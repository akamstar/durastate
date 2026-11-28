package api

import "time"

// Log streams.
const (
	StreamStdout = "stdout"
	StreamStderr = "stderr"
	StreamSystem = "system" // lifecycle markers written by dstate
)

// LogsTailParams reads the last lines kept in memory. Target is a service
// ("api") or an instance ("api:1"). With neither Stdout nor Stderr set,
// both are returned.
type LogsTailParams struct {
	Target string `json:"target"`
	N      int    `json:"n,omitempty"`
	Stdout bool   `json:"stdout,omitempty"`
	Stderr bool   `json:"stderr,omitempty"`
}

// LogsTailResult lists lines, oldest first.
type LogsTailResult struct {
	Lines []LogLine `json:"lines"`
}

// LogsFollowParams streams new lines. An empty Target follows everything.
type LogsFollowParams struct {
	Target string `json:"target,omitempty"`
	Stdout bool   `json:"stdout,omitempty"`
	Stderr bool   `json:"stderr,omitempty"`
}

// LogLine is one line of output, also the item of a logs.follow stream.
// Invalid UTF-8 is replaced by U+FFFD; the log files keep the raw bytes.
type LogLine struct {
	Time      time.Time `json:"time"`
	Instance  string    `json:"instance"`
	Stream    string    `json:"stream"`
	Line      string    `json:"line"`
	Truncated bool      `json:"truncated,omitempty"`
}
