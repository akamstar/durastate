package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/events"
	"github.com/akamstar/durastate/internal/logs"
	"github.com/akamstar/durastate/internal/paths"
	"github.com/akamstar/durastate/internal/proc"
	"github.com/akamstar/durastate/internal/supervisor"
	"github.com/spf13/cobra"
)

// EnvLogLevel sets the daemon log level when --log-level is not given.
const EnvLogLevel = "DSTATE_LOG_LEVEL"

// runOptions are the flags of "dstate run".
type runOptions struct {
	quiet    bool
	logDir   string
	logLevel string
}

func newRunCmd(a *app) *cobra.Command {
	var o runOptions
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the daemon in the foreground",
		Long: `Run the daemon in the foreground: start the services of the config and
keep them running, printing their output and lifecycle events.

The output of each instance is also written to the log directory, with
the daemon own log (dstate.log). Follow it with "dstate logs".

Ctrl+C stops every service gracefully; a second Ctrl+C kills them.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := a.configPath("")
			cfg, err := config.Load(path, a.loadOpts)
			if err != nil {
				return reportConfigError(cmd.ErrOrStderr(), err)
			}
			if o.logLevel == "" {
				o.logLevel = a.paths.Getenv(EnvLogLevel)
			}
			return a.runDaemon(cmd.Context(), cfg, o, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&o.quiet, "quiet", "q", false, "do not print the output of the services")
	f.StringVar(&o.logDir, "log-dir", "", "log directory (default: $"+paths.EnvLogDir+", $"+paths.EnvHome+"/logs or the OS location)")
	f.StringVar(&o.logLevel, "log-level", "", "daemon log level: debug, info, warn, error (default: $"+EnvLogLevel+" or info)")
	return cmd
}

// interrupts returns the channel of stop requests and a function that
// stops the notifications.
func (a *app) interrupts() (<-chan os.Signal, func()) {
	if a.signals != nil {
		return a.signals()
	}
	c := make(chan os.Signal, 2)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	return c, func() { signal.Stop(c) }
}

func (a *app) manager() (proc.Manager, error) {
	if a.newManager != nil {
		return a.newManager()
	}
	return proc.NewManager()
}

// runDaemon supervises cfg until ctx ends or an interrupt arrives, then
// stops every service. A second interrupt kills what is still running.
func (a *app) runDaemon(ctx context.Context, cfg *config.Config, o runOptions, stdout, stderr io.Writer) error {
	level := slog.LevelInfo
	if o.logLevel != "" {
		var err error
		if level, err = logs.ParseLevel(o.logLevel); err != nil {
			return err
		}
	}
	dir := o.logDir
	if dir == "" {
		dir = a.paths.LogDir()
	}
	dlog, err := logs.OpenDaemonLog(dir, nil, func(msg string, err error) {
		_, _ = fmt.Fprintf(stderr, "%s: %s: %v\n", logs.DaemonLogName, msg, err)
	})
	if err != nil {
		return fmt.Errorf("cannot write to the log directory: %w (choose another one with --log-dir or $%s)", err, paths.EnvLogDir)
	}
	defer dlog.Close()
	log := slog.New(logs.Tee(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}), dlog.Handler(level)))

	sigs, stopSignals := a.interrupts()
	defer stopSignals()
	mgr, err := a.manager()
	if err != nil {
		return err
	}

	lm := logs.NewManager(logs.Options{Dir: dir, Warn: func(instance, msg string, err error) {
		if err != nil {
			log.Warn(msg, "instance", instance, "error", err)
		} else {
			log.Info(msg, "instance", instance)
		}
	}})
	lm.Configure(cfg)
	waitConsole := func() {}
	if !o.quiet {
		waitConsole = startConsole(stdout, lm.Subscribe(logs.Filter{}, consoleQueue))
	}
	closeLogs := func() {
		lm.Close() // ends the console subscription
		waitConsole()
	}

	bus := events.NewBus()
	sub := bus.Subscribe(1024)
	printed := make(chan struct{})
	go func() {
		defer close(printed)
		printEvents(log, sub)
	}()
	stopEvents := func() {
		sub.Close()
		<-printed
		if n := sub.Dropped(); n > 0 {
			log.Warn("events dropped", "count", n)
		}
	}

	sup, err := supervisor.New(supervisor.Deps{Manager: mgr, Bus: bus, Output: lm.Output}, cfg)
	if err != nil {
		closeLogs()
		stopEvents()
		return err
	}
	lm.Watch(bus)
	log.Info("logs", "dir", dir)
	bus.Publish(events.Event{Time: time.Now(), Kind: events.DaemonStarted,
		Message: fmt.Sprintf("%s, %s", cfg.File, plural(len(cfg.Services), "service"))})
	sup.StartAll()

	select {
	case <-sigs:
	case <-ctx.Done():
	}
	log.Info("stopping services, interrupt again to kill them")
	killCtx, kill := context.WithCancel(context.Background())
	defer kill()
	stopped := make(chan struct{})
	go func() {
		select {
		case <-sigs:
			log.Warn("killing services")
			kill()
		case <-stopped:
		}
	}()
	sup.Shutdown(killCtx)
	close(stopped)
	bus.Publish(events.Event{Time: time.Now(), Kind: events.DaemonStopped})
	closeLogs()
	stopEvents()
	return nil
}

// printEvents logs each event until the subscription is closed.
func printEvents(log *slog.Logger, sub *events.Subscription) {
	for e := range sub.C() {
		attrs := []any{}
		if e.Instance != "" {
			attrs = append(attrs, "instance", e.Instance)
		}
		if e.Message != "" {
			attrs = append(attrs, "detail", e.Message)
		}
		log.Log(context.Background(), eventLevel(e.Kind), string(e.Kind), attrs...)
	}
}

func eventLevel(k events.Kind) slog.Level {
	switch k {
	case events.Crashed, events.StartFailed, events.WaitTimeout:
		return slog.LevelWarn
	case events.CrashLoop:
		return slog.LevelError
	}
	return slog.LevelInfo
}
