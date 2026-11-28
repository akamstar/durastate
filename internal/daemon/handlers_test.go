package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/events"
	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/internal/logs"
	"github.com/akamstar/durastate/internal/supervisor"
	"github.com/akamstar/durastate/internal/testutil/ipctest"
	"github.com/akamstar/durastate/pkg/api"
)

// harness runs the handlers behind a real IPC server on in-memory
// connections, with a real supervisor driving fake processes.
type harness struct {
	t         *testing.T
	mgr       *fakeManager
	sup       *supervisor.Supervisor
	lm        *logs.Manager
	bus       *events.Bus
	history   *events.History
	h         *handlers
	l         *ipctest.Listener
	srv       *ipc.Server
	stopping  atomic.Bool
	shutdowns atomic.Int32
	kill      context.CancelFunc
	logs      *syncBuffer
}

const testConfig = `services:
  api:
    command: [fake, "out:hello from api", "err:oops from api", "stop:50ms"]
    replicas: 2
    stop_timeout: 5s
  worker:
    command: [fake, "out:working"]
    stop_timeout: 5s
  later:
    command: [fake]
    autostart: false
`

func newHarness(t *testing.T, yaml string) *harness {
	t.Helper()
	cfg := loadConfig(t, yaml)
	hs := &harness{t: t, mgr: &fakeManager{}, bus: events.NewBus(), l: ipctest.NewListener(), logs: &syncBuffer{}}
	hs.lm = logs.NewManager(logs.Options{Dir: t.TempDir()})
	hs.lm.Configure(cfg)
	history := events.NewHistory(hs.bus, 0)
	hs.history = history
	sup, err := supervisor.New(supervisor.Deps{Manager: hs.mgr, Bus: hs.bus, Output: hs.lm.Output}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	hs.sup = sup
	hs.lm.Watch(hs.bus)
	killCtx, kill := context.WithCancel(context.Background())
	hs.kill = kill
	log := slog.New(slog.NewTextHandler(hs.logs, nil))
	hs.h = &handlers{
		sup: sup, logs: hs.lm, history: history, log: log,
		info:    api.DaemonInfo{Version: "dstate test", ProtocolVersion: api.ProtocolVersion, PID: 7, ConfigFile: cfg.File},
		killCtx: killCtx, stopping: hs.stopping.Load, shutdown: func() { hs.shutdowns.Add(1) },
		tailBytes: defaultTailBytes,
	}
	hs.srv, err = ipc.NewServer(ipc.Options{Methods: hs.h.methods(), Identify: ipctest.Identify, Version: "dstate test", Log: log})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- hs.srv.Serve(hs.l) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		hs.srv.Shutdown(ctx)
		if err := <-served; !errors.Is(err, ipc.ErrServerClosed) {
			t.Errorf("Serve = %v", err)
		}
		kill()
		sup.Shutdown(context.Background())
		hs.lm.Close()
		history.Close()
	})
	return hs
}

func (hs *harness) client(role api.Role) *ipc.Client {
	hs.t.Helper()
	c, err := ipc.Dial(ctxTimeout(hs.t), hs.l.Dialer(role), "test")
	if err != nil {
		hs.t.Fatal(err)
	}
	hs.t.Cleanup(func() { _ = c.Close() })
	return c
}

// started starts the autostart services and waits until they run.
func (hs *harness) started() {
	hs.t.Helper()
	hs.sup.StartAll()
	hs.waitStates(map[string]string{"api:1": "running", "api:2": "running", "worker:1": "running", "later:1": "stopped"})
}

func (hs *harness) status(c *ipc.Client, service string) []api.InstanceStatus {
	hs.t.Helper()
	var r api.StatusResult
	if err := c.Call(ctxTimeout(hs.t), api.MethodStatus, api.StatusParams{Service: service}, &r); err != nil {
		hs.t.Fatal(err)
	}
	return r.Instances
}

// waitStates waits until the listed instances are in the given states.
func (hs *harness) waitStates(want map[string]string) {
	hs.t.Helper()
	eventually(hs.t, "states "+mapString(want), func() bool {
		for _, st := range hs.sup.Status() {
			if w, ok := want[st.Name]; ok && string(st.State) != w {
				return false
			}
		}
		return true
	})
}

func mapString(m map[string]string) string {
	var parts []string
	for k, v := range m {
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

func apiCode(err error) api.ErrorCode {
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

func TestMethodTable(t *testing.T) {
	// Every method of the protocol is served, with the role of the plan.
	want := map[string]api.Role{
		api.MethodStatus:         api.RoleOperator,
		api.MethodServiceStart:   api.RoleOperator,
		api.MethodServiceStop:    api.RoleOperator,
		api.MethodServiceRestart: api.RoleOperator,
		api.MethodLogsTail:       api.RoleOperator,
		api.MethodLogsFollow:     api.RoleOperator,
		api.MethodEventsList:     api.RoleOperator,
		api.MethodEventsFollow:   api.RoleOperator,
		api.MethodDaemonInfo:     api.RoleOperator,
		api.MethodDaemonShutdown: api.RoleAdmin,
	}
	ms := (&handlers{}).methods()
	if len(ms) != len(want) {
		t.Errorf("%d methods, want %d", len(ms), len(want))
	}
	for name, role := range want {
		if m, ok := ms[name]; !ok || m.Role != role {
			t.Errorf("%s: role %q (served %v), want %q", name, m.Role, ok, role)
		}
	}
	streams := []string{api.MethodLogsFollow, api.MethodEventsFollow}
	for name, m := range ms {
		if (m.Stream != nil) != slices.Contains(streams, name) {
			t.Errorf("%s: stream %v", name, m.Stream != nil)
		}
	}
}

func TestStatus(t *testing.T) {
	hs := newHarness(t, testConfig)
	c := hs.client(api.RoleOperator)
	sts := hs.status(c, "")
	var names []string
	for _, st := range sts {
		names = append(names, st.Name+"="+st.State)
	}
	if got := strings.Join(names, " "); got != "api:1=stopped api:2=stopped worker:1=stopped later:1=stopped" {
		t.Errorf("before start: %s", got)
	}
	hs.started()
	sts = hs.status(c, "api")
	if len(sts) != 2 || sts[1].Name != "api:2" || sts[1].Service != "api" || sts[1].Index != 2 {
		t.Fatalf("api status %+v", sts)
	}
	st := sts[0]
	if st.State != "running" || st.PID == 0 || st.StartedAt == nil || st.Since.IsZero() || st.NextAttempt != nil || st.LastExit != nil {
		t.Errorf("running instance %+v", st)
	}
	err := c.Call(ctxTimeout(t), api.MethodStatus, api.StatusParams{Service: "nope"}, nil)
	if apiCode(err) != api.CodeNotFound {
		t.Errorf("unknown service: %v", err)
	}
	err = c.Call(ctxTimeout(t), api.MethodStatus, []int{1}, nil)
	if apiCode(err) != api.CodeBadRequest {
		t.Errorf("bad params: %v", err)
	}
}

func TestStatusLastExitAndStop(t *testing.T) {
	hs := newHarness(t, `services:
  crash:
    command: [fake, "exit:3"]
    restart: never
  web:
    command: [fake, "stop:10ms"]
    stop_timeout: 5s
`)
	hs.sup.StartAll()
	hs.waitStates(map[string]string{"crash:1": "crashed", "web:1": "running"})
	c := hs.client(api.RoleOperator)
	var r api.StopResult
	if err := c.Call(ctxTimeout(t), api.MethodServiceStop, api.ServiceParams{Name: "web"}, &r); err != nil {
		t.Fatal(err)
	}
	sts := hs.status(c, "")
	if e := sts[0].LastExit; e == nil || e.Code != 3 {
		t.Errorf("crash last exit %+v", e)
	}
	if s := sts[1].LastStop; s == nil || !s.Graceful || s.Forced || s.Instance != "web:1" {
		t.Errorf("web last stop %+v", s)
	}
	if sts[1].State != "stopped" || sts[1].PID != 0 {
		t.Errorf("stopped web %+v", sts[1])
	}
}

func TestServiceStartStopRestart(t *testing.T) {
	hs := newHarness(t, testConfig)
	hs.started()
	c := hs.client(api.RoleOperator)
	ctx := ctxTimeout(t)

	var r api.StopResult
	if err := c.Call(ctx, api.MethodServiceStop, api.ServiceParams{Name: "api"}, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Reports) != 2 || r.Reports[0].Instance != "api:1" || r.Reports[1].Instance != "api:2" {
		t.Fatalf("reports %+v", r.Reports)
	}
	for _, rep := range r.Reports {
		if !rep.Graceful || rep.Forced || rep.DurationMS < 40 {
			t.Errorf("report %+v, want graceful after about 50ms", rep)
		}
	}
	hs.waitStates(map[string]string{"api:1": "stopped", "api:2": "stopped", "worker:1": "running"})

	if err := c.Call(ctx, api.MethodServiceStart, api.ServiceParams{Name: "api"}, nil); err != nil {
		t.Fatal(err)
	}
	hs.waitStates(map[string]string{"api:1": "running", "api:2": "running"})

	before := hs.mgr.startCount()
	if err := c.Call(ctx, api.MethodServiceRestart, api.ServiceParams{Name: "api", Rolling: true}, nil); err != nil {
		t.Fatal(err)
	}
	if n := hs.mgr.startCount() - before; n != 2 {
		t.Errorf("rolling restart started %d processes, want 2", n)
	}
	hs.waitStates(map[string]string{"api:1": "running", "api:2": "running"})

	// all: every service, autostart or not.
	if err := c.Call(ctx, api.MethodServiceStart, api.ServiceParams{All: true}, nil); err != nil {
		t.Fatal(err)
	}
	hs.waitStates(map[string]string{"later:1": "running"})
	before = hs.mgr.startCount()
	if err := c.Call(ctx, api.MethodServiceRestart, api.ServiceParams{All: true}, nil); err != nil {
		t.Fatal(err)
	}
	if n := hs.mgr.startCount() - before; n != 4 {
		t.Errorf("restart all started %d processes, want 4", n)
	}
	r = api.StopResult{}
	if err := c.Call(ctx, api.MethodServiceStop, api.ServiceParams{All: true}, &r); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, rep := range r.Reports {
		got = append(got, rep.Instance)
	}
	if strings.Join(got, " ") != "api:1 api:2 worker:1 later:1" {
		t.Errorf("stop all reports for %v", got)
	}
	hs.waitStates(map[string]string{"api:1": "stopped", "api:2": "stopped", "worker:1": "stopped", "later:1": "stopped"})
}

func TestServiceParamErrors(t *testing.T) {
	hs := newHarness(t, testConfig)
	c := hs.client(api.RoleOperator)
	cases := []struct {
		p    any
		want api.ErrorCode
	}{
		{api.ServiceParams{}, api.CodeBadRequest},
		{api.ServiceParams{Name: "api", All: true}, api.CodeBadRequest},
		{api.ServiceParams{Name: "nope"}, api.CodeNotFound},
		{api.ServiceParams{Name: "api:1"}, api.CodeNotFound},
		{"api", api.CodeBadRequest},
	}
	for _, m := range []string{api.MethodServiceStart, api.MethodServiceStop, api.MethodServiceRestart} {
		for _, tc := range cases {
			if err := c.Call(ctxTimeout(t), m, tc.p, nil); apiCode(err) != tc.want {
				t.Errorf("%s %+v: %v, want %s", m, tc.p, err, tc.want)
			}
		}
	}
	if hs.mgr.startCount() != 0 {
		t.Errorf("%d processes started by invalid calls", hs.mgr.startCount())
	}
}

func TestServiceCallsWhileStopping(t *testing.T) {
	hs := newHarness(t, testConfig)
	c := hs.client(api.RoleOperator)
	hs.stopping.Store(true)
	for _, m := range []string{api.MethodServiceStart, api.MethodServiceStop, api.MethodServiceRestart} {
		if err := c.Call(ctxTimeout(t), m, api.ServiceParams{Name: "api"}, nil); apiCode(err) != api.CodeUnavailable {
			t.Errorf("%s while stopping: %v", m, err)
		}
	}
	// Reads still work.
	if len(hs.status(c, "")) != 4 {
		t.Error("status unavailable while stopping")
	}
	if hs.mgr.startCount() != 0 {
		t.Error("a service started while stopping")
	}
}

func TestStopSurvivesClientCancel(t *testing.T) {
	// A client giving up must not turn the graceful stop into a kill.
	hs := newHarness(t, `services:
  slow:
    command: [fake, "stop:300ms"]
    stop_timeout: 5s
`)
	hs.sup.StartAll()
	hs.waitStates(map[string]string{"slow:1": "running"})
	c := hs.client(api.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := c.Call(ctx, api.MethodServiceStop, api.ServiceParams{Name: "slow"}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stop = %v, want the client deadline", err)
	}
	hs.waitStates(map[string]string{"slow:1": "stopped"})
	st := hs.sup.Status()[0]
	if st.LastStop == nil || !st.LastStop.Graceful || st.LastStop.Forced || hs.mgr.killed() != 0 {
		t.Errorf("last stop %+v, %d killed: want graceful", st.LastStop, hs.mgr.killed())
	}
}

func TestStopKilledOnForcedShutdown(t *testing.T) {
	hs := newHarness(t, `services:
  stubborn:
    command: [fake, "ignore"]
    stop_timeout: 1h
`)
	hs.sup.StartAll()
	hs.waitStates(map[string]string{"stubborn:1": "running"})
	c := hs.client(api.RoleOperator)
	done := make(chan error, 1)
	var r api.StopResult
	go func() {
		done <- c.Call(context.Background(), api.MethodServiceStop, api.ServiceParams{Name: "stubborn"}, &r)
	}()
	hs.waitStates(map[string]string{"stubborn:1": "stopping"})
	hs.kill()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(wait):
		t.Fatal("stop not ended by the kill")
	}
	if len(r.Reports) != 1 || !r.Reports[0].Forced || hs.mgr.killed() != 1 {
		t.Errorf("reports %+v, %d killed", r.Reports, hs.mgr.killed())
	}
}

func TestLogsTail(t *testing.T) {
	hs := newHarness(t, testConfig)
	hs.started()
	c := hs.client(api.RoleOperator)
	tail := func(p api.LogsTailParams) []string {
		t.Helper()
		var r api.LogsTailResult
		if err := c.Call(ctxTimeout(t), api.MethodLogsTail, p, &r); err != nil {
			t.Fatal(err)
		}
		var out []string
		for i, l := range r.Lines {
			if i > 0 && l.Time.Before(r.Lines[i-1].Time) {
				t.Errorf("lines out of order: %+v", r.Lines)
			}
			out = append(out, l.Instance+" "+l.Stream+" "+strings.TrimPrefix(strings.SplitN(l.Line, ":", 2)[0], "[dstate] "))
		}
		sort.Strings(out) // instances may interleave
		return out
	}
	// Wait for the output of both instances to be recorded.
	eventually(t, "api output", func() bool { return len(tail(api.LogsTailParams{Target: "api", Stdout: true})) >= 4 })

	got := tail(api.LogsTailParams{Target: "api:1"})
	want := []string{"api:1 stderr oops from api", "api:1 stdout hello from api", "api:1 system started"}
	if !slices.Equal(got, want) {
		t.Errorf("api:1 tail\n%v\nwant\n%v", got, want)
	}
	got = tail(api.LogsTailParams{Target: "api", Stderr: true})
	want = []string{"api:1 stderr oops from api", "api:1 system started", "api:2 stderr oops from api", "api:2 system started"}
	if !slices.Equal(got, want) {
		t.Errorf("api stderr tail\n%v\nwant\n%v", got, want)
	}
	if got := tail(api.LogsTailParams{Target: "api", N: 2}); len(got) != 2 {
		t.Errorf("n=2 gave %v", got)
	}

	for _, tc := range []struct {
		p    any
		want api.ErrorCode
	}{
		{api.LogsTailParams{}, api.CodeBadRequest},
		{api.LogsTailParams{Target: "nope"}, api.CodeNotFound},
		{api.LogsTailParams{Target: "api:3"}, api.CodeNotFound},
		{"api", api.CodeBadRequest},
	} {
		if err := c.Call(ctxTimeout(t), api.MethodLogsTail, tc.p, nil); apiCode(err) != tc.want {
			t.Errorf("tail %+v: %v, want %s", tc.p, err, tc.want)
		}
	}
}

func TestLogsTailSizeLimit(t *testing.T) {
	hs := newHarness(t, `services:
  api:
    command: [fake]
`)
	out, _ := hs.lm.Output("api:1")
	for i := range 10 {
		_, _ = io.WriteString(out, strings.Repeat("x", 100)+string(rune('0'+i))+"\n")
	}
	c := hs.client(api.RoleOperator)
	var r api.LogsTailResult
	eventually(t, "10 lines", func() bool {
		_ = c.Call(ctxTimeout(t), api.MethodLogsTail, api.LogsTailParams{Target: "api"}, &r)
		return len(r.Lines) == 10
	})
	// Calls are made one at a time: the handler reads the new limit after
	// this write (the connection synchronizes them).
	hs.h.tailBytes = 3*(101+len("api:1")+lineOverhead) + 10 // room for 3 lines
	if err := c.Call(ctxTimeout(t), api.MethodLogsTail, api.LogsTailParams{Target: "api"}, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Lines) != 3 || !strings.HasSuffix(r.Lines[2].Line, "9") || !strings.HasSuffix(r.Lines[0].Line, "7") {
		t.Errorf("limited tail kept %d lines: %+v", len(r.Lines), r.Lines)
	}
}

// syncStream waits until a stream is live: send produces items until one
// arrives, which drain then skips.
func syncStream(t *testing.T, s *ipc.Stream, send func(i int), v any, arrived func() bool) {
	t.Helper()
	for i := 0; ; i++ {
		if i > 500 {
			t.Fatal("stream never delivered")
		}
		send(i)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		err := s.Next(ctx, v)
		cancel()
		if err == nil && arrived() {
			return
		}
	}
}

func TestLogsFollow(t *testing.T) {
	hs := newHarness(t, testConfig)
	c := hs.client(api.RoleOperator)
	s, err := c.Stream(ctxTimeout(t), api.MethodLogsFollow, api.LogsFollowParams{Target: "api", Stderr: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, apiErr := hs.lm.Output("api:1")
	_, workerErr := hs.lm.Output("worker:1")
	apiOut, _ := hs.lm.Output("api:2")
	var l api.LogLine
	syncStream(t, s, func(int) { writeLine(apiErr, "sync") }, &l, func() bool { return l.Line == "sync" })

	writeLine(workerErr, "other service")
	writeLine(apiOut, "stdout not asked")
	writeLine(apiErr, "wanted")
	for {
		if err := s.Next(ctxTimeout(t), &l); err != nil {
			t.Fatal(err)
		}
		if l.Line == "sync" {
			continue
		}
		if l.Line != "wanted" || l.Instance != "api:1" || l.Stream != "stderr" {
			t.Errorf("got %+v, want only the stderr line of api", l)
		}
		break
	}

	for _, tc := range []struct {
		p    any
		want api.ErrorCode
	}{
		{api.LogsFollowParams{Target: "nope"}, api.CodeNotFound},
		{api.LogsFollowParams{Target: "api:9"}, api.CodeNotFound},
		{"api", api.CodeBadRequest},
	} {
		s, err := c.Stream(ctxTimeout(t), api.MethodLogsFollow, tc.p)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Next(ctxTimeout(t), nil); apiCode(err) != tc.want {
			t.Errorf("follow %+v: %v, want %s", tc.p, err, tc.want)
		}
		s.Close()
	}
}

func TestLogsFollowEndsWithLogs(t *testing.T) {
	hs := newHarness(t, testConfig)
	c := hs.client(api.RoleOperator)
	s, err := c.Stream(ctxTimeout(t), api.MethodLogsFollow, api.LogsFollowParams{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	out, _ := hs.lm.Output("worker:1")
	var l api.LogLine
	syncStream(t, s, func(int) { writeLine(out, "sync") }, &l, func() bool { return l.Instance == "worker:1" })
	hs.lm.Close()
	for {
		err := s.Next(ctxTimeout(t), &l)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("stream ended with %v, want EOF", err)
		}
	}
}

func TestEvents(t *testing.T) {
	hs := newHarness(t, testConfig)
	c := hs.client(api.RoleOperator)
	s, err := c.Stream(ctxTimeout(t), api.MethodEventsFollow, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var e api.Event
	syncStream(t, s, func(int) { hs.bus.Publish(events.Event{Kind: "sync"}) }, &e, func() bool { return e.Kind == "sync" })

	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	code := 3
	hs.bus.Publish(events.Event{Time: t0, Kind: events.Crashed, Service: "api", Instance: "api:1",
		State: "backoff", ExitCode: &code, Delay: 1500 * time.Millisecond, Message: "exit code 3"})
	for {
		if err := s.Next(ctxTimeout(t), &e); err != nil {
			t.Fatal(err)
		}
		if e.Kind != "sync" {
			break
		}
	}
	if !e.Time.Equal(t0) || e.Kind != "crashed" || e.Service != "api" || e.Instance != "api:1" || e.State != "backoff" ||
		e.ExitCode == nil || *e.ExitCode != 3 || e.DelayMS != 1500 || e.Message != "exit code 3" {
		t.Errorf("followed event %+v", e)
	}

	list := func(p api.EventsListParams) []api.Event {
		t.Helper()
		var r api.EventsListResult
		if err := c.Call(ctxTimeout(t), api.MethodEventsList, p, &r); err != nil {
			t.Fatal(err)
		}
		return r.Events
	}
	eventually(t, "crash in history", func() bool {
		es := list(api.EventsListParams{N: 1})
		return len(es) == 1 && es[0].Kind == "crashed"
	})
	since := t0
	if es := list(api.EventsListParams{Since: &since}); len(es) != 1 || es[0].Kind != "crashed" {
		t.Errorf("since %v: %+v", since, es) // the sync events have no time
	}
	if es := list(api.EventsListParams{}); len(es) < 2 {
		t.Errorf("all events: %+v", es)
	}
}

func TestEventsFollowSeesLastEventsOnShutdown(t *testing.T) {
	hs := newHarness(t, testConfig)
	c := hs.client(api.RoleOperator)
	s, err := c.Stream(ctxTimeout(t), api.MethodEventsFollow, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var e api.Event
	syncStream(t, s, func(int) { hs.bus.Publish(events.Event{Kind: "sync"}) }, &e, func() bool { return e.Kind == "sync" })
	// The daemon publishes daemon_stopped, then closes the history.
	hs.bus.Publish(events.Event{Kind: events.DaemonStopped})
	hs.history.Close()
	seen := false
	for {
		err := s.Next(ctxTimeout(t), &e)
		if err != nil {
			if err != io.EOF {
				t.Fatalf("stream ended with %v, want EOF", err)
			}
			break
		}
		seen = seen || e.Kind == string(events.DaemonStopped)
	}
	if !seen {
		t.Error("daemon_stopped not delivered before the end of the stream")
	}
}

func TestDaemonInfoAndShutdown(t *testing.T) {
	hs := newHarness(t, testConfig)
	op := hs.client(api.RoleOperator)
	var info api.DaemonInfo
	if err := op.Call(ctxTimeout(t), api.MethodDaemonInfo, nil, &info); err != nil {
		t.Fatal(err)
	}
	if info.Version != "dstate test" || info.PID != 7 || info.ProtocolVersion != api.ProtocolVersion || info.ConfigFile == "" {
		t.Errorf("info %+v", info)
	}
	if err := op.Call(ctxTimeout(t), api.MethodDaemonShutdown, nil, nil); apiCode(err) != api.CodeForbidden {
		t.Errorf("operator shutdown: %v", err)
	}
	if hs.shutdowns.Load() != 0 {
		t.Fatal("shutdown requested by an operator")
	}
	admin := hs.client(api.RoleAdmin)
	if err := admin.Call(ctxTimeout(t), api.MethodDaemonShutdown, nil, nil); err != nil {
		t.Fatal(err)
	}
	if hs.shutdowns.Load() != 1 {
		t.Errorf("%d shutdown requests", hs.shutdowns.Load())
	}
	if !strings.Contains(hs.logs.String(), "shutdown requested") || !strings.Contains(hs.logs.String(), "user=tester") {
		t.Errorf("shutdown not logged with its user:\n%s", hs.logs)
	}
}

func TestForwardDrainsOnCancel(t *testing.T) {
	ch := make(chan events.Event, 3)
	ch <- events.Event{Kind: events.Stopped}
	ch <- events.Event{Kind: events.DaemonStopped}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var got []string
	err := forward(ctx, ch, func(e events.Event) { got = append(got, string(e.Kind)) })
	if !errors.Is(err, context.Canceled) || strings.Join(got, " ") != "stopped daemon_stopped" {
		t.Errorf("forward = %v, sent %v", err, got)
	}
}

func TestStatusStopTimeout(t *testing.T) {
	hs := newHarness(t, testConfig)
	for _, st := range hs.status(hs.client(api.RoleOperator), "") {
		if st.StopTimeoutMS != 5000 && st.Service != "later" {
			t.Errorf("%s: stop_timeout_ms %d, want 5000", st.Name, st.StopTimeoutMS)
		}
		if st.Service == "later" && st.StopTimeoutMS != 30000 {
			t.Errorf("later: stop_timeout_ms %d, want the 30s default", st.StopTimeoutMS)
		}
	}
}

func TestEventsFollowHistory(t *testing.T) {
	hs := newHarness(t, testConfig)
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	for i, k := range []events.Kind{events.Started, events.Crashed, events.Backoff} {
		hs.bus.Publish(events.Event{Time: t0.Add(time.Duration(i) * time.Second), Kind: k})
	}
	eventually(t, "3 events in history", func() bool { return len(hs.history.List(0, time.Time{})) == 3 })
	c := hs.client(api.RoleOperator)
	kinds := func(p any, n int) []string {
		t.Helper()
		s, err := c.Stream(ctxTimeout(t), api.MethodEventsFollow, p)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var out []string
		for range n {
			var e api.Event
			if err := s.Next(ctxTimeout(t), &e); err != nil {
				t.Fatal(err)
			}
			out = append(out, e.Kind)
		}
		return out
	}
	since := t0.Add(time.Second)
	if got := kinds(api.EventsFollowParams{History: true, Since: &since}, 2); strings.Join(got, " ") != "crashed backoff" {
		t.Errorf("history since: %v", got)
	}
	if got := kinds(api.EventsFollowParams{History: true, N: 1}, 1); strings.Join(got, " ") != "backoff" {
		t.Errorf("history n=1: %v", got)
	}
	// Without history, only new events come.
	s, err := c.Stream(ctxTimeout(t), api.MethodEventsFollow, api.EventsFollowParams{N: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var e api.Event
	syncStream(t, s, func(int) { hs.bus.Publish(events.Event{Kind: "sync"}) }, &e, func() bool { return true })
	if e.Kind != "sync" {
		t.Errorf("first event without history: %q", e.Kind)
	}

	bad, err := c.Stream(ctxTimeout(t), api.MethodEventsFollow, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	if err := bad.Next(ctxTimeout(t), nil); apiCode(err) != api.CodeBadRequest {
		t.Errorf("bad params: %v", err)
	}
}

func TestLogsFollowSince(t *testing.T) {
	hs := newHarness(t, testConfig)
	out, _ := hs.lm.Output("worker:1")
	writeLine(out, "before")
	eventually(t, "line recorded", func() bool { return len(hs.lm.Tail("worker:1", 0, nil)) == 1 })
	time.Sleep(5 * time.Millisecond) // a distinct time for the next lines
	since := time.Now()
	writeLine(out, "while reading the files")
	eventually(t, "line recorded", func() bool { return len(hs.lm.Tail("worker:1", 0, nil)) == 2 })

	c := hs.client(api.RoleOperator)
	s, err := c.Stream(ctxTimeout(t), api.MethodLogsFollow, api.LogsFollowParams{Target: "worker:1", Since: &since})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var l api.LogLine
	if err := s.Next(ctxTimeout(t), &l); err != nil {
		t.Fatal(err)
	}
	if l.Line != "while reading the files" {
		t.Errorf("first line %q, want the one written after since", l.Line)
	}
	writeLine(out, "live")
	if err := s.Next(ctxTimeout(t), &l); err != nil || l.Line != "live" {
		t.Errorf("next line %q, %v", l.Line, err)
	}
}
