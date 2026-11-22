package logs

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/clock"
	"github.com/akamstar/durastate/internal/proc"
	"github.com/akamstar/durastate/internal/testutil/fixture"
)

// flood runs a fixture writing at rate for d, with its stdout sent to out,
// and returns the lines it wrote and its longest blocked write.
func flood(t *testing.T, rate, d string, out io.Writer) (lines int, maxBlock time.Duration) {
	t.Helper()
	journal := filepath.Join(t.TempDir(), "journal")
	mgr, err := proc.NewManager()
	if err != nil {
		t.Fatal(err)
	}
	p, err := mgr.Start(proc.Spec{
		Args:   fixture.Command("-spam", rate, "-line-size", "100", "-exit-after", d, "-journal", journal),
		Env:    append(os.Environ(), fixture.Env()),
		Stdout: out,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := p.WaitTree(ctx); err != nil {
		t.Fatal(err)
	}
	p.ExitStatus() // waits for the output to be fully read
	entries, err := fixture.ReadJournal(journal)
	if err != nil {
		t.Fatal(err)
	}
	done := fixture.Filter(entries, "spam-done")
	if len(done) != 1 {
		t.Fatalf("journal %+v", entries)
	}
	lines, _ = strconv.Atoi(done[0].Fields["lines"])
	ms, _ := strconv.Atoi(done[0].Fields["max-block-ms"])
	return lines, time.Duration(ms) * time.Millisecond
}

// countSource returns the spam lines found in a log file and its archives,
// and the lines reported as dropped by markers.
func countSource(t *testing.T, src Source) (found, dropped int) {
	t.Helper()
	recs, err := Read([]Source{src}, Query{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if fixture.SpamSeq(r.Text) >= 0 {
			found++
		} else if n, ok := strings.CutSuffix(r.Text, " lines dropped (log writer too slow)"); ok {
			v, _ := strconv.Atoi(strings.TrimPrefix(n, "[dstate] "))
			dropped += v
		}
	}
	return found, dropped
}

// TestThroughput replays PoC experiment E6: 20 MB/s for 5 s to a real
// disk. The child must never block more than 100 ms, memory must stay
// bounded, and losses (always reported) must stay under 0.1 %.
func TestThroughput(t *testing.T) {
	if testing.Short() {
		t.Skip("5 s throughput test")
	}
	dir := t.TempDir()
	w := &warnings{}
	m := NewManager(Options{Dir: dir, Clock: clock.Real(), Warn: func(inst, msg string, err error) { w.add(msg, err) }})
	stdout, _ := m.Output("spam:1")
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	lines, block := flood(t, "20MB", "5s", stdout)
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	m.Close()

	found, dropped := countSource(t, Source{Path: filepath.Join(dir, "spam", "1.out.log"), Timestamps: true})
	if len(listArchives(filepath.Join(dir, "spam"), "1.out")) == 0 {
		t.Error("no rotation: the test does not cover it")
	}
	if msgs := w.all(); len(msgs) != 0 {
		t.Errorf("warnings %q", msgs)
	}
	t.Logf("%d lines written, %d in the files, %d reported dropped, longest write %s, heap %d MB",
		lines, found, dropped, block, after.HeapInuse>>20)
	if found+dropped != lines {
		t.Errorf("%d lines written, %d found + %d reported dropped", lines, found, dropped)
	}
	if loss := float64(dropped) / float64(lines); loss > 0.001 && !raceEnabled {
		t.Errorf("%.2f %% lines dropped", loss*100)
	}
	if block > 100*time.Millisecond {
		t.Errorf("a write blocked %s", block)
	}
	if after.HeapInuse > before.HeapInuse+64<<20 {
		t.Errorf("heap grew from %d MB to %d MB", before.HeapInuse>>20, after.HeapInuse>>20)
	}
}

// slowFile sleeps on each write, like a very slow disk.
type slowFile struct{ io.WriteCloser }

func (s slowFile) Write(p []byte) (int, error) {
	time.Sleep(5 * time.Millisecond)
	return s.WriteCloser.Write(p)
}

// TestSlowDisk checks that a disk much slower than the output never
// blocks the child: lines are dropped, counted and reported.
func TestSlowDisk(t *testing.T) {
	if testing.Short() {
		t.Skip("2 s throughput test")
	}
	path := filepath.Join(t.TempDir(), "1.out.log")
	r, err := openRotator(path, Limits{MaxSize: 1 << 30}, clock.Real(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := newSink(slowFile{r}, true, time.Now, nil)
	sp := newSplitter(Stdout, time.Now, s.push)
	lines, block := flood(t, "20MB", "2s", sp)
	s.close()

	found, dropped := countSource(t, Source{Path: path, Timestamps: true})
	t.Logf("%d lines written, %d in the file, %d reported dropped, longest write %s", lines, found, dropped, block)
	if found+dropped != lines {
		t.Errorf("%d lines written, %d found + %d reported dropped", lines, found, dropped)
	}
	if dropped == 0 {
		t.Error("no line dropped: the disk was not slow enough to test anything")
	}
	if block > 100*time.Millisecond {
		t.Errorf("a write blocked %s", block)
	}
}
