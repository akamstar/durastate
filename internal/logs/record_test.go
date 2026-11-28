package logs

import (
	"testing"
	"time"
)

func TestRecordOfMatchesFiles(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 123e6, time.Local)
	lines := []struct {
		l    Line
		file Stream // the file the line goes to
	}{
		{Line{Time: t0, Stream: Stdout, Text: []byte("hello")}, Stdout},
		{Line{Time: t0, Stream: Stderr, Text: []byte("oops")}, Stderr},
		{Line{Time: t0, Stream: System, Text: []byte("started: pid 42")}, Stdout},
		{Line{Time: t0, Stream: Stdout, Text: []byte("long"), Truncated: true}, Stdout},
	}
	for _, stamps := range []bool{true, false} {
		for _, c := range lines {
			src := Source{Instance: "api:1", Stream: c.file, Timestamps: stamps}
			want := src.parse(string(appendLine(nil, c.l, stamps)))
			got := RecordOf("api:1", c.l, stamps)
			if !got.Time.Equal(want.Time) || got.Instance != want.Instance || got.Stream != want.Stream ||
				got.Text != want.Text || got.Raw != want.Raw {
				t.Errorf("stamps %v, %q:\ngot  %+v\nwant %+v", stamps, c.l.Text, got, want)
			}
		}
	}
}
