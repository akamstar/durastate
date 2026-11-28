package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/internal/paths"
	"github.com/akamstar/durastate/internal/testutil/ipctest"
	"github.com/akamstar/durastate/pkg/api"
)

// fakeDaemon serves test methods on in-memory connections.
type fakeDaemon struct {
	t    *testing.T
	l    *ipctest.Listener
	role api.Role

	mu    sync.Mutex
	calls []string // "method params"
}

func newFakeDaemon(t *testing.T, role api.Role, methods ipc.Methods) *fakeDaemon {
	t.Helper()
	f := &fakeDaemon{t: t, l: ipctest.NewListener(), role: role}
	for name, m := range methods {
		m := m
		record := func(c *ipc.Call) { f.record(name, c.Params) }
		if m.Call != nil {
			call := m.Call
			m.Call = func(c *ipc.Call) (any, error) { record(c); return call(c) }
		} else {
			stream := m.Stream
			m.Stream = func(c *ipc.Call) error { record(c); return stream(c) }
		}
		methods[name] = m
	}
	srv, err := ipc.NewServer(ipc.Options{Methods: methods, Identify: ipctest.Identify, Version: "dstate fake"})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(f.l) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		if err := <-served; !errors.Is(err, ipc.ErrServerClosed) {
			t.Errorf("Serve = %v", err)
		}
	})
	return f
}

func (f *fakeDaemon) record(method string, params json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method+" "+string(params))
}

func (f *fakeDaemon) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeDaemon) setup(a *app) {
	a.newDialer = func(string) ipc.DialFunc { return f.l.Dialer(f.role) }
}

func (f *fakeDaemon) run(args ...string) result {
	f.t.Helper()
	return runAppWith(f.t, f.setup, nil, args...)
}

var t0 = time.Date(2026, 11, 28, 10, 0, 0, 0, time.Local)

func statusMethod(insts ...api.InstanceStatus) ipc.Method {
	return ipc.Method{Role: api.RoleOperator, Call: func(c *ipc.Call) (any, error) {
		var p api.StatusParams
		if err := c.Decode(&p); err != nil {
			return nil, err
		}
		if p.Service == "nope" {
			return nil, api.Errorf(api.CodeNotFound, "unknown service %q", p.Service)
		}
		out := api.StatusResult{Instances: []api.InstanceStatus{}}
		for _, st := range insts {
			if p.Service == "" || st.Service == p.Service {
				out.Instances = append(out.Instances, st)
			}
		}
		return out, nil
	}}
}

func TestNotRunning(t *testing.T) {
	addr := ipctest.Address(t)
	for _, args := range [][]string{
		{"status"}, {"start", "api"}, {"stop", "api"}, {"restart", "api"}, {"events"}, {"events", "-f"},
	} {
		r := runApp(t, map[string]string{"DSTATE_IPC": addr}, args...)
		if ExitCode(r.err) != ExitUnreachable {
			t.Errorf("%v: exit %d (%v), want %d", args, ExitCode(r.err), r.err, ExitUnreachable)
			continue
		}
		want := `dstate daemon is not running (no answer on ` + addr + `): start it with "dstate run" or "dstate daemon start"`
		if r.err.Error() != want {
			t.Errorf("%v: %q", args, r.err)
		}
	}
}

func TestIPCFlagWins(t *testing.T) {
	a := &app{paths: resolver(map[string]string{"DSTATE_IPC": "/env.sock"})}
	if a.ipcAddress() != "/env.sock" {
		t.Errorf("env address: %s", a.ipcAddress())
	}
	a.ipcFlag = "/flag.sock"
	if a.ipcAddress() != "/flag.sock" {
		t.Errorf("flag address: %s", a.ipcAddress())
	}
	r := runApp(t, map[string]string{"DSTATE_IPC": "/env.sock"}, "status", "--ipc", ipctest.Address(t))
	if ExitCode(r.err) != ExitUnreachable || strings.Contains(r.err.Error(), "/env.sock") {
		t.Errorf("--ipc not used: %v", r.err)
	}
}

func TestForbidden(t *testing.T) {
	f := newFakeDaemon(t, api.RoleNone, ipc.Methods{api.MethodStatus: statusMethod()})
	r := f.run("status")
	if ExitCode(r.err) != ExitError || !strings.Contains(r.err.Error(), "run as root or add your account to the dstate group") {
		t.Errorf("unix: exit %d, %v", ExitCode(r.err), r.err)
	}
	r = runAppWith(t, func(a *app) { f.setup(a); a.paths.GOOS = "windows" }, nil, "status")
	if !strings.Contains(fmt.Sprint(r.err), "elevated terminal or add your account to the dstate-users group") {
		t.Errorf("windows: %v", r.err)
	}
}

func TestDialErrors(t *testing.T) {
	a := &app{paths: resolver(nil)}
	verr := fmt.Errorf("%w: %w", ipc.ErrVersion, api.Errorf(api.CodeUnsupportedVersion, "the daemon speaks protocol 1, the client needs 2"))
	cases := []struct {
		err  error
		code int
		want string
	}{
		{verr, ExitError, "the daemon speaks protocol 1, the client needs 2: restart the daemon with this version (dstate daemon restart)"},
		{fmt.Errorf("no answer: %w", context.DeadlineExceeded), ExitUnreachable, "the dstate daemon does not answer on X"},
		{errors.New("boom"), ExitError, "cannot talk to the daemon on X: boom"},
	}
	for _, c := range cases {
		err := a.dialError("X", c.err)
		if ExitCode(err) != c.code || err.Error() != c.want {
			t.Errorf("%v: exit %d %q", c.err, ExitCode(err), err)
		}
	}
	if err := callError(context.DeadlineExceeded, time.Minute); !strings.Contains(err.Error(), "within 1m0s") {
		t.Errorf("timeout: %v", err)
	}
	if err := callError(api.Errorf(api.CodeUnavailable, "the daemon is shutting down"), 0); err.Error() != "the daemon cannot do it now: the daemon is shutting down" {
		t.Errorf("unavailable: %v", err)
	}
	if err := callError(api.Errorf(api.CodeNotFound, `unknown service "x"`), 0); err.Error() != `unknown service "x"` {
		t.Errorf("not found: %v", err)
	}
}

func TestStatusCommand(t *testing.T) {
	started := time.Now().Add(-3 * time.Minute)
	f := newFakeDaemon(t, api.RoleOperator, ipc.Methods{api.MethodStatus: statusMethod(
		api.InstanceStatus{Name: "api:1", Service: "api", Index: 1, State: "running", PID: 4242, StartedAt: &started, Restarts: 2},
		api.InstanceStatus{Name: "worker:1", Service: "worker", Index: 1, State: "stopped"},
	)})
	r := f.run("status")
	if r.err != nil {
		t.Fatal(r.err)
	}
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "INSTANCE  STATE    PID   UPTIME  RESTARTS") ||
		!strings.HasPrefix(lines[1], "api:1     running  4242  3m0") || !strings.HasPrefix(lines[2], "worker:1  stopped  -     -       0") {
		t.Errorf("table:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "\x1b[") {
		t.Error("colors written to a buffer")
	}

	r = f.run("ps", "worker", "--json")
	var res api.StatusResult
	if err := json.Unmarshal([]byte(r.stdout), &res); err != nil || len(res.Instances) != 1 || res.Instances[0].Name != "worker:1" {
		t.Errorf("json: %v %s", err, r.stdout)
	}
	r = f.run("ls", "nope")
	if ExitCode(r.err) != ExitError || r.err.Error() != `unknown service "nope"` {
		t.Errorf("unknown service: %v", r.err)
	}
}

func TestRenderStatus(t *testing.T) {
	now := t0
	started := now.Add(-26 * time.Hour)
	next := now.Add(25 * time.Second)
	insts := []api.InstanceStatus{
		{Name: "api:1", State: "running", PID: 7, StartedAt: &started},
		{Name: "flaky:1", State: "crash_loop", CrashLoop: true, NextAttempt: &next, Restarts: 9, LastExit: &api.ExitStatus{Code: 3}},
		{Name: "flaky:2", State: "backoff", NextAttempt: &next, LastExit: &api.ExitStatus{Code: -1, Signal: "killed"}},
		{Name: "php:1", State: "stopped", LastStop: &api.StopReport{Forced: true, DurationMS: 30000}},
		{Name: "job:1", State: "exited", LastExit: &api.ExitStatus{Code: 0}},
	}
	var b strings.Builder
	renderStatus(&b, insts, now, false)
	want := []string{
		"INSTANCE  STATE       PID  UPTIME  RESTARTS  INFO",
		"api:1     running     7    1d02h   0",
		"flaky:1   crash_loop  -    -       9         crash loop, next try in 25s, last exit: code 3",
		"flaky:2   backoff     -    -       0         next try in 25s, last exit: signal killed",
		"php:1     stopped     -    -       0         killed after 30s",
		"job:1     exited      -    -       0         last exit: code 0",
	}
	if got := strings.Split(strings.TrimRight(b.String(), "\n"), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	b.Reset()
	renderStatus(&b, insts[:1], now, true)
	lines := strings.Split(b.String(), "\n")
	if lines[1] != "api:1     "+colorGreen+"running"+colorReset+"  7    1d02h   0" {
		t.Errorf("colored row %q", lines[1])
	}
	if strings.Contains(lines[0], "\x1b[") {
		t.Error("header colored")
	}
}

func TestShortDurations(t *testing.T) {
	cases := map[time.Duration]string{
		-time.Second:                          "0s",
		42 * time.Second:                      "42s",
		3*time.Minute + 12*time.Second:        "3m12s",
		2*time.Hour + 5*time.Minute:           "2h05m",
		3*24*time.Hour + 4*time.Hour:          "3d04h",
		59*time.Second + 600*time.Millisecond: "1m00s",
	}
	for d, want := range cases {
		if got := shortDuration(d); got != want {
			t.Errorf("shortDuration(%v) = %s, want %s", d, got, want)
		}
	}
	for ms, want := range map[int64]string{0: "0s", 120: "120ms", 1234: "1.2s", 30000: "30s"} {
		if got := stopDuration(ms); got != want {
			t.Errorf("stopDuration(%d) = %s, want %s", ms, got, want)
		}
	}
}

func TestUseColor(t *testing.T) {
	term := &app{paths: resolver(nil), isTerminal: func(io.Writer) bool { return true }}
	if !term.useColor(&strings.Builder{}) {
		t.Error("terminal without NO_COLOR: no colors")
	}
	term.paths = resolver(map[string]string{"NO_COLOR": "1"})
	if term.useColor(&strings.Builder{}) {
		t.Error("NO_COLOR ignored")
	}
	plain := &app{paths: resolver(nil)}
	if plain.useColor(&strings.Builder{}) {
		t.Error("colors for a writer that is not a file")
	}
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if plain.useColor(f) {
		t.Error("colors for a regular file")
	}
}

func resolver(env map[string]string) paths.Resolver {
	return paths.Resolver{GOOS: "linux", Getenv: func(k string) string { return env[k] }}
}
