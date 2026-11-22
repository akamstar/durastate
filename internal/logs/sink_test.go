package logs

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// memFile is an in-memory log file. It can fail or block on demand.
type memFile struct {
	mu     sync.Mutex
	b      bytes.Buffer
	writes []int // size of each write
	fail   bool
	gate   chan struct{} // when set, each write waits for a value
	closed bool
}

func (f *memFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return 0, errors.New("disk full")
	}
	f.writes = append(f.writes, len(p))
	return f.b.Write(p)
}

func (f *memFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *memFile) String() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.b.String()
}

func (f *memFile) setFail(v bool) {
	f.mu.Lock()
	f.fail = v
	f.mu.Unlock()
}

func line(text string) Line {
	return Line{Time: t0, Stream: Stdout, Text: []byte(text)}
}

func TestSinkFormat(t *testing.T) {
	f := &memFile{}
	s := newSink(f, true, func() time.Time { return t0 }, nil)
	s.push(line("hello"))
	s.push(Line{Time: t0, Stream: Stderr, Text: []byte("oops"), Truncated: true})
	s.push(Line{Time: t0, Stream: System, Text: []byte("started (pid 42)")})
	s.setTimestamps(false)
	s.close()
	got := f.String()
	// Lines queued before setTimestamps(false) may be written with or
	// without timestamps; compare the texts only.
	for _, want := range []string{"hello\n", "oops [truncated]\n", "[dstate] started (pid 42)\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if !f.closed {
		t.Error("file not closed")
	}
}

func TestSinkTimestamps(t *testing.T) {
	f := &memFile{}
	s := newSink(f, true, nil, nil)
	s.push(line("a"))
	s.close()
	if want := t0.Local().Format(timeLayout) + " a\n"; f.String() != want {
		t.Fatalf("got %q, want %q", f.String(), want)
	}

	f = &memFile{}
	s = newSink(f, false, nil, nil)
	s.push(line("a"))
	s.close()
	if f.String() != "a\n" {
		t.Fatalf("got %q", f.String())
	}
}

func TestSinkOrderAndBatches(t *testing.T) {
	f := &memFile{gate: make(chan struct{})}
	s := newSink(f, false, nil, nil)
	s.push(line("first"))
	f.gate <- struct{}{} // the writer is now waiting on the second write, or idle
	var want strings.Builder
	want.WriteString("first\n")
	text := strings.Repeat("x", 1000)
	for i := 0; i < 200; i++ {
		l := fmt.Sprintf("%03d %s", i, text)
		s.push(line(l))
		want.WriteString(l + "\n")
	}
	close(f.gate) // release the writer
	s.close()
	if f.String() != want.String() {
		t.Fatal("lines lost or out of order")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.writes) > 10 {
		t.Errorf("%d writes for 200 lines: not batched", len(f.writes))
	}
	for _, n := range f.writes {
		if n > batchBytes+2000 {
			t.Errorf("write of %d bytes", n)
		}
	}
}

func TestSinkDropsWhenFull(t *testing.T) {
	f := &memFile{gate: make(chan struct{})}
	s := newSink(f, false, func() time.Time { return t0 }, nil)
	s.max = 10 * line("x").size()
	s.push(line("blocked")) // taken by the writer, which then waits on the gate
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		n := len(s.queue)
		s.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("writer did not take the first line")
		}
		time.Sleep(time.Millisecond)
	}
	start := time.Now()
	for i := 0; i < 25; i++ {
		s.push(line("x")) // never blocks
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("push blocked %s", d)
	}
	close(f.gate) // release the writer
	s.close()
	got := f.String()
	if !strings.Contains(got, "[dstate] 15 lines dropped (log writer too slow)\n") {
		t.Fatalf("no drop marker in %q", got)
	}
	if n := strings.Count(got, "x\n"); n != 10 {
		t.Fatalf("%d lines kept, want 10", n)
	}
}

func TestSinkWriteErrors(t *testing.T) {
	f := &memFile{}
	w := &warnings{}
	s := newSink(f, false, func() time.Time { return t0 }, w.add)
	f.setFail(true)
	sync := func() { // wait until the writer is idle
		s.push(Line{Time: t0, Stream: System, Text: []byte("sync")})
		deadline := time.Now().Add(5 * time.Second)
		for {
			s.mu.Lock()
			n := len(s.queue)
			s.mu.Unlock()
			if n == 0 {
				time.Sleep(20 * time.Millisecond)
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("writer stuck")
			}
			time.Sleep(time.Millisecond)
		}
	}
	s.push(line("lost 1"))
	sync()
	s.push(line("lost 2"))
	sync()
	if msgs := w.all(); len(msgs) != 1 || !strings.Contains(msgs[0], "disk full") {
		t.Fatalf("warnings %q", msgs)
	}
	f.setFail(false)
	s.push(line("back"))
	s.close()
	got := f.String()
	if strings.Contains(got, "lost 1") || !strings.Contains(got, "back\n") || !strings.Contains(got, "[dstate] 4 lines lost (write error)\n") {
		t.Fatalf("file %q", got)
	}
	if msgs := w.all(); len(msgs) != 2 || !strings.Contains(msgs[1], "writable again, 4 lines lost") {
		t.Fatalf("warnings %q", msgs)
	}
}

func TestSinkPushAfterClose(t *testing.T) {
	f := &memFile{}
	s := newSink(f, false, nil, nil)
	s.close()
	s.push(line("late"))
	if f.String() != "" {
		t.Fatalf("got %q", f.String())
	}
}

func TestSinkCloseTimeout(t *testing.T) {
	old := closeWait
	closeWait = 50 * time.Millisecond
	defer func() { closeWait = old }()
	f := &memFile{gate: make(chan struct{})}
	w := &warnings{}
	s := newSink(f, false, nil, w.add)
	s.push(line("stuck"))
	start := time.Now()
	s.close()
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("close waited %s", d)
	}
	if msgs := w.all(); len(msgs) != 1 || !strings.Contains(msgs[0], "still busy") {
		t.Fatalf("warnings %q", msgs)
	}
	close(f.gate)
	<-s.done
	if !strings.Contains(f.String(), "stuck") || !f.closed {
		t.Fatal("the writer did not finish after a slow close")
	}
}
