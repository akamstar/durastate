package events

import (
	"sync"
	"time"
)

// DefaultHistory is the number of events a History keeps (plan 04, Q5).
const DefaultHistory = 1000

// History keeps the last events published on a bus, in memory.
type History struct {
	sub  *Subscription
	done chan struct{}

	mu    sync.Mutex
	buf   []Event // ring, oldest at start
	start int
	n     int
}

// NewHistory subscribes to bus and keeps up to capacity events
// (DefaultHistory when capacity <= 0).
func NewHistory(bus *Bus, capacity int) *History {
	if capacity <= 0 {
		capacity = DefaultHistory
	}
	h := &History{sub: bus.Subscribe(capacity), done: make(chan struct{}), buf: make([]Event, capacity)}
	go h.run()
	return h
}

func (h *History) run() {
	defer close(h.done)
	for e := range h.sub.C() {
		h.add(e)
	}
}

func (h *History) add(e Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.n < len(h.buf) {
		h.buf[(h.start+h.n)%len(h.buf)] = e
		h.n++
		return
	}
	h.buf[h.start] = e
	h.start = (h.start + 1) % len(h.buf)
}

// List returns the last n events (all when n <= 0) at or after since (any
// time when zero), oldest first.
func (h *History) List(n int, since time.Time) []Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []Event{}
	for i := range h.n {
		e := h.buf[(h.start+i)%len(h.buf)]
		if since.IsZero() || !e.Time.Before(since) {
			out = append(out, e)
		}
	}
	if n > 0 && len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// Dropped returns the events missed because they came faster than the
// history could record them.
func (h *History) Dropped() uint64 { return h.sub.Dropped() }

// Close stops recording. The events kept stay readable.
func (h *History) Close() {
	h.sub.Close()
	<-h.done
}
