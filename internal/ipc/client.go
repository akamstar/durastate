package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akamstar/durastate/pkg/api"
)

// DialTimeout bounds the connection and the hello exchange.
const DialTimeout = 2 * time.Second

// streamBuffer is the number of stream items a client keeps for a reader
// that falls behind; beyond, items are dropped and counted.
const streamBuffer = 1024

// readerGrace is how long a failed write waits for the reader to learn
// why the connection ended.
const readerGrace = time.Second

// Client errors. Transports wrap ErrNotRunning when nothing listens.
var (
	ErrNotRunning = errors.New("dstate daemon is not running")
	ErrForbidden  = errors.New("access denied")
	ErrVersion    = errors.New("unsupported protocol version")
	ErrClosed     = errors.New("connection to the daemon closed")
)

// DialFunc opens a raw connection to the daemon.
type DialFunc func(ctx context.Context) (net.Conn, error)

// Client is a connection to the daemon. It is safe for concurrent use.
type Client struct {
	nc    net.Conn
	hello api.HelloResult
	done  chan struct{} // closed when the reader is gone

	wmu sync.Mutex // serializes writes; taken before mu, never after

	mu      sync.Mutex
	nextID  int64
	calls   map[int64]chan callResult
	streams map[int64]*Stream
	err     error // set once, when the connection is gone
}

type callResult struct {
	resp api.Response
	err  error
}

// Dial connects with dial and says hello. client names the caller, e.g.
// "dstate 0.4.0". Access and version refusals match ErrForbidden and
// ErrVersion, and carry the *api.Error of the daemon.
func Dial(ctx context.Context, dial DialFunc, client string) (*Client, error) {
	ctx, cancel := context.WithTimeout(ctx, DialTimeout)
	defer cancel()
	nc, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	c := &Client{nc: nc, done: make(chan struct{}),
		calls: map[int64]chan callResult{}, streams: map[int64]*Stream{}}
	go c.readLoop()

	var h api.HelloResult
	params := api.HelloParams{ProtocolVersion: api.ProtocolVersion, Client: client}
	if err := c.call(ctx, api.MethodHello, params, &h, false); err != nil {
		_ = c.Close()
		return nil, helloError(err)
	}
	c.hello = h
	return c, nil
}

func helloError(err error) error {
	var aerr *api.Error
	if errors.As(err, &aerr) {
		switch aerr.Code {
		case api.CodeForbidden:
			return fmt.Errorf("%w: %w", ErrForbidden, err)
		case api.CodeUnsupportedVersion:
			return fmt.Errorf("%w: %w", ErrVersion, err)
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("no answer from the daemon: %w", err)
	}
	return err
}

// Hello returns what the daemon answered to hello: its version and the
// role it gave this client.
func (c *Client) Hello() api.HelloResult { return c.hello }

// Close ends the connection. Calls and streams in progress fail with
// ErrClosed.
func (c *Client) Close() error {
	c.fail(ErrClosed)
	<-c.done
	return nil
}

// Call sends a request and decodes its result into result (unless nil).
// A daemon error is returned as *api.Error. When ctx ends first, the
// request is cancelled on the daemon side and ctx.Err() is returned.
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	return c.call(ctx, method, params, result, true)
}

func (c *Client) call(ctx context.Context, method string, params, result any, cancelOnAbort bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := marshalParams(params)
	if err != nil {
		return err
	}
	ch := make(chan callResult, 1)
	id, err := c.register(func(id int64) { c.calls[id] = ch })
	if err != nil {
		return err
	}
	if err := c.write(api.Request{ID: id, Method: method, Params: raw}); err != nil {
		c.forget(id)
		return err
	}
	select {
	case r := <-ch:
		switch {
		case r.err != nil:
			return r.err
		case r.resp.Error != nil:
			return r.resp.Error
		case result != nil && len(r.resp.Result) > 0:
			if err := json.Unmarshal(r.resp.Result, result); err != nil {
				return fmt.Errorf("invalid %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.forget(id)
		if cancelOnAbort {
			c.sendCancel(id)
		}
		return ctx.Err()
	}
}

// Stream starts a streaming request. The stream ends when the daemon ends
// it, on Close, or when ctx ends.
func (c *Client) Stream(ctx context.Context, method string, params any) (*Stream, error) {
	raw, err := marshalParams(params)
	if err != nil {
		return nil, err
	}
	s := &Stream{c: c, items: make(chan json.RawMessage, streamBuffer)}
	id, err := c.register(func(id int64) {
		s.id = id
		c.streams[id] = s
	})
	if err != nil {
		return nil, err
	}
	if err := c.write(api.Request{ID: id, Method: method, Params: raw}); err != nil {
		c.forget(id)
		return nil, err
	}
	s.stopWatch = context.AfterFunc(ctx, s.cancel)
	return s, nil
}

func marshalParams(params any) (json.RawMessage, error) {
	if params == nil {
		return nil, nil
	}
	raw, err := json.Marshal(params) // also validates a json.RawMessage
	if err != nil {
		return nil, fmt.Errorf("invalid params: %w", err)
	}
	return raw, nil
}

// register allocates a request id and records the request with add,
// under the lock, unless the connection is gone.
func (c *Client) register(add func(id int64)) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return 0, c.err
	}
	c.nextID++
	add(c.nextID)
	return c.nextID, nil
}

// forget drops a pending call or stream; late responses are then ignored.
func (c *Client) forget(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.calls, id)
	if s, ok := c.streams[id]; ok {
		c.endStream(s, nil)
	}
}

// sendCancel asks the daemon to stop a request, without waiting: the
// answer comes with an unknown id and is ignored.
func (c *Client) sendCancel(id int64) {
	cid, err := c.register(func(int64) {})
	if err != nil {
		return
	}
	raw, _ := json.Marshal(api.CancelParams{ID: id})
	_ = c.write(api.Request{ID: cid, Method: api.MethodCancel, Params: raw})
}

func (c *Client) write(req api.Request) error {
	b, err := encode(req)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.closedErr(); err != nil {
		return err
	}
	if _, err := c.nc.Write(b); err != nil {
		// The reader usually knows why, from the daemon last message or
		// the end of the connection: let it finish first, briefly.
		select {
		case <-c.done:
		case <-time.After(readerGrace):
		}
		c.fail(fmt.Errorf("%w: %w", ErrClosed, err))
		return c.closedErr()
	}
	return nil
}

func (c *Client) closedErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *Client) readLoop() {
	defer close(c.done)
	lr := newLineReader(c.nc, MaxResponseSize)
	for {
		line, err := lr.next()
		if err != nil {
			c.fail(fmt.Errorf("%w: %w", ErrClosed, err))
			return
		}
		resp, err := decodeResponse(line)
		if err != nil {
			c.fail(fmt.Errorf("%w: invalid response: %w", ErrClosed, err))
			return
		}
		if resp.ID == 0 {
			// Not tied to a request (too many connections, unreadable
			// request): the daemon closes the connection after it.
			if resp.Error == nil {
				resp.Error = api.Errorf(api.CodeInternal, "response without id")
			}
			c.fail(fmt.Errorf("%w: %w", ErrClosed, resp.Error))
			return
		}
		c.route(resp)
	}
}

// route delivers a response to its call or stream. Sends never block:
// call channels hold one result, and a full stream buffer drops the item.
func (c *Client) route(resp api.Response) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch, ok := c.calls[resp.ID]; ok {
		delete(c.calls, resp.ID)
		ch <- callResult{resp: resp}
		return
	}
	s, ok := c.streams[resp.ID]
	if !ok {
		return // cancelled or forgotten request
	}
	s.dropped.Add(resp.Dropped)
	if resp.Stream != nil {
		select {
		case s.items <- resp.Stream:
		default:
			s.dropped.Add(1)
		}
	}
	switch {
	case resp.Error != nil:
		c.endStream(s, resp.Error)
	case resp.End:
		c.endStream(s, nil)
	}
}

// endStream ends s with err (nil for a normal end). Called with c.mu held:
// that is what makes the close happen once and after the last send.
func (c *Client) endStream(s *Stream, err error) {
	delete(c.streams, s.id)
	s.err = err
	close(s.items)
}

// fail records the end of the connection, fails every pending request and
// closes the connection. Only the first call has an effect.
func (c *Client) fail(err error) {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return
	}
	c.err = err
	for id, ch := range c.calls {
		delete(c.calls, id)
		ch <- callResult{err: err}
	}
	for _, s := range c.streams {
		c.endStream(s, err)
	}
	c.mu.Unlock()
	_ = c.nc.Close()
}

// Stream receives the items of a streaming request.
type Stream struct {
	c         *Client
	id        int64
	items     chan json.RawMessage // closed at the end, by endStream
	err       error                // written before items is closed
	dropped   atomic.Uint64
	stopWatch func() bool // stops the ctx watch
}

// Next decodes the next item into v (unless nil). It returns io.EOF after
// the last item of a stream that ended normally, the daemon error or
// ErrClosed otherwise, or ctx.Err() when ctx ends first.
func (s *Stream) Next(ctx context.Context, v any) error {
	select {
	case raw, ok := <-s.items:
		if !ok {
			if s.err != nil {
				return s.err
			}
			return io.EOF
		}
		if v != nil {
			if err := json.Unmarshal(raw, v); err != nil {
				return fmt.Errorf("invalid stream item: %w", err)
			}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Dropped returns the number of items lost so far, because the daemon or
// this client could not keep up.
func (s *Stream) Dropped() uint64 { return s.dropped.Load() }

// Close stops the stream. Items already received are still returned by
// Next, then io.EOF.
func (s *Stream) Close() {
	s.stopWatch()
	s.cancel()
}

// cancel ends the stream locally and tells the daemon, once.
func (s *Stream) cancel() {
	c := s.c
	c.mu.Lock()
	active := c.streams[s.id] == s
	if active {
		c.endStream(s, nil)
	}
	c.mu.Unlock()
	if active {
		c.sendCancel(s.id)
	}
}
