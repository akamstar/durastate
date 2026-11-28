package daemon

import (
	"log/slog"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/events"
	"github.com/akamstar/durastate/internal/proc"
	"github.com/akamstar/durastate/internal/supervisor"
	"github.com/akamstar/durastate/pkg/api"
)

func TestStopReportConversion(t *testing.T) {
	r := stopReport(supervisor.StopReport{
		Instance: "php:2", Forced: true, Duration: 1500 * time.Millisecond, Error: "signal failed",
		StopCommand: &supervisor.CommandResult{Shared: true, Exit: proc.ExitStatus{Code: -1, Signal: "killed"},
			TimedOut: true, Error: "timeout", Duration: 2 * time.Second},
	})
	want := api.StopReport{Instance: "php:2", Forced: true, DurationMS: 1500, Error: "signal failed",
		StopCommand: &api.CommandResult{Shared: true, Exit: api.ExitStatus{Code: -1, Signal: "killed"},
			TimedOut: true, Error: "timeout", DurationMS: 2000}}
	if r.StopCommand == nil || *r.StopCommand != *want.StopCommand {
		t.Fatalf("stop command %+v, want %+v", r.StopCommand, want.StopCommand)
	}
	r.StopCommand, want.StopCommand = nil, nil
	if r != want {
		t.Errorf("report %+v, want %+v", r, want)
	}
}

func TestEventLevel(t *testing.T) {
	cases := map[events.Kind]slog.Level{
		events.Crashed:       slog.LevelWarn,
		events.StartFailed:   slog.LevelWarn,
		events.WaitTimeout:   slog.LevelWarn,
		events.CrashLoop:     slog.LevelError,
		events.Started:       slog.LevelInfo,
		events.DaemonStopped: slog.LevelInfo,
	}
	for k, want := range cases {
		if got := eventLevel(k); got != want {
			t.Errorf("%s: level %v, want %v", k, got, want)
		}
	}
}
