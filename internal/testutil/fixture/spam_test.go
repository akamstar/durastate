package fixture

import (
	"bufio"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestSpam(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	code, out, _ := run(t, "-spam", "100KB", "-line-size", "50", "-exit-after", "100ms", "-partial", "tail", "-journal", path)
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	if !strings.HasSuffix(out, "\ntail") {
		t.Errorf("output does not end with the partial text: %q", out[max(0, len(out)-20):])
	}
	lines := strings.Split(strings.TrimSuffix(out, "tail"), "\n")
	lines = lines[:len(lines)-1]
	if len(lines) < 10 {
		t.Fatalf("%d lines", len(lines))
	}
	for i, l := range lines {
		if len(l) != 49 || SpamSeq(l) != i {
			t.Fatalf("line %d = %q", i, l)
		}
	}
	done := Filter(mustRead(t, path), "spam-done")
	if len(done) != 1 || done[0].Fields["lines"] != strconv.Itoa(len(lines)) || done[0].Fields["max-block-ms"] == "" {
		t.Fatalf("spam-done = %+v, %d lines", done, len(lines))
	}
}

// failWriter fails after n writes.
type failWriter struct{ n int }

func (w *failWriter) Write(p []byte) (int, error) {
	if w.n == 0 {
		return 0, errors.New("closed")
	}
	w.n--
	return len(p), nil
}

func TestSpamStopsOnWriteError(t *testing.T) {
	s := startSpam(&failWriter{n: 3}, 1<<20, 10)
	<-s.done
	if lines, _ := s.stop(); lines != 4 {
		t.Fatalf("lines = %d, want 4 (3 written and the failed one)", lines)
	}
}

func TestSpamInvalid(t *testing.T) {
	for _, args := range [][]string{{"-spam", "fast"}, {"-spam", "0"}, {"-spam", "1KB", "-line-size", "1"}} {
		if code, _, _ := run(t, args...); code != 2 {
			t.Errorf("%v: code = %d", args, code)
		}
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"512": 512, "2kb": 2048, "20MB": 20 << 20, "1GB": 1 << 30, "3B": 3} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("%s: %d, %v", in, got, err)
		}
	}
}

func TestSpamSeq(t *testing.T) {
	sc := bufio.NewScanner(strings.NewReader("2026-11-22T10:00:00.000Z spam 000042 xxx\nnoise\nspam x\n"))
	var got []int
	for sc.Scan() {
		got = append(got, SpamSeq(sc.Text()))
	}
	if len(got) != 3 || got[0] != 42 || got[1] != -1 || got[2] != -1 {
		t.Fatalf("got %v", got)
	}
}
