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
	"github.com/akamstar/durastate/internal/testutil/ipctest"
)

func TestMain(m *testing.M) {
	fixture.RunIfRequested()
	os.Exit(m.Run())
}

type runResult struct {
	logDir         string
	stdout, stderr *syncBuffer
	sigs           chan os.Signal
	done           chan error
}

// startRun runs "dstate run" on a config made of fixture services, with a
// controllable interrupt channel.
func startRun(t *testing.T, yaml string, args ...string) *runResult {
	t.Helper()
	t.Setenv(fixture.EnvVar, "1") // inherited by the services
	t.Setenv(paths.EnvIPC, ipctest.Address(t))
	dir := t.TempDir()
	path := writeFile(t, dir, "dstate.yaml", yaml)
	r := &runResult{logDir: filepath.Join(dir, "logs"), stdout: &syncBuffer{}, stderr: &syncBuffer{},
		sigs: make(chan os.Signal, 2), done: make(chan error, 1)}
	a := &app{
		paths:   paths.Host(),
		signals: func() (<-chan os.Signal, func()) { return r.sigs, func() {} },
	}
	cmd := newRootCmd(a)
	cmd.SetOut(r.stdout)
	cmd.SetErr(r.stderr)
	cmd.SetArgs(append([]string{"run", "--config", path, "--log-dir", r.logDir}, args...))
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

	out := readFile(t, filepath.Join(r.logDir, "web", "1.out.log"))
	if !strings.Contains(out, " hello from web\n") || !strings.Contains(out, "[dstate] started: pid ") {
		t.Errorf("web:1 log file:\n%s", out)
	}
	if errs := readFile(t, filepath.Join(r.logDir, "web", "2.err.log")); !strings.Contains(errs, " warn from web\n") {
		t.Errorf("web:2 stderr file:\n%s", errs)
	}
	dlog := readFile(t, filepath.Join(r.logDir, "dstate.log"))
	for _, want := range []string{`"msg":"daemon_started"`, `"msg":"crashed","instance":"flaky:1"`, `"msg":"daemon_stopped"`} {
		if !strings.Contains(dlog, want) {
			t.Errorf("dstate.log misses %s:\n%s", want, dlog)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunQuietAndLogLevel(t *testing.T) {
	r := startRun(t, `services:
  web:
    command: `+fixtureCommand("-stdout", "hello from web", "-exit-after", "50ms")+`
    restart: never
`, "--quiet", "--log-level", "warn")
	waitFile(t, filepath.Join(r.logDir, "web", "1.out.log"), "hello from web")
	r.sigs <- os.Interrupt
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.stdout.String(), "hello") {
		t.Errorf("--quiet printed the output: %q", r.stdout)
	}
	if strings.Contains(r.stderr.String(), "level=INFO") || strings.Contains(readFile(t, filepath.Join(r.logDir, "dstate.log")), `"level":"INFO"`) {
		t.Errorf("info records with --log-level warn:\n%s", r.stderr)
	}
}

func waitFile(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s misses %q: %q", path, want, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunLogOptionErrors(t *testing.T) {
	p := writeFile(t, t.TempDir(), "dstate.yaml", "services:\n  a:\n    command: x\n")
	if r := runApp(t, nil, "run", "--config", p, "--log-level", "loud"); r.err == nil || !strings.Contains(r.err.Error(), "invalid log level") {
		t.Errorf("bad level: %v", r.err)
	}
	if r := runApp(t, map[string]string{EnvLogLevel: "loud"}, "run", "--config", p, "--log-dir", t.TempDir()); r.err == nil || !strings.Contains(r.err.Error(), "invalid log level") {
		t.Errorf("bad level from the environment: %v", r.err)
	}
	file := writeFile(t, t.TempDir(), "file", "")
	if r := runApp(t, nil, "run", "--config", p, "--log-dir", filepath.Join(file, "logs")); r.err == nil || !strings.Contains(r.err.Error(), "--log-dir") {
		t.Errorf("unwritable log dir: %v", r.err)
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

// TestRunControlledFromCLI drives "dstate run" from other commands over
// the real transport, as a user does from a second terminal.
func TestRunControlledFromCLI(t *testing.T) {
	r := startRun(t, `services:
  web:
    command: `+fixtureCommand("-on-signal", "graceful:50ms")+`
    stop_timeout: 5s
`, "--quiet")
	cli := func(args ...string) result {
		t.Helper()
		a := &app{paths: paths.Host()}
		var out, errOut syncBuffer
		cmd := newRootCmd(a)
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return result{out.String(), errOut.String(), err}
	}
	waitStatus := func(want string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			res := cli("status")
			if res.err == nil && strings.Contains(res.stdout, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("status never showed %q: %q, %v\n%s", want, res.stdout, res.err, r.stderr)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitStatus("web:1     running")

	res := cli("stop", "web")
	if res.err != nil || !strings.HasPrefix(res.stdout, "web:1: stopped gracefully in ") {
		t.Fatalf("stop: %q, %v", res.stdout, res.err)
	}
	waitStatus("web:1     stopped")
	if res := cli("start", "web"); res.err != nil || res.stdout != "web: start requested\n" {
		t.Fatalf("start: %q, %v", res.stdout, res.err)
	}
	waitStatus("web:1     running")
	if res := cli("restart", "web", "--rolling"); res.err != nil {
		t.Fatalf("restart: %v", res.err)
	}
	res = cli("events", "-n", "0")
	for _, want := range []string{"daemon_started", "started web:1", "stopped web:1 stopped gracefully"} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("events miss %q:\n%s", want, res.stdout)
		}
	}
	if res := cli("stop", "nope"); ExitCode(res.err) != ExitError {
		t.Errorf("unknown service: exit %d, %v", ExitCode(res.err), res.err)
	}

	r.sigs <- os.Interrupt
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
	if res := cli("status"); ExitCode(res.err) != ExitUnreachable {
		t.Errorf("status after the daemon stopped: exit %d, %v", ExitCode(res.err), res.err)
	}
}

func TestRunSecondDaemonRefused(t *testing.T) {
	r := startRun(t, "services:\n  web:\n    command: "+fixtureCommand()+"\n", "--quiet")
	r.waitOutput(t, r.stderr, "msg=daemon_started")
	second := startRun(t, "services:\n  web:\n    command: "+fixtureCommand()+"\n", "--quiet", "--ipc", os.Getenv(paths.EnvIPC))
	err := second.wait(t)
	if err == nil || !strings.Contains(err.Error(), "another dstate daemon is already listening") || !strings.Contains(err.Error(), "--ipc") {
		t.Fatalf("second run: %v", err)
	}
	if strings.Contains(second.stderr.String(), "daemon_started") {
		t.Error("the refused daemon started")
	}
	r.sigs <- os.Interrupt
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
}

func TestRunContextCancel(t *testing.T) {
	t.Setenv(fixture.EnvVar, "1")
	// A short stop_timeout: a stop signal missed under load must not reach
	// the 30 s default, which this test would take for a hang.
	path := writeFile(t, t.TempDir(), "dstate.yaml",
		"services:\n  a:\n    command: "+fixtureCommand()+"\n    stop_timeout: 3s\n")
	cfg, err := config.Load(path, config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var stderr syncBuffer
	t.Setenv(paths.EnvIPC, ipctest.Address(t))
	a := &app{paths: paths.Host(), signals: func() (<-chan os.Signal, func()) { return nil, func() {} }}
	done := make(chan error, 1)
	go func() { done <- a.runDaemon(ctx, cfg, runOptions{logDir: t.TempDir()}, &syncBuffer{}, &stderr) }()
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
