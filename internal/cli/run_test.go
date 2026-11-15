package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/paths"
	"github.com/akamstar/durastate/internal/testutil/fixture"
)

func TestMain(m *testing.M) {
	fixture.RunIfRequested()
	os.Exit(m.Run())
}

type runResult struct {
	stdout, stderr *syncBuffer
	sigs           chan os.Signal
	done           chan error
}

// startRun runs "dstate run" on a config made of fixture services, with a
// controllable interrupt channel.
func startRun(t *testing.T, yaml string) *runResult {
	t.Helper()
	t.Setenv(fixture.EnvVar, "1") // inherited by the services
	dir := t.TempDir()
	path := writeFile(t, dir, "dstate.yaml", yaml)
	r := &runResult{stdout: &syncBuffer{}, stderr: &syncBuffer{}, sigs: make(chan os.Signal, 2), done: make(chan error, 1)}
	a := &app{
		paths:   paths.Host(),
		signals: func() (<-chan os.Signal, func()) { return r.sigs, func() {} },
	}
	cmd := newRootCmd(a)
	cmd.SetOut(r.stdout)
	cmd.SetErr(r.stderr)
	cmd.SetArgs([]string{"run", "--config", path})
	go func() { r.done <- cmd.Execute() }()
	return r
}

func (r *runResult) waitOutput(t *testing.T, buf *syncBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(buf.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("output misses %q:\nstdout:\n%s\nstderr:\n%s", want, r.stdout, r.stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *runResult) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatalf("run did not return:\n%s", r.stderr)
		return nil
	}
}

// fixtureCommand renders a YAML flow list running the fixture with args.
func fixtureCommand(args ...string) string {
	parts := []string{}
	for _, a := range fixture.Command(args...) {
		parts = append(parts, "'"+strings.ReplaceAll(a, "'", "''")+"'")
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// waitJournal waits for n events in a fixture journal.
func waitJournal(t *testing.T, path, event string, n int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		entries, err := fixture.ReadJournal(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(fixture.Filter(entries, event)) >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d %q events in the journal, want %d: %+v", len(fixture.Filter(entries, event)), event, n, entries)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunSupervisesAndStops(t *testing.T) {
	journal := filepath.Join(t.TempDir(), "journal")
	r := startRun(t, `services:
  web:
    command: `+fixtureCommand("-stdout", "hello from web", "-stderr", "warn from web", "-on-signal", "graceful:100ms", "-journal", journal)+`
    replicas: 2
  flaky:
    command: `+fixtureCommand("-exit-after", "50ms", "-code", "3")+`
    backoff: {initial: 100ms}
  later:
    command: `+fixtureCommand()+`
    autostart: false
`)
	waitJournal(t, journal, "start", 2)
	r.waitOutput(t, r.stdout, "[web:1] hello from web")
	r.waitOutput(t, r.stdout, "[web:2] hello from web")
	r.waitOutput(t, r.stdout, "[web:1 stderr] warn from web")
	r.waitOutput(t, r.stderr, "msg=daemon_started")
	r.waitOutput(t, r.stderr, `level=WARN msg=crashed instance=flaky:1 detail="exit code 3`)
	r.waitOutput(t, r.stderr, "msg=backoff instance=flaky:1")

	r.sigs <- os.Interrupt
	if err := r.wait(t); err != nil {
		t.Fatalf("run: %v\n%s", err, r.stderr)
	}
	r.waitOutput(t, r.stderr, "instance=web:1 detail=\"stopped gracefully")
	r.waitOutput(t, r.stderr, "msg=daemon_stopped")
	if strings.Contains(r.stderr.String(), "later:1") {
		t.Error("a service without autostart was started")
	}
	entries, err := fixture.ReadJournal(journal)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(fixture.Filter(entries, "graceful-done")); n != 2 {
		t.Errorf("%d graceful stops in the journal, want 2", n)
	}
}

func TestRunSecondInterruptKills(t *testing.T) {
	journal := filepath.Join(t.TempDir(), "journal")
	r := startRun(t, `services:
  stubborn:
    command: `+fixtureCommand("-on-signal", "ignore", "-journal", journal)+`
    stop_timeout: 1h
`)
	waitJournal(t, journal, "start", 1) // the fixture handles signals from here
	r.sigs <- os.Interrupt
	r.waitOutput(t, r.stderr, "interrupt again to kill them")
	waitJournal(t, journal, "signal", 1)
	r.sigs <- os.Interrupt
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
	r.waitOutput(t, r.stderr, "msg=\"killing services\"")
	r.waitOutput(t, r.stderr, "instance=stubborn:1 detail=\"killed after")
}

func TestRunContextCancel(t *testing.T) {
	t.Setenv(fixture.EnvVar, "1")
	path := writeFile(t, t.TempDir(), "dstate.yaml", "services:\n  a:\n    command: "+fixtureCommand()+"\n")
	cfg, err := config.Load(path, config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var stderr syncBuffer
	a := &app{signals: func() (<-chan os.Signal, func()) { return nil, func() {} }}
	done := make(chan error, 1)
	go func() { done <- a.runDaemon(ctx, cfg, &syncBuffer{}, &stderr) }()
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(stderr.String(), "msg=started") {
		if time.Now().After(deadline) {
			t.Fatalf("not started:\n%s", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop on context cancel")
	}
}

func TestRunInvalidConfig(t *testing.T) {
	p := writeFile(t, t.TempDir(), "dstate.yaml", invalidSrc)
	r := runApp(t, nil, "run", "--config", p)
	if ExitCode(r.err) != ExitInvalidConfig || !strings.Contains(r.stderr, "invalid configuration") {
		t.Fatalf("err = %v, stderr = %q", r.err, r.stderr)
	}
}

func TestRunRejectsArgs(t *testing.T) {
	if r := runApp(t, nil, "run", "extra"); r.err == nil {
		t.Fatal("extra argument accepted")
	}
}
