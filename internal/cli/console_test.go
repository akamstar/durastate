package cli

import (
	"bytes"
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

func TestConsoleLines(t *testing.T) {
	var buf syncBuffer
	c := newConsole(&buf)
	out, errw := c.writers("api:1")
	_, _ = out.Write([]byte("hel"))
	_, _ = out.Write([]byte("lo\r\nwor"))
	_, _ = out.Write([]byte("ld\n\n"))
	_, _ = errw.Write([]byte("oops\n"))
	_, _ = out.Write([]byte("no newline")) // never printed: incomplete
	c.close()
	want := "[api:1] hello\n[api:1] world\n[api:1] \n[api:1 stderr] oops\n"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	_, _ = out.Write([]byte("after close\n")) // discarded, no panic
	c.close()
}

func TestConsoleTruncatesLongLines(t *testing.T) {
	var buf syncBuffer
	c := newConsole(&buf)
	out, _ := c.writers("a:1")
	long := strings.Repeat("x", consoleMaxLine+100)
	_, _ = out.Write([]byte(long[:1000]))
	_, _ = out.Write([]byte(long[1000:] + "\nnext\n"))
	c.close()
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d lines", len(lines))
	}
	if want := "[a:1] " + long[:consoleMaxLine] + " [truncated]"; lines[0] != want {
		t.Errorf("first line has %d bytes, want %d", len(lines[0]), len(want))
	}
	if lines[1] != "[a:1] next" {
		t.Errorf("second line %q", lines[1])
	}
}

// blockingWriter blocks until released, like a frozen terminal.
type blockingWriter struct {
	release chan struct{}
	buf     syncBuffer
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	<-w.release
	return w.buf.Write(p)
}

func TestConsoleNeverBlocks(t *testing.T) {
	w := &blockingWriter{release: make(chan struct{})}
	c := newConsole(w)
	out, _ := c.writers("a:1")
	for i := 0; i < consoleQueue+500; i++ {
		_, _ = out.Write([]byte("line\n")) // must return even with a frozen terminal
	}
	close(w.release)
	c.close()
	if !strings.Contains(w.buf.String(), "output lines dropped") {
		t.Fatal("dropped lines not reported")
	}
}
