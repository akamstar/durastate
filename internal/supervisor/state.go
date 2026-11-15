package supervisor

// State is the lifecycle state of an instance (project.md 7.1).
type State string

const (
	StateStopped   State = "stopped"    // not running, nothing scheduled
	StateWaiting   State = "waiting"    // wait_for targets not met yet
	StateStarting  State = "starting"   // launching, or waiting for start_delay
	StateRunning   State = "running"    // process alive
	StateStopping  State = "stopping"   // graceful stop in progress
	StateCrashed   State = "crashed"    // crashed and not restarted (restart: never)
	StateBackoff   State = "backoff"    // waiting before a restart
	StateCrashLoop State = "crash_loop" // too many crashes, slow retries
	StateExited    State = "exited"     // normal end, not restarted
)

// States lists every state, in lifecycle order.
var States = []State{
	StateStopped, StateWaiting, StateStarting, StateRunning, StateStopping,
	StateCrashed, StateBackoff, StateCrashLoop, StateExited,
}

// active reports whether the instance runs or is about to: a start request
// is then a no-op.
func (s State) active() bool {
	switch s {
	case StateWaiting, StateStarting, StateRunning, StateStopping:
		return true
	}
	return false
}
