package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/akamstar/durastate/pkg/api"
	"github.com/spf13/cobra"
)

type eventsOptions struct {
	follow bool
	last   int
	since  string
	asJSON bool
}

func newEventsCmd(a *app) *cobra.Command {
	var o eventsOptions
	cmd := &cobra.Command{
		Use:   "events",
		Short: "Show what happened to the services",
		Long: `Show the last lifecycle events kept by the daemon (starts, stops,
crashes, restarts), oldest first. With -f, keep printing new ones.`,
		Example: `  dstate events
  dstate events -f
  dstate events --since 1h -n 0`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.showEvents(cmd.Context(), o, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&o.follow, "follow", "f", false, "keep printing new events")
	f.IntVarP(&o.last, "lines", "n", 50, "number of past events to show, 0 for all")
	f.StringVar(&o.since, "since", "", "only events from this time on: a duration (1h, 2d) or a date (2026-11-22T10:00:00Z)")
	f.BoolVar(&o.asJSON, "json", false, "print one JSON object per line")
	return cmd
}

func (a *app) showEvents(ctx context.Context, o eventsOptions, stdout, stderr io.Writer) error {
	if o.last < 0 {
		return errors.New("--lines must be 0 or more")
	}
	var since *time.Time
	if o.since != "" {
		t, err := parseSince(o.since, time.Now())
		if err != nil {
			return err
		}
		since = &t
	}
	emit := func(e api.Event) {
		if o.asJSON {
			b, _ := json.Marshal(e)
			_, _ = fmt.Fprintf(stdout, "%s\n", b)
			return
		}
		_, _ = fmt.Fprintln(stdout, eventLine(e))
	}
	if !o.follow {
		var r api.EventsListResult
		if err := a.call(ctx, callTimeout, api.MethodEventsList, api.EventsListParams{N: o.last, Since: since}, &r); err != nil {
			return err
		}
		for _, e := range r.Events {
			emit(e)
		}
		return nil
	}

	ctx, stop := a.interruptible(ctx)
	defer stop()
	c, err := a.connect(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer func() { _ = c.Close() }()
	s, err := c.Stream(ctx, api.MethodEventsFollow, api.EventsFollowParams{History: true, N: o.last, Since: since})
	if err != nil {
		return callError(err, 0)
	}
	defer s.Close()
	var dropped uint64
	for {
		var e api.Event
		err := s.Next(ctx, &e)
		switch {
		case err == io.EOF:
			return nil // the daemon stopped: daemon_stopped was the last event
		case ctx.Err() != nil:
			return nil // interrupted
		case err != nil:
			return callError(err, 0)
		}
		if n := s.Dropped(); n > dropped {
			_, _ = fmt.Fprintf(stderr, "[dstate] %d events dropped\n", n-dropped)
			dropped = n
		}
		emit(e)
	}
}

// eventLine prints "2026-11-28 10:00:01 crashed api:1 exit code 3".
func eventLine(e api.Event) string {
	parts := []string{e.Time.Local().Format(time.DateTime), e.Kind}
	switch {
	case e.Instance != "":
		parts = append(parts, e.Instance)
	case e.Service != "":
		parts = append(parts, e.Service)
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	return strings.Join(parts, " ")
}
