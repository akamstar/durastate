package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akamstar/durastate/pkg/api"
)

// dialer returns a DialFunc connecting to the test server.
func (ts *testServer) dialer(t *testing.T) DialFunc {
	return func(context.Context) (net.Conn, error) { return ts.l.dial(t), nil }
}

func dialTest(t *testing.T, ts *testServer) *Client {
	t.Helper()
	c, err := Dial(context.Background(), ts.dialer(t), "test client")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// rawServer runs script on the server end of an in-memory connection, to
// send what a real server never would. script must not call t.Fatal.
func rawServer(script func(lr *lineReader, nc net.Conn)) DialFunc {
	return func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer func() { _ = server.Close() }()
			script(newLineReader(server, api.MaxRequestSize), server)
		}()
		return client, nil
	}
}

// answerHello reads the hello request and accepts it.
func answerHello(lr *lineReader, nc net.Conn) bool {
	if _, err := lr.next(); err != nil {
		return false
	}
	_, err := io.WriteString(nc, `{"id":1,"result":{"protocol_version":1,"daemon":"fake","role":"admin"}}`+"\n")
	return err == nil
}

func ctxTimeout(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	t.Cleanup(cancel)
	return ctx
}

func TestDial(t *testing.T) {
	ts := startServer(t, Options{Methods: Methods{"echo": {Role: api.RoleOperator, Call: echo}}})
	ts.role.Store(api.RoleAdmin)
	c := dialTest(t, ts)
	want := api.HelloResult{ProtocolVersion: api.ProtocolVersion, Daemon: "dstate test", Role: api.RoleAdmin, User: "tester"}
	if c.Hello() != want {
		t.Errorf("hello = %+v, want %+v", c.Hello(), want)
	}
	if !strings.Contains(ts.logs.String(), "client=\"test client\"") {
		t.Errorf("client name not sent:\n%s", ts.logs)
	}

	var got map[string]int
	if err := c.Call(ctxTimeout(t), "echo", map[string]int{"a": 1}, &got); err != nil || got["a"] != 1 {
		t.Fatalf("echo = %v, %v", got, err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := c.Call(ctxTimeout(t), "echo", nil, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("Call after Close = %v", err)
	}
	if _, err := c.Stream(ctxTimeout(t), "echo", nil); !errors.Is(err, ErrClosed) {
		t.Errorf("Stream after Close = %v", err)
	}
}

func TestDialErrors(t *testing.T) {
	t.Run("dial", func(t *testing.T) {
		want := fmt.Errorf("%w: no pipe", ErrNotRunning)
		_, err := Dial(context.Background(), func(context.Context) (net.Conn, error) { return nil, want }, "")
		if !errors.Is(err, ErrNotRunning) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("forbidden", func(t *testing.T) {
		ts := startServer(t, Options{})
		ts.role.Store(api.RoleNone)
		_, err := Dial(context.Background(), ts.dialer(t), "")
		var aerr *api.Error
		if !errors.Is(err, ErrForbidden) || !errors.As(err, &aerr) || aerr.Code != api.CodeForbidden {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("version", func(t *testing.T) {
		_, err := Dial(context.Background(), rawServer(func(lr *lineReader, nc net.Conn) {
			_, _ = lr.next()
			_, _ = io.WriteString(nc, `{"id":1,"error":{"code":"unsupported_version","message":"old daemon"}}`+"\n")
		}), "")
		if !errors.Is(err, ErrVersion) || !strings.Contains(err.Error(), "old daemon") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("too many connections", func(t *testing.T) {
		ts := startServer(t, Options{MaxConns: 1})
		dialTest(t, ts)
		_, err := Dial(context.Background(), ts.dialer(t), "")
		var aerr *api.Error
		if !errors.Is(err, ErrClosed) || !errors.As(err, &aerr) || aerr.Code != api.CodeUnavailable {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		closed := make(chan struct{})
		_, err := Dial(ctx, rawServer(func(lr *lineReader, _ net.Conn) {
			defer close(closed)
			_, _ = lr.next()
			_, _ = lr.next() // returns when the client gives up
		}), "")
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "no answer") {
			t.Errorf("err = %v", err)
		}
		select {
		case <-closed:
		case <-time.After(wait):
			t.Error("connection not closed after the timeout")
		}
	})
	t.Run("refused without reading", func(t *testing.T) {
		// The hello write fails: the reason sent by the daemon must win.
		_, err := Dial(context.Background(), rawServer(func(_ *lineReader, nc net.Conn) {
			_, _ = io.WriteString(nc, `{"id":0,"error":{"code":"unavailable","message":"too many connections"}}`+"\n")
		}), "")
		var aerr *api.Error
		if !errors.Is(err, ErrClosed) || !errors.As(err, &aerr) || aerr.Code != api.CodeUnavailable {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("closed before hello", func(t *testing.T) {
		_, err := Dial(context.Background(), rawServer(func(*lineReader, net.Conn) {}), "")
		if !errors.Is(err, ErrClosed) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestCallErrors(t *testing.T) {
	ts := startServer(t, Options{Methods: Methods{
		"missing": {Role: api.RoleOperator, Call: func(*Call) (any, error) { return nil, api.Errorf(api.CodeNotFound, "no api") }},
		"text":    {Role: api.RoleOperator, Call: func(*Call) (any, error) { return "text", nil }},
	}})
	c := dialTest(t, ts)
	ctx := ctxTimeout(t)

	err := c.Call(ctx, "missing", nil, nil)
	var aerr *api.Error
	if !errors.As(err, &aerr) || aerr.Code != api.CodeNotFound {
		t.Errorf("api error = %v", err)
	}
	var n int
	if err := c.Call(ctx, "text", nil, &n); err == nil || !strings.Contains(err.Error(), "invalid text result") {
		t.Errorf("decode error = %v", err)
	}
	if err := c.Call(ctx, "text", make(chan int), nil); err == nil || !strings.Contains(err.Error(), "invalid params") {
		t.Errorf("params error = %v", err)
	}
	if _, err := c.Stream(ctx, "text", json.RawMessage(`{bad`)); err == nil {
		t.Error("invalid raw params accepted")
	}
	if err := c.Call(ctx, "text", nil, nil); err != nil {
		t.Errorf("result ignored with nil target: %v", err)
	}
	c.mu.Lock()
	pending := len(c.calls) + len(c.streams)
	c.mu.Unlock()
	if pending != 0 {
		t.Errorf("%d requests left pending", pending)
	}
}

func TestConcurrentCalls(t *testing.T) {
	ts := startServer(t, Options{Methods: Methods{"echo": {Role: api.RoleOperator, Call: echo}}})
	c := dialTest(t, ts)
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for i := range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var got map[string]int
			if err := c.Call(context.Background(), "echo", map[string]int{"v": i}, &got); err != nil {
				errs <- err
				return
			}
			if got["v"] != i {
				errs <- fmt.Errorf("call %d got %d", i, got["v"])
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestCallCancel(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	ts := startServer(t, Options{Methods: Methods{
		"wait": {Role: api.RoleOperator, Call: func(c *Call) (any, error) {
			close(started)
			<-c.Ctx.Done()
			close(cancelled)
			return "late", nil // sent with an id the client forgot
		}},
		"echo": {Role: api.RoleOperator, Call: echo},
	}})
	c := dialTest(t, ts)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	if err := c.Call(ctx, "wait", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-cancelled:
	case <-time.After(wait):
		t.Fatal("daemon side not cancelled")
	}
	var got map[string]string
	if err := c.Call(ctxTimeout(t), "echo", map[string]string{"k": "v"}, &got); err != nil || got["k"] != "v" {
		t.Fatalf("call after cancel = %v, %v", got, err)
	}
}

func TestClientStream(t *testing.T) {
	ts := startServer(t, Options{Methods: Methods{
		"count": {Role: api.RoleOperator, Stream: func(c *Call) error {
			for i := range 3 {
				c.Send(i)
			}
			c.AddDropped(2)
			return nil
		}},
		"fail": {Role: api.RoleOperator, Stream: func(c *Call) error {
			c.Send(1)
			return api.Errorf(api.CodeNotFound, "gone")
		}},
	}})
	ts.role.Store(api.RoleOperator)
	c := dialTest(t, ts)
	ctx := ctxTimeout(t)

	s, err := c.Stream(ctx, "count", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := range 3 {
		var n int
		if err := s.Next(ctx, &n); err != nil || n != i {
			t.Fatalf("item %d = %d, %v", i, n, err)
		}
	}
	if err := s.Next(ctx, nil); err != io.EOF {
		t.Fatalf("end = %v", err)
	}
	if err := s.Next(ctx, nil); err != io.EOF {
		t.Fatalf("Next after end = %v", err)
	}
	if s.Dropped() != 2 {
		t.Errorf("dropped = %d", s.Dropped())
	}

	s2, err := c.Stream(ctx, "fail", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	var bad string
	if err := s2.Next(ctx, &bad); err == nil || !strings.Contains(err.Error(), "invalid stream item") {
		t.Fatalf("decode error = %v", err)
	}
	var aerr *api.Error
	if err := s2.Next(ctx, nil); !errors.As(err, &aerr) || aerr.Code != api.CodeNotFound {
		t.Fatalf("final error = %v", err)
	}

	s3, err := c.Stream(ctx, "unknown", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if err := s3.Next(ctx, nil); !errors.As(err, &aerr) || aerr.Code != api.CodeUnknownMethod {
		t.Fatalf("unknown method = %v", err)
	}
}

func TestStreamCloseAndContext(t *testing.T) {
	stopped := make(chan struct{}, 2)
	ts := startServer(t, Options{Methods: Methods{
		"follow": {Role: api.RoleOperator, Stream: func(c *Call) error {
			c.Send("first")
			<-c.Ctx.Done()
			stopped <- struct{}{}
			return nil
		}},
	}})
	c := dialTest(t, ts)
	ctx := ctxTimeout(t)

	check := func(name string, s *Stream, stop func()) {
		t.Helper()
		var v string
		if err := s.Next(ctx, &v); err != nil || v != "first" {
			t.Fatalf("%s: first = %q, %v", name, v, err)
		}
		stop()
		if err := s.Next(ctx, nil); err != io.EOF {
			t.Fatalf("%s: after stop = %v", name, err)
		}
		select {
		case <-stopped:
		case <-time.After(wait):
			t.Fatalf("%s: daemon side not cancelled", name)
		}
	}

	s, err := c.Stream(ctx, "follow", nil)
	if err != nil {
		t.Fatal(err)
	}
	check("Close", s, s.Close)
	s.Close() // twice is fine

	sctx, cancel := context.WithCancel(ctx)
	s, err = c.Stream(sctx, "follow", nil)
	if err != nil {
		t.Fatal(err)
	}
	check("context", s, cancel)
	s.Close()

	// Next gives up with its own context, the stream goes on.
	s, err = c.Stream(ctx, "follow", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Next(ctx, nil); err != nil {
		t.Fatal(err)
	}
	short, cancelShort := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancelShort()
	if err := s.Next(short, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Next with expired context = %v", err)
	}
}

func TestStreamClientDrops(t *testing.T) {
	const items = 3000
	sent := make(chan struct{})
	ts := startServer(t, Options{Methods: Methods{
		"flood": {Role: api.RoleOperator, Stream: func(c *Call) error {
			for i := range items {
				c.Send(i)
			}
			close(sent)
			return nil
		}},
	}})
	c := dialTest(t, ts)
	ctx := ctxTimeout(t)
	s, err := c.Stream(ctx, "flood", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	<-sent
	// Wait for the end of the stream without reading it.
	deadline := time.Now().Add(wait)
	for {
		c.mu.Lock()
		n := len(c.streams)
		c.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stream not ended")
		}
		time.Sleep(time.Millisecond)
	}
	got := 0
	for {
		err := s.Next(ctx, nil)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got++
	}
	if got != streamBuffer || uint64(got)+s.Dropped() != items {
		t.Errorf("got %d items, %d dropped, want %d kept of %d", got, s.Dropped(), streamBuffer, items)
	}
}

func TestConnectionLost(t *testing.T) {
	release := make(chan struct{})
	c, err := Dial(context.Background(), rawServer(func(lr *lineReader, nc net.Conn) {
		if !answerHello(lr, nc) {
			return
		}
		_, _ = lr.next() // stream request, id 2
		_, _ = lr.next() // call request, id 3
		_, _ = io.WriteString(nc, `{"id":2,"stream":"item"}`+"\n")
		<-release
	}), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx := ctxTimeout(t)
	s, err := c.Stream(ctx, "follow", nil)
	if err != nil {
		t.Fatal(err)
	}
	callErr := make(chan error, 1)
	go func() { callErr <- c.Call(ctx, "status", nil, nil) }()
	var v string
	if err := s.Next(ctx, &v); err != nil || v != "item" {
		t.Fatalf("item = %q, %v", v, err)
	}
	close(release) // the server closes the connection
	if err := s.Next(ctx, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("stream = %v", err)
	}
	if err := <-callErr; !errors.Is(err, ErrClosed) {
		t.Errorf("call = %v", err)
	}
}

func TestBadResponses(t *testing.T) {
	cases := map[string]struct {
		line string
		want string
	}{
		"invalid json":   {`{oops`, "invalid response"},
		"error no id":    {`{"error":{"code":"bad_request","message":"too long"}}`, "too long"},
		"no id no error": {`{"result":1}`, "response without id"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, err := Dial(context.Background(), rawServer(func(lr *lineReader, nc net.Conn) {
				if !answerHello(lr, nc) {
					return
				}
				_, _ = lr.next()
				_, _ = io.WriteString(nc, tc.line+"\n")
				_, _ = lr.next() // wait for the client to close
			}), "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			err = c.Call(ctxTimeout(t), "status", nil, nil)
			if !errors.Is(err, ErrClosed) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want ErrClosed with %q", err, tc.want)
			}
		})
	}
}

func TestUnknownIDsIgnored(t *testing.T) {
	c, err := Dial(context.Background(), rawServer(func(lr *lineReader, nc net.Conn) {
		if !answerHello(lr, nc) {
			return
		}
		_, _ = lr.next() // stream, id 2
		_, _ = lr.next() // call, id 3
		for _, l := range []string{
			`{"id":99,"result":{"ok":true}}`, // unknown
			`{"id":2,"result":{"ok":true}}`,  // result on a stream: ignored
			`{"id":2,"stream":"x","dropped":4}`,
			`{"id":2,"end":true}`,
			`{"id":2,"stream":"after end"}`, // late item
			`{"id":3,"result":"done"}`,
		} {
			_, _ = io.WriteString(nc, l+"\n")
		}
		_, _ = lr.next()
	}), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx := ctxTimeout(t)
	s, err := c.Stream(ctx, "follow", nil)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err := c.Call(ctx, "status", nil, &got); err != nil || got != "done" {
		t.Fatalf("call = %q, %v", got, err)
	}
	var v string
	if err := s.Next(ctx, &v); err != nil || v != "x" {
		t.Fatalf("item = %q, %v", v, err)
	}
	if err := s.Next(ctx, nil); err != io.EOF {
		t.Fatalf("end = %v", err)
	}
	if s.Dropped() != 4 {
		t.Errorf("dropped = %d", s.Dropped())
	}
}

func TestWriteFailure(t *testing.T) {
	ts := startServer(t, Options{})
	c := dialTest(t, ts)
	_ = c.nc.Close() // the next write fails
	if err := c.Call(ctxTimeout(t), "status", nil, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("err = %v", err)
	}
}

func TestStreamWriteFailure(t *testing.T) {
	ts := startServer(t, Options{})
	c := dialTest(t, ts)
	_ = c.nc.Close()
	if _, err := c.Stream(ctxTimeout(t), "follow", nil); !errors.Is(err, ErrClosed) {
		t.Errorf("err = %v", err)
	}
	c.mu.Lock()
	pending := len(c.streams)
	c.mu.Unlock()
	if pending != 0 {
		t.Errorf("%d streams left pending", pending)
	}
}

func TestClientNoLeak(t *testing.T) {
	ts := startServer(t, Options{Methods: Methods{
		"follow": {Role: api.RoleOperator, Stream: func(c *Call) error { <-c.Ctx.Done(); return nil }},
	}})
	base := runtime.NumGoroutine()
	for range 10 {
		c, err := Dial(context.Background(), ts.dialer(t), "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Stream(context.Background(), "follow", nil); err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
	}
	waitConns(t, ts.Server, 0)
	waitGoroutines(t, base)
}

func TestCallWithDoneContext(t *testing.T) {
	ts := startServer(t, Options{})
	c := dialTest(t, ts)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Call(ctx, "status", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	c.mu.Lock()
	sent := c.nextID
	c.mu.Unlock()
	if sent != 1 { // hello only
		t.Errorf("%d requests sent, want hello only", sent)
	}
}
