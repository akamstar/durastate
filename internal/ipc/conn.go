package ipc

import (
	"context"
	"errors"
	"net"
	"runtime/debug"
	"sync"

	"github.com/akamstar/durastate/pkg/api"
)

// conn is one client connection: a reader goroutine, a writer goroutine
// fed by a bounded queue, and one goroutine per request.
type conn struct {
	srv  *Server
	nc   net.Conn
	id   Identity
	ctx  context.Context // ends with the connection
	stop context.CancelFunc

	mu       sync.Mutex
	cond     *sync.Cond
	out      [][]byte
	outSize  int
	finish   bool // flush the queue then close
	broken   bool // closed, drop everything
	inflight map[int64]context.CancelFunc
	calls    sync.WaitGroup
	done     chan struct{} // closed when the writer is gone
}

func newConn(srv *Server, nc net.Conn) *conn {
	ctx, stop := context.WithCancel(context.Background())
	c := &conn{srv: srv, nc: nc, ctx: ctx, stop: stop,
		inflight: map[int64]context.CancelFunc{}, done: make(chan struct{})}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// serve runs the connection until the client leaves or the server closes it.
func (c *conn) serve() {
	go c.writeLoop()
	c.readLoop()
	c.stop() // cancels every call of the connection
	c.calls.Wait()
	c.close(true)
	<-c.done
}

// queue adds a response to the output queue. Droppable messages (stream
// items) may fill three quarters of it and are refused beyond. Any other
// message is always accepted in an empty queue, whatever its size; when it
// does not fit behind others, the client stopped reading: the connection
// is closed.
func (c *conn) queue(resp api.Response, droppable bool) bool {
	b, err := encode(resp)
	if err != nil {
		c.srv.log.Error("ipc: cannot encode response", "error", err)
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.broken || c.finish {
		return false
	}
	limit := c.srv.opts.WriteQueue
	if droppable {
		limit -= limit / 4 // headroom for responses and end of streams
	}
	if c.outSize+len(b) > limit && (droppable || c.outSize > 0) {
		if droppable {
			return false
		}
		c.srv.log.Warn("ipc: client too slow, disconnected", c.logAttrs()...)
		c.breakLocked()
		return false
	}
	c.out = append(c.out, b)
	c.outSize += len(b)
	c.cond.Signal()
	return true
}

// close ends the connection: after flushing the queue when graceful,
// immediately otherwise.
func (c *conn) close(graceful bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if graceful {
		c.finish = true
		c.cond.Signal()
		return
	}
	c.breakLocked()
}

func (c *conn) breakLocked() {
	if !c.broken {
		c.broken = true
		_ = c.nc.Close() // unblocks a stuck Write and the reader
		c.cond.Signal()
	}
}

func (c *conn) writeLoop() {
	defer close(c.done)
	for {
		c.mu.Lock()
		for len(c.out) == 0 && !c.finish && !c.broken {
			c.cond.Wait()
		}
		if c.broken || (c.finish && len(c.out) == 0) {
			c.breakLocked()
			c.mu.Unlock()
			return
		}
		batch := net.Buffers(c.out)
		c.out, c.outSize = nil, 0
		c.mu.Unlock()
		if _, err := batch.WriteTo(c.nc); err != nil {
			c.close(false)
		}
	}
}

func (c *conn) readLoop() {
	lr := newLineReader(c.nc, api.MaxRequestSize)
	if !c.hello(lr) {
		return
	}
	for {
		line, err := lr.next()
		if err != nil {
			if errors.Is(err, ErrLineTooLong) {
				c.reject(0, api.Errorf(api.CodeBadRequest, "request larger than %d bytes", api.MaxRequestSize))
			}
			return
		}
		req, aerr := decodeRequest(line)
		if aerr != nil {
			c.reject(req.ID, aerr)
			continue
		}
		c.dispatch(req)
	}
}

// hello reads the mandatory first request, identifies the client and
// answers. It returns false when the connection must end.
func (c *conn) hello(lr *lineReader) bool {
	timer := c.srv.opts.Clock.NewTimer(c.srv.opts.HelloTimeout)
	said := make(chan struct{})
	stopTimer := sync.OnceFunc(func() { close(said) })
	defer stopTimer()
	go func() {
		select {
		case <-timer.C():
			c.srv.log.Warn("ipc: no hello, disconnected")
			c.close(false)
		case <-said:
			timer.Stop()
		}
	}()

	line, err := lr.next()
	if err != nil {
		return false
	}
	// The client did its part: identification time (an account lookup can
	// be slow) does not count against it.
	stopTimer()
	id, err := c.srv.opts.Identify(c.nc)
	if err != nil {
		id.Role = api.RoleNone // fail closed, keep what was read for the log
		c.srv.log.Warn("ipc: cannot identify client", "user", id.User, "pid", id.PID, "error", err)
	}
	c.id = id
	req, aerr := decodeRequest(line)
	switch {
	case aerr != nil:
	case req.Method != api.MethodHello:
		aerr = api.Errorf(api.CodeBadRequest, "the first request must be %q", api.MethodHello)
	}
	var p api.HelloParams
	if aerr == nil {
		aerr = decodeParams(req.Params, &p)
	}
	if aerr == nil && (p.ProtocolVersion < 1 || p.ProtocolVersion > api.ProtocolVersion) {
		aerr = api.Errorf(api.CodeUnsupportedVersion,
			"the daemon speaks protocol %d, the client needs %d", api.ProtocolVersion, p.ProtocolVersion)
	}
	if aerr == nil && !id.Role.Allows(api.RoleOperator) {
		aerr = api.Errorf(api.CodeForbidden, "access denied for %s", nameOr(id.User, "this user"))
	}
	if aerr != nil {
		c.srv.log.Warn("ipc: connection refused", append(c.logAttrs(), "error", aerr.Error())...)
		c.queue(api.Response{ID: req.ID, Error: aerr}, false)
		return false
	}
	c.srv.log.Debug("ipc: client connected", append(c.logAttrs(), "client", p.Client)...)
	raw, _ := marshal(api.HelloResult{ProtocolVersion: api.ProtocolVersion,
		Daemon: c.srv.opts.Version, Role: id.Role, User: id.User})
	return c.queue(api.Response{ID: req.ID, Result: raw}, false)
}

func (c *conn) dispatch(req api.Request) {
	switch req.Method {
	case api.MethodHello:
		c.reject(req.ID, api.Errorf(api.CodeBadRequest, "hello already done"))
		return
	case api.MethodCancel:
		c.cancel(req)
		return
	}
	m, ok := c.srv.opts.Methods[req.Method]
	if !ok {
		c.reject(req.ID, api.Errorf(api.CodeUnknownMethod, "unknown method %q", req.Method))
		return
	}
	if !c.id.Role.Allows(m.Role) {
		// Only operators and admins get past hello: a refusal is always
		// for an admin method.
		c.reject(req.ID, api.Errorf(api.CodeForbidden, "%s is reserved to administrators", req.Method))
		return
	}
	if c.srv.stopping.Err() != nil {
		c.reject(req.ID, api.Errorf(api.CodeUnavailable, "the daemon is shutting down"))
		return
	}

	ctx, cancel := context.WithCancel(c.ctx)
	if m.Stream != nil {
		stopOnShutdown := context.AfterFunc(c.srv.stopping, cancel)
		cancelAll := cancel
		cancel = func() { stopOnShutdown(); cancelAll() }
	}
	c.mu.Lock()
	switch {
	case c.inflight[req.ID] != nil:
		c.mu.Unlock()
		cancel()
		c.reject(req.ID, api.Errorf(api.CodeBadRequest, "request id %d already in flight", req.ID))
		return
	case len(c.inflight) >= c.srv.opts.MaxInFlight:
		c.mu.Unlock()
		cancel()
		c.reject(req.ID, api.Errorf(api.CodeUnavailable, "too many requests in flight (max %d)", c.srv.opts.MaxInFlight))
		return
	}
	c.inflight[req.ID] = cancel
	c.calls.Add(1)
	c.srv.calls.Add(1)
	c.mu.Unlock()

	c.srv.log.Debug("ipc: request", append(c.logAttrs(), "id", req.ID, "method", req.Method)...)
	call := &Call{Ctx: ctx, Identity: c.id, Params: req.Params, id: req.ID, conn: c}
	go c.run(call, req.Method, m)
}

// run executes a call and sends its outcome.
func (c *conn) run(call *Call, method string, m Method) {
	defer func() {
		c.mu.Lock()
		cancel := c.inflight[call.id]
		delete(c.inflight, call.id)
		c.mu.Unlock()
		cancel()
		c.srv.calls.Done()
		c.calls.Done()
	}()
	result, err := c.invoke(call, method, m)
	if aerr, ok := err.(*api.Error); ok && aerr == nil {
		err = nil // typed nil: the handler meant success
	}
	// Returning the context error after a cancellation is the normal way
	// for a handler to stop: not a failure.
	cancelled := err != nil && call.Ctx.Err() != nil && errors.Is(err, call.Ctx.Err())
	if m.Stream != nil && (err == nil || cancelled) {
		if n := call.dropped.Load(); n > 0 {
			c.queue(api.Response{ID: call.id, Dropped: n}, false)
		}
		c.queue(api.Response{ID: call.id, End: true}, false)
		return
	}
	if cancelled {
		c.queue(api.Response{ID: call.id, Error: api.Errorf(api.CodeUnavailable, "%s cancelled", method)}, false)
		return
	}
	if err != nil {
		c.queue(api.Response{ID: call.id, Error: c.toAPIError(method, err)}, false)
		return
	}
	if result == nil {
		result = api.OK{OK: true}
	}
	raw, merr := marshal(result)
	if merr != nil {
		c.queue(api.Response{ID: call.id, Error: c.toAPIError(method, merr)}, false)
		return
	}
	c.queue(api.Response{ID: call.id, Result: raw}, false)
}

// invoke calls the handler, turning a panic into an internal error.
func (c *conn) invoke(call *Call, method string, m Method) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			c.srv.log.Error("ipc: handler panic", "method", method, "panic", r, "stack", string(debug.Stack()))
			result, err = nil, api.Errorf(api.CodeInternal, "internal error in %s", method)
		}
	}()
	if m.Stream != nil {
		return nil, m.Stream(call)
	}
	return m.Call(call)
}

func (c *conn) toAPIError(method string, err error) *api.Error {
	var aerr *api.Error
	if errors.As(err, &aerr) {
		return aerr
	}
	c.srv.log.Error("ipc: request failed", "method", method, "error", err)
	return api.Errorf(api.CodeInternal, "%s: %v", method, err)
}

// cancel stops a call of this connection. Cancelling a call that already
// ended is not an error: the client cannot avoid that race.
func (c *conn) cancel(req api.Request) {
	var p api.CancelParams
	if aerr := decodeParams(req.Params, &p); aerr != nil {
		c.reject(req.ID, aerr)
		return
	}
	c.mu.Lock()
	cancel := c.inflight[p.ID]
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	raw, _ := marshal(api.OK{OK: true})
	c.queue(api.Response{ID: req.ID, Result: raw}, false)
}

func (c *conn) reject(id int64, aerr *api.Error) {
	c.srv.log.Warn("ipc: request rejected", append(c.logAttrs(), "id", id, "error", aerr.Error())...)
	c.queue(api.Response{ID: id, Error: aerr}, false)
}

func (c *conn) logAttrs() []any {
	return []any{"user", c.id.User, "pid", c.id.PID}
}

func nameOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
