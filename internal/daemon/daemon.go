// Package daemon assembles the components of a running dstate: daemon log,
// instance logs, event bus and history, supervisor, and IPC server. "dstate
// run" and the OS service (plan 07) both run a Daemon.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/events"
	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/internal/logs"
	"github.com/akamstar/durastate/internal/paths"
	"github.com/akamstar/durastate/internal/proc"
	"github.com/akamstar/durastate/internal/supervisor"
	"github.com/akamstar/durastate/pkg/api"
)

// ipcShutdownWait bounds the end of the IPC server once the services are
// stopped: its streams end at once and no call is left but quick ones.
const ipcShutdownWait = 5 * time.Second

// Options configures a Daemon. LogDir and IPCAddress are required.
type Options struct {
	Version    string // e.g. "dstate 0.4.0", sent to clients
	LogDir     string
	LogLevel   slog.Level
	IPCAddress string
	IPCGroup   string // group of the operators; the OS default when empty
	Quiet      bool   // do not print the output of the services
	// Interactive tells that a second interrupt kills the services: the
	// stop message says so.
	Interactive bool
	Stdout      io.Writer // output of the services, unless Quiet
	Stderr      io.Writer // daemon log, besides the dstate.log file
	Manager     proc.Manager
}

// Daemon runs a config until it is asked to stop.
type Daemon struct {
	cfg *config.Config
	o   Options

	shutdownOnce sync.Once
	shutdownCh   chan struct{}
	killCtx      context.Context
	kill         context.CancelFunc
	stopping     atomic.Bool
}

// New returns a daemon for cfg. Nothing runs before Run.
func New(cfg *config.Config, o Options) *Daemon {
	if o.Stdout == nil {
		o.Stdout = io.Discard
	}
	if o.Stderr == nil {
		o.Stderr = io.Discard
	}
	killCtx, kill := context.WithCancel(context.Background())
	return &Daemon{cfg: cfg, o: o, shutdownCh: make(chan struct{}), killCtx: killCtx, kill: kill}
}

// Shutdown asks Run to stop every service gracefully and return. It does
// not wait and may be called at any time, more than once.
func (d *Daemon) Shutdown() { d.shutdownOnce.Do(func() { close(d.shutdownCh) }) }

// Kill asks for a shutdown that kills the services still running.
func (d *Daemon) Kill() {
	d.Shutdown()
	d.kill()
}

// Run starts the IPC server, then the services, and supervises them until
// ctx ends or Shutdown is called; it then stops everything and returns
// nil. Errors are returned before any service starts. Run is called once.
func (d *Daemon) Run(ctx context.Context) error {
	defer d.kill()
	dlog, err := logs.OpenDaemonLog(d.o.LogDir, nil, func(msg string, err error) {
		_, _ = fmt.Fprintf(d.o.Stderr, "%s: %s: %v\n", logs.DaemonLogName, msg, err)
	})
	if err != nil {
		return fmt.Errorf("cannot write to the log directory: %w (choose another one with --log-dir or $%s)", err, paths.EnvLogDir)
	}
	defer dlog.Close()
	log := slog.New(logs.Tee(slog.NewTextHandler(d.o.Stderr, &slog.HandlerOptions{Level: d.o.LogLevel}), dlog.Handler(d.o.LogLevel)))

	mgr := d.o.Manager
	if mgr == nil {
		if mgr, err = proc.NewManager(); err != nil {
			return err
		}
	}
	listener, identify, err := ipc.Listen(ipc.ListenConfig{Address: d.o.IPCAddress, Group: d.o.IPCGroup})
	if err != nil {
		if errors.Is(err, ipc.ErrAddressInUse) {
			return fmt.Errorf("%w (use --ipc or $%s to run a second daemon)", err, paths.EnvIPC)
		}
		return err
	}

	lm := logs.NewManager(logs.Options{Dir: d.o.LogDir, Warn: func(instance, msg string, err error) {
		if err != nil {
			log.Warn(msg, "instance", instance, "error", err)
		} else {
			log.Info(msg, "instance", instance)
		}
	}})
	lm.Configure(d.cfg)
	waitConsole := func() {}
	if !d.o.Quiet {
		waitConsole = startConsole(d.o.Stdout, lm.Subscribe(logs.Filter{}, consoleQueue))
	}
	bus := events.NewBus()
	history := events.NewHistory(bus, 0)
	stopEvents := printEvents(log, bus)
	closeAll := func() {
		lm.Close() // ends the console subscription
		waitConsole()
		history.Close()
		stopEvents()
	}

	sup, err := supervisor.New(supervisor.Deps{Manager: mgr, Bus: bus, Output: lm.Output}, d.cfg)
	if err != nil {
		_ = listener.Close()
		closeAll()
		return err
	}
	h := &handlers{
		sup: sup, logs: lm, history: history, log: log,
		info: api.DaemonInfo{
			Version: d.o.Version, ProtocolVersion: api.ProtocolVersion, PID: os.Getpid(),
			StartedAt: time.Now(), ConfigFile: d.cfg.File, LogDir: d.o.LogDir, IPCAddress: d.o.IPCAddress,
		},
		killCtx: d.killCtx, stopping: d.stopping.Load, shutdown: d.Shutdown, tailBytes: defaultTailBytes,
	}
	srv, err := ipc.NewServer(ipc.Options{Methods: h.methods(), Identify: identify, Version: d.o.Version, Log: log})
	if err != nil {
		_ = listener.Close()
		sup.Shutdown(context.Background())
		closeAll()
		return err
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()

	lm.Watch(bus)
	log.Info("logs", "dir", d.o.LogDir)
	log.Info("ipc", "address", d.o.IPCAddress)
	bus.Publish(events.Event{Time: time.Now(), Kind: events.DaemonStarted,
		Message: fmt.Sprintf("%s, %s", d.cfg.File, plural(len(d.cfg.Services), "service"))})
	sup.StartAll()

	select {
	case <-ctx.Done():
	case <-d.shutdownCh:
	}
	d.stopping.Store(true)
	if d.o.Interactive {
		log.Info("stopping services, interrupt again to kill them")
	} else {
		log.Info("stopping services")
	}
	stopped := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-d.killCtx.Done():
		case <-stopped:
			// Both may be ready at once: the kill must still be logged.
			if d.killCtx.Err() == nil {
				return
			}
		}
		log.Warn("killing services")
	}()
	sup.Shutdown(d.killCtx)
	close(stopped)
	<-watched
	bus.Publish(events.Event{Time: time.Now(), Kind: events.DaemonStopped})
	history.Close() // ends events.follow streams after daemon_stopped

	ipcCtx, cancel := context.WithTimeout(context.Background(), ipcShutdownWait)
	srv.Shutdown(ipcCtx)
	cancel()
	if err := <-served; !errors.Is(err, ipc.ErrServerClosed) {
		log.Error("ipc server failed", "error", err)
	}
	closeAll()
	return nil
}

// printEvents logs each event of bus until the returned function is
// called; it then waits for the logger.
func printEvents(log *slog.Logger, bus *events.Bus) (stop func()) {
	sub := bus.Subscribe(1024)
	done := make(chan struct{})
	go func() {
		defer close(done)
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
	}()
	return func() {
		sub.Close()
		<-done
		if n := sub.Dropped(); n > 0 {
			log.Warn("events dropped", "count", n)
		}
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

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}
