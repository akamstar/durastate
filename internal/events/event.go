// Package events defines what happens to services and spreads it to the
// components that care: logs, alerts, IPC subscribers.
package events

import "time"

// Kind is the type of an event.
type Kind string

// Alertable kinds. Their names appear in alerts.rules of the config file:
// they are part of the config format and must not change.
const (
	Crashed        Kind = "crashed"
	CrashLoop      Kind = "crash_loop"
	Recovered      Kind = "recovered"
	StartFailed    Kind = "start_failed"
	ConfigRejected Kind = "config_rejected"
	WaitTimeout    Kind = "wait_timeout"
	DaemonStarted  Kind = "daemon_started"
	DaemonStopped  Kind = "daemon_stopped"
)

// Internal kinds, free to evolve.
const (
	Started Kind = "started" // the process is running
	Exited  Kind = "exited"  // normal end, not restarted
	Stopped Kind = "stopped" // stopped on request
	Backoff Kind = "backoff" // waiting before a restart
	Waiting Kind = "waiting" // waiting for wait_for targets
)

var alertable = []Kind{
	Crashed, CrashLoop, Recovered, StartFailed,
	ConfigRejected, WaitTimeout, DaemonStarted, DaemonStopped,
}

// Alertable returns the kinds that alert rules can refer to.
func Alertable() []Kind { return append([]Kind(nil), alertable...) }

// IsAlertable reports whether alert rules can refer to k.
func (k Kind) IsAlertable() bool {
	for _, a := range alertable {
		if a == k {
			return true
		}
	}
	return false
}

// Event is something that happened to the daemon, a service or an instance.
type Event struct {
	Time     time.Time
	Kind     Kind
	Service  string        // empty for daemon events
	Instance string        // "api:1", empty for service and daemon events
	State    string        // instance state after the event, when relevant
	ExitCode *int          // when a process ended
	Delay    time.Duration // before the next attempt (backoff, crash loop)
	Message  string        // human readable, secrets already masked
}
