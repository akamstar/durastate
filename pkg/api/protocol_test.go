package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRoleAllows(t *testing.T) {
	cases := []struct {
		r, need Role
		want    bool
	}{
		{RoleAdmin, RoleAdmin, true},
		{RoleAdmin, RoleOperator, true},
		{RoleAdmin, RoleNone, true},
		{RoleOperator, RoleAdmin, false},
		{RoleOperator, RoleOperator, true},
		{RoleOperator, RoleNone, true},
		{RoleNone, RoleOperator, false},
		{RoleNone, RoleNone, true},
		{Role("bogus"), RoleOperator, false},
		{Role(""), RoleNone, true},
	}
	for _, c := range cases {
		if got := c.r.Allows(c.need); got != c.want {
			t.Errorf("%q.Allows(%q) = %v, want %v", c.r, c.need, got, c.want)
		}
	}
}

func TestError(t *testing.T) {
	e := Errorf(CodeNotFound, "no service %q", "api")
	if e.Code != CodeNotFound || e.Message != `no service "api"` {
		t.Fatalf("Errorf = %+v", e)
	}
	if got := e.Error(); got != `not_found: no service "api"` {
		t.Errorf("Error() = %q", got)
	}
	var err error = e // *Error is an error
	_ = err
}

// The wire format is a public contract: these examples come from the plan
// and must keep decoding to the same values.
func TestWireExamples(t *testing.T) {
	var req Request
	mustUnmarshal(t, `{"id":2,"method":"service.restart","params":{"name":"api","rolling":true}}`, &req)
	if req.ID != 2 || req.Method != MethodServiceRestart {
		t.Fatalf("request = %+v", req)
	}
	var sp ServiceParams
	mustUnmarshal(t, string(req.Params), &sp)
	if sp != (ServiceParams{Name: "api", Rolling: true}) {
		t.Errorf("params = %+v", sp)
	}

	var resp Response
	mustUnmarshal(t, `{"id":5,"error":{"code":"forbidden","message":"no"}}`, &resp)
	if resp.ID != 5 || resp.Error == nil || resp.Error.Code != CodeForbidden {
		t.Errorf("error response = %+v", resp)
	}
	mustUnmarshal(t, `{"id":3,"dropped":120}`, &resp)
	if resp.Dropped != 120 {
		t.Errorf("dropped = %d", resp.Dropped)
	}
	resp = Response{}
	mustUnmarshal(t, `{"id":3,"end":true,"future_field":1}`, &resp)
	if !resp.End {
		t.Error("end not decoded")
	}
}

func TestOmitEmpty(t *testing.T) {
	got := mustMarshal(t, Response{ID: 1, Result: json.RawMessage(`{"ok":true}`)})
	if got != `{"id":1,"result":{"ok":true}}` {
		t.Errorf("response = %s", got)
	}
	st := InstanceStatus{Name: "api:1", Service: "api", Index: 1, State: "stopped", Since: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)}
	got = mustMarshal(t, st)
	want := `{"name":"api:1","service":"api","index":1,"state":"stopped","since":"2026-11-28T10:00:00Z","restarts":0}`
	if got != want {
		t.Errorf("status =\n%s\nwant\n%s", got, want)
	}
}

func TestFollowParams(t *testing.T) {
	var ep EventsFollowParams
	mustUnmarshal(t, `{"history":true,"n":5,"since":"2026-11-28T10:00:00Z"}`, &ep)
	if !ep.History || ep.N != 5 || ep.Since == nil || !ep.Since.Equal(time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("events.follow params = %+v", ep)
	}
	if got := mustMarshal(t, LogsFollowParams{Target: "api"}); got != `{"target":"api"}` {
		t.Errorf("logs.follow params = %s", got)
	}
	if got := mustMarshal(t, InstanceStatus{StopTimeoutMS: 30000}); !strings.Contains(got, `"stop_timeout_ms":30000`) {
		t.Errorf("status = %s", got)
	}
}

func TestLogLineInvalidUTF8(t *testing.T) {
	// The replacement may be written escaped or not, depending on the Go
	// version: check the decoded value.
	got := mustMarshal(t, LogLine{Instance: "api:1", Stream: StreamStdout, Line: "a\xffb"})
	var back LogLine
	mustUnmarshal(t, got, &back)
	if back.Line != "a\ufffdb" {
		t.Errorf("invalid UTF-8 not replaced: %s", got)
	}
}

func mustUnmarshal(t *testing.T, s string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatalf("unmarshal %s: %v", s, err)
	}
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
