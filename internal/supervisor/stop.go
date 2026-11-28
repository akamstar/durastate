package supervisor

import (
	"context"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/akamstar/durastate/internal/clock"
	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/proc"
)

// killWait bounds the wait for a tree after Kill. Killing is immediate on
// both OSes; this only guards against a stuck OS call.
const killWait = 10 * time.Second

// StopReport describes how a process tree was stopped.
type StopReport struct {
	Instance    string         // "api:1"; empty when no process was stopped, except from a Service
	Graceful    bool           // the tree ended before stop_timeout
	Forced      bool           // killed on timeout or on a forced shutdown
	Duration    time.Duration  // from the stop request to the end of the tree
	Error       string         // signal error, if any
	StopCommand *CommandResult // nil when no stop_command ran for this instance
}

// CommandResult is the outcome of a stop_command.
type CommandResult struct {
	Shared   bool // run once for several instances; this one waited for it
	Exit     proc.ExitStatus
	TimedOut bool // killed on stop_timeout
	Error    string
	Duration time.Duration
}

// OK reports whether the command ran and exited with code 0.
func (r *CommandResult) OK() bool {
	return r.Error == "" && !r.TimedOut && r.Exit.Code == 0 && r.Exit.Signal == ""
}

// stopRequest gathers what the stop sequence needs.
type stopRequest struct {
	clock   clock.Clock
	manager proc.Manager
	process proc.Process
	signal  config.StopSignal
	timeout time.Duration
	command proc.Spec // stop_command, Args nil when unset
	group   *stopGroup
}

// stopProcess runs the stop sequence (ADR 0003): stop_command, graceful
// signal, wait for the whole tree, all within stop_timeout, then kill.
// Cancelling ctx kills at once.
func stopProcess(ctx context.Context, req stopRequest) StopReport {
	clk := req.clock
	start := clk.Now()
	var r StopReport
	dctx, cancel := withClockTimeout(ctx, clk, req.timeout)
	defer cancel()

	if req.command.Args != nil {
		r.StopCommand = req.group.run(dctx, commandKey(req.command), func() *CommandResult {
			return runStopCommand(dctx, clk, req.manager, req.command)
		})
	}
	if err := req.process.Signal(req.signal); err != nil {
		r.Error = err.Error()
	}
	err := req.process.WaitTree(dctx)
	if err == nil && req.signal != config.SignalKill {
		r.Graceful = true
	} else {
		r.Forced = true
		killTree(req.process)
	}
	_ = req.process.Close()
	r.Duration = clk.Now().Sub(start)
	return r
}

func killTree(p proc.Process) {
	_ = p.Kill()
	ctx, cancel := context.WithTimeout(context.Background(), killWait)
	defer cancel()
	_ = p.WaitTree(ctx)
}

// runStopCommand runs a stop_command in its own process tree, bounded by
// ctx. Its output goes where the instance output goes.
func runStopCommand(ctx context.Context, clk clock.Clock, m proc.Manager, spec proc.Spec) *CommandResult {
	start := clk.Now()
	r := &CommandResult{}
	p, err := m.Start(spec)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	if err := p.WaitTree(ctx); err != nil {
		r.TimedOut = true
		killTree(p)
	}
	r.Exit = p.ExitStatus()
	_ = p.Close()
	r.Duration = clk.Now().Sub(start)
	return r
}

func commandKey(spec proc.Spec) string {
	return spec.Dir + "\x00" + strings.Join(spec.Args, "\x00")
}

// stopGroup runs each distinct stop_command once when several instances
// stop together: "messenger:stop-workers" already stops every worker
// (decision Q4). A nil group runs the command for each caller.
//
// It is also a barrier: a command only runs once every member joined the
// stop. Otherwise a worker stopped by another member's command could be
// restarted by its own instance before that instance is told to stop.
type stopGroup struct {
	mu      sync.Mutex
	runs    map[string]*sharedRun
	members int
	joined  int
	ready   chan struct{} // closed once every member joined
}

type sharedRun struct {
	done   chan struct{}
	result *CommandResult
}

// newStopGroup returns a group for members instances.
func newStopGroup(members int) *stopGroup {
	g := &stopGroup{runs: map[string]*sharedRun{}, members: members, ready: make(chan struct{})}
	if members <= 0 {
		close(g.ready)
	}
	return g
}

// join marks a member as stopping: its restarts are cancelled and the exit
// of its process is no longer acted upon.
func (g *stopGroup) join() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.joined++
	if g.joined == g.members {
		close(g.ready)
	}
}

// run calls f for the first caller of key, once every member joined; later
// callers wait for its result. Each caller gives up when its ctx ends.
func (g *stopGroup) run(ctx context.Context, key string, f func() *CommandResult) *CommandResult {
	if g == nil {
		return f()
	}
	g.mu.Lock()
	sr, ok := g.runs[key]
	if !ok {
		sr = &sharedRun{done: make(chan struct{})}
		g.runs[key] = sr
	}
	g.mu.Unlock()
	if !ok {
		select {
		case <-g.ready:
			sr.result = f()
		case <-ctx.Done():
			sr.result = &CommandResult{TimedOut: true, Error: "waiting for the other instances: " + ctx.Err().Error()}
		}
		close(sr.done)
		return sr.result
	}
	select {
	case <-sr.done:
		shared := *sr.result
		shared.Shared = true
		return &shared
	case <-ctx.Done():
		return &CommandResult{Shared: true, TimedOut: true, Error: "waiting for the shared stop_command: " + ctx.Err().Error()}
	}
}

// stopCommandSpec builds the spec of a stop_command, or a zero spec.
func stopCommandSpec(svc *config.Service, def *config.Instance, stdout, stderr io.Writer) proc.Spec {
	if def.StopCommand == nil {
		return proc.Spec{}
	}
	return proc.Spec{
		Args:   def.StopCommand,
		Shell:  svc.Shell,
		Dir:    def.Cwd,
		Env:    proc.Environ(svc.InheritEnv, def.Env),
		Stdout: stdout,
		Stderr: stderr,
	}
}

// withClockTimeout is context.WithTimeout driven by clk, so tests can use
// a fake clock.
func withClockTimeout(parent context.Context, clk clock.Clock, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	t := clk.NewTimer(d)
	go func() {
		select {
		case <-t.C():
			cancel()
		case <-ctx.Done():
			t.Stop()
		}
	}()
	return ctx, cancel
}

// describe explains a failed command.
func (r *CommandResult) describe() string {
	switch {
	case r.Error != "":
		return r.Error
	case r.TimedOut:
		return "timed out"
	}
	return r.Exit.String()
}
