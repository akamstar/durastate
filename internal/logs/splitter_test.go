package logs

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 22, 18, 30, 1, 123e6, time.UTC)

func collect(stream Stream) (*splitter, *[]Line) {
	var lines []Line
	s := newSplitter(stream, func() time.Time { return t0 }, func(l Line) { lines = append(lines, l) })
	return s, &lines
}

func texts(lines []Line) []string {
	var out []string
	for _, l := range lines {
		out = append(out, string(l.Text))
	}
	return out
}

func TestSplitterLines(t *testing.T) {
	s, lines := collect(Stderr)
	for _, w := range []string{"hel", "lo\r\nwor", "ld\n\n", "a\nb\nc", "d\n"} {
		if n, err := s.Write([]byte(w)); n != len(w) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", w, n, err)
		}
	}
	want := []string{"hello", "world", "", "a", "b", "cd"}
	if got := texts(*lines); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
	for _, l := range *lines {
		if l.Stream != Stderr || !l.Time.Equal(t0) || l.Truncated {
			t.Fatalf("line %+v", l)
		}
	}
}

func TestSplitterCopiesInput(t *testing.T) {
	s, lines := collect(Stdout)
	buf := []byte("first\nsec")
	_, _ = s.Write(buf)
	copy(buf, "XXXXXXXXX")
	_, _ = s.Write([]byte("ond\n"))
	if got := texts(*lines); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("reused buffer corrupted lines: %q", got)
	}
}

func TestSplitterTruncates(t *testing.T) {
	s, lines := collect(Stdout)
	long := strings.Repeat("x", MaxLine+100)
	// The long line arrives in pieces, the cut falls inside the second one.
	_, _ = s.Write([]byte(long[:1000]))
	_, _ = s.Write([]byte(long[1000 : MaxLine+50]))
	_, _ = s.Write([]byte(long[MaxLine+50:] + "\nnext\n"))
	got := *lines
	if len(got) != 2 {
		t.Fatalf("%d lines", len(got))
	}
	if !got[0].Truncated || len(got[0].Text) != MaxLine {
		t.Errorf("first line: truncated=%v, %d bytes", got[0].Truncated, len(got[0].Text))
	}
	if got[1].Truncated || string(got[1].Text) != "next" {
		t.Errorf("second line %+v", got[1])
	}
}

func TestSplitterExactMaxLine(t *testing.T) {
	s, lines := collect(Stdout)
	_, _ = s.Write([]byte(strings.Repeat("y", MaxLine) + "\n"))
	if got := *lines; len(got) != 1 || got[0].Truncated || len(got[0].Text) != MaxLine {
		t.Fatalf("a line of exactly MaxLine bytes must be kept whole: %d lines", len(got))
	}
}

func TestSplitterClose(t *testing.T) {
	s, lines := collect(Stdout)
	_, _ = s.Write([]byte("done\nPassword: "))
	_ = s.Close()
	_ = s.Close()
	if got := texts(*lines); len(got) != 2 || got[1] != "Password: " {
		t.Fatalf("got %q", got)
	}

	// The end of a truncated line is not emitted again on Close.
	s, lines = collect(Stdout)
	_, _ = s.Write(bytes.Repeat([]byte("z"), MaxLine+10))
	_ = s.Close()
	if got := *lines; len(got) != 1 || !got[0].Truncated {
		t.Fatalf("got %d lines", len(got))
	}
}

func TestStreamString(t *testing.T) {
	if Stdout.String() != "stdout" || Stderr.String() != "stderr" || System.String() != "system" {
		t.Fatal("stream names")
	}
}
