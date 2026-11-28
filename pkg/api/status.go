package api

import "time"

// StatusParams selects the instances of one service, or all when empty.
type StatusParams struct {
	Service string `json:"service,omitempty"`
}

// StatusResult lists instances, services in config file order.
type StatusResult struct {
	Instances []InstanceStatus `json:"instances"`
}

// InstanceStatus is a snapshot of an instance.
type InstanceStatus struct {
	Name        string      `json:"name"` // "api:1"
	Service     string      `json:"service"`
	Index       int         `json:"index"`
	State       string      `json:"state"` // stopped, waiting, starting, running, ...
	Since       time.Time   `json:"since"`
	PID         int         `json:"pid,omitempty"`
	StartedAt   *time.Time  `json:"started_at,omitempty"`
	Restarts    int         `json:"restarts"`
	CrashLoop   bool        `json:"crash_loop,omitempty"`
	NextAttempt *time.Time  `json:"next_attempt,omitempty"`
	LastExit    *ExitStatus `json:"last_exit,omitempty"`
	LastStop    *StopReport `json:"last_stop,omitempty"`
	Override    string      `json:"override,omitempty"` // runtime override, e.g. "stopped" (plan 02b)
	// StopTimeoutMS is the stop_timeout of the service: clients size their
	// wait on service.stop and service.restart with it.
	StopTimeoutMS int64 `json:"stop_timeout_ms,omitempty"`
	// Resource usage, filled by the metrics collector when available.
	CPUPercent  *float64 `json:"cpu_percent,omitempty"`
	MemoryBytes *uint64  `json:"memory_bytes,omitempty"`
}

// ExitStatus is how a process ended.
type ExitStatus struct {
	Code   int    `json:"code"`             // -1 when killed by a signal
	Signal string `json:"signal,omitempty"` // Unix only
}

// StopReport describes how an instance was stopped.
type StopReport struct {
	Instance    string         `json:"instance,omitempty"`
	Graceful    bool           `json:"graceful"`
	Forced      bool           `json:"forced"`
	DurationMS  int64          `json:"duration_ms"`
	Error       string         `json:"error,omitempty"`
	StopCommand *CommandResult `json:"stop_command,omitempty"`
}

// CommandResult is the outcome of a stop_command.
type CommandResult struct {
	Shared     bool       `json:"shared,omitempty"`
	Exit       ExitStatus `json:"exit"`
	TimedOut   bool       `json:"timed_out,omitempty"`
	Error      string     `json:"error,omitempty"`
	DurationMS int64      `json:"duration_ms"`
}

// ServiceParams targets a service by name, or every service with All.
type ServiceParams struct {
	Name    string `json:"name,omitempty"`
	All     bool   `json:"all,omitempty"`
	Rolling bool   `json:"rolling,omitempty"` // service.restart only
}

// StopResult reports each stopped instance.
type StopResult struct {
	Reports []StopReport `json:"reports"`
}

// DaemonInfo describes the running daemon.
type DaemonInfo struct {
	Version         string    `json:"version"`
	ProtocolVersion int       `json:"protocol_version"`
	PID             int       `json:"pid"`
	StartedAt       time.Time `json:"started_at"`
	ConfigFile      string    `json:"config_file"`
	LogDir          string    `json:"log_dir"`
	IPCAddress      string    `json:"ipc_address"`
}
