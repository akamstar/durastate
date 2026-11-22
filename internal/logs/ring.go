package logs

import (
	"strings"
	"sync"
)

// Memory kept per instance for tailing.
const (
	ringLines = 1000
	ringBytes = 1 << 20
)

// ring keeps the last lines of an instance, all streams together.
type ring struct {
	mu       sync.Mutex
	buf      []Line // circular, len(buf) == maxLines once full
	start    int    // oldest line
	count    int
	bytes    int
	maxLines int
	maxBytes int
}

func newRing(maxLines, maxBytes int) *ring {
	return &ring{maxLines: maxLines, maxBytes: maxBytes}
}

func (r *ring) add(l Line) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.count > 0 && (r.count == r.maxLines || r.bytes+l.size() > r.maxBytes) {
		r.bytes -= r.buf[r.start].size()
		r.buf[r.start] = Line{}
		r.start = (r.start + 1) % len(r.buf)
		r.count--
	}
	if len(r.buf) < r.maxLines {
		// Grow until full; the content is contiguous from start.
		r.buf = append(r.buf[:r.start+r.count], l)
	} else {
		r.buf[(r.start+r.count)%len(r.buf)] = l
	}
	r.count++
	r.bytes += l.size()
}

// tail returns up to n of the last lines (all when n <= 0) whose stream is
// accepted by keep (all when nil), oldest first.
func (r *ring) tail(n int, keep func(Stream) bool) []Line {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Line
	for i := r.count - 1; i >= 0 && (n <= 0 || len(out) < n); i-- {
		l := r.buf[(r.start+i)%len(r.buf)]
		if keep == nil || keep(l.Stream) {
			out = append(out, l)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// Entry is a line of an instance, as sent to subscribers.
type Entry struct {
	Instance string // "api:1"
	Line
}

// Filter selects the lines of a subscription. Zero value: everything.
type Filter struct {
	Service  string // "api": every instance of the service
	Instance string // "api:1"
}

func (f Filter) match(instance string) bool {
	if f.Instance != "" {
		return instance == f.Instance
	}
	if f.Service != "" {
		svc, _, _ := strings.Cut(instance, ":")
		return svc == f.Service
	}
	return true
}

// Subscription receives live lines. A slow reader misses lines; they are
// counted.
type Subscription struct {
	c       chan Entry
	filter  Filter
	hub     *hub
	mu      sync.Mutex
	dropped int
}

// C returns the channel of lines. It is closed by Close.
func (s *Subscription) C() <-chan Entry { return s.c }

// Dropped returns the lines missed because the reader was too slow.
func (s *Subscription) Dropped() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

// Close stops the subscription and closes its channel.
func (s *Subscription) Close() { s.hub.remove(s) }

// hub fans lines out to subscriptions without blocking.
type hub struct {
	mu   sync.RWMutex
	subs map[*Subscription]struct{}
}

func newHub() *hub { return &hub{subs: map[*Subscription]struct{}{}} }

func (h *hub) subscribe(f Filter, size int) *Subscription {
	s := &Subscription{c: make(chan Entry, size), filter: f, hub: h}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

func (h *hub) remove(s *Subscription) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[s]; ok {
		delete(h.subs, s)
		close(s.c)
	}
}

// closeAll ends every subscription.
func (h *hub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		delete(h.subs, s)
		close(s.c)
	}
}

func (h *hub) publish(e Entry) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for s := range h.subs {
		if !s.filter.match(e.Instance) {
			continue
		}
		select {
		case s.c <- e:
		default:
			s.mu.Lock()
			s.dropped++
			s.mu.Unlock()
		}
	}
}
