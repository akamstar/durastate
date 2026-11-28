package daemon

import (
	"fmt"
	"io"

	"github.com/akamstar/durastate/internal/logs"
)

// consoleQueue is the number of lines waiting to be printed. When the
// terminal is slow (or frozen by a selection in a Windows console), lines
// are dropped and counted: instance output never waits for it (ADR 0006).
const consoleQueue = 4096

// startConsole prints the output of every instance to w, one prefixed line
// at a time, until sub is closed. The returned function waits for the end.
func startConsole(w io.Writer, sub *logs.Subscription) (wait func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		reported := 0
		for e := range sub.C() {
			if e.Stream == logs.System {
				continue // lifecycle events are printed by the event logger
			}
			prefix := e.Instance
			if e.Stream == logs.Stderr {
				prefix += " stderr"
			}
			suffix := ""
			if e.Truncated {
				suffix = " [truncated]"
			}
			_, _ = fmt.Fprintf(w, "[%s] %s%s\n", prefix, e.Text, suffix)
			if n := sub.Dropped(); n > reported {
				_, _ = fmt.Fprintf(w, "[dstate] %d output lines dropped\n", n-reported)
				reported = n
			}
		}
	}()
	return func() { <-done }
}
