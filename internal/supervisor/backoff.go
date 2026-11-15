// Package supervisor keeps instances in the state the config asks for:
// it starts them, restarts them after a crash with an exponential backoff,
// detects crash loops and stops them gracefully.
package supervisor

import (
	"math"
	"time"
)

// jitter spreads delays by up to plus or minus 10 %, so that replicas
// crashing together do not restart together.
const jitter = 0.1

// backoff computes the delays between attempts: initial, then multiplied
// at each attempt, capped at max. The same type serves restarts after a
// crash and slow retries in crash loop.
type backoff struct {
	initial    time.Duration
	max        time.Duration
	multiplier float64
	rand       func() float64 // in [0, 1)
	attempt    int
}

func newBackoff(initial, max time.Duration, multiplier float64, rand func() float64) *backoff {
	return &backoff{initial: initial, max: max, multiplier: multiplier, rand: rand}
}

// next returns the delay before the next attempt and counts it.
func (b *backoff) next() time.Duration {
	d := float64(b.initial) * math.Pow(b.multiplier, float64(b.attempt))
	b.attempt++
	if d > float64(b.max) || math.IsInf(d, 0) || math.IsNaN(d) {
		d = float64(b.max)
	}
	d *= 1 + jitter*(2*b.rand()-1)
	return min(time.Duration(d), b.max)
}

// reset starts again from initial.
func (b *backoff) reset() { b.attempt = 0 }
