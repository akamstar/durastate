package logs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/akamstar/durastate/internal/clock"
)

// DaemonLogName is the file of the daemon log, in the log directory.
const DaemonLogName = "dstate.log"

// Rotation of the daemon log: fixed, not configurable.
var daemonLimits = Limits{MaxSize: 10 << 20, MaxFiles: 5, Compress: true}

// DaemonLog is the daemon own log file. Records are queued and written in
// the background like instance output, so logging never blocks.
type DaemonLog struct {
	sink *sink
	now  func() time.Time
}

// OpenDaemonLog opens dir/dstate.log. warn reports file problems (it must
// not log to the DaemonLog itself).
func OpenDaemonLog(dir string, clk clock.Clock, warn func(string, error)) (*DaemonLog, error) {
	if clk == nil {
		clk = clock.Real()
	}
	r, err := openRotator(filepath.Join(dir, DaemonLogName), daemonLimits, clk, warn)
	if err != nil {
		return nil, err
	}
	return &DaemonLog{sink: newSink(r, false, clk.Now, warn), now: clk.Now}, nil
}

// Write queues the records in p, one per line.
func (d *DaemonLog) Write(p []byte) (int, error) {
	for _, rec := range bytes.Split(bytes.TrimSuffix(p, []byte("\n")), []byte("\n")) {
		d.sink.push(Line{Time: d.now(), Stream: Stdout, Text: bytes.Clone(rec)})
	}
	return len(p), nil
}

// Handler returns a JSON handler writing to the file.
func (d *DaemonLog) Handler(level slog.Leveler) slog.Handler {
	return slog.NewJSONHandler(d, &slog.HandlerOptions{Level: level})
}

// Close writes what is queued and closes the file.
func (d *DaemonLog) Close() { d.sink.close() }

// ParseLevel reads "debug", "info", "warn" or "error".
func ParseLevel(s string) (slog.Level, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(s)); err != nil || strings.ContainsAny(s, "+-") {
		return 0, fmt.Errorf("invalid log level %q (debug, info, warn, error)", s)
	}
	return l, nil
}

// Tee returns a handler sending each record to every handler.
func Tee(handlers ...slog.Handler) slog.Handler { return tee(handlers) }

type tee []slog.Handler

func (t tee) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range t {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (t tee) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range t {
		if h.Enabled(ctx, r.Level) {
			errs = append(errs, h.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (t tee) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(tee, len(t))
	for i, h := range t {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (t tee) WithGroup(name string) slog.Handler {
	out := make(tee, len(t))
	for i, h := range t {
		out[i] = h.WithGroup(name)
	}
	return out
}
