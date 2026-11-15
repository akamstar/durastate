package supervisor

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestCrashWindowThreshold(t *testing.T) {
	w := &crashWindow{window: 10 * time.Minute, max: 3}
	for i := 0; i < 3; i++ {
		if w.add(t0.Add(time.Duration(i) * time.Second)) {
			t.Fatalf("crash %d exceeded the threshold", i+1)
		}
	}
	if !w.add(t0.Add(3 * time.Second)) {
		t.Fatal("4th crash with max 3 did not exceed the threshold")
	}
}

func TestCrashWindowSlides(t *testing.T) {
	w := &crashWindow{window: 10 * time.Minute, max: 2}
	w.add(t0)
	w.add(t0.Add(5 * time.Minute))
	// The first crash is exactly one window old: it no longer counts.
	if w.add(t0.Add(10 * time.Minute)) {
		t.Fatal("old crash still counted")
	}
	if got := w.count(t0.Add(10 * time.Minute)); got != 2 {
		t.Fatalf("count = %d, want 2", got)
	}
	if got := w.count(t0.Add(30 * time.Minute)); got != 0 {
		t.Fatalf("count after the window = %d", got)
	}
}

func TestCrashWindowReset(t *testing.T) {
	w := &crashWindow{window: time.Hour, max: 1}
	w.add(t0)
	w.reset()
	if w.add(t0.Add(time.Second)) {
		t.Fatal("reset did not clear the crashes")
	}
}

func TestCrashWindowZeroMax(t *testing.T) {
	// Config requires max_restarts >= 1; 0 still behaves sensibly.
	w := &crashWindow{window: time.Hour, max: 0}
	if !w.add(t0) {
		t.Fatal("first crash with max 0 did not exceed")
	}
}
