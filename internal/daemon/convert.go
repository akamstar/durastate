package daemon

import (
	"time"

	"github.com/akamstar/durastate/internal/events"
	"github.com/akamstar/durastate/internal/logs"
	"github.com/akamstar/durastate/internal/proc"
	"github.com/akamstar/durastate/internal/supervisor"
	"github.com/akamstar/durastate/pkg/api"
)

// Conversions from the internal types to the protocol types.

func instanceStatus(s supervisor.Status) api.InstanceStatus {
	out := api.InstanceStatus{
		Name:        s.Name,
		Service:     s.Service,
		Index:       s.Index,
		State:       string(s.State),
		Since:       s.Since,
		PID:         s.PID,
		StartedAt:   timePtr(s.StartedAt),
		Restarts:    s.Restarts,
		CrashLoop:   s.CrashLoop,
		NextAttempt: timePtr(s.NextAttempt),
	}
	if s.LastExit != nil {
		e := exitStatus(*s.LastExit)
		out.LastExit = &e
	}
	if s.LastStop != nil {
		r := stopReport(*s.LastStop)
		out.LastStop = &r
	}
	return out
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func exitStatus(e proc.ExitStatus) api.ExitStatus {
	return api.ExitStatus{Code: e.Code, Signal: e.Signal}
}

func stopReport(r supervisor.StopReport) api.StopReport {
	out := api.StopReport{
		Instance:   r.Instance,
		Graceful:   r.Graceful,
		Forced:     r.Forced,
		DurationMS: r.Duration.Milliseconds(),
		Error:      r.Error,
	}
	if c := r.StopCommand; c != nil {
		out.StopCommand = &api.CommandResult{
			Shared:     c.Shared,
			Exit:       exitStatus(c.Exit),
			TimedOut:   c.TimedOut,
			Error:      c.Error,
			DurationMS: c.Duration.Milliseconds(),
		}
	}
	return out
}

func event(e events.Event) api.Event {
	return api.Event{
		Time:     e.Time,
		Kind:     string(e.Kind),
		Service:  e.Service,
		Instance: e.Instance,
		State:    e.State,
		ExitCode: e.ExitCode,
		DelayMS:  e.Delay.Milliseconds(),
		Message:  e.Message,
	}
}

func logLine(instance string, l logs.Line) api.LogLine {
	return api.LogLine{
		Time:      l.Time,
		Instance:  instance,
		Stream:    l.Stream.String(),
		Line:      string(l.Text),
		Truncated: l.Truncated,
	}
}
