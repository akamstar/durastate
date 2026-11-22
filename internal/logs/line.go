// Package logs captures the output of instances without ever blocking them,
// writes it to rotated files, and keeps the last lines in memory for live
// tailing (ADR 0006).
package logs

import "time"

// Stream is the origin of a line.
type Stream uint8

const (
	Stdout Stream = iota
	Stderr
	System // written by dstate itself: lifecycle markers
)

func (s Stream) String() string {
	switch s {
	case Stdout:
		return "stdout"
	case Stderr:
		return "stderr"
	}
	return "system"
}

// MaxLine is the longest line kept; the rest of a longer line is dropped.
const MaxLine = 64 * 1024

// Line is one line of output, without its newline.
type Line struct {
	Time      time.Time
	Stream    Stream
	Text      []byte
	Truncated bool
}

// size is the memory a line holds, used to bound queues and buffers.
func (l Line) size() int { return len(l.Text) + 64 }
