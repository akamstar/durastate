package supervisor

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/clock/fakeclock"
	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/events"
	"github.com/akamstar/durastate/internal/proc"
)

func TestStartRuns(t *testing.T) {
	h := newHarness(t, testService())
	if st := h.inst.Status(); st.State != StateStopped || st.Name != "api:1" || st.Service != "api" || st.Index != 1 {
		t.Fatalf("initial status %+v", st)
	}
	h.inst.Start()
	p := h.running(1)
	st := h.inst.Status()
	if st.PID != p.pid || !st.StartedAt.Equal(t0) || st.Restarts != 0 {
		t.Errorf("status %+v", st)
	}
	e := h.expect(events.Started)[0]
	if e.Instance != "api:1" || e.Service != "api" || e.State != "running" || !e.Time.Equal(t0) {
		t.Errorf("event %+v", e)
	}
	spec := h.mgr.lastSpec()
	if !reflect.DeepEqual(spec.Args, []string{"app"}) || spec.Dir != "/srv" {
		t.Errorf("spec %+v", spec)
	}
	for _, want := range []string{"A=1", "DSTATE_INSTANCE=1", "DSTATE_SERVICE=api", "DSTATE_REPLICAS=1"} {
		if !contains(spec.Env, want) {
			t.Errorf("env misses %s", want)
		}
	}
	// A second start is a no-op.
	h.inst.Start()
	if h.mgr.count() != 1 {
		t.Fatal("second start launched a process")
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestCrashBackoffGrows(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	h.expect(events.Started)
	for n, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		h.running(n + 1).exit(3)
		evs := h.expect(events.Crashed, events.Backoff)
		if *evs[0].ExitCode != 3 || evs[0].State != "crashed" && evs[0].State != "running" {
			t.Errorf("crashed event %+v", evs[0])
		}
		if evs[1].Delay != want {
			t.Fatalf("crash %d: delay %v, want %v", n+1, evs[1].Delay, want)
		}
		st := h.waitState(StateBackoff)
		if !st.NextAttempt.Equal(h.clock.Now().Add(want)) || st.LastExit.Code != 3 {
			t.Errorf("status %+v", st)
		}
		h.clock.Advance(want - time.Millisecond)
		h.noEvent()
		h.clock.Advance(time.Millisecond)
		h.expect(events.Started)
	}
	if st := h.inst.Status(); st.Restarts != 3 {
		t.Errorf("restarts = %d", st.Restarts)
	}
}

func TestCrashLoopAndSlowRetry(t *testing.T) {
	svc := testService()
	svc.MaxRestarts = 2
	h := newHarness(t, svc)
	h.inst.Start()
	h.expect(events.Started)
	h.running(1).exit(1)
	h.expect(events.Crashed, events.Backoff)
	h.clock.Advance(time.Second)
	h.expect(events.Started)
	h.running(2).exit(1)
	h.expect(events.Crashed, events.Backoff)
	h.clock.Advance(2 * time.Second)
	h.expect(events.Started)

	h.running(3).exit(1)
	loop := h.expect(events.Crashed, events.CrashLoop)[1]
	if loop.Delay != 5*time.Minute || !strings.Contains(loop.Message, "3 crashes") {
		t.Fatalf("crash loop event %+v", loop)
	}
	if st := h.waitState(StateCrashLoop); !st.CrashLoop {
		t.Fatal("CrashLoop flag not set")
	}
	h.clock.Advance(5 * time.Minute)
	h.expect(events.Started)

	// A failed retry stays in crash loop, with a longer delay and no new
	// crash_loop alert.
	h.running(4).exit(1)
	retry := h.expect(events.Crashed, events.Backoff)[1]
	if retry.Delay != 10*time.Minute || retry.State != string(StateCrashLoop) {
		t.Fatalf("retry event %+v", retry)
	}
	h.waitState(StateCrashLoop)
}

func TestCrashLoopRetryDisabled(t *testing.T) {
	svc := testService()
	svc.MaxRestarts = 1
	svc.CrashLoopRetry.Enabled = false
	h := newHarness(t, svc)
	h.inst.Start()
	h.running(1).exit(1)
	h.expect(events.Started, events.Crashed, events.Backoff)
	h.clock.Advance(time.Second)
	h.running(2).exit(1)
	h.expect(events.Started, events.Crashed, events.CrashLoop)
	h.waitState(StateCrashLoop)
	if n := h.clock.Pending(); n != 0 {
		t.Fatalf("%d timers pending", n)
	}
	h.clock.Advance(24 * time.Hour)
	h.noEvent()

	// A manual start leaves the crash loop.
	h.inst.Start()
	h.running(3)
	h.expect(events.Started)
	if h.inst.Status().CrashLoop {
		t.Error("still in crash loop after a manual start")
	}
}

func TestStableResetsBackoffAndRecovers(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	h.running(1).exit(1)
	h.expect(events.Started, events.Crashed, events.Backoff)
	h.clock.Advance(time.Second)
	h.running(2).exit(1)
	h.expect(events.Started, events.Crashed, events.Backoff) // 2s
	h.clock.Advance(2 * time.Second)
	h.running(3)
	h.expect(events.Started)
	h.clock.Advance(time.Minute)
	rec := h.expect(events.Recovered)[0]
	if !strings.Contains(rec.Message, "1m3s") {
		t.Errorf("recovered message %q", rec.Message)
	}
	h.mgr.last().exit(1)
	if d := h.expect(events.Crashed, events.Backoff)[1].Delay; d != time.Second {
		t.Fatalf("delay after a stable run: %v", d)
	}
}

func TestRecoveryFromCrashLoop(t *testing.T) {
	svc := testService()
	svc.MaxRestarts = 1
	h := newHarness(t, svc)
	h.inst.Start()
	h.running(1).exit(1)
	h.expect(events.Started, events.Crashed, events.Backoff)
	h.clock.Advance(time.Second)
	h.running(2).exit(1)
	h.expect(events.Started, events.Crashed, events.CrashLoop)
	h.clock.Advance(5 * time.Minute)
	h.running(3)
	h.expect(events.Started)
	h.clock.Advance(time.Minute)
	h.expect(events.Recovered)
	if h.inst.Status().CrashLoop {
		t.Fatal("still in crash loop")
	}
	// The crash window was reset: the next crash is a plain backoff.
	h.mgr.last().exit(1)
	h.expect(events.Crashed, events.Backoff)
	h.waitState(StateBackoff)
}

func TestSuccessfulExitAlways(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	h.expect(events.Started)
	p := h.running(1)
	h.clock.Advance(time.Hour) // like a worker reaching --time-limit
	p.exit(0)
	e := h.expect(events.Exited, events.Started)[0]
	if *e.ExitCode != 0 {
		t.Errorf("exit event %+v", e)
	}
	h.running(2)
	if st := h.inst.Status(); st.Restarts != 1 {
		t.Errorf("restarts = %d", st.Restarts)
	}
}

func TestQuickSuccessfulExitUsesBackoff(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	h.expect(events.Started)
	h.running(1).exit(0) // exits at once: no tight restart loop
	e := h.expect(events.Backoff)[0]
	if e.Delay != time.Second {
		t.Fatalf("delay %v", e.Delay)
	}
	h.waitState(StateBackoff)
	h.clock.Advance(time.Second)
	h.expect(events.Started)
}

func TestRestartPolicies(t *testing.T) {
	tests := []struct {
		policy config.RestartPolicy
		code   int
		state  State
		kinds  []events.Kind
	}{
		{config.RestartOnFailure, 0, StateExited, []events.Kind{events.Exited}},
		{config.RestartOnFailure, 2, StateBackoff, []events.Kind{events.Crashed, events.Backoff}},
		{config.RestartNever, 0, StateExited, []events.Kind{events.Exited}},
		{config.RestartNever, 2, StateCrashed, []events.Kind{events.Crashed}},
		{config.RestartAlways, 3, StateExited, []events.Kind{events.Exited}}, // 3 is a success code below
	}
	for _, tt := range tests {
		t.Run(string(tt.policy), func(t *testing.T) {
			svc := testService()
			svc.Restart = tt.policy
			if tt.policy == config.RestartAlways {
				svc.Restart = config.RestartOnFailure
				svc.SuccessExitCodes = []int{0, 3}
			}
			h := newHarness(t, svc)
			h.inst.Start()
			h.expect(events.Started)
			h.running(1).exit(tt.code)
			h.expect(tt.kinds...)
			h.waitState(tt.state)
			if tt.state != StateBackoff { // final states: nothing follows
				h.clock.Advance(time.Hour)
				h.noEvent()
			}
		})
	}
}

func TestStartFailure(t *testing.T) {
	h := newHarness(t, testService())
	h.mgr.setStartErr(&proc.NotFoundError{Name: "app"})
	h.inst.Start()
	evs := h.expect(events.StartFailed, events.Backoff)
	if !strings.Contains(evs[0].Message, "executable not found") {
		t.Errorf("message %q", evs[0].Message)
	}
	h.waitState(StateBackoff)
	h.mgr.setStartErr(nil)
	h.clock.Advance(time.Second)
	h.expect(events.Started)
}

func TestStartDelayFirstStartOnly(t *testing.T) {
	svc := testService()
	svc.StartDelay = config.Duration(10 * time.Second)
	h := newHarness(t, svc)
	h.inst.Start()
	st := h.waitState(StateStarting)
	if !st.NextAttempt.Equal(t0.Add(10 * time.Second)) {
		t.Errorf("next attempt %v", st.NextAttempt)
	}
	if h.mgr.count() != 0 {
		t.Fatal("started before start_delay")
	}
	h.clock.Advance(10 * time.Second)
	h.running(1)
	h.inst.Stop(context.Background())
	h.inst.Start()
	h.running(2) // no delay this time
}

func TestStopGraceful(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	p := h.running(1)
	h.expect(events.Started)
	r := h.inst.Stop(context.Background())
	if !r.Graceful || r.Forced || r.Error != "" || r.Instance != h.inst.Name() {
		t.Fatalf("report %+v", r)
	}
	if !reflect.DeepEqual(p.gotSignals(), []config.StopSignal{config.SignalTerm}) {
		t.Errorf("signals %v", p.gotSignals())
	}
	if !p.isClosed() {
		t.Error("process not closed")
	}
	st := h.inst.Status()
	if st.State != StateStopped || st.PID != 0 || st.LastStop == nil || !st.LastStop.Graceful || st.LastStop.Instance != h.inst.Name() {
		t.Errorf("status %+v", st)
	}
	if e := h.expect(events.Stopped)[0]; !strings.Contains(e.Message, "gracefully") {
		t.Errorf("message %q", e.Message)
	}
	h.clock.Advance(time.Hour)
	h.noEvent() // no restart after a manual stop
	if h.inst.Stop(context.Background()) != (StopReport{}) {
		t.Error("stopping a stopped instance did something")
	}
	h.noEvent()
}

func TestStopTimeoutKills(t *testing.T) {
	h := newHarness(t, testService())
	h.mgr.setIgnoreSig(true)
	h.inst.Start()
	p := h.running(1)
	done := make(chan StopReport)
	go func() { done <- h.inst.Stop(context.Background()) }()
	h.waitState(StateStopping)
	h.clock.BlockUntil(1) // the stop timeout (stable_after was cancelled)
	h.clock.Advance(30 * time.Second)
	r := <-done
	if !r.Forced || r.Graceful || r.Duration != 30*time.Second {
		t.Fatalf("report %+v", r)
	}
	if !p.wasKilled() {
		t.Fatal("not killed")
	}
}

func TestStopCancelledKills(t *testing.T) {
	h := newHarness(t, testService())
	h.mgr.setIgnoreSig(true)
	h.inst.Start()
	p := h.running(1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan StopReport)
	go func() { done <- h.inst.Stop(ctx) }()
	h.waitState(StateStopping)
	cancel() // forced shutdown
	if r := <-done; !r.Forced {
		t.Fatalf("report %+v", r)
	}
	if !p.wasKilled() {
		t.Fatal("not killed")
	}
}

func TestStopSignalKill(t *testing.T) {
	svc := testService()
	svc.StopSignal = config.SignalKill
	h := newHarness(t, svc)
	h.inst.Start()
	h.running(1)
	if r := h.inst.Stop(context.Background()); !r.Forced {
		t.Fatalf("report %+v", r)
	}
}

func TestStopDuringBackoff(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	h.running(1).exit(1)
	h.waitState(StateBackoff)
	h.inst.Stop(context.Background())
	if st := h.inst.Status(); st.State != StateStopped || !st.NextAttempt.IsZero() {
		t.Fatalf("status %+v", st)
	}
	if n := h.clock.Pending(); n != 0 {
		t.Fatalf("%d timers pending", n)
	}
	h.clock.Advance(time.Hour)
	if h.mgr.count() != 1 {
		t.Fatal("restarted after stop")
	}
}

func TestRestart(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	first := h.running(1)
	r := h.inst.Restart(context.Background())
	if !r.Graceful {
		t.Fatalf("report %+v", r)
	}
	second := h.running(2)
	if first == second || h.inst.Status().Restarts != 0 {
		t.Fatalf("restart did not start a new process, or counted as automatic")
	}
	// Restart of a stopped instance just starts it.
	h.inst.Stop(context.Background())
	h.inst.Restart(context.Background())
	h.running(3)
}

func TestManualStartResetsCounters(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	h.running(1).exit(1)
	h.waitState(StateBackoff)
	h.clock.Advance(time.Second)
	h.running(2).exit(1)
	h.waitState(StateBackoff) // next delay would be 4s
	h.inst.Start()            // starts now
	h.running(3).exit(1)
	h.waitState(StateBackoff)
	if st := h.inst.Status(); !st.NextAttempt.Equal(h.clock.Now().Add(time.Second)) {
		t.Fatalf("backoff not reset: next attempt %v", st.NextAttempt.Sub(h.clock.Now()))
	}
}

func TestWaitFor(t *testing.T) {
	svc := testService()
	svc.WaitFor.Targets = []string{"tcp://db:3306"}
	h := newHarness(t, svc)
	h.inst.Start()
	h.expect(events.Waiting)
	h.waitState(StateWaiting)
	// Polls every 2s; the wait_timeout event fires once after 1m.
	for elapsed := 2 * time.Second; elapsed <= 3*time.Minute; elapsed += 2 * time.Second {
		h.clock.BlockUntil(1)
		h.clock.Advance(2 * time.Second)
		if elapsed == time.Minute {
			e := h.expect(events.WaitTimeout)[0]
			if !strings.Contains(e.Message, "tcp://db:3306: connection refused") {
				t.Errorf("message %q", e.Message)
			}
		}
	}
	h.clock.BlockUntil(1)
	h.noEvent()
	if h.mgr.count() != 0 {
		t.Fatal("started while waiting")
	}
	h.check.setReady()
	h.clock.Advance(2 * time.Second)
	h.running(1)
	h.expect(events.Started)
}

func TestStopWhileWaiting(t *testing.T) {
	svc := testService()
	svc.WaitFor.Targets = []string{"tcp://db:3306"}
	h := newHarness(t, svc)
	h.inst.Start()
	h.waitState(StateWaiting)
	h.inst.Stop(context.Background())
	h.check.setReady()
	h.clock.Advance(time.Hour)
	if h.mgr.count() != 0 || h.inst.Status().State != StateStopped {
		t.Fatal("started after stop")
	}
}

func TestWaitForBeforeEachRestart(t *testing.T) {
	svc := testService()
	svc.WaitFor.Targets = []string{"tcp://db:3306"}
	h := newHarness(t, svc)
	h.check.setReady()
	h.inst.Start()
	h.running(1).exit(1)
	h.waitState(StateBackoff)
	h.clock.Advance(time.Second)
	h.running(2)
	if h.check.callCount() != 2 {
		t.Fatalf("checker called %d times, want 2", h.check.callCount())
	}
}

func TestUpdatePolicy(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	p := h.running(1)
	svc := testService()
	svc.Restart = config.RestartNever
	h.inst.Update(svc)
	if h.inst.Status().PID != p.pid {
		t.Fatal("update touched the process")
	}
	p.exit(1)
	h.waitState(StateCrashed)
}

func TestUpdateBackoff(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	svc := testService()
	svc.Backoff.Initial = config.Duration(7 * time.Second)
	svc.Backoff.Max = config.Duration(time.Minute)
	h.inst.Update(svc)
	h.running(1).exit(1)
	st := h.waitState(StateBackoff)
	if d := st.NextAttempt.Sub(h.clock.Now()); d != 7*time.Second {
		t.Fatalf("delay %v", d)
	}
}

func TestClose(t *testing.T) {
	h := newHarness(t, testService())
	h.inst.Start()
	p := h.running(1)
	if r := h.inst.Close(context.Background()); !r.Graceful {
		t.Fatalf("report %+v", r)
	}
	if !p.isClosed() {
		t.Fatal("process not stopped")
	}
	h.inst.Start() // no-op once closed
	h.inst.Close(context.Background())
	if h.mgr.count() != 1 {
		t.Fatal("started after close")
	}
}

func TestOutputWriters(t *testing.T) {
	var out, errb bytes.Buffer
	names := make(chan string, 1)
	mgr := &fakeManager{}
	inst, err := newInstance(Deps{
		Manager: mgr,
		Clock:   fakeclock.New(t0),
		Output: func(name string) (io.Writer, io.Writer) {
			names <- name
			return &out, &errb
		},
	}, testService(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(context.Background())
	inst.Start()
	if name := <-names; name != "api:1" {
		t.Errorf("Output called with %q", name)
	}
	spec := mgr.lastSpec()
	if spec.Stdout != &out || spec.Stderr != &errb {
		t.Error("writers not passed to the process")
	}
}

func TestInstanceTemplateError(t *testing.T) {
	svc := testService()
	svc.Command = []string{"{{.Nope}}"}
	if _, err := newInstance(Deps{Manager: &fakeManager{}}, svc, 1); err == nil {
		t.Fatal("template error not reported")
	}
}

func TestStatesListed(t *testing.T) {
	seen := map[State]bool{}
	for _, s := range States {
		seen[s] = true
	}
	if len(seen) != 9 {
		t.Fatalf("States = %v", States)
	}
	for _, s := range []State{StateWaiting, StateStarting, StateRunning, StateStopping} {
		if !s.active() {
			t.Errorf("%s not active", s)
		}
	}
	for _, s := range []State{StateStopped, StateCrashed, StateBackoff, StateCrashLoop, StateExited} {
		if s.active() {
			t.Errorf("%s active", s)
		}
	}
}
