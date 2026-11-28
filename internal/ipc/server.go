package ipc

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/akamstar/durastate/internal/clock"
	"github.com/akamstar/durastate/pkg/api"
)

// ErrServerClosed is returned by Serve after Shutdown.
var ErrServerClosed = errors.New("ipc: server closed")

// Default limits (plan 04, section 4).
const (
	DefaultMaxConns      = 64
	DefaultMaxInFlight   = 32
	DefaultWriteQueue    = 4 << 20
	DefaultHelloTimeout  = 5 * time.Second
	DefaultShutdownGrace = 2 * time.Second

	acceptMinDelay = 5 * time.Millisecond
	acceptMaxDelay = time.Second
)

// Options configures a Server. Identify is required.
type Options struct {
	Methods  Methods
	Identify IdentifyFunc
	Version  string // daemon version, sent in hello
	Log      *slog.Logger
	Clock    clock.Clock

	MaxConns      int           // simultaneous connections
	MaxInFlight   int           // requests in flight per connection
	WriteQueue    int           // bytes queued per connection
	HelloTimeout  time.Duration // delay to receive hello
	ShutdownGrace time.Duration // delay left to plain calls on shutdown
}

func (o Options) withDefaults() Options {
	if o.Log == nil {
		o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	setDefault(&o.MaxConns, DefaultMaxConns)
	setDefault(&o.MaxInFlight, DefaultMaxInFlight)
	setDefault(&o.WriteQueue, DefaultWriteQueue)
	setDefault(&o.HelloTimeout, DefaultHelloTimeout)
	setDefault(&o.ShutdownGrace, DefaultShutdownGrace)
	return o
}

func setDefault[T int | time.Duration](v *T, def T) {
	if *v <= 0 {
		*v = def
	}
}

// Server answers the protocol on the connections of one or more listeners.
type Server struct {
	opts     Options
	log      *slog.Logger
	stopping context.Context // done once Shutdown starts
	stop     context.CancelFunc
	calls    counter // calls in flight, all connections

	mu        sync.Mutex
	closed    bool
	listeners map[net.Listener]struct{}
	conns     map[*conn]struct{}
	connsWG   sync.WaitGroup
}

// NewServer checks the method table and returns a server.
func NewServer(o Options) (*Server, error) {
	if o.Identify == nil {
		return nil, errors.New("ipc: no identify function")
	}
	if err := o.Methods.check(); err != nil {
		return nil, err
	}
	o = o.withDefaults()
	ctx, stop := context.WithCancel(context.Background())
	return &Server{opts: o, log: o.Log, stopping: ctx, stop: stop,
		listeners: map[net.Listener]struct{}{}, conns: map[*conn]struct{}{}}, nil
}

// Serve accepts connections on l until Shutdown, then returns
// ErrServerClosed. Any other accept error is returned as is.
func (s *Server) Serve(l net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = l.Close()
		return ErrServerClosed
	}
	s.listeners[l] = struct{}{}
	s.mu.Unlock()

	var delay time.Duration
	for {
		nc, err := l.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			if closed || errors.Is(err, net.ErrClosed) {
				delete(s.listeners, l)
			}
			s.mu.Unlock()
			switch {
			case closed:
				return ErrServerClosed
			case errors.Is(err, net.ErrClosed):
				return err
			}
			// A client that leaves while connecting makes one Accept fail:
			// keep serving, with a growing delay if the error persists.
			delay = min(max(2*delay, acceptMinDelay), acceptMaxDelay)
			s.log.Warn("ipc: accept failed, retrying", "error", err, "delay", delay)
			timer := s.opts.Clock.NewTimer(delay)
			select {
			case <-timer.C():
			case <-s.stopping.Done():
				timer.Stop()
			}
			continue
		}
		delay = 0
		s.mu.Lock()
		switch {
		case s.closed:
			s.mu.Unlock()
			_ = nc.Close()
			continue
		case len(s.conns) >= s.opts.MaxConns:
			s.mu.Unlock()
			s.log.Warn("ipc: too many connections, refused", "max", s.opts.MaxConns)
			go refuse(nc, api.Errorf(api.CodeUnavailable, "too many connections (max %d)", s.opts.MaxConns))
			continue
		}
		c := newConn(s, nc)
		s.conns[c] = struct{}{}
		s.connsWG.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.connsWG.Done()
			c.serve()
			s.mu.Lock()
			delete(s.conns, c)
			s.mu.Unlock()
		}()
	}
}

// refuse answers a connection that will not be served, then closes it.
func refuse(nc net.Conn, aerr *api.Error) {
	defer func() { _ = nc.Close() }()
	b, err := encode(api.Response{Error: aerr})
	if err != nil {
		return
	}
	_ = nc.SetWriteDeadline(time.Now().Add(time.Second))
	_, _ = nc.Write(b)
}

// Shutdown stops accepting, ends the streams, leaves ShutdownGrace to the
// plain calls in flight, then closes every connection. Cancelling ctx
// closes them at once.
func (s *Server) Shutdown(ctx context.Context) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		for l := range s.listeners {
			_ = l.Close()
		}
	}
	s.mu.Unlock()
	s.stop() // ends streams, new requests get "unavailable"

	timer := s.opts.Clock.NewTimer(s.opts.ShutdownGrace)
	select {
	case <-s.calls.zero():
	case <-timer.C():
	case <-ctx.Done():
	}
	timer.Stop()

	for _, c := range s.snapshot() {
		c.stop()
		c.close(true)
	}
	done := make(chan struct{})
	go func() {
		s.connsWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		for _, c := range s.snapshot() {
			c.close(false)
		}
	}
}

func (s *Server) snapshot() []*conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		out = append(out, c)
	}
	return out
}

// counter counts calls in flight and tells when there are none. Unlike a
// WaitGroup, it may go up again while someone waits for zero.
type counter struct {
	mu   sync.Mutex
	n    int
	idle chan struct{} // closed while n == 0
}

func (c *counter) Add(delta int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idle == nil {
		c.idle = make(chan struct{})
		close(c.idle)
	}
	if c.n == 0 && delta > 0 {
		c.idle = make(chan struct{})
	}
	c.n += delta
	if c.n == 0 {
		close(c.idle)
	}
}

func (c *counter) Done() { c.Add(-1) }

func (c *counter) zero() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idle == nil {
		c.idle = make(chan struct{})
		close(c.idle)
	}
	return c.idle
}
