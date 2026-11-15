package supervisor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/clock/fakeclock"
	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/events"
	"github.com/akamstar/durastate/internal/proc"
)

// fakeManager hands out scripted processes.
type fakeManager struct {
	mu        sync.Mutex
	procs     []*fakeProc
	specs     []proc.Spec
	startErr  error // returned by the next Start calls while set
	ignoreSig bool  // new processes ignore graceful signals
	nextPID   int
	// onStart, when set, is called for each started process (outside the
	// lock), e.g. to script a stop_command.
	onStart func(proc.Spec, *fakeProc)
}

func (m *fakeManager) Start(spec proc.Spec) (proc.Process, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.specs = append(m.specs, spec)
	if m.startErr != nil {
		return nil, m.startErr
	}
	m.nextPID++
	p := &fakeProc{pid: 1000 + m.nextPID, done: make(chan struct{}), ignoreSig: m.ignoreSig}
	m.procs = append(m.procs, p)
	if hook := m.onStart; hook != nil {
		m.mu.Unlock()
		hook(spec, p)
		m.mu.Lock()
	}
	return p, nil
}

// startsOf counts the processes started with arg0.
func (m *fakeManager) startsOf(arg0 string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, s := range m.specs {
		if len(s.Args) > 0 && s.Args[0] == arg0 {
			n++
		}
	}
	return n
}

// specsOf returns the specs started with arg0.
func (m *fakeManager) specsOf(arg0 string) []proc.Spec {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []proc.Spec
	for _, s := range m.specs {
		if len(s.Args) > 0 && s.Args[0] == arg0 {
			out = append(out, s)
		}
	}
	return out
}

func (m *fakeManager) setStartErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.startErr = err
}

func (m *fakeManager) setIgnoreSig(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ignoreSig = v
}

func (m *fakeManager) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.procs)
}

func (m *fakeManager) proc(i int) *fakeProc {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.procs[i]
}

func (m *fakeManager) last() *fakeProc {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.procs[len(m.procs)-1]
}

func (m *fakeManager) lastSpec() proc.Spec {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.specs[len(m.specs)-1]
}

// fakeProc is a process tree reduced to its main process.
type fakeProc struct {
	pid       int
	ignoreSig bool

	mu      sync.Mutex
	done    chan struct{}
	status  proc.ExitStatus
	signals []config.StopSignal
	killed  bool
	closed  bool
}

func (p *fakeProc) exit(code int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.done:
	default:
		p.status = proc.ExitStatus{Code: code}
		close(p.done)
	}
}

func (p *fakeProc) PID() int                    { return p.pid }
func (p *fakeProc) Done() <-chan struct{}       { return p.done }
func (p *fakeProc) ExitStatus() proc.ExitStatus { <-p.done; return p.status }

func (p *fakeProc) Signal(s config.StopSignal) error {
	p.mu.Lock()
	p.signals = append(p.signals, s)
	ignore := p.ignoreSig
	p.mu.Unlock()
	switch {
	case s == config.SignalKill:
		return p.Kill()
	case s == config.SignalNone || ignore:
		return nil
	}
	p.exit(0)
	return nil
}

func (p *fakeProc) WaitTree(ctx context.Context) error {
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *fakeProc) Kill() error {
	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()
	p.exit(1)
	return nil
}

func (p *fakeProc) Stats() (proc.Stats, error) { return proc.Stats{}, errors.ErrUnsupported }

func (p *fakeProc) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return nil
}

func (p *fakeProc) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func (p *fakeProc) wasKilled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.killed
}

func (p *fakeProc) gotSignals() []config.StopSignal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.signals)
}

// fakeChecker fails until ready is set.
type fakeChecker struct {
	mu    sync.Mutex
	ready bool
	calls int
}

func (c *fakeChecker) Check(context.Context, string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if !c.ready {
		return errors.New("connection refused")
	}
	return nil
}

func (c *fakeChecker) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *fakeChecker) setReady() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ready = true
}

// harness wires an instance to fakes.
type harness struct {
	t     *testing.T
	clock *fakeclock.Clock
	mgr   *fakeManager
	check *fakeChecker
	bus   *events.Bus
	sub   *events.Subscription
	inst  *Instance
}

// testService returns a service with the documented defaults and fast,
// round numbers.
func testService() *config.Service {
	return &config.Service{
		Name:             "api",
		Command:          []string{"app"},
		Cwd:              "/srv",
		Env:              map[string]string{"A": "1"},
		Replicas:         1,
		Autostart:        true,
		Restart:          config.RestartAlways,
		SuccessExitCodes: []int{0},
		Backoff:          config.Backoff{Initial: config.Duration(time.Second), Max: config.Duration(10 * time.Second), Multiplier: 2},
		MaxRestarts:      3,
		RestartWindow:    config.Duration(10 * time.Minute),
		StableAfter:      config.Duration(time.Minute),
		CrashLoopRetry:   config.CrashLoopRetry{Enabled: true, Initial: config.Duration(5 * time.Minute), Max: config.Duration(time.Hour)},
		WaitFor:          config.WaitFor{Timeout: config.Duration(time.Minute), Interval: config.Duration(2 * time.Second)},
		StopSignal:       config.SignalTerm,
		StopTimeout:      config.Duration(30 * time.Second),
	}
}

func newHarness(t *testing.T, svc *config.Service) *harness {
	t.Helper()
	h := &harness{
		t:     t,
		clock: fakeclock.New(t0),
		mgr:   &fakeManager{},
		check: &fakeChecker{},
		bus:   events.NewBus(),
	}
	h.sub = h.bus.Subscribe(1000)
	inst, err := newInstance(h.deps(), svc, 1)
	if err != nil {
		t.Fatal(err)
	}
	h.inst = inst
	t.Cleanup(func() { inst.Close(context.Background()) })
	return h
}

func (h *harness) deps() Deps {
	return Deps{Manager: h.mgr, Clock: h.clock, Bus: h.bus, Checker: h.check, Rand: fixedRand(0.5)}
}

// waitState waits until the instance reaches state. The snapshot is
// published after timers are armed, so Advance is safe afterwards.
func (h *harness) waitState(want State) Status {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := h.inst.Status()
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("state %s, want %s", st.State, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitProcs waits until n processes were started.
func (h *harness) waitProcs(n int) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for h.mgr.count() < n {
		if time.Now().After(deadline) {
			h.t.Fatalf("%d processes started, want %d", h.mgr.count(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// running waits until process n runs and the snapshot shows it.
func (h *harness) running(n int) *fakeProc {
	h.t.Helper()
	h.waitProcs(n)
	p := h.mgr.last()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := h.inst.Status()
		if st.State == StateRunning && st.PID == p.pid {
			return p
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("process %d not shown as running: %+v", p.pid, st)
		}
		time.Sleep(time.Millisecond)
	}
}

// next returns the next event, failing after a timeout.
func (h *harness) next() events.Event {
	h.t.Helper()
	select {
	case e := <-h.sub.C():
		return e
	case <-time.After(5 * time.Second):
		h.t.Fatal("no event")
		return events.Event{}
	}
}

// expect checks the kinds of the next events.
func (h *harness) expect(kinds ...events.Kind) []events.Event {
	h.t.Helper()
	var out []events.Event
	for _, k := range kinds {
		e := h.next()
		if e.Kind != k {
			h.t.Fatalf("event %s (%s), want %s", e.Kind, e.Message, k)
		}
		out = append(out, e)
	}
	return out
}

// noEvent checks that no event is pending.
func (h *harness) noEvent() {
	h.t.Helper()
	select {
	case e := <-h.sub.C():
		h.t.Fatalf("unexpected event %s (%s)", e.Kind, e.Message)
	case <-time.After(20 * time.Millisecond):
	}
}

func (h *harness) String() string { return fmt.Sprintf("%+v", h.inst.Status()) }
