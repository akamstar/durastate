package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/testutil/fixture"
)

// helperEnv makes the test binary act as a tiny supervisor (orphan test).
const helperEnv = "DSTATE_PROC_HELPER"

func TestMain(m *testing.M) {
	fixture.RunIfRequested()
	if os.Getenv(helperEnv) != "" {
		os.Exit(superviseHelper(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// superviseHelper starts a fixture with args and waits to be killed.
func superviseHelper(args []string) int {
	m, err := NewManager()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	env := append(os.Environ(), fixture.Env())
	if _, err := m.Start(Spec{Args: fixture.Command(args...), Env: env}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	time.Sleep(time.Hour)
	return 0
}

func newManager(t *testing.T) Manager {
	t.Helper()
	m, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func fixtureEnv() []string { return append(os.Environ(), fixture.Env()) }

// startFixture starts a fixture and returns it with its journal path. The
// tree is killed at the end of the test.
func startFixture(t *testing.T, spec Spec, args ...string) (Process, string) {
	t.Helper()
	journal := filepath.Join(t.TempDir(), "journal")
	spec.Args = fixture.Command(append([]string{"-journal", journal}, args...)...)
	if spec.Env == nil {
		spec.Env = fixtureEnv()
	}
	p, err := newManager(t).Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = p.Kill()
		_ = p.Close()
	})
	return p, journal
}

func waitEvents(t *testing.T, journal, event string, n int) []fixture.Entry {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		entries, err := fixture.ReadJournal(journal)
		if err != nil {
			t.Fatal(err)
		}
		if got := fixture.Filter(entries, event); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d %q events, want %d: %+v", len(fixture.Filter(entries, event)), event, n, entries)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitDone(t *testing.T, p Process) {
	t.Helper()
	select {
	case <-p.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("process did not exit")
	}
}

func waitTree(t *testing.T, p Process) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := p.WaitTree(ctx); err != nil {
		t.Fatalf("WaitTree: %v", err)
	}
}

// waitDead fails unless every pid is gone before the timeout.
func waitDead(t *testing.T, pids []int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var left []int
		for _, pid := range pids {
			if alive(pid) {
				left = append(left, pid)
			}
		}
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("survivors: %v", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStartExitCode(t *testing.T) {
	p, _ := startFixture(t, Spec{}, "-exit-after", "10ms", "-code", "7")
	if p.PID() <= 0 {
		t.Fatalf("PID = %d", p.PID())
	}
	waitDone(t, p)
	if st := p.ExitStatus(); st.Code != 7 || st.Signal != "" {
		t.Fatalf("exit = %+v", st)
	}
	waitTree(t, p)
}

func TestStartErrors(t *testing.T) {
	m := newManager(t)
	if _, err := m.Start(Spec{}); err == nil {
		t.Error("empty command accepted")
	}
	_, err := m.Start(Spec{Args: []string{"dstate-missing-command"}, Env: os.Environ()})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("missing command: %v", err)
	}
	_, err = m.Start(Spec{Args: fixture.Command(), Env: fixtureEnv(), Dir: filepath.Join(t.TempDir(), "missing")})
	if err == nil {
		t.Error("missing working directory accepted")
	}
}

func TestOutputEnvAndDir(t *testing.T) {
	var out, errb syncBuffer
	dir := t.TempDir()
	env := Environ(true, map[string]string{"DSTATE_PROC_VAR": "value with spaces", fixture.EnvVar: "1"})
	p, _ := startFixture(t, Spec{Dir: dir, Env: env, Stdout: &out, Stderr: &errb},
		"-print-cwd", "-print-env", "-stderr", "to stderr", "-exit-after", "1ms")
	waitTree(t, p)
	waitFor(t, func() bool { return strings.Contains(errb.String(), "to stderr\n") })
	waitFor(t, func() bool { return strings.Contains(out.String(), "DSTATE_PROC_VAR=value with spaces\n") })
	// macOS reports /private/var for the /var symlink, so accept the resolved path too.
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cwd="+dir+"\n") && !strings.Contains(out.String(), "cwd="+real+"\n") {
		t.Errorf("stdout misses the working directory %s: %q", dir, out.String())
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestKillTree(t *testing.T) {
	p, journal := startFixture(t, Spec{}, "-children", "2", "-depth", "2")
	pids := fixture.PIDs(waitEvents(t, journal, "start", 7))
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	waitTree(t, p)
	waitDead(t, pids)
	if len(fixture.Filter(waitEvents(t, journal, "start", 7), "exit")) != 0 {
		t.Error("a killed process logged a clean exit")
	}
}

func TestCloseKillsTree(t *testing.T) {
	p, journal := startFixture(t, Spec{}, "-children", "1", "-depth", "1")
	pids := fixture.PIDs(waitEvents(t, journal, "start", 2))
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	waitDead(t, pids)
	waitDone(t, p)
	if err := p.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestGracefulSignal(t *testing.T) {
	p, journal := startFixture(t, Spec{}, "-on-signal", "graceful:200ms", "-children", "1", "-depth", "1")
	waitEvents(t, journal, "start", 2)
	if err := p.Signal(gracefulSignal); err != nil {
		t.Fatal(err)
	}
	waitTree(t, p)
	if st := p.ExitStatus(); st.Code != 0 {
		t.Errorf("exit = %+v", st)
	}
	waitEvents(t, journal, "graceful-done", 2) // the child got it too
}

func TestIgnoredSignalThenKill(t *testing.T) {
	p, journal := startFixture(t, Spec{}, "-on-signal", "ignore")
	waitEvents(t, journal, "start", 1)
	if err := p.Signal(gracefulSignal); err != nil {
		t.Fatal(err)
	}
	waitEvents(t, journal, "signal", 1)
	select {
	case <-p.Done():
		t.Fatal("exited on an ignored signal")
	case <-time.After(200 * time.Millisecond):
	}
	if err := p.Signal(config.SignalKill); err != nil {
		t.Fatal(err)
	}
	waitTree(t, p)
}

func TestSignalNone(t *testing.T) {
	p, _ := startFixture(t, Spec{})
	if err := p.Signal(config.SignalNone); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
		t.Fatal("exited on SignalNone")
	case <-time.After(100 * time.Millisecond):
	}
	if err := p.Signal(unsupportedSignal); err == nil {
		t.Errorf("signal %q accepted", unsupportedSignal)
	}
}

func TestWaitTreeWaitsForDescendants(t *testing.T) {
	// The root exits at once, its child lives for 1s more.
	p, journal := startFixture(t, Spec{}, "-exit-after", "50ms", "-children", "1", "-depth", "1", "-sleep", "1s")
	start := time.Now()
	waitDone(t, p)
	waitTree(t, p)
	if d := time.Since(start); d < 700*time.Millisecond {
		t.Errorf("WaitTree returned after %v, before the child exited", d)
	}
	waitEvents(t, journal, "exit", 2)
}

func TestWaitTreeContext(t *testing.T) {
	p, _ := startFixture(t, Spec{})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := p.WaitTree(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitTree = %v", err)
	}
}

func TestOutputAfterMainExit(t *testing.T) {
	// Output of a descendant is still captured once the main process is gone.
	var out syncBuffer
	line := "from-the-shell"
	p, err := newManager(t).Start(Spec{Args: []string{sleepThenEcho(line)}, Shell: true, Env: os.Environ(), Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	waitTree(t, p)
	waitFor(t, func() bool { return strings.Contains(out.String(), line) })
}

func TestDaemonDeathKillsTree(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("no parent death signal on macOS")
	}
	journal := filepath.Join(t.TempDir(), "journal")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(exe, "-journal", journal, "-children", "2", "-depth", "1")
	helper.Env = append(os.Environ(), helperEnv+"=1")
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	starts := waitEvents(t, journal, "start", 3)
	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait()

	expected := fixture.PIDs(starts)
	if runtime.GOOS == "linux" {
		// Pdeathsig only covers the group leader.
		expected = nil
		for _, e := range starts {
			if e.Name == "root" {
				expected = append(expected, e.PID)
			} else {
				defer killPID(e.PID)
			}
		}
	}
	waitDead(t, expected)
}
