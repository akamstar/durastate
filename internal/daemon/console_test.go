package daemon

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/akamstar/durastate/internal/logs"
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

func TestConsole(t *testing.T) {
	lm := logs.NewManager(logs.Options{Dir: t.TempDir()})
	var buf syncBuffer
	wait := startConsole(&buf, lm.Subscribe(logs.Filter{}, consoleQueue))
	out, errw := lm.Output("api:1")
	_, _ = io.WriteString(out, "hello\r\n")
	_, _ = io.WriteString(errw, "oops\n")
	_, _ = io.WriteString(out, strings.Repeat("x", logs.MaxLine+1)+"\n")
	lm.Close()
	wait()
	want := "[api:1] hello\n[api:1 stderr] oops\n[api:1] " + strings.Repeat("x", logs.MaxLine) + " [truncated]\n"
	if got := buf.String(); got != want {
		t.Fatalf("got %q", got[:min(len(got), 200)])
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
	lm := logs.NewManager(logs.Options{Dir: t.TempDir()})
	w := &blockingWriter{release: make(chan struct{})}
	wait := startConsole(w, lm.Subscribe(logs.Filter{}, 10))
	out, _ := lm.Output("a:1")
	for i := 0; i < 500; i++ {
		_, _ = io.WriteString(out, "line\n") // must return even with a frozen terminal
	}
	close(w.release)
	lm.Close()
	wait()
	if !strings.Contains(w.buf.String(), "output lines dropped") {
		t.Fatal("dropped lines not reported")
	}
}
