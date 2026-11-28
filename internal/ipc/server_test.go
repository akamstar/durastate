package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/clock/fakeclock"
	"github.com/akamstar/durastate/pkg/api"
)

const wait = 5 * time.Second

// pipeListener hands out in-memory connections.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(t *testing.T) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	select {
	case l.conns <- server:
	case <-time.After(wait):
		t.Fatal("server does not accept")
	}
	return client
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// testServer runs a Server on a pipeListener. The role given to the next
// connection is set with role.
type testServer struct {
	*Server
	l      *pipeListener
	role   atomic.Value // api.Role
	served chan error
	logs   *syncBuffer
}

func startServer(t *testing.T, o Options) *testServer {
	t.Helper()
	ts := &testServer{l: newPipeListener(), served: make(chan error, 1), logs: &syncBuffer{}}
	ts.role.Store(api.RoleOperator)
	if o.Identify == nil {
		o.Identify = func(net.Conn) (Identity, error) {
			return Identity{User: "tester", PID: 42, Role: ts.role.Load().(api.Role)}, nil
		}
	}
	if o.Version == "" {
		o.Version = "dstate test"
	}
	if o.Log == nil {
		o.Log = slog.New(slog.NewTextHandler(ts.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	srv, err := NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	ts.Server = srv
	go func() { ts.served <- srv.Serve(ts.l) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		srv.Shutdown(ctx)
		select {
		case err := <-ts.served:
			if !errors.Is(err, ErrServerClosed) {
				t.Errorf("Serve = %v, want ErrServerClosed", err)
			}
		case <-time.After(wait):
			t.Error("Serve did not return")
		}
	})
	return ts
}

// testClient speaks raw protocol lines.
type testClient struct {
	t      *testing.T
	nc     net.Conn
	resps  chan api.Response
	closed chan struct{}
	start  sync.Once
}

func (ts *testServer) connect(t *testing.T) *testClient {
	c := ts.connectPaused(t)
	c.resume()
	return c
}

// connectPaused returns a client that does not read until resume.
func (ts *testServer) connectPaused(t *testing.T) *testClient {
	t.Helper()
	c := &testClient{t: t, nc: ts.l.dial(t), resps: make(chan api.Response, 1024), closed: make(chan struct{})}
	t.Cleanup(func() { _ = c.nc.Close() })
	return c
}

func (c *testClient) resume() {
	c.start.Do(func() {
		go func() {
			defer close(c.closed)
			lr := newLineReader(c.nc, MaxResponseSize)
			for {
				line, err := lr.next()
				if err != nil {
					return
				}
				resp, err := decodeResponse(line)
				if err != nil {
					c.t.Errorf("bad response %q: %v", line, err)
					return
				}
				c.resps <- resp
			}
		}()
	})
}

func (c *testClient) sendRaw(line string) {
	c.t.Helper()
	done := make(chan struct{})
	go func() {
		_, _ = c.nc.Write([]byte(line + "\n")) // errors show up as a closed connection
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
		c.t.Fatalf("write of %.40q blocked", line)
	}
}

func (c *testClient) send(id int64, method string, params any) {
	c.t.Helper()
	req := api.Request{ID: id, Method: method}
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			c.t.Fatal(err)
		}
		req.Params = raw
	}
	b, _ := json.Marshal(req)
	c.sendRaw(string(b))
}

func (c *testClient) recv() api.Response {
	c.t.Helper()
	select {
	case r := <-c.resps:
		return r
	case <-c.closed:
		select {
		case r := <-c.resps:
			return r
		default:
		}
		c.t.Fatal("connection closed while waiting for a response")
	case <-time.After(wait):
		c.t.Fatal("no response")
	}
	return api.Response{}
}

func (c *testClient) waitClosed() {
	c.t.Helper()
	select {
	case <-c.closed:
	case <-time.After(wait):
		c.t.Fatal("connection still open")
	}
}

func (c *testClient) hello() api.HelloResult {
	c.t.Helper()
	c.send(1, api.MethodHello, api.HelloParams{ProtocolVersion: api.ProtocolVersion, Client: "test"})
	r := c.recv()
	if r.Error != nil {
		c.t.Fatalf("hello: %v", r.Error)
	}
	var h api.HelloResult
	if err := json.Unmarshal(r.Result, &h); err != nil {
		c.t.Fatal(err)
	}
	return h
}

func wantError(t *testing.T, r api.Response, id int64, code api.ErrorCode) {
	t.Helper()
	if r.ID != id || r.Error == nil || r.Error.Code != code {
		t.Fatalf("response %+v (error %v), want id %d error %s", r, r.Error, id, code)
	}
}

func wantResult(t *testing.T, r api.Response, id int64, want string) {
	t.Helper()
	if r.ID != id || r.Error != nil || string(r.Result) != want {
		t.Fatalf("response id %d result %s error %v, want id %d result %s", r.ID, r.Result, r.Error, id, want)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func echo(c *Call) (any, error) {
	var v map[string]any
	if err := c.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func TestNewServerChecks(t *testing.T) {
	id := func(net.Conn) (Identity, error) { return Identity{}, nil }
	call := func(*Call) (any, error) { return nil, nil }
	stream := func(*Call) error { return nil }
	cases := map[string]Options{
		"no identify":   {Methods: Methods{}},
		"hello":         {Identify: id, Methods: Methods{api.MethodHello: {Role: api.RoleNone, Call: call}}},
		"cancel":        {Identify: id, Methods: Methods{api.MethodCancel: {Role: api.RoleNone, Call: call}}},
		"no role":       {Identify: id, Methods: Methods{"x": {Call: call}}},
		"bad role":      {Identify: id, Methods: Methods{"x": {Role: "root", Call: call}}},
		"no handler":    {Identify: id, Methods: Methods{"x": {Role: api.RoleOperator}}},
		"both handlers": {Identify: id, Methods: Methods{"x": {Role: api.RoleOperator, Call: call, Stream: stream}}},
	}
	for name, o := range cases {
		if _, err := NewServer(o); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := NewServer(Options{Identify: id, Methods: Methods{"x": {Role: api.RoleNone, Call: call}}}); err != nil {
		t.Errorf("valid options: %v", err)
	}
}

func TestHello(t *testing.T) {
	ts := startServer(t, Options{})
	ts.role.Store(api.RoleAdmin)
	h := ts.connect(t).hello()
	want := api.HelloResult{ProtocolVersion: api.ProtocolVersion, Daemon: "dstate test", Role: api.RoleAdmin, User: "tester"}
	if h != want {
		t.Errorf("hello = %+v, want %+v", h, want)
	}
	if !strings.Contains(ts.logs.String(), "client connected") {
		t.Errorf("connection not logged:\n%s", ts.logs)
	}
}

func TestHelloRefused(t *testing.T) {
	cases := []struct {
		name string
		line string
		role api.Role
		code api.ErrorCode
		id   int64
	}{
		{"other method first", `{"id":1,"method":"status"}`, api.RoleAdmin, api.CodeBadRequest, 1},
		{"invalid json", `{oops`, api.RoleAdmin, api.CodeBadRequest, 0},
		{"bad params", `{"id":1,"method":"hello","params":{"protocol_version":"1"}}`, api.RoleAdmin, api.CodeBadRequest, 1},
		{"newer client", `{"id":1,"method":"hello","params":{"protocol_version":2}}`, api.RoleAdmin, api.CodeUnsupportedVersion, 1},
		{"no version", `{"id":1,"method":"hello"}`, api.RoleAdmin, api.CodeUnsupportedVersion, 1},
		{"role none", `{"id":1,"method":"hello","params":{"protocol_version":1}}`, api.RoleNone, api.CodeForbidden, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ts := startServer(t, Options{})
			ts.role.Store(c.role)
			cl := ts.connect(t)
			cl.sendRaw(c.line)
			wantError(t, cl.recv(), c.id, c.code)
			cl.waitClosed()
			if !strings.Contains(ts.logs.String(), "connection refused") {
				t.Errorf("refusal not logged:\n%s", ts.logs)
			}
		})
	}
}

func TestHelloIdentifyError(t *testing.T) {
	ts := startServer(t, Options{Identify: func(net.Conn) (Identity, error) {
		return Identity{Role: api.RoleAdmin}, errors.New("no token")
	}})
	cl := ts.connect(t)
	cl.send(1, api.MethodHello, api.HelloParams{ProtocolVersion: 1})
	wantError(t, cl.recv(), 1, api.CodeForbidden)
	cl.waitClosed()
	if !strings.Contains(ts.logs.String(), "no token") {
		t.Errorf("identify error not logged:\n%s", ts.logs)
	}
}

func TestHelloTimeout(t *testing.T) {
	clk := fakeclock.New(time.Now())
	ts := startServer(t, Options{Clock: clk})
	cl := ts.connect(t)
	waitAtLeastTimers(t, clk, 1)
	clk.Advance(DefaultHelloTimeout - time.Millisecond)
	select {
	case <-cl.closed:
		t.Fatal("closed before the timeout")
	case <-time.After(20 * time.Millisecond):
	}
	clk.Advance(time.Millisecond)
	cl.waitClosed()
}

func TestHelloSlowIdentify(t *testing.T) {
	clk := fakeclock.New(time.Now())
	identifying := make(chan struct{})
	release := make(chan struct{})
	ts := startServer(t, Options{Clock: clk, Identify: func(net.Conn) (Identity, error) {
		close(identifying)
		<-release
		return Identity{User: "slow", Role: api.RoleOperator}, nil
	}})
	cl := ts.connect(t)
	cl.send(1, api.MethodHello, api.HelloParams{ProtocolVersion: 1})
	<-identifying
	waitNoTimers(t, clk)
	clk.Advance(10 * DefaultHelloTimeout)
	close(release)
	r := cl.recv()
	if r.Error != nil {
		t.Fatalf("hello refused after a slow identification: %v", r.Error)
	}
}

func TestHelloStopsTimer(t *testing.T) {
	clk := fakeclock.New(time.Now())
	ts := startServer(t, Options{Clock: clk})
	cl := ts.connect(t)
	cl.hello()
	waitNoTimers(t, clk)
	clk.Advance(time.Hour)
	cl.send(2, api.MethodCancel, api.CancelParams{ID: 9})
	wantResult(t, cl.recv(), 2, `{"ok":true}`)
}

func waitNoTimers(t *testing.T, clk *fakeclock.Clock) {
	t.Helper()
	waitTimers(t, clk, func(n int) bool { return n == 0 }, "no timer")
}

// waitAtLeastTimers is a bounded fakeclock.BlockUntil: a regression fails
// the test instead of hanging the suite.
func waitAtLeastTimers(t *testing.T, clk *fakeclock.Clock, n int) {
	t.Helper()
	waitTimers(t, clk, func(p int) bool { return p >= n }, fmt.Sprintf("%d timers", n))
}

func waitTimers(t *testing.T, clk *fakeclock.Clock, ok func(int) bool, want string) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !ok(clk.Pending()) {
		if time.Now().After(deadline) {
			t.Fatalf("%d timers pending, want %s", clk.Pending(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRoles(t *testing.T) {
	ok := func(*Call) (any, error) { return nil, nil }
	methods := Methods{
		"none.call":     {Role: api.RoleNone, Call: ok},
		"operator.call": {Role: api.RoleOperator, Call: ok},
		"admin.call":    {Role: api.RoleAdmin, Call: ok},
	}
	ts := startServer(t, Options{Methods: methods})
	for _, role := range []api.Role{api.RoleOperator, api.RoleAdmin} {
		ts.role.Store(role)
		cl := ts.connect(t)
		cl.hello()
		id := int64(10)
		for name, m := range methods {
			id++
			cl.send(id, name, nil)
			r := cl.recv()
			if role.Allows(m.Role) {
				wantResult(t, r, id, `{"ok":true}`)
			} else {
				wantError(t, r, id, api.CodeForbidden)
				if !strings.Contains(r.Error.Message, "administrators") {
					t.Errorf("message %q does not name administrators", r.Error.Message)
				}
			}
		}
	}
}

func TestRequestErrors(t *testing.T) {
	ts := startServer(t, Options{Methods: Methods{"echo": {Role: api.RoleOperator, Call: echo}}})
	cl := ts.connect(t)
	cl.hello()

	cl.sendRaw(`not json`)
	wantError(t, cl.recv(), 0, api.CodeBadRequest)
	cl.send(2, api.MethodHello, api.HelloParams{ProtocolVersion: 1})
	wantError(t, cl.recv(), 2, api.CodeBadRequest)
	cl.send(3, "nope", nil)
	wantError(t, cl.recv(), 3, api.CodeUnknownMethod)
	cl.sendRaw(`{"id":4,"method":"echo","params":[1]}`)
	wantError(t, cl.recv(), 4, api.CodeBadRequest)
	cl.sendRaw(`{"id":5,"method":"cancel","params":{"id":"x"}}`)
	wantError(t, cl.recv(), 5, api.CodeBadRequest)

	// The connection survives all of the above.
	cl.send(6, "echo", map[string]any{"a": 1})
	wantResult(t, cl.recv(), 6, `{"a":1}`)
}

func TestLineTooLong(t *testing.T) {
	ts := startServer(t, Options{})
	cl := ts.connect(t)
	cl.hello()
	cl.sendRaw(strings.Repeat("x", api.MaxRequestSize))
	wantError(t, cl.recv(), 0, api.CodeBadRequest)
	cl.waitClosed()
}

func TestResults(t *testing.T) {
	ts := startServer(t, Options{Methods: Methods{
		"nil":      {Role: api.RoleOperator, Call: func(*Call) (any, error) { return nil, nil }},
		"value":    {Role: api.RoleOperator, Call: func(*Call) (any, error) { return api.StatusResult{}, nil }},
		"apierr":   {Role: api.RoleOperator, Call: func(*Call) (any, error) { return nil, api.Errorf(api.CodeNotFound, "no api") }},
		"wrapped":  {Role: api.RoleOperator, Call: func(*Call) (any, error) { return nil, errorsJoin(api.Errorf(api.CodeNotFound, "x")) }},
		"plainerr": {Role: api.RoleOperator, Call: func(*Call) (any, error) { return nil, errors.New("disk on fire") }},
		"badvalue": {Role: api.RoleOperator, Call: func(*Call) (any, error) { return make(chan int), nil }},
		"panic":    {Role: api.RoleOperator, Call: func(*Call) (any, error) { panic("boom") }},
	}})
	cl := ts.connect(t)
	cl.hello()

	cl.send(2, "nil", nil)
	wantResult(t, cl.recv(), 2, `{"ok":true}`)
	cl.send(3, "value", nil)
	wantResult(t, cl.recv(), 3, `{"instances":null}`)
	cl.send(4, "apierr", nil)
	wantError(t, cl.recv(), 4, api.CodeNotFound)
	cl.send(5, "wrapped", nil)
	wantError(t, cl.recv(), 5, api.CodeNotFound)
	cl.send(6, "plainerr", nil)
	r := cl.recv()
	wantError(t, r, 6, api.CodeInternal)
	if !strings.Contains(r.Error.Message, "disk on fire") {
		t.Errorf("message = %q", r.Error.Message)
	}
	cl.send(7, "badvalue", nil)
	wantError(t, cl.recv(), 7, api.CodeInternal)
	cl.send(8, "panic", nil)
	wantError(t, cl.recv(), 8, api.CodeInternal)
	if !strings.Contains(ts.logs.String(), "handler panic") {
		t.Errorf("panic not logged:\n%s", ts.logs)
	}
	cl.send(9, "nil", nil)
	wantResult(t, cl.recv(), 9, `{"ok":true}`)
}

func errorsJoin(err error) error { return errors.Join(errors.New("context"), err) }

func TestMultiplexing(t *testing.T) {
	release := make(chan struct{})
	ts := startServer(t, Options{Methods: Methods{
		"slow": {Role: api.RoleOperator, Call: func(*Call) (any, error) { <-release; return "slow", nil }},
		"fast": {Role: api.RoleOperator, Call: func(*Call) (any, error) { return "fast", nil }},
	}})
	cl := ts.connect(t)
	cl.hello()
	cl.send(2, "slow", nil)
	cl.send(3, "fast", nil)
	wantResult(t, cl.recv(), 3, `"fast"`)
	close(release)
	wantResult(t, cl.recv(), 2, `"slow"`)
}

func TestInFlightLimits(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 10)
	ts := startServer(t, Options{MaxInFlight: 2, Methods: Methods{
		"block": {Role: api.RoleOperator, Call: func(*Call) (any, error) { started <- struct{}{}; <-release; return nil, nil }},
	}})
	cl := ts.connect(t)
	cl.hello()
	cl.send(2, "block", nil)
	<-started
	cl.send(2, "block", nil)
	wantError(t, cl.recv(), 2, api.CodeBadRequest) // duplicate id
	cl.send(3, "block", nil)
	<-started
	cl.send(4, "block", nil)
	wantError(t, cl.recv(), 4, api.CodeUnavailable)
	close(release)
	got := map[int64]bool{}
	for range 2 {
		r := cl.recv()
		got[r.ID] = r.Error == nil
	}
	if !got[2] || !got[3] {
		t.Errorf("results = %v", got)
	}
}

func TestStream(t *testing.T) {
	ts := startServer(t, Options{Methods: Methods{
		"count": {Role: api.RoleOperator, Stream: func(c *Call) error {
			var p struct{ N int }
			if err := c.Decode(&p); err != nil {
				return err
			}
			for i := range p.N {
				c.Send(i)
			}
			c.AddDropped(3)
			return nil
		}},
		"fail": {Role: api.RoleOperator, Stream: func(c *Call) error {
			c.Send("x")
			return api.Errorf(api.CodeNotFound, "gone")
		}},
		"badItem": {Role: api.RoleOperator, Stream: func(c *Call) error {
			if c.Send(make(chan int)) {
				return errors.New("unencodable item sent")
			}
			return nil
		}},
	}})
	cl := ts.connect(t)
	cl.hello()

	cl.send(2, "count", map[string]int{"n": 3})
	for i := range 3 {
		r := cl.recv()
		if r.ID != 2 || string(r.Stream) != string(rune('0'+i)) {
			t.Fatalf("item %d = %+v", i, r)
		}
	}
	if r := cl.recv(); r.ID != 2 || r.Dropped != 3 {
		t.Fatalf("dropped = %+v", r)
	}
	if r := cl.recv(); r.ID != 2 || !r.End {
		t.Fatalf("end = %+v", r)
	}

	cl.send(3, "fail", nil)
	if r := cl.recv(); string(r.Stream) != `"x"` {
		t.Fatalf("item = %+v", r)
	}
	wantError(t, cl.recv(), 3, api.CodeNotFound)

	cl.send(4, "count", map[string]string{"n": "x"})
	wantError(t, cl.recv(), 4, api.CodeBadRequest)

	cl.send(5, "badItem", nil)
	if r := cl.recv(); r.ID != 5 || !r.End {
		t.Fatalf("badItem = %+v", r)
	}
}

func TestStreamCancel(t *testing.T) {
	ts := startServer(t, Options{Methods: Methods{
		"follow": {Role: api.RoleOperator, Stream: func(c *Call) error {
			c.Send("first")
			<-c.Ctx.Done()
			return nil
		}},
	}})
	cl := ts.connect(t)
	cl.hello()
	cl.send(2, "follow", nil)
	if r := cl.recv(); string(r.Stream) != `"first"` {
		t.Fatalf("item = %+v", r)
	}
	cl.send(3, api.MethodCancel, api.CancelParams{ID: 2})
	got := map[string]bool{}
	for range 2 {
		r := cl.recv()
		switch {
		case r.ID == 3 && string(r.Result) == `{"ok":true}`:
			got["cancel"] = true
		case r.ID == 2 && r.End:
			got["end"] = true
		default:
			t.Fatalf("unexpected %+v", r)
		}
	}
	if !got["cancel"] || !got["end"] {
		t.Errorf("got %v", got)
	}
	// The id is free again.
	cl.send(2, "follow", nil)
	if r := cl.recv(); r.ID != 2 || string(r.Stream) != `"first"` {
		t.Fatalf("reused id = %+v", r)
	}
}

// rawHello does the handshake without starting the reader goroutine, so
// that the client can then stop reading.
func (c *testClient) rawHello() {
	c.t.Helper()
	c.send(1, api.MethodHello, api.HelloParams{ProtocolVersion: 1})
	line, err := newLineReader(c.nc, MaxResponseSize).next()
	if err != nil {
		c.t.Fatal(err)
	}
	if r, _ := decodeResponse(line); r.Error != nil {
		c.t.Fatalf("hello: %v", r.Error)
	}
}

func TestSlowStreamClient(t *testing.T) {
	const items = 2000
	sent := make(chan int, 1)
	ts := startServer(t, Options{WriteQueue: 4096, Methods: Methods{
		"flood": {Role: api.RoleOperator, Stream: func(c *Call) error {
			n := 0
			for range items {
				if c.Send(strings.Repeat("y", 100)) {
					n++
				}
			}
			sent <- n
			return nil
		}},
	}})
	cl := ts.connectPaused(t)
	cl.rawHello()
	// Nobody reads: the server writer blocks on the pipe and the queue fills.
	cl.send(2, "flood", nil)
	if n := <-sent; n >= items {
		t.Fatalf("no item dropped (%d sent)", n)
	}
	cl.resume()
	var stream, dropped uint64
	for {
		r := cl.recv()
		if r.ID != 2 {
			t.Fatalf("unexpected %+v", r)
		}
		if r.End {
			break
		}
		if r.Stream != nil {
			stream++
		}
		dropped += r.Dropped
	}
	if stream+dropped != items || dropped == 0 {
		t.Errorf("stream %d + dropped %d, want %d with drops", stream, dropped, items)
	}
}

func TestSlowClientDisconnected(t *testing.T) {
	big := strings.Repeat("z", 3000)
	ts := startServer(t, Options{WriteQueue: 4096, Methods: Methods{
		"big": {Role: api.RoleOperator, Call: func(*Call) (any, error) { return big, nil }},
	}})
	other := ts.connect(t)
	other.hello()

	cl := ts.connectPaused(t)
	cl.rawHello()
	// Nobody reads: one response blocks the writer, one waits in the
	// queue, the next one does not fit.
	for i := int64(2); i < 6; i++ {
		cl.send(i, "big", nil)
	}
	deadline := time.Now().Add(wait)
	for !strings.Contains(ts.logs.String(), "client too slow") {
		if time.Now().After(deadline) {
			t.Fatalf("slow client not disconnected:\n%s", ts.logs)
		}
		time.Sleep(time.Millisecond)
	}
	waitConns(t, ts.Server, 1)
	other.send(2, "big", nil)
	if r := other.recv(); r.Error != nil {
		t.Fatalf("other client: %v", r.Error)
	}
}

func TestDisconnectCancelsCalls(t *testing.T) {
	base := runtime.NumGoroutine()
	cancelled := make(chan struct{}, 2)
	running := make(chan struct{}, 2)
	ts := startServer(t, Options{Methods: Methods{
		"follow": {Role: api.RoleOperator, Stream: func(c *Call) error {
			running <- struct{}{}
			<-c.Ctx.Done()
			cancelled <- struct{}{}
			return nil
		}},
		"wait": {Role: api.RoleOperator, Call: func(c *Call) (any, error) {
			running <- struct{}{}
			<-c.Ctx.Done()
			cancelled <- struct{}{}
			return nil, c.Ctx.Err()
		}},
	}})
	cl := ts.connect(t)
	cl.hello()
	cl.send(2, "follow", nil)
	cl.send(3, "wait", nil)
	<-running
	<-running
	_ = cl.nc.Close()
	for range 2 {
		select {
		case <-cancelled:
		case <-time.After(wait):
			t.Fatal("call not cancelled on disconnect")
		}
	}
	waitConns(t, ts.Server, 0)
	// Server goroutines left: Serve only (plus the test listener).
	waitGoroutines(t, base+1)
}

func waitConns(t *testing.T, s *Server, n int) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for len(s.snapshot()) != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections, want %d", len(s.snapshot()), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitGoroutines(t *testing.T, max int) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for runtime.NumGoroutine() > max {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Fatalf("%d goroutines, want at most %d\n%s", runtime.NumGoroutine(), max, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(time.Millisecond)
	}
}

func TestMaxConns(t *testing.T) {
	ts := startServer(t, Options{MaxConns: 1})
	first := ts.connect(t)
	first.hello()
	second := ts.connect(t)
	wantError(t, second.recv(), 0, api.CodeUnavailable)
	second.waitClosed()
	_ = first.nc.Close()
	waitConns(t, ts.Server, 0)
	ts.connect(t).hello()
}

func TestShutdown(t *testing.T) {
	clk := fakeclock.New(time.Now())
	release := make(chan struct{})
	inCall := make(chan struct{}, 1)
	ts := startServer(t, Options{Clock: clk, Methods: Methods{
		"follow": {Role: api.RoleOperator, Stream: func(c *Call) error { <-c.Ctx.Done(); return nil }},
		"slow": {Role: api.RoleOperator, Call: func(*Call) (any, error) {
			inCall <- struct{}{}
			<-release
			return "done", nil
		}},
		"quick": {Role: api.RoleOperator, Call: func(*Call) (any, error) { return nil, nil }},
	}})
	cl := ts.connect(t)
	cl.hello()
	cl.send(2, "follow", nil)
	cl.send(3, "slow", nil)
	<-inCall

	shut := make(chan struct{})
	go func() {
		ts.Shutdown(context.Background())
		close(shut)
	}()
	if r := cl.recv(); r.ID != 2 || !r.End {
		t.Fatalf("stream not ended: %+v", r)
	}
	cl.send(4, "quick", nil)
	wantError(t, cl.recv(), 4, api.CodeUnavailable)

	// The plain call finishes within the grace delay.
	close(release)
	wantResult(t, cl.recv(), 3, `"done"`)
	select {
	case <-shut:
	case <-time.After(wait):
		t.Fatal("Shutdown did not return")
	}
	cl.waitClosed()
	if err := <-ts.served; !errors.Is(err, ErrServerClosed) {
		t.Errorf("Serve = %v", err)
	}
	ts.served <- ErrServerClosed // for the cleanup
	if err := ts.Serve(newPipeListener()); !errors.Is(err, ErrServerClosed) {
		t.Errorf("Serve after Shutdown = %v", err)
	}
}

func TestShutdownGraceExpires(t *testing.T) {
	clk := fakeclock.New(time.Now())
	release := make(chan struct{})
	defer close(release)
	ts := startServer(t, Options{Clock: clk, Methods: Methods{
		"stuck": {Role: api.RoleOperator, Call: func(c *Call) (any, error) {
			select {
			case <-c.Ctx.Done():
			case <-release:
			}
			return nil, nil
		}},
	}})
	cl := ts.connect(t)
	cl.hello()
	waitNoTimers(t, clk) // the hello timer must not fire with the grace one
	cl.send(2, "stuck", nil)
	waitInFlight(t, ts.Server, 1)
	shut := make(chan struct{})
	go func() {
		ts.Shutdown(context.Background())
		close(shut)
	}()
	waitAtLeastTimers(t, clk, 1)
	clk.Advance(DefaultShutdownGrace)
	select {
	case <-shut:
	case <-time.After(wait):
		t.Fatal("Shutdown did not return after the grace delay")
	}
	cl.waitClosed()
}

func TestShutdownForced(t *testing.T) {
	release := make(chan struct{})
	ts := startServer(t, Options{ShutdownGrace: time.Millisecond, Methods: Methods{
		"deaf": {Role: api.RoleOperator, Call: func(*Call) (any, error) { <-release; return nil, nil }},
	}})
	t.Cleanup(func() { close(release) })
	cl := ts.connect(t)
	cl.hello()
	cl.send(2, "deaf", nil)
	waitInFlight(t, ts.Server, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	ts.Shutdown(ctx) // returns although the handler ignores its context
	cl.waitClosed()
}

func waitInFlight(t *testing.T, s *Server, n int) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for {
		s.calls.mu.Lock()
		got := s.calls.n
		s.calls.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d calls in flight, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// flakyListener fails its first Accept calls, then works.
type flakyListener struct {
	*pipeListener
	fails atomic.Int64
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.fails.Add(-1) >= 0 {
		return nil, errors.New("accept failed")
	}
	return l.pipeListener.Accept()
}

func TestServeRetriesAccept(t *testing.T) {
	ts := startServer(t, Options{})
	fl := &flakyListener{pipeListener: newPipeListener()}
	fl.fails.Store(3)
	served := make(chan error, 1)
	go func() { served <- ts.Serve(fl) }()

	cl := &testClient{t: t, nc: fl.dial(t), resps: make(chan api.Response, 16), closed: make(chan struct{})}
	t.Cleanup(func() { _ = cl.nc.Close() })
	cl.resume()
	cl.hello()
	if n := strings.Count(ts.logs.String(), "accept failed, retrying"); n != 3 {
		t.Errorf("%d retries logged, want 3:\n%s", n, ts.logs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	ts.Shutdown(ctx)
	if err := <-served; !errors.Is(err, ErrServerClosed) {
		t.Errorf("Serve = %v", err)
	}
}

func TestServeRetryStopsOnShutdown(t *testing.T) {
	clk := fakeclock.New(time.Now())
	ts := startServer(t, Options{Clock: clk})
	fl := &flakyListener{pipeListener: newPipeListener()}
	fl.fails.Store(1 << 40)
	served := make(chan error, 1)
	go func() { served <- ts.Serve(fl) }()
	waitAtLeastTimers(t, clk, 1) // waiting before the next Accept
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	ts.Shutdown(ctx)
	select {
	case err := <-served:
		if !errors.Is(err, ErrServerClosed) {
			t.Errorf("Serve = %v", err)
		}
	case <-time.After(wait):
		t.Fatal("Serve still retrying after Shutdown")
	}
}

func TestServeListenerClosed(t *testing.T) {
	ts := startServer(t, Options{})
	l := newPipeListener()
	_ = l.Close()
	if err := ts.Serve(l); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Serve = %v, want net.ErrClosed", err)
	}
}

func TestCounter(t *testing.T) {
	var c counter
	select {
	case <-c.zero():
	default:
		t.Fatal("new counter not idle")
	}
	c.Add(2)
	z := c.zero()
	c.Done()
	select {
	case <-z:
		t.Fatal("idle with one call left")
	default:
	}
	c.Done()
	<-z
	c.Add(1)
	select {
	case <-c.zero():
		t.Fatal("idle with one call")
	default:
	}
	c.Done()
	<-c.zero()
}

func TestLargeResponse(t *testing.T) {
	big := strings.Repeat("a", 5000)
	ts := startServer(t, Options{WriteQueue: 1024, Methods: Methods{
		"big": {Role: api.RoleOperator, Call: func(*Call) (any, error) { return big, nil }},
	}})
	cl := ts.connect(t)
	cl.hello()
	for id := int64(2); id < 4; id++ {
		cl.send(id, "big", nil)
		wantResult(t, cl.recv(), id, `"`+big+`"`)
	}
}

func TestTypedNilError(t *testing.T) {
	ts := startServer(t, Options{Methods: Methods{
		"typednil": {Role: api.RoleOperator, Call: func(*Call) (any, error) {
			var aerr *api.Error
			return "fine", aerr
		}},
		"typednilStream": {Role: api.RoleOperator, Stream: func(c *Call) error {
			var aerr *api.Error
			c.Send(1)
			return aerr
		}},
	}})
	cl := ts.connect(t)
	cl.hello()
	cl.send(2, "typednil", nil)
	wantResult(t, cl.recv(), 2, `"fine"`)
	cl.send(3, "typednilStream", nil)
	if r := cl.recv(); string(r.Stream) != "1" {
		t.Fatalf("item = %+v", r)
	}
	if r := cl.recv(); r.ID != 3 || !r.End {
		t.Fatalf("end = %+v", r)
	}
}

func TestCancelledHandlerReturnsContextError(t *testing.T) {
	started := make(chan struct{}, 2)
	ts := startServer(t, Options{Methods: Methods{
		"follow": {Role: api.RoleOperator, Stream: func(c *Call) error {
			started <- struct{}{}
			<-c.Ctx.Done()
			return c.Ctx.Err()
		}},
		"wait": {Role: api.RoleOperator, Call: func(c *Call) (any, error) {
			started <- struct{}{}
			<-c.Ctx.Done()
			return nil, fmt.Errorf("waiting: %w", c.Ctx.Err())
		}},
	}})
	cl := ts.connect(t)
	cl.hello()

	cl.send(2, "follow", nil)
	<-started
	cl.send(3, api.MethodCancel, api.CancelParams{ID: 2})
	cl.send(4, "wait", nil)
	<-started
	cl.send(5, api.MethodCancel, api.CancelParams{ID: 4})
	seen := map[string]bool{}
	for range 4 {
		r := cl.recv()
		switch {
		case r.ID == 2 && r.End:
			seen["stream end"] = true
		case r.ID == 4 && r.Error != nil && r.Error.Code == api.CodeUnavailable:
			seen["call cancelled"] = true
		case (r.ID == 3 || r.ID == 5) && string(r.Result) == `{"ok":true}`:
		default:
			t.Fatalf("unexpected %+v (error %v)", r, r.Error)
		}
	}
	if !seen["stream end"] || !seen["call cancelled"] {
		t.Errorf("seen %v", seen)
	}
	if strings.Contains(ts.logs.String(), "request failed") {
		t.Errorf("a cancellation was logged as a failure:\n%s", ts.logs)
	}
}

func TestHandlerContextErrorWithoutCancel(t *testing.T) {
	// A context error that does not come from the request is a failure.
	ts := startServer(t, Options{Methods: Methods{
		"inner": {Role: api.RoleOperator, Stream: func(*Call) error { return context.Canceled }},
	}})
	cl := ts.connect(t)
	cl.hello()
	cl.send(2, "inner", nil)
	wantError(t, cl.recv(), 2, api.CodeInternal)
}
