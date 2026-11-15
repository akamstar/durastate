package events

import (
	"sync"
	"sync/atomic"
)

// Bus spreads events to subscribers. Publish never blocks: an event that
// does not fit in a subscriber buffer is dropped and counted, so a slow
// consumer can never stall supervision.
type Bus struct {
	mu   sync.RWMutex
	subs map[*Subscription]struct{}
}

// NewBus returns an empty bus.
func NewBus() *Bus { return &Bus{subs: map[*Subscription]struct{}{}} }

// Publish sends e to every subscriber.
func (b *Bus) Publish(e Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for s := range b.subs {
		select {
		case s.ch <- e:
		default:
			s.dropped.Add(1)
		}
	}
}

// Subscribe returns a subscription buffering up to size events.
func (b *Bus) Subscribe(size int) *Subscription {
	s := &Subscription{bus: b, ch: make(chan Event, size)}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	return s
}

// Subscription receives the events published after it was created.
type Subscription struct {
	bus     *Bus
	ch      chan Event
	dropped atomic.Uint64
	once    sync.Once
}

// C delivers the events. It is closed by Close.
func (s *Subscription) C() <-chan Event { return s.ch }

// Dropped returns the number of events lost because the buffer was full.
func (s *Subscription) Dropped() uint64 { return s.dropped.Load() }

// Close stops the delivery and closes C. It is safe to call twice.
func (s *Subscription) Close() {
	s.once.Do(func() {
		s.bus.mu.Lock()
		delete(s.bus.subs, s)
		s.bus.mu.Unlock()
		close(s.ch) // no Publish holds the read lock anymore
	})
}
