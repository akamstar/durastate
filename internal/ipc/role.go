package ipc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync/atomic"

	"github.com/akamstar/durastate/pkg/api"
)

// Identity is who is at the other end of a connection, as told by the OS.
type Identity struct {
	User string // "SRV\deploy", "deploy"
	PID  int    // 0 when unknown
	Role api.Role
}

// IdentifyFunc resolves the identity of a connection. The server calls it
// once, after the first line was read: Windows impersonation needs data on
// the pipe.
type IdentifyFunc func(net.Conn) (Identity, error)

// Method is a call the server exposes. Exactly one of Call and Stream is
// set. Role is the minimal role required, checked before params are read.
// A handler must return once its Ctx ends; returning Ctx.Err() then is not
// a failure (a stream ends normally). Errors of type *api.Error reach the
// client as is, any other error as "internal".
type Method struct {
	Role   api.Role
	Call   func(*Call) (any, error) // nil result means {"ok":true}
	Stream func(*Call) error        // runs until it returns or Ctx ends
}

// Methods maps method names to their implementation.
type Methods map[string]Method

func (ms Methods) check() error {
	for name, m := range ms {
		switch {
		case name == api.MethodHello || name == api.MethodCancel:
			return fmt.Errorf("ipc: method %q is built in", name)
		case m.Role != api.RoleNone && m.Role != api.RoleOperator && m.Role != api.RoleAdmin:
			return fmt.Errorf("ipc: method %q has no valid role", name)
		case (m.Call == nil) == (m.Stream == nil):
			return fmt.Errorf("ipc: method %q needs exactly one of Call and Stream", name)
		}
	}
	return nil
}

// Call is one request being handled.
type Call struct {
	// Ctx ends when the client cancels, the connection closes, or, for a
	// stream, when the server shuts down.
	Ctx      context.Context
	Identity Identity
	Params   json.RawMessage

	id      int64
	conn    *conn
	dropped atomic.Uint64
}

// Decode fills v from the request params; absent params leave v as is.
func (c *Call) Decode(v any) error {
	if err := decodeParams(c.Params, v); err != nil {
		return err
	}
	return nil
}

// Send queues a stream item without blocking. When the client is too slow
// the item is dropped, counted, and reported later; Send returns false.
func (c *Call) Send(item any) bool {
	raw, err := marshal(item)
	if err != nil {
		c.conn.srv.log.Error("ipc: cannot encode stream item", "method", "stream", "error", err)
		return false
	}
	if n := c.dropped.Load(); n > 0 {
		if !c.conn.queue(api.Response{ID: c.id, Dropped: n}, true) {
			c.dropped.Add(1)
			return false
		}
		c.dropped.Add(^(n - 1)) // subtract n
	}
	if !c.conn.queue(api.Response{ID: c.id, Stream: raw}, true) {
		c.dropped.Add(1)
		return false
	}
	return true
}

// AddDropped reports items lost upstream (a full subscription buffer), so
// that the client sees them in the next dropped message.
func (c *Call) AddDropped(n uint64) { c.dropped.Add(n) }
