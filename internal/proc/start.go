package proc

import (
	"context"
	"errors"
	"os/exec"
)

// prepare builds the command of spec and its output pipes. OS attributes
// are added by the caller.
func prepare(spec Spec) (*exec.Cmd, *outputs, error) {
	if len(spec.Args) == 0 {
		return nil, nil, errors.New("empty command")
	}
	cmd := &exec.Cmd{Dir: spec.Dir, Env: spec.Env}
	if spec.Shell {
		shellCommand(cmd, spec.Args[0], spec.Env)
	} else {
		path, err := lookPath(spec.Args[0], spec.Dir, spec.Env)
		if err != nil {
			return nil, nil, err
		}
		cmd.Path = path
		cmd.Args = spec.Args
	}
	out, err := newOutputs(spec.Stdout, spec.Stderr)
	if err != nil {
		return nil, nil, err
	}
	cmd.Stdout, cmd.Stderr = out.outW, out.errW
	return cmd, out, nil
}

// base holds what every Process implementation shares.
type base struct {
	cmd  *exec.Cmd
	out  *outputs
	done chan struct{}
	exit ExitStatus
}

func newBase(cmd *exec.Cmd, out *outputs) base {
	return base{cmd: cmd, out: out, done: make(chan struct{})}
}

func (b *base) PID() int               { return b.cmd.Process.Pid }
func (b *base) Done() <-chan struct{}  { return b.done }
func (b *base) ExitStatus() ExitStatus { <-b.done; return b.exit }

func (b *base) waitDone(ctx context.Context) error {
	select {
	case <-b.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// wait reaps the main process. The output pipes are files, so Wait does
// not wait for the descendants that still hold them.
func (b *base) wait() {
	_ = b.cmd.Wait()
	b.exit = exitStatus(b.cmd.ProcessState)
	close(b.done)
}
