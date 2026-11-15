package supervisor

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/events"
	"github.com/akamstar/durastate/internal/proc"
)

// phpService is a worker stopped by a framework command, as recommended
// for PHP on Windows (ADR 0003).
func phpService() *config.Service {
	svc := testService()
	svc.Name = "messenger"
	svc.Command = []string{"php", "bin/console", "messenger:consume"}
	svc.StopCommand = []string{"phpstop", "bin/console", "messenger:stop-workers"}
	svc.StopSignal = config.SignalNone
	return svc
}

// stopWorkersOnCommand makes each stop_command stop every running worker,
// like messenger:stop-workers, then exit with code.
func stopWorkersOnCommand(m *fakeManager, code int) {
	m.onStart = func(spec proc.Spec, p *fakeProc) {
		if spec.Args[0] != "phpstop" {
			return
		}
		m.mu.Lock()
		workers := []*fakeProc{}
		for i, s := range m.specs {
			if s.Args[0] == "php" && i < len(m.procs) {
				workers = append(workers, m.procs[i])
			}
		}
		m.mu.Unlock()
		for _, w := range workers {
			w.exit(0)
		}
		p.exit(code)
	}
}

func TestStopCommand(t *testing.T) {
	h := newHarness(t, phpService())
	stopWorkersOnCommand(h.mgr, 0)
	h.inst.Start()
	worker := h.running(1)
	r := h.inst.Stop(context.Background())
	if !r.Graceful || r.StopCommand == nil || !r.StopCommand.OK() || r.StopCommand.Shared {
		t.Fatalf("report %+v, command %+v", r, r.StopCommand)
	}
	if !reflect.DeepEqual(worker.gotSignals(), []config.StopSignal{config.SignalNone}) {
		t.Errorf("signals %v", worker.gotSignals())
	}
	spec := h.mgr.specsOf("phpstop")[0]
	if spec.Dir != "/srv" || !contains(spec.Env, "DSTATE_INSTANCE=1") || spec.Args[2] != "messenger:stop-workers" {
		t.Errorf("stop_command spec %+v", spec)
	}
}

func TestStopCommandFailureContinues(t *testing.T) {
	svc := phpService()
	svc.StopSignal = config.SignalTerm
	h := newHarness(t, svc)
	h.mgr.onStart = func(spec proc.Spec, p *fakeProc) {
		if spec.Args[0] == "phpstop" {
			p.exit(1)
		}
	}
	h.inst.Start()
	h.running(1)
	h.expect(events.Started)
	r := h.inst.Stop(context.Background())
	if !r.Graceful || r.StopCommand.OK() || r.StopCommand.Exit.Code != 1 {
		t.Fatalf("report %+v, command %+v", r, r.StopCommand)
	}
	if e := h.expect(events.Stopped)[0]; !strings.Contains(e.Message, "stop_command failed: exit code 1") {
		t.Errorf("message %q", e.Message)
	}
}

func TestStopCommandNotFound(t *testing.T) {
	svc := phpService()
	svc.StopSignal = config.SignalTerm
	h := newHarness(t, svc)
	h.inst.Start()
	h.running(1)
	h.mgr.setStartErr(&proc.NotFoundError{Name: "phpstop"})
	r := h.inst.Stop(context.Background())
	if !r.Graceful || !strings.Contains(r.StopCommand.Error, "executable not found") {
		t.Fatalf("report %+v, command %+v", r, r.StopCommand)
	}
}

func TestStopCommandBoundedByStopTimeout(t *testing.T) {
	h := newHarness(t, phpService()) // the stop command never exits
	h.inst.Start()
	worker := h.running(1)
	done := make(chan StopReport)
	go func() { done <- h.inst.Stop(context.Background()) }()
	h.waitProcs(2)
	h.clock.BlockUntil(1)
	h.clock.Advance(30 * time.Second)
	r := <-done
	if !r.Forced || !r.StopCommand.TimedOut || !worker.wasKilled() {
		t.Fatalf("report %+v, command %+v", r, r.StopCommand)
	}
	if !h.mgr.last().wasKilled() {
		t.Error("stop_command not killed")
	}
	if r.StopCommand.describe() != "timed out" {
		t.Errorf("describe = %q", r.StopCommand.describe())
	}
}

func TestStopCommandSharedBetweenReplicas(t *testing.T) {
	svc := phpService()
	svc.Replicas = 3
	h := newHarness(t, svc)
	stopWorkersOnCommand(h.mgr, 0)
	insts := []*Instance{h.inst}
	for n := 2; n <= 3; n++ {
		inst, err := newInstance(h.deps(), svc, n)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { inst.Close(context.Background()) })
		insts = append(insts, inst)
	}
	for n, inst := range insts {
		inst.Start()
		h.waitProcs(n + 1)
	}
	// Workers that ran long enough would be restarted at once after a
	// successful exit: the barrier must prevent it.
	h.clock.Advance(time.Hour)
	g := newStopGroup(len(insts))
	reports := make([]StopReport, len(insts))
	// A regression must fail the test, not hang it on the fake clock.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	stop := func(n int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports[n] = insts[n].stopWith(ctx, g)
		}()
	}
	// The first instance alone: its stop_command must wait for the others,
	// or it would stop their workers while they may still restart them.
	stop(0)
	time.Sleep(50 * time.Millisecond)
	if n := h.mgr.startsOf("phpstop"); n != 0 {
		t.Fatal("stop_command ran before every instance joined the stop")
	}
	stop(1)
	stop(2)
	wg.Wait()
	if n := h.mgr.startsOf("phpstop"); n != 1 {
		t.Fatalf("stop_command ran %d times, want 1", n)
	}
	if n := h.mgr.startsOf("php"); n != 3 {
		t.Fatalf("%d workers started, want 3 (none restarted)", n)
	}
	shared := 0
	for _, r := range reports {
		if !r.Graceful || !r.StopCommand.OK() {
			t.Errorf("report %+v, command %+v", r, r.StopCommand)
		}
		if r.StopCommand.Shared {
			shared++
		}
	}
	if shared != 2 {
		t.Errorf("%d shared results, want 2", shared)
	}
}

func TestStopCommandPerInstanceWhenRendered(t *testing.T) {
	svc := phpService()
	svc.Replicas = 2
	svc.StopCommand = []string{"phpstop", "--worker={{.Instance}}"}
	h := newHarness(t, svc)
	stopWorkersOnCommand(h.mgr, 0)
	second, err := newInstance(h.deps(), svc, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close(context.Background())
	h.inst.Start()
	h.waitProcs(1)
	second.Start()
	h.waitProcs(2)
	g := newStopGroup(2)
	var wg sync.WaitGroup
	for _, inst := range []*Instance{h.inst, second} {
		wg.Add(1)
		go func() { defer wg.Done(); inst.stopWith(context.Background(), g) }()
	}
	wg.Wait()
	if n := h.mgr.startsOf("phpstop"); n != 2 {
		t.Fatalf("stop_command ran %d times, want 2", n)
	}
}

func TestStopCommandWithoutGroupRunsEachTime(t *testing.T) {
	h := newHarness(t, phpService())
	stopWorkersOnCommand(h.mgr, 0)
	for n := 1; n <= 2; n++ {
		h.inst.Start()
		h.running(n*2 - 1)
		h.inst.Stop(context.Background())
	}
	if n := h.mgr.startsOf("phpstop"); n != 2 {
		t.Fatalf("stop_command ran %d times, want 2", n)
	}
}

func TestUpdateStopCommand(t *testing.T) {
	h := newHarness(t, phpService())
	h.mgr.onStart = func(spec proc.Spec, p *fakeProc) {
		if spec.Args[0] == "newstop" {
			p.exit(0)
		}
	}
	h.inst.Start()
	h.running(1)
	svc := phpService()
	svc.StopCommand = []string{"newstop"}
	svc.StopSignal = config.SignalTerm
	h.inst.Update(svc)
	r := h.inst.Stop(context.Background())
	if !r.Graceful || h.mgr.startsOf("newstop") != 1 || h.mgr.startsOf("phpstop") != 0 {
		t.Fatalf("report %+v", r)
	}
}

func TestStopGroupWaitCancelled(t *testing.T) {
	g := newStopGroup(0)
	release := make(chan struct{})
	started := make(chan struct{})
	go g.run(context.Background(), "k", func() *CommandResult {
		close(started)
		<-release
		return &CommandResult{}
	})
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := g.run(ctx, "k", func() *CommandResult { t.Fatal("ran twice"); return nil })
	if !r.Shared || !r.TimedOut || !strings.Contains(r.Error, "context canceled") {
		t.Fatalf("result %+v", r)
	}
	close(release)
}

func TestStopGroupBarrier(t *testing.T) {
	g := newStopGroup(2)
	ran := make(chan struct{})
	go g.run(context.Background(), "k", func() *CommandResult { close(ran); return &CommandResult{} })
	g.join()
	select {
	case <-ran:
		t.Fatal("ran before every member joined")
	case <-time.After(20 * time.Millisecond):
	}
	g.join()
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("did not run once every member joined")
	}
}

func TestStopGroupBarrierCancelled(t *testing.T) {
	g := newStopGroup(2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := g.run(ctx, "k", func() *CommandResult { t.Fatal("ran without every member"); return nil })
	if !r.TimedOut || r.Shared || !strings.Contains(r.Error, "other instances") {
		t.Fatalf("result %+v", r)
	}
}

func TestCommandResult(t *testing.T) {
	tests := []struct {
		r    CommandResult
		ok   bool
		desc string
	}{
		{CommandResult{}, true, "exit code 0"},
		{CommandResult{Exit: proc.ExitStatus{Code: 2}}, false, "exit code 2"},
		{CommandResult{Exit: proc.ExitStatus{Code: -1, Signal: "killed"}}, false, "signal: killed"},
		{CommandResult{TimedOut: true}, false, "timed out"},
		{CommandResult{Error: "boom"}, false, "boom"},
	}
	for _, tt := range tests {
		if tt.r.OK() != tt.ok || tt.r.describe() != tt.desc {
			t.Errorf("%+v: OK %v describe %q", tt.r, tt.r.OK(), tt.r.describe())
		}
	}
}
