// Package proc starts and controls process trees. It is the only package
// that talks to the OS about processes: Job Objects and CTRL_BREAK on
// Windows, process groups and signals on Unix.
//
// A Process covers the started command and all its descendants. Stopping
// gracefully is a sequence built by the caller from Signal, WaitTree and
// Kill, so that business rules (stop_command, timeouts) stay out of here.
package proc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/akamstar/durastate/internal/config"
)

// Manager starts process trees. A daemon uses a single Manager.
type Manager interface {
	Start(spec Spec) (Process, error)
}

// Spec describes a process to start.
type Spec struct {
	// Args is the command and its arguments. Args[0] is resolved with the
	// PATH found in Env, relative to Dir if it is a relative path. With
	// Shell, Args holds a single element: the whole command line.
	Args  []string
	Shell bool
	Dir   string
	Env   []string // full environment, "KEY=value"

	// Stdout and Stderr receive the output of the whole tree. They must
	// never block: a blocked writer would stall the child. Nil discards.
	// A writer that is an io.Closer is closed once its stream has ended.
	Stdout io.Writer
	Stderr io.Writer
}

// Process is a started command with all its descendants.
type Process interface {
	PID() int
	// Done is closed when the main process exits. Descendants may still
	// be running: see WaitTree.
	Done() <-chan struct{}
	// ExitStatus is valid once Done is closed.
	ExitStatus() ExitStatus
	// Signal sends the graceful stop signal to the tree. SignalNone does
	// nothing, SignalKill is the same as Kill.
	Signal(s config.StopSignal) error
	// WaitTree returns once no process of the tree is left, or with the
	// context error.
	WaitTree(ctx context.Context) error
	// Kill kills the whole tree immediately.
	Kill() error
	// Stats returns usage aggregated over the tree, or an error wrapping
	// errors.ErrUnsupported.
	Stats() (Stats, error)
	// Close releases OS resources and kills what is left of the tree.
	Close() error
}

// ExitStatus is how the main process ended.
type ExitStatus struct {
	Code   int    // -1 when killed by a signal
	Signal string // Unix only, e.g. "terminated"
}

func (e ExitStatus) String() string {
	if e.Signal != "" {
		return "signal: " + e.Signal
	}
	return fmt.Sprintf("exit code %d", e.Code)
}

// Stats is the resource usage of a process tree.
type Stats struct {
	CPU       time.Duration // user + kernel time, cumulative
	Processes int           // processes alive in the tree
	Memory    uint64        // resident memory (working set), bytes
}

// ErrNotFound reports an executable that cannot be resolved.
var ErrNotFound = errors.New("executable not found")

// NotFoundError says which executable was not found and where it was looked
// up.
type NotFoundError struct {
	Name string
	Path string // the PATH searched, empty for an explicit path
}

func (e *NotFoundError) Error() string {
	if e.Path == "" {
		return fmt.Sprintf("%s: %s", ErrNotFound, e.Name)
	}
	return fmt.Sprintf("%s: %s (searched PATH=%s)", ErrNotFound, e.Name, e.Path)
}

func (e *NotFoundError) Unwrap() error { return ErrNotFound }
