package supervisor

import "time"

// crashWindow counts crashes over a sliding window, to detect crash loops:
// more than max crashes within the window.
type crashWindow struct {
	window time.Duration
	max    int
	times  []time.Time
}

// add records a crash at t and reports whether the threshold is exceeded.
func (w *crashWindow) add(t time.Time) bool {
	w.times = append(w.times, t)
	w.prune(t)
	return len(w.times) > w.max
}

// count returns the crashes within the window ending at now.
func (w *crashWindow) count(now time.Time) int {
	w.prune(now)
	return len(w.times)
}

func (w *crashWindow) reset() { w.times = nil }

// prune drops the crashes that happened a full window or more before now.
func (w *crashWindow) prune(now time.Time) {
	i := 0
	for i < len(w.times) && now.Sub(w.times[i]) >= w.window {
		i++
	}
	w.times = w.times[i:]
}
