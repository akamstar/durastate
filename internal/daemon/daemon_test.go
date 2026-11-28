package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/internal/testutil/ipctest"
	"github.com/akamstar/durastate/pkg/api"
)

type running struct {
	d      *Daemon
	addr   string
	logDir string
	stdout *syncBuffer
	stderr *syncBuffer
	done   chan error
	mgr    *fakeManager
}

func startDaemon(t *testing.T, yaml string, edit func(*Options)) *running {
	t.Helper()
	r := &running{addr: ipctest.Address(t), logDir: filepath.Join(t.TempDir(), "logs"),
		stdout: &syncBuffer{}, stderr: &syncBuffer{}, done: make(chan error, 1), mgr: &fakeManager{}}
	o := Options{Version: "dstate test", LogDir: r.logDir, IPCAddress: r.addr,
		Stdout: r.stdout, Stderr: r.stderr, Manager: r.mgr}
	if edit != nil {
		edit(&o)
	}
	r.d = New(loadConfig(t, yaml), o)
	go func() { r.done <- r.d.Run(context.Background()) }()
	t.Cleanup(func() {
		r.d.Kill()
		select {
		case err := <-r.done:
			if err != nil {
				t.Errorf("Run = %v", err)
			}
		case <-time.After(wait):
			t.Error("daemon did not stop")
		}
	})
	return r
}

// dial connects once the daemon listens.
func (r *running) dial(t *testing.T) *ipc.Client {
	t.Helper()
	var c *ipc.Client
	eventually(t, "daemon listening", func() bool {
		var err error
		c, err = ipc.Dial(ctxTimeout(t), ipc.Dialer(r.addr), "test")
		return err == nil
	})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (r *running) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		r.done <- err // for the cleanup
		return err
	case <-time.After(wait):
		t.Fatalf("Run did not return:\n%s", r.stderr)
		return nil
	}
}

func TestRunServesAndShutsDown(t *testing.T) {
	r := startDaemon(t, `services:
  api:
    command: [fake, "out:hello", "stop:20ms"]
    stop_timeout: 5s
`, nil)
	c := r.dial(t)
	if c.Hello().Daemon != "dstate test" || c.Hello().Role != api.RoleAdmin {
		t.Errorf("hello %+v, want admin (owner rule)", c.Hello())
	}
	var info api.DaemonInfo
	if err := c.Call(ctxTimeout(t), api.MethodDaemonInfo, nil, &info); err != nil {
		t.Fatal(err)
	}
	if info.PID != os.Getpid() || info.IPCAddress != r.addr || info.LogDir != r.logDir || info.StartedAt.IsZero() ||
		!strings.HasSuffix(info.ConfigFile, "dstate.yaml") {
		t.Errorf("info %+v", info)
	}
	eventually(t, "api running", func() bool {
		var st api.StatusResult
		return c.Call(ctxTimeout(t), api.MethodStatus, nil, &st) == nil && len(st.Instances) == 1 && st.Instances[0].State == "running"
	})
	eventually(t, "console output", func() bool { return strings.Contains(r.stdout.String(), "[api:1] hello") })

	ev, err := c.Stream(ctxTimeout(t), api.MethodEventsFollow, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	if err := c.Call(ctxTimeout(t), api.MethodDaemonShutdown, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for {
		var e api.Event
		if err := ev.Next(ctxTimeout(t), &e); err != nil {
			break
		}
		kinds = append(kinds, e.Kind)
	}
	if got := strings.Join(kinds, " "); !strings.Contains(got, "stopped") || !strings.HasSuffix(got, "daemon_stopped") {
		t.Errorf("events during shutdown: %s", got)
	}
	logs := r.stderr.String()
	for _, want := range []string{"msg=\"shutdown requested\"", "msg=\"stopping services\"", "msg=daemon_stopped", "ipc address="} {
		if !strings.Contains(logs, want) {
			t.Errorf("daemon log misses %s:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "interrupt again") {
		t.Error("kill hint printed by a daemon that is not interactive")
	}
	if _, err := ipc.Dial(ctxTimeout(t), ipc.Dialer(r.addr), "test"); !errors.Is(err, ipc.ErrNotRunning) {
		t.Errorf("dial after shutdown = %v, want ErrNotRunning", err)
	}
}

func TestRunListensBeforeStarting(t *testing.T) {
	first := startDaemon(t, "services:\n  api:\n    command: [fake]\n", nil)
	first.dial(t)
	second := New(loadConfig(t, "services:\n  api:\n    command: [fake]\n"), Options{
		LogDir: filepath.Join(t.TempDir(), "logs"), IPCAddress: first.addr, Manager: first.mgr})
	before := first.mgr.startCount()
	err := second.Run(context.Background())
	if !errors.Is(err, ipc.ErrAddressInUse) || !strings.Contains(err.Error(), "DSTATE_IPC") {
		t.Fatalf("second daemon: %v, want ErrAddressInUse with a hint", err)
	}
	if first.mgr.startCount() != before {
		t.Error("the refused daemon started services")
	}
}

func TestRunInteractiveKill(t *testing.T) {
	r := startDaemon(t, `services:
  stubborn:
    command: [fake, "ignore"]
    stop_timeout: 1h
`, func(o *Options) { o.Interactive = true; o.Quiet = true })
	c := r.dial(t)
	eventually(t, "running", func() bool {
		var st api.StatusResult
		return c.Call(ctxTimeout(t), api.MethodStatus, nil, &st) == nil && st.Instances[0].State == "running"
	})
	r.d.Shutdown()
	eventually(t, "stop hint", func() bool {
		return strings.Contains(r.stderr.String(), "stopping services, interrupt again to kill them")
	})
	// While stopping, reads work and changes are refused.
	var st api.StatusResult
	if err := c.Call(ctxTimeout(t), api.MethodStatus, nil, &st); err != nil || st.Instances[0].State != "stopping" {
		t.Errorf("status while stopping: %+v, %v", st, err)
	}
	if err := c.Call(ctxTimeout(t), api.MethodServiceStart, api.ServiceParams{All: true}, nil); apiCode(err) != api.CodeUnavailable {
		t.Errorf("start while stopping: %v", err)
	}
	r.d.Kill()
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
	if r.mgr.killed() != 1 || !strings.Contains(r.stderr.String(), "killing services") {
		t.Errorf("%d killed, log:\n%s", r.mgr.killed(), r.stderr)
	}
	if r.stdout.String() != "" {
		t.Errorf("quiet daemon printed %q", r.stdout)
	}
}

func TestRunKillLogged(t *testing.T) {
	// Kill without a prior Shutdown: the stop ends at once, and the kill
	// must be logged however the race between both ends goes.
	for i := range 5 {
		r := startDaemon(t, "services:\n  api:\n    command: [fake, ignore]\n", nil)
		r.dial(t)
		r.d.Kill()
		if err := r.wait(t); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(r.stderr.String(), "killing services") {
			t.Fatalf("run %d: kill not logged:\n%s", i, r.stderr)
		}
	}
}

func TestRunContextCancel(t *testing.T) {
	addr := ipctest.Address(t)
	d := New(loadConfig(t, "services:\n  api:\n    command: [fake]\n"), Options{
		LogDir: filepath.Join(t.TempDir(), "logs"), IPCAddress: addr, Manager: &fakeManager{}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	eventually(t, "listening", func() bool {
		c, err := ipc.Dial(ctxTimeout(t), ipc.Dialer(addr), "test")
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(wait):
		t.Fatal("Run ignored the context")
	}
}

func TestRunErrors(t *testing.T) {
	cfg := loadConfig(t, "services:\n  api:\n    command: [fake]\n")
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The log directory cannot be created.
	err := New(cfg, Options{LogDir: filepath.Join(file, "logs"), IPCAddress: ipctest.Address(t), Manager: &fakeManager{}}).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "log directory") {
		t.Errorf("bad log dir: %v", err)
	}
	// The address cannot be listened on.
	bad := filepath.Join(file, "d.sock")
	if strings.HasPrefix(ipctest.Address(t), `\\`) {
		bad = `\.\notapipe\dstate`
	}
	err = New(cfg, Options{LogDir: t.TempDir(), IPCAddress: bad, Manager: &fakeManager{}}).Run(context.Background())
	if err == nil || errors.Is(err, ipc.ErrAddressInUse) {
		t.Errorf("bad address: %v", err)
	}
}

func TestPlural(t *testing.T) {
	if plural(1, "service") != "1 service" || plural(0, "service") != "0 services" || plural(2, "service") != "2 services" {
		t.Error("plural")
	}
}
