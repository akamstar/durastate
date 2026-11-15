package supervisor

import (
	"math"
	"reflect"
	"testing"
	"time"
)

func fixedRand(v float64) func() float64 { return func() float64 { return v } }

func delays(b *backoff, n int) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = b.next()
	}
	return out
}

func TestBackoffSequence(t *testing.T) {
	// rand 0.5 means no jitter.
	b := newBackoff(time.Second, 10*time.Second, 2, fixedRand(0.5))
	want := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second, 10 * time.Second}
	if got := delays(b, 6); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	b.reset()
	if got := b.next(); got != time.Second {
		t.Fatalf("after reset: %v", got)
	}
}

func TestBackoffCrashLoopRetry(t *testing.T) {
	b := newBackoff(5*time.Minute, time.Hour, 2, fixedRand(0.5))
	want := []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour}
	if got := delays(b, 6); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestBackoffJitter(t *testing.T) {
	low := newBackoff(time.Second, time.Minute, 2, fixedRand(0))
	if got := low.next(); got != 900*time.Millisecond {
		t.Errorf("low jitter: %v", got)
	}
	high := newBackoff(time.Second, time.Minute, 2, fixedRand(math.Nextafter(1, 0)))
	if got := high.next(); got < 1099*time.Millisecond || got > 1100*time.Millisecond {
		t.Errorf("high jitter: %v", got)
	}
	// At the cap, jitter can only lower the delay.
	capped := newBackoff(time.Minute, time.Minute, 2, fixedRand(math.Nextafter(1, 0)))
	if got := capped.next(); got != time.Minute {
		t.Errorf("capped: %v", got)
	}
}

func TestBackoffNoOverflow(t *testing.T) {
	b := newBackoff(time.Hour, 2*time.Hour, 10, fixedRand(0.5))
	for i := 0; i < 2000; i++ {
		if d := b.next(); d <= 0 || d > 2*time.Hour {
			t.Fatalf("attempt %d: %v", i, d)
		}
	}
}

func TestBackoffMultiplierOne(t *testing.T) {
	b := newBackoff(3*time.Second, time.Minute, 1, fixedRand(0.5))
	if got := delays(b, 3); !reflect.DeepEqual(got, []time.Duration{3 * time.Second, 3 * time.Second, 3 * time.Second}) {
		t.Fatalf("got %v", got)
	}
}
