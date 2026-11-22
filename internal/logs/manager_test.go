package logs

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/events"
)

func newTestManager(t *testing.T) (*Manager, string, *warnings) {
	t.Helper()
	dir := t.TempDir()
	w := &warnings{}
	m := NewManager(Options{Dir: dir, Warn: func(inst, msg string, err error) { w.add(inst+": "+msg, err) }})
	t.Cleanup(m.Close)
	return m, dir, w
}

func configWith(name string, l config.Logs) *config.Config {
	return &config.Config{Services: []*config.Service{{Name: name, Logs: l}}}
}

func plainLogs() config.Logs {
	return config.Logs{MaxSize: 1 << 20, MaxFiles: 3}
}

func put(t *testing.T, w io.Writer, s string) {
	t.Helper()
	if _, err := io.WriteString(w, s); err != nil {
		t.Fatal(err)
	}
}

func fileContent(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// waitFile waits until path contains want.
func waitFile(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s misses %q: %q", path, want, b)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestManagerFiles(t *testing.T) {
	m, dir, _ := newTestManager(t)
	m.Configure(configWith("api", plainLogs()))
	out, errw := m.Output("api:1")
	put(t, out, "hello\nworld\n")
	put(t, errw, "oops\n")
	_ = out.(io.Closer).Close()
	_ = errw.(io.Closer).Close()
	m.Close()
	if got := fileContent(t, filepath.Join(dir, "api", "1.out.log")); got != "hello\nworld\n" {
		t.Errorf("stdout file %q", got)
	}
	if got := fileContent(t, filepath.Join(dir, "api", "1.err.log")); got != "oops\n" {
		t.Errorf("stderr file %q", got)
	}
}

func TestManagerDefaultsWithTimestamps(t *testing.T) {
	m, dir, _ := newTestManager(t) // no Configure: defaults, timestamps on
	out, _ := m.Output("web:2")
	put(t, out, "hi\n")
	m.Close()
	got := fileContent(t, filepath.Join(dir, "web", "2.out.log"))
	if !strings.HasSuffix(got, " hi\n") || len(got) < len("2026-11-22T18:30:01.123Z hi\n") {
		t.Fatalf("got %q", got)
	}
	if _, err := time.Parse(timeLayout, strings.Fields(got)[0]); err != nil {
		t.Fatalf("timestamp: %v", err)
	}
}

func TestManagerMergeStderr(t *testing.T) {
	m, dir, _ := newTestManager(t)
	l := plainLogs()
	l.MergeStderr = true
	m.Configure(configWith("api", l))
	out, errw := m.Output("api:1")
	put(t, out, "one\n")
	put(t, errw, "two\n")
	m.Close()
	got := fileContent(t, filepath.Join(dir, "api", "1.log"))
	if !strings.Contains(got, "one\n") || !strings.Contains(got, "two\n") {
		t.Fatalf("merged file %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "api", "1.out.log")); err == nil {
		t.Fatal("separate file created")
	}
}

func TestManagerConfigureHot(t *testing.T) {
	m, dir, w := newTestManager(t)
	m.Configure(configWith("api", plainLogs()))
	out, errw := m.Output("api:1")
	put(t, out, "before\n")
	l := plainLogs()
	l.MergeStderr = true
	m.Configure(configWith("api", l)) // switch to one file, same process
	put(t, out, "after out\n")
	put(t, errw, "after err\n")
	waitFile(t, filepath.Join(dir, "api", "1.log"), "after err\n")
	l.MaxSize = 1 // rotate at each write from now on
	l.Timestamps = true
	m.Configure(configWith("api", l))
	put(t, out, "stamped\n")
	m.Close()
	if got := fileContent(t, filepath.Join(dir, "api", "1.out.log")); got != "before\n" {
		t.Errorf("old file %q", got)
	}
	merged := filepath.Join(dir, "api", "1.log")
	if got := fileContent(t, merged); !strings.HasSuffix(got, " stamped\n") {
		t.Errorf("merged file %q", got)
	}
	if a := listArchives(filepath.Join(dir, "api"), "1"); len(a) != 1 || fileContent(t, a[0].path) != "after out\nafter err\n" {
		t.Errorf("archives %+v, files %v, warnings %q", a, names(t, filepath.Join(dir, "api")), w.all())
	}
}

func TestManagerNewSplitterPerStart(t *testing.T) {
	m, dir, _ := newTestManager(t)
	m.Configure(configWith("api", plainLogs()))
	out, _ := m.Output("api:1")
	put(t, out, "partial from a process that crashed")
	_ = out.(io.Closer).Close()
	out2, _ := m.Output("api:1")
	put(t, out2, "fresh\n")
	m.Close()
	want := "partial from a process that crashed\nfresh\n"
	if got := fileContent(t, filepath.Join(dir, "api", "1.out.log")); got != want {
		t.Fatalf("got %q", got)
	}
}

func TestManagerTailAndSubscribe(t *testing.T) {
	m, _, _ := newTestManager(t)
	m.Configure(configWith("api", plainLogs()))
	sub := m.Subscribe(Filter{Service: "api"}, 10)
	other := m.Subscribe(Filter{Instance: "web:1"}, 10)
	out, errw := m.Output("api:1")
	put(t, out, "a\n")
	put(t, errw, "b\n")
	if got := texts(m.Tail("api:1", 0, nil)); strings.Join(got, ",") != "a,b" {
		t.Fatalf("tail %v", got)
	}
	if got := m.Tail("api:9", 0, nil); got != nil {
		t.Fatalf("unknown instance: %v", got)
	}
	e := <-sub.C()
	if e.Instance != "api:1" || string(e.Text) != "a" || e.Stream != Stdout {
		t.Fatalf("entry %+v", e)
	}
	if e := <-sub.C(); e.Stream != Stderr {
		t.Fatalf("entry %+v", e)
	}
	if len(other.C()) != 0 {
		t.Fatal("filter ignored")
	}
	m.Close()
	if _, ok := <-sub.C(); ok {
		t.Fatal("subscription open after Close")
	}
}

func TestManagerRemove(t *testing.T) {
	m, dir, _ := newTestManager(t)
	m.Configure(configWith("api", plainLogs()))
	out, _ := m.Output("api:2")
	put(t, out, "last words\n")
	m.Remove("api:2")
	m.Remove("api:2")
	if got := fileContent(t, filepath.Join(dir, "api", "2.out.log")); got != "last words\n" {
		t.Fatalf("got %q", got)
	}
	if m.Tail("api:2", 0, nil) != nil {
		t.Fatal("lines kept after Remove")
	}
	put(t, out, "late\n") // a process still writing: no panic, not saved
}

func TestManagerClosed(t *testing.T) {
	m, _, _ := newTestManager(t)
	m.Close()
	m.Close()
	out, errw := m.Output("api:1")
	if out != io.Discard || errw != io.Discard {
		t.Fatal("writers after Close")
	}
	m.Watch(events.NewBus()) // no goroutine left behind
}

func TestManagerOpenFailure(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w := &warnings{}
	m := NewManager(Options{Dir: file, Warn: func(inst, msg string, err error) { w.add(inst+": "+msg, err) }})
	defer m.Close()
	out, _ := m.Output("api:1")
	put(t, out, "kept in memory\n")
	if got := texts(m.Tail("api:1", 0, nil)); len(got) != 1 {
		t.Fatalf("tail %v", got)
	}
	if msgs := w.all(); len(msgs) != 2 || !strings.HasPrefix(msgs[0], "api:1: cannot open log file") {
		t.Fatalf("warnings %q", msgs)
	}
}

func TestManagerMarkers(t *testing.T) {
	m, dir, _ := newTestManager(t)
	m.Configure(configWith("api", plainLogs()))
	bus := events.NewBus()
	m.Watch(bus)
	out, _ := m.Output("api:1")
	code := 3
	bus.Publish(events.Event{Time: t0, Kind: events.Started, Instance: "api:1", Message: "pid 42"})
	bus.Publish(events.Event{Time: t0, Kind: events.Backoff, Instance: "api:1", Message: "1s"})
	bus.Publish(events.Event{Time: t0, Kind: events.Crashed, Instance: "api:1", ExitCode: &code, Message: "exit code 3"})
	bus.Publish(events.Event{Time: t0, Kind: events.Stopped, Instance: "api:1"})
	bus.Publish(events.Event{Time: t0, Kind: events.Started, Instance: "web:1"}) // unknown: ignored
	bus.Publish(events.Event{Time: t0, Kind: events.DaemonStarted})
	deadline := time.Now().Add(5 * time.Second)
	for len(m.Tail("api:1", 0, nil)) < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("markers: %v", texts(m.Tail("api:1", 0, nil)))
		}
		time.Sleep(5 * time.Millisecond)
	}
	put(t, out, "output\n")
	m.Close()
	want := "[dstate] started: pid 42\n[dstate] crashed: exit code 3\n[dstate] stopped\noutput\n"
	if got := fileContent(t, filepath.Join(dir, "api", "1.out.log")); got != want {
		t.Fatalf("got %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "web")); err == nil {
		t.Fatal("marker created an unknown instance")
	}
}
