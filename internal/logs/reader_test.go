package logs

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/clock/fakeclock"
)

func stamp(t time.Time, text string) string { return t.Local().Format(timeLayout) + " " + text }

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := ""
	if len(lines) > 0 {
		content = strings.Join(lines, "\n") + "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func textsOf(recs []Record) []string {
	var out []string
	for _, r := range recs {
		out = append(out, r.Text)
	}
	return out
}

func TestSources(t *testing.T) {
	dir := filepath.FromSlash("/logs")
	got := Sources(dir, "api:2", false, true, true, true)
	if len(got) != 2 || got[0].Path != filepath.Join(dir, "api", "2.out.log") || got[1].Stream != Stderr || !got[1].Timestamps {
		t.Fatalf("got %+v", got)
	}
	if got := Sources(dir, "api:2", false, true, false, true); len(got) != 1 || got[0].Stream != Stderr {
		t.Fatalf("stderr only: %+v", got)
	}
	if got := Sources(dir, "api:2", true, false, false, true); len(got) != 1 || got[0].Path != filepath.Join(dir, "api", "2.log") {
		t.Fatalf("merged: %+v", got)
	}
}

// history builds a current file and two archives (one gzipped) of 3 lines
// each, one minute apart: lines 1 to 9, oldest first.
func history(t *testing.T) (Source, time.Time) {
	t.Helper()
	dir := t.TempDir()
	src := Source{Instance: "api:1", Stream: Stdout, Path: filepath.Join(dir, "api", "1.out.log"), Timestamps: true}
	base := time.Date(2026, 11, 22, 10, 0, 0, 0, time.Local)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * time.Minute) }
	var files [3][]string
	for i := 1; i <= 9; i++ {
		files[(i-1)/3] = append(files[(i-1)/3], stamp(at(i), fmt.Sprintf("line %d", i)))
	}
	old := filepath.Join(dir, "api", "1.out-"+at(3).Format(archiveLayout)+".log")
	writeLines(t, old, files[0]...)
	if err := compress(old, nil); err != nil {
		t.Fatal(err)
	}
	writeLines(t, filepath.Join(dir, "api", "1.out-"+at(6).Format(archiveLayout)+".log"), files[1]...)
	writeLines(t, src.Path, files[2]...)
	return src, base
}

func TestReadLast(t *testing.T) {
	src, base := history(t)
	recs, err := Read([]Source{src}, Query{Last: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := textsOf(recs); strings.Join(got, ",") != "line 8,line 9" {
		t.Fatalf("got %v", got)
	}
	if !recs[0].Time.Equal(base.Add(8*time.Minute)) || recs[0].Raw != stamp(base.Add(8*time.Minute), "line 8") {
		t.Fatalf("record %+v", recs[0])
	}
	// Across the plain and the gzipped archive.
	recs, _ = Read([]Source{src}, Query{Last: 8})
	if got := textsOf(recs); len(got) != 8 || got[0] != "line 2" || got[7] != "line 9" {
		t.Fatalf("got %v", got)
	}
	recs, _ = Read([]Source{src}, Query{})
	if len(recs) != 9 {
		t.Fatalf("all: %d records", len(recs))
	}
}

func TestReadSinceAndMatch(t *testing.T) {
	src, base := history(t)
	recs, err := Read([]Source{src}, Query{Since: base.Add(5 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if got := textsOf(recs); strings.Join(got, ",") != "line 5,line 6,line 7,line 8,line 9" {
		t.Fatalf("since: %v", got)
	}
	re := regexp.MustCompile(`line [13579]`)
	recs, _ = Read([]Source{src}, Query{Last: 3, Match: re.MatchString})
	if got := textsOf(recs); strings.Join(got, ",") != "line 5,line 7,line 9" {
		t.Fatalf("grep: %v", got)
	}
}

func TestReadMergesSources(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 11, 22, 10, 0, 0, 0, time.Local)
	a := Source{Instance: "api:1", Stream: Stdout, Path: filepath.Join(dir, "api", "1.out.log"), Timestamps: true}
	b := Source{Instance: "api:2", Stream: Stderr, Path: filepath.Join(dir, "api", "2.err.log"), Timestamps: true}
	writeLines(t, a.Path, stamp(base, "a1"), stamp(base.Add(2*time.Second), "a2"), stamp(base.Add(3*time.Second), "[dstate] stopped"))
	writeLines(t, b.Path, stamp(base.Add(time.Second), "b1"))
	recs, err := Read([]Source{a, b}, Query{Last: 3})
	if err != nil {
		t.Fatal(err)
	}
	if got := textsOf(recs); strings.Join(got, ",") != "b1,a2,[dstate] stopped" {
		t.Fatalf("got %v", got)
	}
	if recs[0].Instance != "api:2" || recs[0].Stream != Stderr || recs[2].Stream != System {
		t.Fatalf("records %+v", recs)
	}
}

func TestReadWithoutTimestamps(t *testing.T) {
	dir := t.TempDir()
	src := Source{Instance: "api:1", Path: filepath.Join(dir, "1.out.log")}
	writeLines(t, src.Path, "2026-11-22T10:00:00.000Z looks like a time", "plain")
	recs, err := Read([]Source{src}, Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || !recs[0].Time.IsZero() || recs[0].Text != recs[0].Raw {
		t.Fatalf("records %+v", recs)
	}
	// Timestamps expected but missing: the line is kept as is.
	src.Timestamps = true
	recs, _ = Read([]Source{src}, Query{})
	if recs[1].Text != "plain" || !recs[1].Time.IsZero() {
		t.Fatalf("record %+v", recs[1])
	}
}

func TestReadMissingAndExists(t *testing.T) {
	src := Source{Instance: "api:1", Path: filepath.Join(t.TempDir(), "api", "1.out.log")}
	if src.Exists() {
		t.Fatal("exists")
	}
	if recs, err := Read([]Source{src}, Query{}); err != nil || len(recs) != 0 {
		t.Fatalf("got %v, %v", recs, err)
	}
	h, _ := history(t)
	if !h.Exists() {
		t.Fatal("history does not exist")
	}
	_ = os.Remove(h.Path)
	if !h.Exists() {
		t.Fatal("archives alone must count")
	}
}

func TestReadBadGzip(t *testing.T) {
	dir := t.TempDir()
	src := Source{Instance: "api:1", Path: filepath.Join(dir, "1.out.log")}
	writeLines(t, filepath.Join(dir, "1.out-20261122T100000.000.log.gz"), "not gzip")
	if _, err := Read([]Source{src}, Query{}); err == nil {
		t.Fatal("no error on a corrupt archive")
	}
}

func TestFollower(t *testing.T) {
	clk := fakeclock.New(time.Now())
	dir := t.TempDir()
	path := filepath.Join(dir, "api", "1.out.log")
	src := Source{Instance: "api:1", Path: path}
	fl := Follow(src) // the file does not exist yet
	defer fl.Close()
	if got := fl.Poll(); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	r, err := openRotator(path, Limits{MaxSize: 20}, clk, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	write(t, r, "one\n")
	write(t, r, "tw")
	if got := textsOf(fl.Poll()); strings.Join(got, ",") != "one" {
		t.Fatalf("got %v", got)
	}
	write(t, r, "o\n")
	write(t, r, "three is long\n") // rotates: "one\ntwo\n" is archived
	write(t, r, "four\n")
	if got := textsOf(fl.Poll()); strings.Join(got, ",") != "two,three is long,four" {
		t.Fatalf("across rotation: %v", got)
	}
	if got := fl.Poll(); len(got) != 0 {
		t.Fatalf("repeated lines: %v", textsOf(got))
	}
}

func TestFollowerStartsAtEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "1.out.log")
	writeLines(t, path, "history")
	fl := Follow(Source{Instance: "api:1", Path: path})
	defer fl.Close()
	f, err := openAppend(path)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("new\n")
	_ = f.Close()
	if got := textsOf(fl.Poll()); strings.Join(got, ",") != "new" {
		t.Fatalf("got %v", got)
	}
	// Truncated in place: read again from the start.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	fl.Poll()
	writeLines(t, path, "after truncate")
	if got := textsOf(fl.Poll()); strings.Join(got, ",") != "after truncate" {
		t.Fatalf("got %v", got)
	}
}
