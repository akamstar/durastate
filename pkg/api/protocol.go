// Package api defines the protocol spoken between the dstate daemon and its
// clients (CLI, TUI, and later the REST API): newline-delimited JSON,
// requests multiplexed by id, and cancellable streams.
//
// Compatibility rule: adding a method or a field keeps ProtocolVersion;
// removing a field or changing its meaning bumps it. Unknown fields are
// ignored on both sides.
package api

import (
	"encoding/json"
	"fmt"
)

// ProtocolVersion is the version spoken by this build. A daemon accepts
// every version from 1 up to its own.
const ProtocolVersion = 1

// MaxRequestSize bounds one request line, newline included.
const MaxRequestSize = 1 << 20

// Methods.
const (
	MethodHello          = "hello"
	MethodCancel         = "cancel"
	MethodStatus         = "status"
	MethodServiceStart   = "service.start"
	MethodServiceStop    = "service.stop"
	MethodServiceRestart = "service.restart"
	MethodLogsTail       = "logs.tail"
	MethodLogsFollow     = "logs.follow"
	MethodEventsList     = "events.list"
	MethodEventsFollow   = "events.follow"
	MethodDaemonInfo     = "daemon.info"
	MethodDaemonShutdown = "daemon.shutdown"
)

// Request is a call from a client. ID is chosen by the client, positive,
// and unique among its requests in flight.
type Request struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// Response answers a request. A plain call gets exactly one Result or
// Error. A stream gets Stream items, possibly Dropped counts, then End or
// a final Error.
type Response struct {
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
	Stream  json.RawMessage `json:"stream,omitempty"`
	Dropped uint64          `json:"dropped,omitempty"` // items skipped because the client is too slow
	End     bool            `json:"end,omitempty"`
}

// ErrorCode is a stable error category. Clients choose their message and
// exit code from it, never from the text.
type ErrorCode string

const (
	CodeBadRequest         ErrorCode = "bad_request"
	CodeUnknownMethod      ErrorCode = "unknown_method"
	CodeForbidden          ErrorCode = "forbidden"
	CodeNotFound           ErrorCode = "not_found"
	CodeUnsupportedVersion ErrorCode = "unsupported_version"
	CodeUnavailable        ErrorCode = "unavailable" // daemon shutting down or overloaded
	CodeInternal           ErrorCode = "internal"
)

// Error is a failed call.
type Error struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// Errorf returns an Error with a formatted message.
func Errorf(code ErrorCode, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// OK is the result of calls that return nothing else.
type OK struct {
	OK bool `json:"ok"`
}

// HelloParams opens a session. It must be the first request.
type HelloParams struct {
	ProtocolVersion int    `json:"protocol_version"`
	Client          string `json:"client,omitempty"` // e.g. "dstate 0.4.0"
}

// HelloResult tells the client who the daemon thinks it is.
type HelloResult struct {
	ProtocolVersion int    `json:"protocol_version"`
	Daemon          string `json:"daemon"` // e.g. "dstate 0.4.0"
	Role            Role   `json:"role"`
	User            string `json:"user,omitempty"`
}

// Role is what a caller may do, derived by the daemon from the OS identity
// of the connection, never from the payload.
type Role string

const (
	RoleNone     Role = "none"
	RoleOperator Role = "operator" // member of the dstate group
	RoleAdmin    Role = "admin"
)

// Allows reports whether r grants at least the rights of need.
func (r Role) Allows(need Role) bool { return r.rank() >= need.rank() }

func (r Role) rank() int {
	switch r {
	case RoleAdmin:
		return 2
	case RoleOperator:
		return 1
	}
	return 0
}

// CancelParams stops a stream of the same connection.
type CancelParams struct {
	ID int64 `json:"id"`
}
