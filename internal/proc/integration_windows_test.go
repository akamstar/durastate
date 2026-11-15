package proc

import (
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/testutil/fixture"
)

const (
	gracefulSignal    = config.SignalCtrlBreak
	unsupportedSignal = config.SignalTerm
)

func alive(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	ev, _ := windows.WaitForSingleObject(h, 0)
	return ev == uint32(windows.WAIT_TIMEOUT)
}

func killPID(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

func sleepThenEcho(line string) string {
	return `start /b cmd /c "ping -n 2 127.0.0.1 >nul & echo ` + line + `"`
}

func TestShellWindows(t *testing.T) {
	tests := []struct {
		line, want string
		code       int
	}{
		{`echo one && echo two`, "one \r\ntwo\r\n", 0},
		{`echo "a b"`, "\"a b\"\r\n", 0},
		{`exit /b 3`, "", 3},
	}
	for _, tt := range tests {
		var out syncBuffer
		p, err := newManager(t).Start(Spec{Args: []string{tt.line}, Shell: true, Env: os.Environ(), Stdout: &out})
		if err != nil {
			t.Fatal(err)
		}
		waitTree(t, p)
		_ = p.Close()
		if p.ExitStatus().Code != tt.code {
			t.Errorf("%s: exit = %+v", tt.line, p.ExitStatus())
		}
		waitFor(t, func() bool { return out.String() == tt.want })
	}
}

// An intermediate cmd.exe may die at once on CTRL_BREAK (seen in the PoC)
// or wait for its child (seen here): either way, the tree is only done
// once the real worker finished its graceful stop (ADR 0003).
func TestTreeOutlivesIntermediate(t *testing.T) {
	exe := fixture.Command()[0]
	journal := t.TempDir() + `\journal`
	line := `"` + exe + `" -journal "` + journal + `" -on-signal graceful:700ms`
	p, err := newManager(t).Start(Spec{Args: []string{line}, Shell: true, Env: fixtureEnv()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	waitEvents(t, journal, "start", 1)
	start := time.Now()
	if err := p.Signal(config.SignalCtrlBreak); err != nil {
		t.Fatal(err)
	}
	waitTree(t, p)
	if d := time.Since(start); d < 600*time.Millisecond {
		t.Errorf("tree done after %v, before the worker finished", d)
	}
	waitEvents(t, journal, "graceful-done", 1)
}

func TestStatsWindows(t *testing.T) {
	p, journal := startFixture(t, Spec{}, "-children", "1", "-depth", "1")
	waitEvents(t, journal, "start", 2)
	s, err := p.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if s.Processes != 2 || s.Memory == 0 {
		t.Errorf("stats = %+v", s)
	}
	_ = p.Close()
	if _, err := p.Stats(); err == nil {
		t.Error("Stats after Close succeeded")
	}
}

func TestShellComSpecFromEnv(t *testing.T) {
	var out syncBuffer
	env := Environ(true, map[string]string{"ComSpec": os.Getenv("SystemRoot") + `\System32\cmd.exe`})
	p, err := newManager(t).Start(Spec{Args: []string{"echo %ComSpec%"}, Shell: true, Env: env, Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	waitTree(t, p)
	_ = p.Close()
	waitFor(t, func() bool { return strings.Contains(strings.ToLower(out.String()), `system32\cmd.exe`) })
}
