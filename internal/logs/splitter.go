package logs

import (
	"bytes"
	"time"
)

// splitter turns a stream into lines. It is written by a single goroutine
// (proc drains each pipe in one) and never blocks: emit must not either.
type splitter struct {
	stream  Stream
	now     func() time.Time
	emit    func(Line)
	partial []byte
	cut     bool // the current line was too long: skip until its end
}

func newSplitter(stream Stream, now func() time.Time, emit func(Line)) *splitter {
	return &splitter{stream: stream, now: now, emit: emit}
}

// Write never fails: the caller reuses p, so kept bytes are copied.
func (s *splitter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk, p = p[:i], p[i+1:]
		} else {
			p = nil
		}
		if !s.cut {
			if room := MaxLine - len(s.partial); len(chunk) > room {
				s.partial = append(s.partial, chunk[:room]...)
				s.flush(true)
				s.cut = true
			} else {
				s.partial = append(s.partial, chunk...)
			}
		}
		if i >= 0 {
			if !s.cut {
				s.flush(false)
			}
			s.cut = false
		}
	}
	return n, nil
}

// Close emits a last line without newline, if any. The stream has ended.
func (s *splitter) Close() error {
	if len(s.partial) > 0 && !s.cut {
		s.flush(false)
	}
	s.partial, s.cut = nil, false
	return nil
}

func (s *splitter) flush(truncated bool) {
	text := bytes.TrimSuffix(s.partial, []byte("\r"))
	s.emit(Line{Time: s.now(), Stream: s.stream, Text: bytes.Clone(text), Truncated: truncated})
	s.partial = s.partial[:0]
}
