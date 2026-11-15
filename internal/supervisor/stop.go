package supervisor

import (
	"context"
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
	Graceful bool          // the tree ended before stop_timeout
	Forced   bool          // killed on timeout or on a forced shutdown
	Duration time.Duration // from the stop request to the end of the tree
	Error    string        // signal error, if any
}

// stopProcess runs the stop sequence (ADR 0003): graceful signal, wait for
// the whole tree up to timeout, then kill. Cancelling ctx kills at once.
func stopProcess(ctx context.Context, clk clock.Clock, p proc.Process, sig config.StopSignal, timeout time.Duration) StopReport {
	start := clk.Now()
	var r StopReport
	if err := p.Signal(sig); err != nil {
		r.Error = err.Error()
	}
	wctx, cancel := withClockTimeout(ctx, clk, timeout)
	err := p.WaitTree(wctx)
	cancel()
	if err == nil && sig != config.SignalKill {
		r.Graceful = true
	} else {
		r.Forced = true
		_ = p.Kill()
		kctx, kcancel := context.WithTimeout(context.Background(), killWait)
		_ = p.WaitTree(kctx)
		kcancel()
	}
	_ = p.Close()
	r.Duration = clk.Now().Sub(start)
	return r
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
