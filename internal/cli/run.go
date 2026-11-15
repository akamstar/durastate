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
	"github.com/akamstar/durastate/internal/proc"
	"github.com/akamstar/durastate/internal/supervisor"
	"github.com/spf13/cobra"
)

func newRunCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run the daemon in the foreground",
		Long: `Run the daemon in the foreground: start the services of the config and
keep them running, printing their output and lifecycle events.

Ctrl+C stops every service gracefully; a second Ctrl+C kills them.
There is no control from another terminal yet.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := a.configPath("")
			cfg, err := config.Load(path, a.loadOpts)
			if err != nil {
				return reportConfigError(cmd.ErrOrStderr(), err)
			}
			return a.runDaemon(cmd.Context(), cfg, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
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
func (a *app) runDaemon(ctx context.Context, cfg *config.Config, stdout, stderr io.Writer) error {
	sigs, stopSignals := a.interrupts()
	defer stopSignals()

	mgr, err := a.manager()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	out := newConsole(stdout)
	defer out.close()
	bus := events.NewBus()
	sub := bus.Subscribe(1024)
	printed := make(chan struct{})
	go func() {
		defer close(printed)
		printEvents(log, sub)
	}()

	sup, err := supervisor.New(supervisor.Deps{Manager: mgr, Bus: bus, Output: out.writers}, cfg)
	if err != nil {
		sub.Close()
		<-printed
		return err
	}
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

	sub.Close()
	<-printed
	if n := sub.Dropped(); n > 0 {
		log.Warn("events dropped", "count", n)
	}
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
