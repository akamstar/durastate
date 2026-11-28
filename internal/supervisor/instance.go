package supervisor

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/akamstar/durastate/internal/clock"
	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/events"
	"github.com/akamstar/durastate/internal/proc"
)

// quickExit is the minimum run time for an immediate restart after a
// successful exit with restart: always. A command that exits faster goes
// through the backoff instead, without counting as a crash.
const quickExit = time.Second

// Checker tests one wait_for target.
type Checker interface {
	Check(ctx context.Context, target string) error
}

// Deps holds what instances depend on. Zero fields get defaults, except
// Manager.
type Deps struct {
	Manager proc.Manager
	Clock   clock.Clock
	Bus     *events.Bus
	Checker Checker
	Rand    func() float64 // in [0, 1), for jitter
	// Output returns the writers of an instance output. They must never
	// block. Nil discards the output.
	Output func(instance string) (stdout, stderr io.Writer)
}

func (d Deps) withDefaults() Deps {
	if d.Clock == nil {
		d.Clock = clock.Real()
	}
	if d.Rand == nil {
		d.Rand = rand.Float64
	}
	if d.Checker == nil {
		d.Checker = NewChecker()
	}
	return d
}

// Status is a snapshot of an instance.
type Status struct {
	Name        string // "api:1"
	Service     string
	Index       int
	State       State
	Since       time.Time // when the instance entered State
	PID         int       // 0 when no process runs
	StartedAt   time.Time // start of the current process
	Restarts    int       // automatic restarts since the instance was created
	CrashLoop   bool
	NextAttempt time.Time // scheduled start, zero if none
	LastExit    *proc.ExitStatus
	LastStop    *StopReport
}

// Instance supervises one process of a service. A single goroutine owns
// its state and handles commands, process exits and timers in turn.
type Instance struct {
	name    string
	service string
	index   int
	deps    Deps

	cmds   chan command
	exits  chan exitMsg
	checks chan checkMsg
	quit   chan struct{} // closed when the goroutine ends

	mu     sync.RWMutex
	status Status

	// Owned by the goroutine.
	svc         *config.Service
	def         *config.Instance
	state       State
	since       time.Time
	gen         int // bumped by each launch, check and stop: stale messages are ignored
	proc        proc.Process
	startedAt   time.Time
	restarts    int
	lastExit    *proc.ExitStatus
	lastStop    *StopReport
	backoff     *backoff
	retry       *backoff // crash loop retries
	crashes     crashWindow
	inCrashLoop bool
	downSince   time.Time // first crash since the last stable run
	delayed     bool      // start_delay already applied
	wake        clock.Timer
	wakeFn      func()
	nextAttempt time.Time
	stable      clock.Timer
	waitSince   time.Time
	waitWarned  bool
	waitCancel  context.CancelFunc
}

type cmdKind int

const (
	cmdStart cmdKind = iota
	cmdStop
	cmdRestart
	cmdUpdate
	cmdClose
)

type command struct {
	kind  cmdKind
	ctx   context.Context
	svc   *config.Service
	group *stopGroup // shares stop_command runs between instances
	reply chan StopReport
}

type exitMsg struct {
	gen    int
	status proc.ExitStatus
}

type checkMsg struct {
	gen int
	err error
}

// newInstance creates instance n (1-based) of svc. It starts stopped.
func newInstance(deps Deps, svc *config.Service, n int) (*Instance, error) {
	def, err := svc.Instance(n)
	if err != nil {
		return nil, err
	}
	deps = deps.withDefaults()
	i := &Instance{
		name:    def.Name,
		service: svc.Name,
		index:   n,
		deps:    deps,
		cmds:    make(chan command),
		exits:   make(chan exitMsg),
		checks:  make(chan checkMsg),
		quit:    make(chan struct{}),
		svc:     svc,
		def:     def,
		state:   StateStopped,
		since:   deps.Clock.Now(),
	}
	i.applyPolicy()
	i.publish()
	go i.run()
	return i, nil
}

// Name returns "service:n".
func (i *Instance) Name() string { return i.name }

// Status returns a snapshot of the instance.
func (i *Instance) Status() Status {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.status
}

// Start starts the instance unless it is already running or about to.
// It returns once the request is handled, not once the process runs.
func (i *Instance) Start() { i.send(command{kind: cmdStart}) }

// Stop stops the instance gracefully and returns when it is stopped.
// Cancelling ctx kills the process tree at once.
func (i *Instance) Stop(ctx context.Context) StopReport { return i.stopWith(ctx, nil) }

// stopWith stops the instance, sharing stop_command runs through g.
func (i *Instance) stopWith(ctx context.Context, g *stopGroup) StopReport {
	r, ok := i.send(command{kind: cmdStop, ctx: ctx, group: g})
	if !ok {
		g.join() // closed: never hold the other members back
	}
	return r
}

// Restart stops the instance, then starts it again.
func (i *Instance) Restart(ctx context.Context) StopReport {
	r, _ := i.send(command{kind: cmdRestart, ctx: ctx})
	return r
}

// Update applies the settings that need no restart (restart policy,
// backoff, stop settings, wait_for) to the instance.
func (i *Instance) Update(svc *config.Service) { i.send(command{kind: cmdUpdate, svc: svc}) }

// Close stops the instance and ends its goroutine. Later calls do nothing.
func (i *Instance) Close(ctx context.Context) StopReport { return i.closeWith(ctx, nil) }

func (i *Instance) closeWith(ctx context.Context, g *stopGroup) StopReport {
	r, ok := i.send(command{kind: cmdClose, ctx: ctx, group: g})
	if !ok {
		g.join()
	}
	<-i.quit
	return r
}

func (i *Instance) send(c command) (StopReport, bool) {
	if c.ctx == nil {
		c.ctx = context.Background()
	}
	c.reply = make(chan StopReport, 1)
	select {
	case i.cmds <- c:
	case <-i.quit:
		return StopReport{}, false
	}
	return <-c.reply, true
}

func (i *Instance) run() {
	defer close(i.quit)
	for {
		select {
		case c := <-i.cmds:
			r, done := i.handle(c)
			i.publish()
			c.reply <- r
			if done {
				return
			}
			continue
		case m := <-i.exits:
			if m.gen == i.gen && i.proc != nil {
				i.onExit(m.status)
			}
		case m := <-i.checks:
			if m.gen == i.gen && i.state == StateWaiting {
				i.onCheck(m.err)
			}
		case <-timerC(i.wake):
			f := i.wakeFn
			i.wake, i.wakeFn, i.nextAttempt = nil, nil, time.Time{}
			f()
		case <-timerC(i.stable):
			i.stable = nil
			i.onStable()
		}
		i.publish()
	}
}

func (i *Instance) handle(c command) (StopReport, bool) {
	switch c.kind {
	case cmdStart:
		i.start(true)
	case cmdStop:
		return i.stop(c.ctx, c.group), false
	case cmdRestart:
		r := i.stop(c.ctx, c.group)
		i.start(false)
		return r, false
	case cmdUpdate:
		i.update(c.svc)
	case cmdClose:
		return i.stop(c.ctx, c.group), true
	}
	return StopReport{}, false
}

// start handles a manual start: failure counters are reset, so a crash loop
// ends at once. start_delay applies to the first start only.
func (i *Instance) start(withDelay bool) {
	if i.state.active() {
		return
	}
	i.cancelWake()
	i.backoff.reset()
	i.retry.reset()
	i.crashes.reset()
	i.inCrashLoop = false
	if withDelay && !i.delayed && i.svc.StartDelay > 0 {
		i.delayed = true
		i.schedule(StateStarting, time.Duration(i.svc.StartDelay), i.beginStart)
		return
	}
	i.delayed = true
	i.beginStart()
}

// beginStart checks wait_for, then launches.
func (i *Instance) beginStart() {
	if len(i.svc.WaitFor.Targets) == 0 {
		i.launch()
		return
	}
	i.setState(StateWaiting)
	i.waitSince = i.deps.Clock.Now()
	i.waitWarned = false
	i.emit(events.Waiting, events.Event{Message: fmt.Sprintf("waiting for %v", i.svc.WaitFor.Targets)})
	i.check()
}

// check runs one pass over the wait_for targets in the background.
func (i *Instance) check() {
	i.gen++
	gen := i.gen
	ctx, cancel := context.WithCancel(context.Background())
	i.waitCancel = cancel
	targets := slices.Clone(i.svc.WaitFor.Targets)
	checker := i.deps.Checker
	go func() {
		var err error
		for _, t := range targets {
			if err = checker.Check(ctx, t); err != nil {
				err = fmt.Errorf("%s: %w", t, err)
				break
			}
		}
		select {
		case i.checks <- checkMsg{gen: gen, err: err}:
		case <-i.quit:
		}
	}()
}

func (i *Instance) onCheck(err error) {
	i.waitCancel = nil
	if err == nil {
		i.launch()
		return
	}
	now := i.deps.Clock.Now()
	if !i.waitWarned && now.Sub(i.waitSince) >= time.Duration(i.svc.WaitFor.Timeout) {
		i.waitWarned = true
		i.emit(events.WaitTimeout, events.Event{Message: fmt.Sprintf("still waiting after %s: %v",
			now.Sub(i.waitSince).Round(time.Second), err)})
	}
	i.schedule(StateWaiting, time.Duration(i.svc.WaitFor.Interval), i.check)
}

// launch starts the process. A launch failure counts as a crash.
func (i *Instance) launch() {
	i.setState(StateStarting)
	stdout, stderr := i.output()
	p, err := i.deps.Manager.Start(proc.Spec{
		Args:   i.def.Command,
		Shell:  i.svc.Shell,
		Dir:    i.def.Cwd,
		Env:    proc.Environ(i.svc.InheritEnv, i.def.Env),
		Stdout: stdout,
		Stderr: stderr,
	})
	if err != nil {
		i.emit(events.StartFailed, events.Event{Message: err.Error()})
		i.crashed()
		return
	}
	i.gen++
	gen := i.gen
	i.proc = p
	i.startedAt = i.deps.Clock.Now()
	i.setState(StateRunning)
	i.stable = i.deps.Clock.NewTimer(time.Duration(i.svc.StableAfter))
	i.emit(events.Started, events.Event{Message: fmt.Sprintf("pid %d", p.PID())})
	go func() {
		<-p.Done()
		select {
		case i.exits <- exitMsg{gen: gen, status: p.ExitStatus()}:
		case <-i.quit:
		}
	}()
}

// onExit applies the restart policy once the main process ended.
func (i *Instance) onExit(st proc.ExitStatus) {
	_ = i.proc.Close() // kills what is left of the tree
	i.proc = nil
	i.stopStable()
	i.lastExit = &st
	ranFor := i.deps.Clock.Now().Sub(i.startedAt)
	code := st.Code

	if st.Signal == "" && slices.Contains(i.svc.SuccessExitCodes, code) {
		if i.svc.Restart != config.RestartAlways {
			i.setState(StateExited)
			i.emit(events.Exited, events.Event{ExitCode: &code, Message: st.String()})
			return
		}
		if ranFor >= quickExit {
			i.emit(events.Exited, events.Event{ExitCode: &code, Message: st.String() + ", restarting"})
			i.restarts++
			i.beginStart()
			return
		}
		d := i.backoff.next()
		i.schedule(StateBackoff, d, i.autoRestart)
		i.emit(events.Backoff, events.Event{ExitCode: &code, Delay: d,
			Message: fmt.Sprintf("%s after %s, restarting in %s", st, ranFor.Round(time.Millisecond), d.Round(time.Millisecond))})
		return
	}
	i.emit(events.Crashed, events.Event{ExitCode: &code,
		Message: fmt.Sprintf("%s after %s", st, ranFor.Round(time.Millisecond))})
	i.crashed()
}

// crashed decides what follows a crash or a launch failure.
func (i *Instance) crashed() {
	now := i.deps.Clock.Now()
	if i.downSince.IsZero() {
		i.downSince = now
	}
	switch {
	case i.svc.Restart == config.RestartNever:
		i.setState(StateCrashed)
	case i.inCrashLoop:
		i.scheduleRetry(events.Backoff)
	case i.crashes.add(now):
		i.inCrashLoop = true
		i.scheduleRetry(events.CrashLoop)
	default:
		d := i.backoff.next()
		i.schedule(StateBackoff, d, i.autoRestart)
		i.emit(events.Backoff, events.Event{Delay: d, Message: fmt.Sprintf("restarting in %s", d.Round(time.Millisecond))})
	}
}

// scheduleRetry plans the next slow retry of a crash loop.
func (i *Instance) scheduleRetry(kind events.Kind) {
	if !i.svc.CrashLoopRetry.Enabled {
		i.setState(StateCrashLoop)
		i.emit(kind, events.Event{Message: "no more retries until a manual start"})
		return
	}
	d := i.retry.next()
	i.schedule(StateCrashLoop, d, i.autoRestart)
	msg := fmt.Sprintf("%d crashes within %s, next retry in %s", i.crashes.count(i.deps.Clock.Now()),
		time.Duration(i.svc.RestartWindow), d.Round(time.Second))
	if kind == events.Backoff {
		msg = fmt.Sprintf("crash loop, next retry in %s", d.Round(time.Second))
	}
	i.emit(kind, events.Event{Delay: d, Message: msg})
}

func (i *Instance) autoRestart() {
	i.restarts++
	i.beginStart()
}

// onStable runs once a process has been up for stable_after.
func (i *Instance) onStable() {
	i.backoff.reset()
	if i.downSince.IsZero() {
		return
	}
	down := i.deps.Clock.Now().Sub(i.downSince)
	i.downSince = time.Time{}
	if i.inCrashLoop {
		i.inCrashLoop = false
		i.retry.reset()
		i.crashes.reset()
	}
	i.emit(events.Recovered, events.Event{Message: fmt.Sprintf("stable again after %s", down.Round(time.Second))})
}

func (i *Instance) output() (stdout, stderr io.Writer) {
	if i.deps.Output == nil {
		return nil, nil
	}
	return i.deps.Output(i.name)
}

// stop cancels everything scheduled and stops the process tree.
func (i *Instance) stop(ctx context.Context, g *stopGroup) StopReport {
	i.cancelWake()
	i.stopStable()
	if i.waitCancel != nil {
		i.waitCancel()
		i.waitCancel = nil
	}
	i.gen++ // from now on, the exit of the process is not acted upon
	g.join()
	prev := i.state
	var r StopReport
	if i.proc != nil {
		i.setState(StateStopping)
		i.publish()
		stdout, stderr := i.output()
		r = stopProcess(ctx, stopRequest{
			clock:   i.deps.Clock,
			manager: i.deps.Manager,
			process: i.proc,
			signal:  i.svc.StopSignal,
			timeout: time.Duration(i.svc.StopTimeout),
			command: stopCommandSpec(i.svc, i.def, stdout, stderr),
			group:   g,
		})
		r.Instance = i.name
		st := i.proc.ExitStatus()
		i.lastExit = &st
		i.lastStop = &r
		i.proc = nil
	}
	i.setState(StateStopped)
	if prev != StateStopped {
		msg := "stopped"
		switch {
		case r.Forced:
			msg = fmt.Sprintf("killed after %s", r.Duration.Round(time.Millisecond))
		case r.Graceful:
			msg = fmt.Sprintf("stopped gracefully in %s", r.Duration.Round(time.Millisecond))
		}
		if c := r.StopCommand; c != nil && !c.OK() {
			msg += ", stop_command failed: " + c.describe()
		}
		i.emit(events.Stopped, events.Event{Message: msg})
	}
	return r
}

// update applies hot settings. The command of a running process is never
// changed here: that needs a restart.
func (i *Instance) update(svc *config.Service) {
	if def, err := svc.Instance(i.index); err == nil {
		i.def.StopCommand = def.StopCommand
	}
	i.svc = svc
	i.applyPolicy()
}

// applyPolicy sets the backoff and crash window parameters from i.svc,
// keeping their progress.
func (i *Instance) applyPolicy() {
	s := i.svc
	if i.backoff == nil {
		i.backoff = newBackoff(0, 0, 0, i.deps.Rand)
		i.retry = newBackoff(0, 0, 2, i.deps.Rand)
	}
	i.backoff.initial = time.Duration(s.Backoff.Initial)
	i.backoff.max = time.Duration(s.Backoff.Max)
	i.backoff.multiplier = s.Backoff.Multiplier
	i.retry.initial = time.Duration(s.CrashLoopRetry.Initial)
	i.retry.max = time.Duration(s.CrashLoopRetry.Max)
	i.crashes.window = time.Duration(s.RestartWindow)
	i.crashes.max = s.MaxRestarts
}

// schedule enters state and runs f after d.
func (i *Instance) schedule(state State, d time.Duration, f func()) {
	i.cancelWake()
	i.setState(state)
	i.wake = i.deps.Clock.NewTimer(d)
	i.wakeFn = f
	i.nextAttempt = i.deps.Clock.Now().Add(d)
}

func (i *Instance) cancelWake() {
	if i.wake != nil {
		i.wake.Stop()
	}
	i.wake, i.wakeFn, i.nextAttempt = nil, nil, time.Time{}
}

func (i *Instance) stopStable() {
	if i.stable != nil {
		i.stable.Stop()
		i.stable = nil
	}
}

func (i *Instance) setState(s State) {
	if s != i.state {
		i.state = s
		i.since = i.deps.Clock.Now()
	}
}

// emit publishes an event. The snapshot is refreshed first, so a
// subscriber that calls Status on an event sees the matching state.
func (i *Instance) emit(kind events.Kind, e events.Event) {
	if i.deps.Bus == nil {
		return
	}
	i.publish()
	e.Time = i.deps.Clock.Now()
	e.Kind = kind
	e.Service = i.service
	e.Instance = i.name
	e.State = string(i.state)
	i.deps.Bus.Publish(e)
}

// publish refreshes the snapshot returned by Status.
func (i *Instance) publish() {
	s := Status{
		Name:        i.name,
		Service:     i.service,
		Index:       i.index,
		State:       i.state,
		Since:       i.since,
		Restarts:    i.restarts,
		CrashLoop:   i.inCrashLoop,
		NextAttempt: i.nextAttempt,
		LastExit:    i.lastExit,
		LastStop:    i.lastStop,
	}
	if i.proc != nil {
		s.PID = i.proc.PID()
		s.StartedAt = i.startedAt
	}
	i.mu.Lock()
	i.status = s
	i.mu.Unlock()
}

func timerC(t clock.Timer) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C()
}
