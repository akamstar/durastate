package api

import "time"

// EventsListParams selects events from the in-memory history.
type EventsListParams struct {
	N     int        `json:"n,omitempty"`     // last n events, 0 for all
	Since *time.Time `json:"since,omitempty"` // only events at or after
}

// EventsListResult lists events, oldest first.
type EventsListResult struct {
	Events []Event `json:"events"`
}

// EventsFollowParams streams new events. With History, the events of the
// history selected by N and Since (as in EventsListParams) come first,
// with no gap or duplicate between them and the live ones.
type EventsFollowParams struct {
	History bool       `json:"history,omitempty"`
	N       int        `json:"n,omitempty"`
	Since   *time.Time `json:"since,omitempty"`
}

// Event is something that happened to the daemon, a service or an instance.
// It is also the item of an events.follow stream.
type Event struct {
	Time     time.Time `json:"time"`
	Kind     string    `json:"kind"` // crashed, started, stopped, ...
	Service  string    `json:"service,omitempty"`
	Instance string    `json:"instance,omitempty"`
	State    string    `json:"state,omitempty"`
	ExitCode *int      `json:"exit_code,omitempty"`
	DelayMS  int64     `json:"delay_ms,omitempty"`
	Message  string    `json:"message,omitempty"` // secrets already masked
}
