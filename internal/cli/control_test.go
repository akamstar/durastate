package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/pkg/api"
)

func controlDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	ok := func(*ipc.Call) (any, error) { return nil, nil }
	return newFakeDaemon(t, api.RoleOperator, ipc.Methods{
		api.MethodStatus: statusMethod(
			api.InstanceStatus{Name: "api:1", Service: "api", StopTimeoutMS: 2000},
			api.InstanceStatus{Name: "api:2", Service: "api", StopTimeoutMS: 2000},
		),
		api.MethodServiceStart:   {Role: api.RoleOperator, Call: ok},
		api.MethodServiceRestart: {Role: api.RoleOperator, Call: ok},
		api.MethodServiceStop: {Role: api.RoleOperator, Call: func(*ipc.Call) (any, error) {
			return api.StopResult{Reports: []api.StopReport{
				{Instance: "api:1", Graceful: true, DurationMS: 1234},
				{Instance: "api:2", Forced: true, DurationMS: 2000},
			}}, nil
		}},
	})
}

func TestControlCommands(t *testing.T) {
	f := controlDaemon(t)
	cases := []struct {
		args []string
		out  string
		call string
	}{
		{[]string{"start", "api"}, "api: start requested\n", `service.start {"name":"api"}`},
		{[]string{"start", "all"}, "all services: start requested\n", `service.start {"all":true}`},
		{[]string{"stop", "api"}, "api:1: stopped gracefully in 1.2s\napi:2: killed after 2s\n", `service.stop {"name":"api"}`},
		{[]string{"restart", "api", "--rolling"}, "api: restarted (rolling)\n", `service.restart {"name":"api","rolling":true}`},
		{[]string{"restart", "all"}, "all services: restarted\n", `service.restart {"all":true}`},
	}
	for _, c := range cases {
		r := f.run(c.args...)
		if r.err != nil || r.stdout != c.out {
			t.Errorf("%v: %q, %v", c.args, r.stdout, r.err)
		}
		calls := f.called()
		if last := calls[len(calls)-1]; last != c.call {
			t.Errorf("%v: daemon got %s, want %s", c.args, last, c.call)
		}
	}
	// Stop and restart first ask for the stop timeouts, scoped to the target.
	if !strings.Contains(strings.Join(f.called(), "\n"), `status {"service":"api"}`) {
		t.Errorf("no status call: %v", f.called())
	}
}

func TestControlUnknownService(t *testing.T) {
	f := controlDaemon(t)
	for _, cmd := range []string{"stop", "restart"} {
		r := f.run(cmd, "nope")
		if ExitCode(r.err) != ExitError || r.err.Error() != `unknown service "nope"` {
			t.Errorf("%s: %v", cmd, r.err)
		}
	}
	for _, c := range f.called() {
		if !strings.HasPrefix(c, "status ") {
			t.Errorf("action sent for an unknown service: %s", c)
		}
	}
	if r := f.run("start"); r.err == nil {
		t.Error("start without a service accepted")
	}
}

func TestWaitFor(t *testing.T) {
	insts := []api.InstanceStatus{
		{Service: "api", StopTimeoutMS: 2000},
		{Service: "api", StopTimeoutMS: 2000},
		{Service: "php", StopTimeoutMS: 30000},
	}
	cases := []struct {
		restart, rolling bool
		want             time.Duration
	}{
		{false, false, 40 * time.Second},                // longest stop + margin
		{true, false, 12*time.Second + 40*time.Second},  // one service after the other
		{true, true, 2*12*time.Second + 40*time.Second}, // one instance after the other
	}
	for _, c := range cases {
		if got := waitFor(insts, c.restart, c.rolling); got != c.want {
			t.Errorf("restart %v rolling %v: %v, want %v", c.restart, c.rolling, got, c.want)
		}
	}
	if got := waitFor(nil, true, true); got != stopMargin {
		t.Errorf("no instance: %v", got)
	}
}

func TestPrintStopReports(t *testing.T) {
	var b strings.Builder
	printStopReports(&b, []api.StopReport{
		{Instance: "a:1"},
		{Instance: "a:2", Graceful: true, DurationMS: 80, StopCommand: &api.CommandResult{Exit: api.ExitStatus{Code: 1}}},
		{Instance: "a:3", Forced: true, DurationMS: 30000, StopCommand: &api.CommandResult{TimedOut: true}, Error: "signal failed"},
		{Instance: "a:4", Graceful: true, DurationMS: 5, StopCommand: &api.CommandResult{Error: "not found"}},
		{Instance: "a:5", Graceful: true, DurationMS: 5, StopCommand: &api.CommandResult{}},
	})
	want := `a:1: already stopped
a:2: stopped gracefully in 80ms, stop_command exit code 1
a:3: killed after 30s, stop_command timed out (signal failed)
a:4: stopped gracefully in 5ms, stop_command failed: not found
a:5: stopped gracefully in 5ms
`
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}
}

func eventsDaemon(t *testing.T, follow func(*ipc.Call) error) *fakeDaemon {
	t.Helper()
	code := 3
	evs := []api.Event{
		{Time: t0, Kind: "daemon_started", Message: "dstate.yaml, 1 service"},
		{Time: t0.Add(time.Second), Kind: "crashed", Service: "api", Instance: "api:1", ExitCode: &code, Message: "exit code 3"},
		{Time: t0.Add(2 * time.Second), Kind: "backoff", Service: "api"},
	}
	return newFakeDaemon(t, api.RoleOperator, ipc.Methods{
		api.MethodEventsList: {Role: api.RoleOperator, Call: func(*ipc.Call) (any, error) {
			return api.EventsListResult{Events: evs}, nil
		}},
		api.MethodEventsFollow: {Role: api.RoleOperator, Stream: func(c *ipc.Call) error {
			for _, e := range evs[1:] {
				c.Send(e)
			}
			return follow(c)
		}},
	})
}

func TestEventsCommand(t *testing.T) {
	f := eventsDaemon(t, func(*ipc.Call) error { return nil })
	r := f.run("events", "-n", "5", "--since", "2026-11-28T09:00:00Z")
	want := "2026-11-28 10:00:00 daemon_started dstate.yaml, 1 service\n" +
		"2026-11-28 10:00:01 crashed api:1 exit code 3\n" +
		"2026-11-28 10:00:02 backoff api\n"
	if r.err != nil || r.stdout != want {
		t.Errorf("got %q, %v", r.stdout, r.err)
	}
	if c := f.called(); c[0] != `events.list {"n":5,"since":"2026-11-28T09:00:00Z"}` {
		t.Errorf("params %s", c[0])
	}
	r = f.run("events", "--json")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	var e api.Event
	if len(lines) != 3 || json.Unmarshal([]byte(lines[1]), &e) != nil || e.Instance != "api:1" || *e.ExitCode != 3 {
		t.Errorf("json: %s", r.stdout)
	}
	for _, bad := range [][]string{{"events", "-n", "-1"}, {"events", "--since", "yesterday"}} {
		if r := f.run(bad...); r.err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestEventsFollowCommand(t *testing.T) {
	// The stream ends when the daemon stops.
	f := eventsDaemon(t, func(*ipc.Call) error { return nil })
	r := f.run("events", "-f", "-n", "2")
	if r.err != nil || strings.Count(r.stdout, "\n") != 2 || !strings.Contains(r.stdout, "backoff api") {
		t.Errorf("got %q, %v", r.stdout, r.err)
	}
	if c := f.called(); c[0] != `events.follow {"history":true,"n":2}` {
		t.Errorf("params %s", c[0])
	}

	// An interrupt ends a stream that would go on.
	f = eventsDaemon(t, func(c *ipc.Call) error { <-c.Ctx.Done(); return c.Ctx.Err() })
	sigs := make(chan os.Signal, 1)
	done := make(chan result, 1)
	go func() {
		done <- runAppWith(t, func(a *app) {
			f.setup(a)
			a.signals = func() (<-chan os.Signal, func()) { return sigs, func() {} }
		}, nil, "events", "-f")
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.called()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	sigs <- os.Interrupt
	select {
	case r := <-done:
		if r.err != nil || !strings.Contains(r.stdout, "crashed api:1") {
			t.Errorf("interrupted follow: %q, %v", r.stdout, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("events -f ignored the interrupt")
	}
}

func TestLogsFollowDaemon(t *testing.T) {
	cfg, dir := logsFixture(t)
	f := newFakeDaemon(t, api.RoleOperator, ipc.Methods{
		api.MethodLogsFollow: {Role: api.RoleOperator, Stream: func(c *ipc.Call) error {
			c.Send(api.LogLine{Time: logBase.Add(10 * time.Second), Instance: "api:1", Stream: "stdout", Line: "live one"})
			c.Send(api.LogLine{Time: logBase.Add(11 * time.Second), Instance: "api:2", Stream: "stdout", Line: "filtered out"})
			c.Send(api.LogLine{Time: logBase.Add(12 * time.Second), Instance: "api:1", Stream: "system", Line: "stopped"})
			return nil // the daemon stops
		}},
	})
	before := time.Now()
	r := f.run("logs", "api", "-f", "-n", "1", "--grep", "one|stopped", "--config", cfg, "--log-dir", dir)
	if r.err != nil {
		t.Fatal(r.err)
	}
	want := "[api:1] " + stamped(4*time.Second, "[dstate] stopped") + "\n" +
		"[api:1] " + stamped(10*time.Second, "live one") + "\n" +
		"[api:1] " + stamped(12*time.Second, "[dstate] stopped") + "\n"
	if r.stdout != want {
		t.Errorf("got\n%s\nwant\n%s", r.stdout, want)
	}
	if !strings.Contains(r.stderr, "[dstate] the daemon stopped") {
		t.Errorf("stderr %q", r.stderr)
	}
	var p api.LogsFollowParams
	call := f.called()[0]
	if !strings.HasPrefix(call, "logs.follow ") || json.Unmarshal([]byte(strings.TrimPrefix(call, "logs.follow ")), &p) != nil ||
		p.Target != "api" || p.Since == nil || p.Since.Before(before.Add(-time.Second)) {
		t.Errorf("params %s", call)
	}
}

func TestLogsFollowDaemonEmptyDir(t *testing.T) {
	// With no file yet, the follow still goes through the daemon.
	cfg := writeFile(t, t.TempDir(), "dstate.yaml", logsConfig)
	f := newFakeDaemon(t, api.RoleOperator, ipc.Methods{
		api.MethodLogsFollow: {Role: api.RoleOperator, Stream: func(c *ipc.Call) error {
			c.Send(api.LogLine{Instance: "plain:1", Stream: "stderr", Line: "first words"})
			return nil
		}},
	})
	r := f.run("logs", "plain", "-f", "--config", cfg, "--log-dir", filepath.Join(t.TempDir(), "none"))
	if r.err != nil || r.stdout != "first words\n" {
		t.Errorf("got %q, %v", r.stdout, r.err)
	}
}

func TestVersionWithDaemon(t *testing.T) {
	f := newFakeDaemon(t, api.RoleOperator, ipc.Methods{})
	r := f.run("version")
	if r.err != nil || !strings.HasSuffix(r.stdout, "\ndaemon: dstate fake (protocol 1)\n") {
		t.Errorf("got %q, %v", r.stdout, r.err)
	}
	r = f.run("version", "--json")
	var v versionOutput
	if err := json.Unmarshal([]byte(r.stdout), &v); err != nil || v.Daemon != "dstate fake" || v.DaemonProtocol != api.ProtocolVersion {
		t.Errorf("json %s: %v", r.stdout, err)
	}
}
