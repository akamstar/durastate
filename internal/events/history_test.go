package events

import (
	"fmt"
	"testing"
	"time"
)

// waitLen waits until h holds n events.
func waitLen(t *testing.T, h *History, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(h.List(0, time.Time{})) != n {
		if time.Now().After(deadline) {
			t.Fatalf("history holds %d events, want %d", len(h.List(0, time.Time{})), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func messages(es []Event) []string {
	out := []string{}
	for _, e := range es {
		out = append(out, e.Message)
	}
	return out
}

func TestHistoryCapacity(t *testing.T) {
	bus := NewBus()
	h := NewHistory(bus, 3)
	defer h.Close()
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	for i := range 5 {
		bus.Publish(Event{Time: t0.Add(time.Duration(i) * time.Second), Kind: Started, Message: fmt.Sprint(i)})
		if i < 3 {
			waitLen(t, h, i+1)
		}
	}
	// The ring is full: wait for the last event to replace the oldest.
	deadline := time.Now().Add(5 * time.Second)
	for fmt.Sprint(messages(h.List(0, time.Time{}))) != "[2 3 4]" {
		if time.Now().After(deadline) {
			t.Fatalf("history %v, want [2 3 4]", messages(h.List(0, time.Time{})))
		}
		time.Sleep(time.Millisecond)
	}

	cases := []struct {
		n     int
		since time.Time
		want  string
	}{
		{0, time.Time{}, "[2 3 4]"},
		{2, time.Time{}, "[3 4]"},
		{10, time.Time{}, "[2 3 4]"},
		{-1, time.Time{}, "[2 3 4]"},
		{0, t0.Add(3 * time.Second), "[3 4]"},       // at or after
		{0, t0.Add(3500 * time.Millisecond), "[4]"}, // after
		{1, t0.Add(2 * time.Second), "[4]"},         // n applies after since
		{0, t0.Add(time.Hour), "[]"},                // nothing that recent
	}
	for _, c := range cases {
		if got := fmt.Sprint(messages(h.List(c.n, c.since))); got != c.want {
			t.Errorf("List(%d, %v) = %s, want %s", c.n, c.since, got, c.want)
		}
	}
	if h.Dropped() != 0 {
		t.Errorf("dropped %d", h.Dropped())
	}
}

func TestHistoryEmptyAndClose(t *testing.T) {
	bus := NewBus()
	h := NewHistory(bus, 0)
	if len(h.buf) != DefaultHistory {
		t.Errorf("capacity %d, want %d", len(h.buf), DefaultHistory)
	}
	if got := h.List(0, time.Time{}); got == nil || len(got) != 0 {
		t.Errorf("empty history = %#v, want an empty non nil slice", got)
	}
	bus.Publish(Event{Kind: Started, Message: "kept"})
	waitLen(t, h, 1)
	h.Close()
	bus.Publish(Event{Kind: Started, Message: "after close"})
	if got := messages(h.List(0, time.Time{})); fmt.Sprint(got) != "[kept]" {
		t.Errorf("after Close: %v", got)
	}
}
