package cli

import (
	"bytes"
	"fmt"
	"io"
	"sync"
)

// Console limits. The full log pipeline (files, rotation) comes later; this
// only shows instance output in the terminal of "dstate run".
const (
	consoleQueue   = 4096      // lines waiting to be printed
	consoleMaxLine = 64 * 1024 // longer lines are cut
)

// console prints the output of every instance, one prefixed line at a time.
// Writers never block: when the terminal is slow (or frozen by a selection
// in a Windows console), lines are dropped and counted (ADR 0006).
type console struct {
	w       io.Writer
	lines   chan []byte
	mu      sync.Mutex // guards dropped and closed
	dropped int
	closed  bool
	done    chan struct{}
}

func newConsole(w io.Writer) *console {
	c := &console{w: w, lines: make(chan []byte, consoleQueue), done: make(chan struct{})}
	go c.print()
	return c
}

func (c *console) print() {
	defer close(c.done)
	for line := range c.lines {
		_, _ = c.w.Write(line)
		c.mu.Lock()
		n := c.dropped
		c.dropped = 0
		c.mu.Unlock()
		if n > 0 {
			_, _ = fmt.Fprintf(c.w, "[dstate] %d output lines dropped\n", n)
		}
	}
}

func (c *console) send(line []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.lines <- line:
	default:
		c.dropped++
	}
}

// close prints what is queued and stops. Later writes are discarded.
func (c *console) close() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.lines)
	}
	c.mu.Unlock()
	<-c.done
}

// writers returns the stdout and stderr writers of an instance.
func (c *console) writers(instance string) (io.Writer, io.Writer) {
	return &lineWriter{c: c, prefix: "[" + instance + "] "},
		&lineWriter{c: c, prefix: "[" + instance + " stderr] "}
}

// lineWriter splits a stream into lines and sends them with a prefix. A
// stream is written by a single goroutine (proc drains each pipe in one).
type lineWriter struct {
	c       *console
	prefix  string
	partial []byte
	cut     bool // the current line was too long: skip until its end
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
			p = p[i+1:]
		} else {
			p = nil
		}
		if !w.cut {
			if room := consoleMaxLine - len(w.partial); len(chunk) > room {
				w.partial = append(w.partial, chunk[:room]...)
				w.emit(" [truncated]")
				w.cut = true
			} else {
				w.partial = append(w.partial, chunk...)
			}
		}
		if i >= 0 {
			if !w.cut {
				w.emit("")
			}
			w.cut = false
		}
	}
	return n, nil
}

func (w *lineWriter) emit(suffix string) {
	line := make([]byte, 0, len(w.prefix)+len(w.partial)+len(suffix)+1)
	line = append(line, w.prefix...)
	line = append(line, bytes.TrimSuffix(w.partial, []byte("\r"))...)
	line = append(line, suffix...)
	line = append(line, '\n')
	w.c.send(line)
	w.partial = w.partial[:0]
}
