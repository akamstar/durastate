package events

import (
	"sync"
	"sync/atomic"
	"time"
)

// DefaultHistory is the number of events a History keeps (plan 04, Q5).
const DefaultHistory = 1000

// History keeps the last events published on a bus, in memory, and passes
// them on to its followers.
type History struct {
	sub       *Subscription
	done      chan struct{}
	closeOnce sync.Once

	mu        sync.Mutex
	buf       []Event // ring, oldest at start
	start     int
	n         int
	followers map[*Follower]struct{}
	closed    bool
}

// NewHistory subscribes to bus and keeps up to capacity events
// (DefaultHistory when capacity <= 0).
func NewHistory(bus *Bus, capacity int) *History {
	if capacity <= 0 {
		capacity = DefaultHistory
	}
	h := &History{sub: bus.Subscribe(capacity), done: make(chan struct{}),
		buf: make([]Event, capacity), followers: map[*Follower]struct{}{}}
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
	} else {
		h.buf[h.start] = e
		h.start = (h.start + 1) % len(h.buf)
	}
	for f := range h.followers {
		select {
		case f.ch <- e:
		default:
			f.dropped.Add(1)
		}
	}
}

// List returns the last n events (all when n <= 0) at or after since (any
// time when zero), oldest first.
func (h *History) List(n int, since time.Time) []Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.list(n, since)
}

func (h *History) list(n int, since time.Time) []Event {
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

// Follow returns what List(n, since) returns, and a follower that receives
// every later event, buffered up to size: nothing is missed or repeated
// between both. The follower ends when the history is closed.
func (h *History) Follow(n int, since time.Time, size int) ([]Event, *Follower) {
	f := &Follower{h: h, ch: make(chan Event, size)}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		close(f.ch)
	} else {
		h.followers[f] = struct{}{}
	}
	return h.list(n, since), f
}

// Dropped returns the events missed because they came faster than the
// history could record them.
func (h *History) Dropped() uint64 { return h.sub.Dropped() }

// Close records the events already published, ends the followers, and
// stops recording. The events kept stay readable. It is safe to call twice.
func (h *History) Close() {
	h.closeOnce.Do(func() {
		h.sub.Close()
		<-h.done // every published event is recorded and passed on
		h.mu.Lock()
		defer h.mu.Unlock()
		h.closed = true
		for f := range h.followers {
			delete(h.followers, f)
			close(f.ch)
		}
	})
}

// Follower receives the events recorded after it was created. A slow
// reader misses events; they are counted.
type Follower struct {
	h       *History
	ch      chan Event
	dropped atomic.Uint64
}

// C delivers the events. It is closed by Close and by History.Close.
func (f *Follower) C() <-chan Event { return f.ch }

// Dropped returns the events missed because the buffer was full.
func (f *Follower) Dropped() uint64 { return f.dropped.Load() }

// Close stops the delivery. It is safe to call twice.
func (f *Follower) Close() {
	f.h.mu.Lock()
	defer f.h.mu.Unlock()
	if _, ok := f.h.followers[f]; ok {
		delete(f.h.followers, f)
		close(f.ch)
	}
}
