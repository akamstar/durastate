package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/pkg/api"
)

const (
	// callTimeout bounds the quick calls: a frozen daemon must not hang
	// the CLI (a write to it cannot be interrupted otherwise).
	callTimeout = 30 * time.Second
	// stopMargin is added to stop_timeout when waiting for a stop.
	stopMargin = 10 * time.Second
)

// ipcAddress returns the daemon address: --ipc, then $DSTATE_IPC and the
// OS default.
func (a *app) ipcAddress() string {
	if a.ipcFlag != "" {
		return a.ipcFlag
	}
	return a.paths.IPCAddress()
}

func (a *app) dialFunc(addr string) ipc.DialFunc {
	if a.newDialer != nil {
		return a.newDialer(addr)
	}
	return ipc.Dialer(addr)
}

// connect opens a session with the daemon. Errors carry the message and
// exit code of the CLI contract.
func (a *app) connect(ctx context.Context) (*ipc.Client, error) {
	addr := a.ipcAddress()
	c, err := ipc.Dial(ctx, a.dialFunc(addr), "dstate "+orDefault(a.info.Version, "dev"))
	if err != nil {
		return nil, a.dialError(addr, err)
	}
	return c, nil
}

func (a *app) dialError(addr string, err error) error {
	var aerr *api.Error
	switch {
	case errors.Is(err, ipc.ErrNotRunning):
		return &exitError{code: ExitUnreachable, err: fmt.Errorf(
			`dstate daemon is not running (no answer on %s): start it with "dstate run" or "dstate daemon start"`, addr)}
	case errors.Is(err, context.DeadlineExceeded):
		return &exitError{code: ExitUnreachable, err: fmt.Errorf("the dstate daemon does not answer on %s", addr)}
	case errors.Is(err, ipc.ErrForbidden):
		if a.paths.GOOS == "windows" {
			return errors.New("access denied: run from an elevated terminal or add your account to the dstate-users group (then log off and on)")
		}
		return errors.New("access denied: run as root or add your account to the dstate group (then log in again)")
	case errors.Is(err, ipc.ErrVersion) && errors.As(err, &aerr):
		return fmt.Errorf("%s: restart the daemon with this version (dstate daemon restart)", aerr.Message)
	}
	return fmt.Errorf("cannot talk to the daemon on %s: %w", addr, err)
}

// callError turns the error of a call into what the user reads.
func callError(err error, timeout time.Duration) error {
	var aerr *api.Error
	switch {
	case errors.As(err, &aerr) && aerr.Code == api.CodeUnavailable:
		return fmt.Errorf("the daemon cannot do it now: %s", aerr.Message)
	case errors.As(err, &aerr):
		return errors.New(aerr.Message)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("no answer from the daemon within %s (the action may still be in progress)", timeout)
	}
	return err
}

// call connects, makes one call within timeout, and closes.
func (a *app) call(ctx context.Context, timeout time.Duration, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := c.Call(ctx, method, params, result); err != nil {
		return callError(err, timeout)
	}
	return nil
}

// interruptible returns a context that ends on the first interrupt.
func (a *app) interruptible(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	sigs, stop := a.interrupts()
	done := make(chan struct{})
	go func() {
		select {
		case <-sigs:
			cancel()
		case <-done:
		}
	}()
	return ctx, func() {
		close(done)
		stop()
		cancel()
	}
}
