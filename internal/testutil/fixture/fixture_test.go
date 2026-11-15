package fixture

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	RunIfRequested()
	os.Exit(m.Run())
}

func run(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = Main(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestExitAfter(t *testing.T) {
	code, _, _ := run(t, "-exit-after", "10ms", "-code", "7")
	if code != 7 {
		t.Fatalf("code = %d, want 7", code)
	}
}

func TestSleepElapsed(t *testing.T) {
	if code, _, _ := run(t, "-sleep", "10ms"); code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
}

func TestOutput(t *testing.T) {
	t.Setenv("DSTATE_TEST_VAR", "hello")
	_, out, errb := run(t, "-sleep", "1ms", "-stdout", "to out", "-stderr", "to err", "-print-env")
	if !strings.HasPrefix(out, "to out\n") {
		t.Errorf("stdout = %q", out)
	}
	if !strings.Contains(out, "DSTATE_TEST_VAR=hello\n") {
		t.Errorf("stdout misses the environment: %q", out)
	}
	if errb != "to err\n" {
		t.Errorf("stderr = %q", errb)
	}
	wd, _ := os.Getwd()
	if _, out, _ := run(t, "-sleep", "1ms", "-print-cwd"); out != "cwd="+wd+"\n" {
		t.Errorf("print-cwd = %q", out)
	}
}

func TestInvalidArgs(t *testing.T) {
	for _, args := range [][]string{{"-nope"}, {"-on-signal", "graceful:x"}, {"-on-signal", "what"}} {
		if code, _, _ := run(t, args...); code != 2 {
			t.Errorf("%v: code = %d, want 2", args, code)
		}
	}
}

func TestJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	run(t, "-name", "x", "-exit-after", "1ms", "-code", "3", "-journal", path)
	entries, err := ReadJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	start, exit := entries[0], entries[1]
	if start.Event != "start" || start.Name != "x" || start.PID != os.Getpid() || start.Fields["depth"] != "0" {
		t.Errorf("start = %+v", start)
	}
	if exit.Event != "exit" || exit.Fields["code"] != "3" {
		t.Errorf("exit = %+v", exit)
	}
	if got := PIDs(entries); len(got) != 1 || got[0] != os.Getpid() {
		t.Errorf("PIDs = %v", got)
	}
}

func TestReadJournalMissing(t *testing.T) {
	entries, err := ReadJournal(filepath.Join(t.TempDir(), "none"))
	if err != nil || entries != nil {
		t.Fatalf("got %v, %v", entries, err)
	}
}

func TestHeartbeat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hb")
	run(t, "-sleep", "300ms", "-heartbeat", path)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := time.Parse(time.RFC3339Nano, string(b)); err != nil {
		t.Fatalf("heartbeat = %q: %v", b, err)
	}
}

// start runs a fixture as a real subprocess.
func start(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	argv := Command(args...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), Env())
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func waitEvents(t *testing.T, path, event string, n int) []Entry {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		entries, err := ReadJournal(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := Filter(entries, event); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d %q events, want %d: %+v", len(Filter(entries, event)), event, n, entries)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSubprocessExitCode(t *testing.T) {
	cmd := start(t, "-exit-after", "1ms", "-code", "5")
	err := cmd.Wait()
	if cmd.ProcessState.ExitCode() != 5 {
		t.Fatalf("exit code = %d (%v)", cmd.ProcessState.ExitCode(), err)
	}
}

func TestTree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	cmd := start(t, "-children", "2", "-depth", "2", "-sleep", "2s", "-journal", path)
	_ = cmd.Wait()
	starts := waitEvents(t, path, "start", 7) // 1 + 2 + 4
	waitEvents(t, path, "exit", 7)
	names := map[string]bool{}
	for _, e := range starts {
		names[e.Name] = true
	}
	for _, n := range []string{"root", "root.1", "root.2", "root.1.1", "root.2.2"} {
		if !names[n] {
			t.Errorf("missing %s in %v", n, names)
		}
	}
}

func TestGracefulSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("CTRL_BREAK delivery is tested in internal/proc")
	}
	path := filepath.Join(t.TempDir(), "journal")
	cmd := start(t, "-on-signal", "graceful:50ms", "-journal", path)
	waitEvents(t, path, "start", 1)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if cmd.ProcessState.ExitCode() != 0 {
		t.Fatalf("exit code = %d", cmd.ProcessState.ExitCode())
	}
	sig := waitEvents(t, path, "signal", 1)[0]
	if sig.Fields["action"] != "graceful" || sig.Fields["sig"] != "terminated" {
		t.Errorf("signal = %+v", sig)
	}
	waitEvents(t, path, "graceful-done", 1)
}

func TestIgnoreSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("CTRL_BREAK delivery is tested in internal/proc")
	}
	path := filepath.Join(t.TempDir(), "journal")
	cmd := start(t, "-on-signal", "ignore", "-journal", path)
	waitEvents(t, path, "start", 1)
	_ = cmd.Process.Signal(syscall.SIGTERM)
	waitEvents(t, path, "signal", 1)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if n := len(Filter(mustRead(t, path), "exit")); n != 0 {
		t.Fatalf("fixture exited on an ignored signal")
	}
}

func mustRead(t *testing.T, path string) []Entry {
	t.Helper()
	e, err := ReadJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	return e
}
