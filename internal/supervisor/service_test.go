package supervisor

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/clock/fakeclock"
	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/events"
)

type svcHarness struct {
	t     *testing.T
	clock *fakeclock.Clock
	mgr   *fakeManager
	bus   *events.Bus
	sub   *events.Subscription
}

func newSvcHarness(t *testing.T) *svcHarness {
	h := &svcHarness{t: t, clock: fakeclock.New(t0), mgr: &fakeManager{}, bus: events.NewBus()}
	h.sub = h.bus.Subscribe(1000)
	return h
}

func (h *svcHarness) deps() Deps {
	return Deps{Manager: h.mgr, Clock: h.clock, Bus: h.bus, Checker: &fakeChecker{ready: true}, Rand: fixedRand(0.5)}
}

func (h *svcHarness) service(cfg *config.Service) *Service {
	h.t.Helper()
	s, err := newService(h.deps(), cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { s.Close(context.Background()) })
	return s
}

// states waits until the instances show want, in index order.
func (h *svcHarness) states(statuses func() []Status, want ...State) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var got []State
		for _, st := range statuses() {
			got = append(got, st.State)
		}
		if reflect.DeepEqual(got, want) {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("states %v, want %v", got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// drain returns "kind instance" for the pending events of the given kinds.
func (h *svcHarness) drain(kinds ...events.Kind) []string {
	var out []string
	for {
		select {
		case e := <-h.sub.C():
			for _, k := range kinds {
				if e.Kind == k {
					out = append(out, string(e.Kind)+" "+e.Instance)
				}
			}
		case <-time.After(50 * time.Millisecond):
			return out
		}
	}
}

func replicated(n int) *config.Service {
	svc := testService()
	svc.Replicas = n
	return svc
}

func TestServiceStartStop(t *testing.T) {
	h := newSvcHarness(t)
	s := h.service(replicated(3))
	if s.Name() != "api" || len(s.Instances()) != 3 {
		t.Fatalf("name %q, %d instances", s.Name(), len(s.Instances()))
	}
	h.states(s.Status, StateStopped, StateStopped, StateStopped)
	s.Start()
	h.states(s.Status, StateRunning, StateRunning, StateRunning)
	names := []string{}
	for _, st := range s.Status() {
		names = append(names, st.Name)
	}
	if !reflect.DeepEqual(names, []string{"api:1", "api:2", "api:3"}) {
		t.Errorf("names %v", names)
	}
	reports := s.Stop(context.Background())
	if len(reports) != 3 {
		t.Fatalf("%d reports", len(reports))
	}
	for i, r := range reports {
		if !r.Graceful || r.Instance != names[i] {
			t.Errorf("report %d: %+v, want graceful for %s", i, r, names[i])
		}
	}
	h.states(s.Status, StateStopped, StateStopped, StateStopped)
	for i, r := range s.Close(context.Background()) {
		if r.Instance != names[i] {
			t.Errorf("close report %d for %q, want %s", i, r.Instance, names[i])
		}
	}
}

func TestServiceStopSharesStopCommand(t *testing.T) {
	h := newSvcHarness(t)
	svc := phpService()
	svc.Replicas = 3
	stopWorkersOnCommand(h.mgr, 0)
	s := h.service(svc)
	s.Start()
	h.states(s.Status, StateRunning, StateRunning, StateRunning)
	h.clock.Advance(time.Hour)
	s.Stop(context.Background())
	if n := h.mgr.startsOf("phpstop"); n != 1 {
		t.Fatalf("stop_command ran %d times", n)
	}
	if n := h.mgr.startsOf("php"); n != 3 {
		t.Fatalf("%d workers started, want 3", n)
	}
}

func TestServiceRollingRestart(t *testing.T) {
	h := newSvcHarness(t)
	s := h.service(replicated(2))
	s.Start()
	h.states(s.Status, StateRunning, StateRunning)
	h.drain()
	s.Restart(context.Background(), true)
	got := h.drain(events.Stopped, events.Started)
	want := []string{"stopped api:1", "started api:1", "stopped api:2", "started api:2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
}

func TestServiceRestartAll(t *testing.T) {
	h := newSvcHarness(t)
	s := h.service(replicated(2))
	s.Start()
	h.states(s.Status, StateRunning, StateRunning)
	h.drain()
	s.Restart(context.Background(), false)
	got := h.drain(events.Stopped, events.Started)
	if len(got) != 4 || !strings.HasPrefix(got[0], "stopped") || !strings.HasPrefix(got[1], "stopped") ||
		!strings.HasPrefix(got[2], "started") || !strings.HasPrefix(got[3], "started") {
		t.Fatalf("events %v: want both stops before both starts", got)
	}
}

func TestServiceScale(t *testing.T) {
	h := newSvcHarness(t)
	s := h.service(replicated(2))
	s.Start()
	h.states(s.Status, StateRunning, StateRunning)
	if err := s.Scale(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	h.states(s.Status, StateRunning, StateRunning, StateRunning, StateRunning)
	if !contains(h.mgr.lastSpec().Env, "DSTATE_INSTANCE=4") {
		t.Error("new instance has the wrong index")
	}
	removed := s.Instances()[2:]
	if err := s.Scale(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	h.states(s.Status, StateRunning)
	if s.Status()[0].Name != "api:1" {
		t.Errorf("kept %s, want api:1", s.Status()[0].Name)
	}
	for _, inst := range removed {
		if st := inst.Status().State; st != StateStopped {
			t.Errorf("%s is %s after removal", inst.Name(), st)
		}
	}
	if err := s.Scale(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
}

func TestServiceScaleStopped(t *testing.T) {
	h := newSvcHarness(t)
	s := h.service(replicated(1))
	if err := s.Scale(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	h.states(s.Status, StateStopped, StateStopped)
	s.Start()
	s.Stop(context.Background())
	if err := s.Scale(context.Background(), 3); err != nil {
		t.Fatal(err)
	}
	h.states(s.Status, StateStopped, StateStopped, StateStopped)
}

func TestServiceScaleTemplateError(t *testing.T) {
	h := newSvcHarness(t)
	svc := replicated(1)
	s := h.service(svc)
	broken := replicated(1)
	broken.Command = []string{"{{.Nope}}"}
	s.Update(broken)
	if err := s.Scale(context.Background(), 2); err == nil {
		t.Fatal("template error not reported")
	}
}

func TestServiceUpdate(t *testing.T) {
	h := newSvcHarness(t)
	s := h.service(replicated(2))
	s.Start()
	h.states(s.Status, StateRunning, StateRunning)
	cfg := replicated(2)
	cfg.Restart = config.RestartNever
	s.Update(cfg)
	if s.Config() != cfg {
		t.Fatal("definition not replaced")
	}
	h.mgr.proc(0).exit(1)
	h.states(s.Status, StateCrashed, StateRunning)
}

func TestNewServiceTemplateError(t *testing.T) {
	h := newSvcHarness(t)
	svc := replicated(2)
	svc.Command = []string{"{{.Nope}}"}
	if _, err := newService(h.deps(), svc); err == nil || !strings.Contains(err.Error(), "service api") {
		t.Fatalf("err = %v", err)
	}
}

func TestServiceCloseTwice(t *testing.T) {
	h := newSvcHarness(t)
	stopWorkersOnCommand(h.mgr, 0)
	s := h.service(phpService())
	s.Start()
	s.Close(context.Background())
	done := make(chan struct{})
	go func() {
		s.Close(context.Background()) // closed instances must not block the barrier
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("second Close blocked")
	}
}

func testConfig() *config.Config {
	api := replicated(2)
	worker := testService()
	worker.Name = "worker"
	reports := testService()
	reports.Name = "reports"
	reports.Autostart = false
	return &config.Config{Services: []*config.Service{api, worker, reports}}
}

func TestSupervisor(t *testing.T) {
	h := newSvcHarness(t)
	sup, err := New(h.deps(), testConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer sup.Shutdown(context.Background())
	if sup.Bus() != h.bus || len(sup.Services()) != 3 || sup.Service("worker") == nil || sup.Service("nope") != nil {
		t.Fatal("services not set up")
	}
	sup.StartAll()
	h.states(sup.Status, StateRunning, StateRunning, StateRunning, StateStopped) // reports has no autostart
	sup.Shutdown(context.Background())
	h.states(sup.Status, StateStopped, StateStopped, StateStopped, StateStopped)
	sup.StartAll() // no-op once shut down
	if h.mgr.count() != 3 {
		t.Fatalf("%d processes started", h.mgr.count())
	}
}

func TestSupervisorShutdownParallel(t *testing.T) {
	h := newSvcHarness(t)
	h.mgr.setIgnoreSig(true)
	sup, err := New(h.deps(), testConfig())
	if err != nil {
		t.Fatal(err)
	}
	sup.StartAll()
	h.states(sup.Status, StateRunning, StateRunning, StateRunning, StateStopped)
	done := make(chan struct{})
	go func() {
		sup.Shutdown(context.Background())
		close(done)
	}()
	// The three stop timeouts run together: one Advance releases them all.
	// Stopping cancels the stable_after timers first.
	h.states(sup.Status, StateStopping, StateStopping, StateStopping, StateStopped)
	h.clock.BlockUntil(3)
	h.clock.Advance(30 * time.Second)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown is not parallel")
	}
}

func TestSupervisorErrors(t *testing.T) {
	if _, err := New(Deps{}, testConfig()); err == nil {
		t.Error("missing manager accepted")
	}
	cfg := testConfig()
	cfg.Services[1].Command = []string{"{{.Nope}}"}
	h := newSvcHarness(t)
	if _, err := New(h.deps(), cfg); err == nil {
		t.Error("template error accepted")
	}
	sup, err := New(Deps{Manager: h.mgr}, &config.Config{})
	if err != nil || sup.Bus() == nil {
		t.Errorf("default bus: %v", err)
	}
}
