//go:build unix

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akamstar/durastate/internal/config"
)

// NewManager returns the Unix manager. It is a minimal implementation for
// tests and development: each instance gets its own process group, which
// a descendant can leave with setsid. Full support (cgroups, orphan cleanup)
// comes with the Linux and macOS port.
func NewManager() (Manager, error) { return manager{}, nil }

type manager struct{}

func (manager) Start(spec Spec) (Process, error) {
	cmd, out, err := prepare(spec)
	if err != nil {
		return nil, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	setPdeathsig(cmd.SysProcAttr)
	if err := cmd.Start(); err != nil {
		out.abort()
		return nil, err
	}
	out.started()
	p := &process{base: newBase(cmd, out), pgid: cmd.Process.Pid}
	go p.wait()
	return p, nil
}

func shellCommand(cmd *exec.Cmd, line string, _ []string) {
	cmd.Path = "/bin/sh"
	cmd.Args = []string{"sh", "-c", line}
}

func exitStatus(ps *os.ProcessState) ExitStatus {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ExitStatus{Code: -1, Signal: ws.Signal().String()}
	}
	return ExitStatus{Code: ps.ExitCode()}
}

type process struct {
	base
	pgid int
	gone atomic.Bool // the group is known to be empty
}

func (p *process) Signal(s config.StopSignal) error {
	switch s {
	case config.SignalNone:
		return nil
	case config.SignalKill:
		return p.Kill()
	case config.SignalTerm:
		return p.signalGroup(syscall.SIGTERM)
	case config.SignalInt:
		return p.signalGroup(syscall.SIGINT)
	}
	return fmt.Errorf("stop signal %q is not supported on Unix", s)
}

func (p *process) signalGroup(sig syscall.Signal) error {
	if p.gone.Load() {
		return nil
	}
	err := syscall.Kill(-p.pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// waitTreePoll is how often WaitTree checks the process group.
const waitTreePoll = 50 * time.Millisecond

// WaitTree waits until the group is empty. The main process is reaped by
// wait; orphaned descendants are reaped by init.
func (p *process) WaitTree(ctx context.Context) error {
	if err := p.waitDone(ctx); err != nil {
		return err
	}
	t := time.NewTicker(waitTreePoll)
	defer t.Stop()
	for {
		if errors.Is(syscall.Kill(-p.pgid, 0), syscall.ESRCH) {
			p.gone.Store(true)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (p *process) Kill() error { return p.signalGroup(syscall.SIGKILL) }

func (p *process) Stats() (Stats, error) {
	return Stats{}, fmt.Errorf("process stats: %w", errors.ErrUnsupported)
}

// Close kills what is left of the group, unless it is known to be empty:
// the group id could then belong to an unrelated process.
func (p *process) Close() error { return p.Kill() }
