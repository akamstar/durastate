package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/internal/logs"
	"github.com/akamstar/durastate/internal/paths"
	"github.com/akamstar/durastate/pkg/api"
	"github.com/spf13/cobra"
)

// pollInterval is how often "dstate logs -f" checks the files.
var pollInterval = 250 * time.Millisecond

type logsOptions struct {
	follow         bool
	last           int
	lastSet        bool
	stdout, stderr bool
	grep           string
	since          string
	asJSON         bool
	logDir         string
}

func newLogsCmd(a *app) *cobra.Command {
	var o logsOptions
	cmd := &cobra.Command{
		Use:   "logs <service[:n]>",
		Short: "Show the output of a service",
		Long: `Show the output of a service, read from its log files. Without an
instance number, every instance of the service is shown, merged by time.

With -f, new lines come from the daemon when it answers, from the files
otherwise.`,
		Example: `  dstate logs api:1 -f
  dstate logs api --stderr --since 1h
  dstate logs worker -n 0 --grep "Exception|Error"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o.lastSet = cmd.Flags().Changed("lines")
			return a.showLogs(cmd.Context(), args[0], o, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&o.follow, "follow", "f", false, "keep printing new lines")
	f.IntVarP(&o.last, "lines", "n", 100, "number of past lines to show, 0 for all")
	f.BoolVar(&o.stdout, "stdout", false, "only the standard output")
	f.BoolVar(&o.stderr, "stderr", false, "only the error output")
	f.StringVar(&o.grep, "grep", "", "only lines matching this regular expression")
	f.StringVar(&o.since, "since", "", "only lines from this time on: a duration (1h, 2d) or a date (2026-11-22T10:00:00Z)")
	f.BoolVar(&o.asJSON, "json", false, "print one JSON object per line")
	f.StringVar(&o.logDir, "log-dir", "", "log directory (default: $"+paths.EnvLogDir+", $"+paths.EnvHome+"/logs or the OS location)")
	cmd.MarkFlagsMutuallyExclusive("stdout", "stderr")
	return cmd
}

func (a *app) showLogs(ctx context.Context, target string, o logsOptions, stdout, stderr io.Writer) error {
	cfg, err := config.Load(a.configPath(""), a.loadOpts)
	if err != nil {
		return reportConfigError(stderr, err)
	}
	instances, svc, err := resolveInstances(cfg, target)
	if err != nil {
		return err
	}
	if o.last < 0 {
		return errors.New("--lines must be 0 or more")
	}
	q := logs.Query{Last: o.last}
	if o.grep != "" {
		re, err := regexp.Compile(o.grep)
		if err != nil {
			return fmt.Errorf("invalid --grep: %w", err)
		}
		q.Match = re.MatchString
	}
	if o.since != "" {
		if !svc.Logs.Timestamps {
			return fmt.Errorf("--since needs timestamps, disabled for %s (logs.timestamps: false)", svc.Name)
		}
		if q.Since, err = parseSince(o.since, time.Now()); err != nil {
			return err
		}
		if !o.lastSet {
			q.Last = 0 // a time range shows all of it
		}
	}
	dir := o.logDir
	if dir == "" {
		dir = a.paths.LogDir()
	}
	both := !o.stdout && !o.stderr
	var sources []logs.Source
	for _, inst := range instances {
		sources = append(sources, logs.Sources(dir, inst, svc.Logs.MergeStderr, svc.Logs.Timestamps, both || o.stdout, both || o.stderr)...)
	}
	exists := false
	for _, s := range sources {
		exists = exists || s.Exists()
	}
	if !exists && !o.follow {
		_, _ = fmt.Fprintf(stderr, "no logs yet for %s in %s\n", target, dir)
		return nil
	}
	p := &recordPrinter{w: stdout, asJSON: o.asJSON, prefix: len(sources) > 1}

	if o.follow {
		if c, err := a.connect(ctx); err == nil {
			defer func() { _ = c.Close() }()
			return a.followDaemon(ctx, c, target, svc.Logs.Timestamps, o, sources, q, p, stderr)
		}
	}

	// Followers start before the history is read, so that no line written
	// in between is lost (it may show twice instead).
	var fls []*logs.Follower
	if o.follow {
		for _, s := range sources {
			fl := logs.Follow(s)
			defer fl.Close()
			fls = append(fls, fl)
		}
	}
	recs, err := logs.Read(sources, q)
	if err != nil {
		return err
	}
	for _, r := range recs {
		p.print(r)
	}
	if !o.follow {
		return nil
	}
	return a.followLogs(ctx, fls, q, p)
}

// followDaemon prints the history from the files, then the new lines sent
// by the daemon. The daemon first sends the lines it got since the files
// were read: a line may show twice, none is missed.
func (a *app) followDaemon(ctx context.Context, c *ipc.Client, target string, stamps bool, o logsOptions,
	sources []logs.Source, q logs.Query, p *recordPrinter, stderr io.Writer) error {
	ctx, stop := a.interruptible(ctx)
	defer stop()
	since := time.Now()
	recs, err := logs.Read(sources, q)
	if err != nil {
		return err
	}
	for _, r := range recs {
		p.print(r)
	}
	s, err := c.Stream(ctx, api.MethodLogsFollow, api.LogsFollowParams{Target: target, Stdout: o.stdout, Stderr: o.stderr, Since: &since})
	if err != nil {
		return callError(err, 0)
	}
	defer s.Close()
	var dropped uint64
	for {
		var l api.LogLine
		err := s.Next(ctx, &l)
		switch {
		case err == io.EOF:
			_, _ = fmt.Fprintln(stderr, "[dstate] the daemon stopped")
			return nil
		case ctx.Err() != nil:
			return nil // interrupted
		case err != nil:
			return callError(err, 0)
		}
		if n := s.Dropped(); n > dropped {
			_, _ = fmt.Fprintf(stderr, "[dstate] %d lines dropped\n", n-dropped)
			dropped = n
		}
		r := logs.RecordOf(l.Instance, logs.Line{Time: l.Time, Stream: streamOf(l.Stream), Text: []byte(l.Line), Truncated: l.Truncated}, stamps)
		if q.Match == nil || q.Match(r.Text) {
			p.print(r)
		}
	}
}

func streamOf(s string) logs.Stream {
	switch s {
	case api.StreamStdout:
		return logs.Stdout
	case api.StreamStderr:
		return logs.Stderr
	}
	return logs.System
}

// followLogs prints new lines until an interrupt or the end of ctx.
func (a *app) followLogs(ctx context.Context, fls []*logs.Follower, q logs.Query, p *recordPrinter) error {
	sigs, stop := a.interrupts()
	defer stop()
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for {
		for _, fl := range fls {
			for _, r := range fl.Poll() {
				if q.Match == nil || q.Match(r.Text) {
					p.print(r)
				}
			}
		}
		select {
		case <-sigs:
			return nil
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// resolveInstances turns "api" or "api:2" into instance names.
func resolveInstances(cfg *config.Config, target string) ([]string, *config.Service, error) {
	name, index, hasIndex := strings.Cut(target, ":")
	svc := cfg.Service(name)
	if svc == nil {
		return nil, nil, fmt.Errorf("unknown service %q", name)
	}
	if hasIndex {
		n, err := strconv.Atoi(index)
		if err != nil || n < 1 || n > svc.Replicas {
			return nil, nil, fmt.Errorf("unknown instance %q: %s has %s", target, name, plural(svc.Replicas, "instance"))
		}
		return []string{target}, svc, nil
	}
	var out []string
	for i := 1; i <= svc.Replicas; i++ {
		out = append(out, fmt.Sprintf("%s:%d", name, i))
	}
	return out, svc, nil
}

// parseSince reads a duration back from now, or an RFC 3339 date.
func parseSince(s string, now time.Time) (time.Time, error) {
	if d, err := config.ParseDuration(s); err == nil {
		return now.Add(-time.Duration(d)), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid --since %q: use a duration (30m, 1h, 2d) or a date (2026-11-22T10:00:00Z)", s)
}

type recordPrinter struct {
	w      io.Writer
	asJSON bool
	prefix bool // several files: show the instance and stream
}

type jsonRecord struct {
	Time     *time.Time `json:"time,omitempty"`
	Instance string     `json:"instance"`
	Stream   string     `json:"stream"`
	Line     string     `json:"line"`
}

func (p *recordPrinter) print(r logs.Record) {
	if p.asJSON {
		j := jsonRecord{Instance: r.Instance, Stream: r.Stream.String(), Line: r.Text}
		if !r.Time.IsZero() {
			j.Time = &r.Time
		}
		b, _ := json.Marshal(j)
		_, _ = fmt.Fprintf(p.w, "%s\n", b)
		return
	}
	if !p.prefix {
		_, _ = fmt.Fprintln(p.w, r.Raw)
		return
	}
	tag := r.Instance
	if r.Stream == logs.Stderr {
		tag += " stderr"
	}
	_, _ = fmt.Fprintf(p.w, "[%s] %s\n", tag, r.Raw)
}
