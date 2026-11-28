package cli

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/daemon"
	"github.com/akamstar/durastate/internal/logs"
	"github.com/akamstar/durastate/internal/paths"
	"github.com/akamstar/durastate/internal/proc"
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
	var mgr proc.Manager
	if a.newManager != nil {
		var err error
		if mgr, err = a.newManager(); err != nil {
			return err
		}
	}
	d := daemon.New(cfg, daemon.Options{
		Version:     "dstate " + orDefault(a.info.Version, "dev"),
		LogDir:      dir,
		LogLevel:    level,
		IPCAddress:  a.paths.IPCAddress(),
		Quiet:       o.quiet,
		Interactive: true,
		Stdout:      stdout,
		Stderr:      stderr,
		Manager:     mgr,
	})

	sigs, stopSignals := a.interrupts()
	defer stopSignals()
	done := make(chan struct{})
	defer close(done)
	go func() {
		for n := 0; n < 2; n++ {
			select {
			case <-sigs:
			case <-done:
				return
			}
			if n == 0 {
				d.Shutdown()
			} else {
				d.Kill()
			}
		}
	}()
	return d.Run(ctx)
}
