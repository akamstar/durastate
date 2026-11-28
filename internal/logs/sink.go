package logs

import (
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	queueBytes = 1 << 20  // per file; a full queue drops lines
	batchBytes = 64 << 10 // largest single write
	timeLayout = "2006-01-02T15:04:05.000Z07:00"
)

// closeWait bounds the time close waits for queued lines (a var for tests).
var closeWait = 5 * time.Second

// sink queues the lines of a file and writes them in batches from its own
// goroutine. push never blocks: when the queue is full the line is dropped,
// counted, and reported in the file as soon as the writer catches up.
type sink struct {
	out  io.WriteCloser // a rotator
	now  func() time.Time
	warn func(string, error)

	mu         sync.Mutex
	queue      []Line
	queued     int // bytes in queue
	max        int
	dropped    int // lines dropped since the last report
	timestamps bool
	closed     bool

	wake chan struct{}
	done chan struct{}

	// writer goroutine only
	buf    []byte
	lines  int // lines in buf
	lost   int // lines lost to write errors since the last report
	failed bool
}

func newSink(out io.WriteCloser, timestamps bool, now func() time.Time, warn func(string, error)) *sink {
	if warn == nil {
		warn = func(string, error) {}
	}
	// Load the local time zone now: on Windows the first use reads the
	// registry (about 40 ms), long enough to fill the queue at high rates.
	_, _ = time.Now().Local().Zone()
	s := &sink{out: out, now: now, warn: warn, max: queueBytes, timestamps: timestamps,
		wake: make(chan struct{}, 1), done: make(chan struct{})}
	go s.run()
	return s
}

// push queues a line, or drops it when the queue is full.
func (s *sink) push(l Line) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if n := l.size(); s.queued+n > s.max {
		s.dropped++
	} else {
		s.queue = append(s.queue, l)
		s.queued += n
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// setTimestamps applies to the lines written from now on.
func (s *sink) setTimestamps(on bool) {
	s.mu.Lock()
	s.timestamps = on
	s.mu.Unlock()
}

func (s *sink) run() {
	defer close(s.done)
	defer func() { _ = s.out.Close() }()
	var batch []Line
	for {
		<-s.wake
		s.mu.Lock()
		batch, s.queue = s.queue, batch[:0]
		s.queued = 0
		dropped := s.dropped
		s.dropped = 0
		stamps, closed := s.timestamps, s.closed
		s.mu.Unlock()

		if dropped > 0 {
			s.marker(fmt.Sprintf("%d lines dropped (log writer too slow)", dropped), stamps)
		}
		for _, l := range batch {
			s.format(l, stamps)
			if len(s.buf) >= batchBytes {
				s.flush()
			}
		}
		s.flush()
		clear(batch) // release the texts
		if closed {
			return
		}
	}
}

func (s *sink) marker(msg string, stamps bool) {
	s.format(Line{Time: s.now(), Stream: System, Text: []byte(msg)}, stamps)
}

// format appends a line to the batch, with its time and markers.
func (s *sink) format(l Line, stamps bool) {
	s.buf = append(appendLine(s.buf, l, stamps), '\n')
	s.lines++
}

// appendLine appends l as it is written in a log file, without newline.
func appendLine(buf []byte, l Line, stamps bool) []byte {
	if stamps {
		buf = l.Time.Local().AppendFormat(buf, timeLayout)
		buf = append(buf, ' ')
	}
	if l.Stream == System {
		buf = append(buf, "[dstate] "...)
	}
	buf = append(buf, l.Text...)
	if l.Truncated {
		buf = append(buf, " [truncated]"...)
	}
	return buf
}

// flush writes the batch. On error the lines are counted as lost; the
// first error of a series and the recovery are reported.
func (s *sink) flush() {
	if len(s.buf) == 0 {
		return
	}
	_, err := s.out.Write(s.buf)
	lines := s.lines
	s.buf, s.lines = s.buf[:0], 0
	if err != nil {
		s.lost += lines
		if !s.failed {
			s.failed = true
			s.warn("cannot write log file, lines are lost", err)
		}
		return
	}
	if s.failed {
		s.failed = false
		lost := s.lost
		s.lost = 0
		s.warn(fmt.Sprintf("log file writable again, %d lines lost", lost), nil)
		s.mu.Lock()
		stamps := s.timestamps
		s.mu.Unlock()
		s.marker(fmt.Sprintf("%d lines lost (write error)", lost), stamps)
		s.flush()
	}
}

// close writes what is queued (waiting at most closeWait) and closes the
// file. Later pushes are ignored.
func (s *sink) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	select {
	case <-s.done:
	case <-time.After(closeWait):
		s.warn("log writer still busy after "+closeWait.String()+", giving up", nil)
	}
}
