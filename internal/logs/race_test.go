//go:build race

package logs

// raceEnabled slows everything down: throughput thresholds do not apply.
const raceEnabled = true
