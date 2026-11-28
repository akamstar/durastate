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

func TestHistoryFollowNoGapNoDuplicate(t *testing.T) {
	// A follower created while events flow sees each one exactly once,
	// in the snapshot or in the stream.
	const total = 2000
	bus := NewBus()
	h := NewHistory(bus, total)
	published := make(chan struct{})
	go func() {
		defer close(published)
		for i := range total {
			bus.Publish(Event{Kind: Started, Message: fmt.Sprint(i)})
			if i%100 == 0 {
				time.Sleep(time.Millisecond) // let the history keep up
			}
		}
	}()
	time.Sleep(5 * time.Millisecond)
	snap, f := h.Follow(0, time.Time{}, total)
	<-published
	h.Close() // records what is left, then ends the follower
	got := messages(snap)
	for e := range f.C() {
		got = append(got, e.Message)
	}
	if len(got) != total {
		t.Fatalf("%d events seen (%d in the snapshot), want %d", len(got), len(snap), total)
	}
	for i, m := range got {
		if m != fmt.Sprint(i) {
			t.Fatalf("event %d is %s", i, m)
		}
	}
	if f.Dropped() != 0 || h.Dropped() != 0 {
		t.Errorf("dropped: follower %d, history %d", f.Dropped(), h.Dropped())
	}
}

func TestHistoryFollow(t *testing.T) {
	bus := NewBus()
	h := NewHistory(bus, 10)
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	for i := range 3 {
		bus.Publish(Event{Time: t0.Add(time.Duration(i) * time.Second), Message: fmt.Sprint(i)})
	}
	waitLen(t, h, 3)
	snap, f := h.Follow(1, t0.Add(time.Second), 1)
	if got := fmt.Sprint(messages(snap)); got != "[2]" {
		t.Errorf("snapshot %s, want [2]", got)
	}
	bus.Publish(Event{Message: "a"})
	bus.Publish(Event{Message: "b"}) // buffer of 1: dropped unless already read
	waitLen(t, h, 5)
	if e := <-f.C(); e.Message != "a" {
		t.Errorf("first followed event %q", e.Message)
	}
	if f.Dropped() != 1 {
		t.Errorf("dropped %d, want 1", f.Dropped())
	}
	f.Close()
	f.Close()
	if _, ok := <-f.C(); ok {
		t.Error("channel open after Close")
	}
	bus.Publish(Event{Message: "c"}) // must not panic on the closed follower
	waitLen(t, h, 6)

	_, f2 := h.Follow(0, time.Time{}, 4)
	h.Close()
	h.Close()
	if _, ok := <-f2.C(); ok {
		t.Error("follower not ended by History.Close")
	}
	snap, f3 := h.Follow(0, time.Time{}, 4)
	if len(snap) != 6 {
		t.Errorf("snapshot after Close has %d events", len(snap))
	}
	if _, ok := <-f3.C(); ok {
		t.Error("follower of a closed history is open")
	}
	f3.Close()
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
