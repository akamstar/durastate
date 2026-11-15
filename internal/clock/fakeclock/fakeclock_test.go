package fakeclock

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func fired(t *testing.T, ch <-chan time.Time) (time.Time, bool) {
	t.Helper()
	select {
	case v := <-ch:
		return v, true
	default:
		return time.Time{}, false
	}
}

func TestNowAndAdvance(t *testing.T) {
	c := New(t0)
	if !c.Now().Equal(t0) {
		t.Fatalf("Now = %v", c.Now())
	}
	c.Advance(90 * time.Second)
	if want := t0.Add(90 * time.Second); !c.Now().Equal(want) {
		t.Fatalf("Now = %v, want %v", c.Now(), want)
	}
}

func TestTimerFiresAtDeadline(t *testing.T) {
	c := New(t0)
	tm := c.NewTimer(10 * time.Second)
	c.Advance(9 * time.Second)
	if _, ok := fired(t, tm.C()); ok {
		t.Fatal("fired too early")
	}
	c.Advance(time.Second)
	v, ok := fired(t, tm.C())
	if !ok {
		t.Fatal("did not fire")
	}
	if want := t0.Add(10 * time.Second); !v.Equal(want) {
		t.Fatalf("fired with %v, want %v", v, want)
	}
	if c.Pending() != 0 {
		t.Fatalf("Pending = %d", c.Pending())
	}
	if tm.Stop() {
		t.Fatal("Stop after fire returned true")
	}
}

func TestTimerZeroFiresImmediately(t *testing.T) {
	c := New(t0)
	for _, d := range []time.Duration{0, -time.Second} {
		if _, ok := fired(t, c.NewTimer(d).C()); !ok {
			t.Fatalf("timer(%v) did not fire", d)
		}
	}
	if c.Pending() != 0 {
		t.Fatalf("Pending = %d", c.Pending())
	}
}

func TestStop(t *testing.T) {
	c := New(t0)
	tm := c.NewTimer(time.Second)
	if !tm.Stop() {
		t.Fatal("Stop returned false")
	}
	if tm.Stop() {
		t.Fatal("second Stop returned true")
	}
	c.Advance(time.Hour)
	if _, ok := fired(t, tm.C()); ok {
		t.Fatal("stopped timer fired")
	}
}

func TestAdvanceFiresInOrder(t *testing.T) {
	c := New(t0)
	late := c.NewTimer(3 * time.Second)
	early := c.NewTimer(time.Second)
	c.Advance(5 * time.Second)
	e, _ := fired(t, early.C())
	l, _ := fired(t, late.C())
	if !e.Before(l) {
		t.Fatalf("early=%v late=%v", e, l)
	}
}

func TestBlockUntil(t *testing.T) {
	c := New(t0)
	done := make(chan struct{})
	go func() {
		c.BlockUntil(2)
		close(done)
	}()
	c.NewTimer(time.Second)
	select {
	case <-done:
		t.Fatal("returned with one timer")
	case <-time.After(20 * time.Millisecond):
	}
	c.NewTimer(time.Second)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("BlockUntil did not return")
	}
}
