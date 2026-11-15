package clock

import (
	"testing"
	"time"
)

func TestRealTimer(t *testing.T) {
	c := Real()
	start := c.Now()
	tm := c.NewTimer(time.Millisecond)
	select {
	case v := <-tm.C():
		if v.Before(start) {
			t.Fatalf("fired at %v, before %v", v, start)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timer did not fire")
	}
	if !c.NewTimer(time.Hour).Stop() {
		t.Fatal("Stop on a pending timer returned false")
	}
}
