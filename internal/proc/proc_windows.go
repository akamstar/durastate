package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/akamstar/durastate/internal/config"
)

// NewManager returns the Windows manager. It makes sure the daemon owns a
// console, needed to send CTRL_BREAK to children (ADR 0002).
func NewManager() (Manager, error) {
	if err := ensureConsole(); err != nil {
		return nil, err
	}
	return manager{}, nil
}

var (
	consoleOnce sync.Once
	consoleErr  error
)

// ensureConsole allocates a hidden console when the process has none, as
// a Windows service. Children inherit it, each in its own process group.
func ensureConsole() error {
	consoleOnce.Do(func() {
		if getConsoleWindow() != 0 {
			return
		}
		if err := allocConsole(); err != nil {
			// ERROR_ACCESS_DENIED: a console without window is attached.
			if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				consoleErr = fmt.Errorf("AllocConsole: %w", err)
			}
			return
		}
		if hwnd := getConsoleWindow(); hwnd != 0 {
			showWindow(hwnd, swHide)
		}
	})
	return consoleErr
}

type manager struct{}

// Start runs spec suspended, assigns it to a new job, then resumes it, so
// no descendant can escape the job (ADR 0001).
func (manager) Start(spec Spec) (Process, error) {
	cmd, out, err := prepare(spec)
	if err != nil {
		return nil, err
	}
	j, err := newJob()
	if err != nil {
		out.abort()
		return nil, err
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP
	if err := cmd.Start(); err != nil {
		out.abort()
		_ = j.close()
		return nil, err
	}
	if err := j.adopt(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		out.abort()
		_ = j.close()
		return nil, err
	}
	out.started()
	p := &process{base: newBase(cmd, out), job: j}
	go p.wait()
	return p, nil
}

// shellCommand runs line through cmd.exe. With /s, cmd strips the outer
// quotes and runs the rest verbatim; the line is passed raw because the
// usual argument escaping would break cmd quoting. /d skips AutoRun.
func shellCommand(cmd *exec.Cmd, line string, env []string) {
	comspec := lookupEnv(env, "ComSpec", true)
	if comspec == "" {
		comspec = os.Getenv("ComSpec")
	}
	if comspec == "" {
		comspec = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	}
	cmd.Path = comspec
	cmd.Args = []string{comspec, "/d", "/s", "/c", line}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: syscall.EscapeArg(comspec) + ` /d /s /c "` + line + `"`,
	}
}

func exitStatus(ps *os.ProcessState) ExitStatus {
	return ExitStatus{Code: ps.ExitCode()}
}

type process struct {
	base
	job *job
}

func (p *process) Signal(s config.StopSignal) error {
	switch s {
	case config.SignalNone:
		return nil
	case config.SignalKill:
		return p.Kill()
	case config.SignalCtrlBreak:
		// The group id is the pid of its first process.
		return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(p.PID()))
	}
	return fmt.Errorf("stop signal %q is not supported on Windows", s)
}

// waitTreePoll is how often WaitTree checks the job.
const waitTreePoll = 50 * time.Millisecond

func (p *process) WaitTree(ctx context.Context) error {
	t := time.NewTicker(waitTreePoll)
	defer t.Stop()
	for {
		a, err := p.job.accounting()
		if errors.Is(err, errJobClosed) || (err == nil && a.ActiveProcesses == 0) {
			return p.waitDone(ctx) // reaped right after the job empties
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (p *process) Kill() error { return p.job.terminate() }

func (p *process) Stats() (Stats, error) { return p.job.stats() }

func (p *process) Close() error { return p.job.close() }
