package proc

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"testing"
)

// syncBuffer is a goroutine-safe bytes.Buffer.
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

type failingWriter struct{ calls int }

func (w *failingWriter) Write([]byte) (int, error) {
	w.calls++
	return 0, errors.New("disk full")
}

func TestDrainKeepsReadingOnWriteError(t *testing.T) {
	data := strings.Repeat("x", 200*1024) // several reads
	w := &failingWriter{}
	r := &closeTracker{Reader: strings.NewReader(data)}
	drain(r, w)
	if w.calls < 2 {
		t.Fatalf("drain stopped after %d writes", w.calls)
	}
	if !r.closed {
		t.Fatal("reader not closed")
	}
}

type closingWriter struct {
	syncBuffer
	closed bool
}

func (w *closingWriter) Close() error {
	w.closed = true
	return nil
}

func TestDrainClosesWriter(t *testing.T) {
	w := &closingWriter{}
	drain(&closeTracker{Reader: strings.NewReader("last line")}, w)
	if !w.closed || w.String() != "last line" {
		t.Fatalf("closed=%v, got %q", w.closed, w.String())
	}
}

func TestDrainNilWriter(t *testing.T) {
	r := &closeTracker{Reader: strings.NewReader("data")}
	drain(r, nil)
	if !r.closed {
		t.Fatal("reader not closed")
	}
}

type closeTracker struct {
	*strings.Reader
	closed bool
}

func (c *closeTracker) Close() error {
	c.closed = true
	return nil
}

func TestOutputs(t *testing.T) {
	var out, errb syncBuffer
	o, err := newOutputs(&out, &errb)
	if err != nil {
		t.Fatal(err)
	}
	// Data written by a child that already exited sits in the pipe buffer:
	// it must be read once the write ends are closed.
	_, _ = o.outW.WriteString("hello\n")
	_, _ = o.errW.WriteString("oops\n")
	o.started()
	o.wait()
	if out.String() != "hello\n" || errb.String() != "oops\n" {
		t.Fatalf("stdout %q, stderr %q", out.String(), errb.String())
	}
}

func TestOutputsAbort(t *testing.T) {
	o, err := newOutputs(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	o.abort()
	if _, err := o.outW.Write([]byte("x")); err == nil {
		t.Fatal("write end still open")
	}
}
