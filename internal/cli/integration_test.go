package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/internal/paths"
	"github.com/akamstar/durastate/internal/testutil/ipctest"
	"github.com/akamstar/durastate/pkg/api"
)

// envCLIArgs makes the test binary run dstate with these arguments (a
// JSON list), so that a test can kill a real daemon process.
const envCLIArgs = "DSTATE_TEST_CLI_ARGS"

// runCLIIfRequested runs dstate and exits when the current process was
// started for it. Call it first in TestMain.
func runCLIIfRequested() {
	v := os.Getenv(envCLIArgs)
	if v == "" {
		return
	}
	_ = os.Unsetenv(envCLIArgs) // not inherited by the services
	var args []string
	if err := json.Unmarshal([]byte(v), &args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cmd := NewRootCmd(BuildInfo{})
	cmd.SetArgs(args)
	err := cmd.Execute()
	if err != nil && !Silent(err) {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	os.Exit(ExitCode(err))
}

// cliRun is a dstate command running in the background, as in another
// terminal.
type cliRun struct {
	name           string
	stdout, stderr *syncBuffer
	sigs           chan os.Signal
	done           chan error
}

func startCLI(args ...string) *cliRun {
	return startApp(&app{paths: paths.Host()}, args...)
}

// startApp runs a command of a in the background; c.sigs interrupts it.
func startApp(a *app, args ...string) *cliRun {
	c := &cliRun{name: strings.Join(args, " "), stdout: &syncBuffer{}, stderr: &syncBuffer{},
		sigs: make(chan os.Signal, 1), done: make(chan error, 1)}
	a.signals = func() (<-chan os.Signal, func()) { return c.sigs, func() {} }
	cmd := newRootCmd(a)
	cmd.SetOut(c.stdout)
	cmd.SetErr(c.stderr)
	cmd.SetArgs(args)
	go func() { c.done <- cmd.Execute() }()
	return c
}

func (c *cliRun) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-c.done:
		return err
	case <-time.After(60 * time.Second):
		t.Fatalf("%q did not return:\nstdout:\n%s\nstderr:\n%s", c.name, c.stdout, c.stderr)
		return nil
	}
}

func (c *cliRun) waitOutput(t *testing.T, want string, n int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for strings.Count(c.stdout.String(), want) < n {
		if time.Now().After(deadline) {
			t.Fatalf("%q printed %q %d times, want %d:\nstdout:\n%s\nstderr:\n%s",
				c.name, want, strings.Count(c.stdout.String(), want), n, c.stdout, c.stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// runCLI runs a dstate command to its end.
func runCLI(t *testing.T, args ...string) result {
	t.Helper()
	c := startCLI(args...)
	err := c.wait(t)
	return result{c.stdout.String(), c.stderr.String(), err}
}

// TestRunFollowFromCLI follows events and logs of "dstate run" from other
// commands until the daemon is shut down over IPC.
func TestRunFollowFromCLI(t *testing.T) {
	r := startRun(t, `services:
  api:
    command: `+fixtureCommand("-stdout", "hello from api", "-on-signal", "graceful:50ms")+`
    stop_timeout: 5s
  crashy:
    command: `+fixtureCommand("-exit-after", "50ms", "-code", "3")+`
    autostart: false
    restart: never
`, "--quiet")
	addr := os.Getenv(paths.EnvIPC)
	waitFile(t, filepath.Join(r.logDir, "api", "1.out.log"), "hello from api")

	// The history comes with the subscription: once daemon_started is
	// printed, no later event can be missed.
	events := startCLI("events", "-f", "-n", "0")
	events.waitOutput(t, "daemon_started", 1)
	// The first line comes from the files; the one of the restart can only
	// come from the daemon (no file is read after the history).
	follow := startCLI("logs", "api:1", "-f", "-n", "0", "--config", r.config, "--log-dir", r.logDir)
	follow.waitOutput(t, "hello from api", 1)
	if res := runCLI(t, "restart", "api"); res.err != nil {
		t.Fatalf("restart: %v", res.err)
	}
	follow.waitOutput(t, "hello from api", 2)

	if res := runCLI(t, "start", "crashy"); res.err != nil {
		t.Fatalf("start: %v", res.err)
	}
	events.waitOutput(t, "crashed crashy:1 exit code 3", 1)

	// Shut down as the daemon owner, hence admin.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := ipc.Dial(ctx, ipc.Dialer(addr), "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, api.MethodDaemonShutdown, nil, nil); err != nil {
		t.Fatalf("daemon.shutdown: %v", err)
	}
	_ = c.Close()
	if err := r.wait(t); err != nil {
		t.Fatalf("run: %v\n%s", err, r.stderr)
	}
	r.waitOutput(t, r.stderr, `instance=api:1 detail="stopped gracefully`)

	// Both followers end by themselves when the daemon stops.
	if err := events.wait(t); err != nil {
		t.Fatalf("events -f: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(events.stdout.String()), "\n")
	if last := lines[len(lines)-1]; !strings.Contains(last, "daemon_stopped") {
		t.Errorf("events -f did not end with daemon_stopped:\n%s", events.stdout)
	}
	if err := follow.wait(t); err != nil {
		t.Fatalf("logs -f: %v", err)
	}
	if !strings.Contains(follow.stderr.String(), "[dstate] the daemon stopped") {
		t.Errorf("logs -f did not follow through the daemon: %q", follow.stderr)
	}
}

// TestRunAfterDaemonKilled kills a daemon process: the next one starts on
// the same address (under Unix, it replaces the stale socket).
func TestRunAfterDaemonKilled(t *testing.T) {
	addr := ipctest.Address(t)
	dir := t.TempDir()
	// No service runs: a killed daemon leaves no orphan behind on macOS.
	yaml := "services:\n  web:\n    command: " + fixtureCommand() + "\n    autostart: false\n"
	cfg := writeFile(t, dir, "dstate.yaml", yaml)
	args, err := json.Marshal([]string{"run", "--config", cfg, "--log-dir", filepath.Join(dir, "logs"), "--quiet", "--ipc", addr})
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), envCLIArgs+"="+string(args))
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})

	deadline := time.Now().Add(20 * time.Second)
	for {
		res := runCLI(t, "status", "--ipc", addr)
		if res.err == nil && strings.Contains(res.stdout, "web:1") {
			break
		}
		select {
		case <-exited:
			t.Fatalf("the daemon exited:\n%s", &out)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the daemon never answered: %v\n%s", res.err, &out)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(20 * time.Second):
		t.Fatal("the killed daemon did not exit")
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Lstat(addr)
		if err != nil || fi.Mode()&os.ModeSocket == 0 {
			t.Fatalf("no stale socket left, the test proves nothing: %v", err)
		}
	}
	if res := runCLI(t, "status", "--ipc", addr); ExitCode(res.err) != ExitUnreachable {
		t.Fatalf("status with the daemon killed: exit %d, %v", ExitCode(res.err), res.err)
	}

	r := startRun(t, yaml, "--quiet", "--ipc", addr)
	r.waitOutput(t, r.stderr, "msg=daemon_started")
	if res := runCLI(t, "status", "--ipc", addr); res.err != nil || !strings.Contains(res.stdout, "web:1") {
		t.Errorf("status after the restart: %q, %v", res.stdout, res.err)
	}
	r.sigs <- os.Interrupt
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
}
