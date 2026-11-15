//go:build unix

package proc

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/akamstar/durastate/internal/config"
)

const (
	gracefulSignal    = config.SignalTerm
	unsupportedSignal = config.SignalCtrlBreak
)

// alive treats zombies as dead: they wait to be reaped by their parent.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true // no procfs (macOS)
	}
	// "pid (comm) S ...": the state follows the last ')'.
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i < 0 || i+2 >= len(s) || s[i+2] != 'Z'
}

func killPID(pid int) { _ = syscall.Kill(pid, syscall.SIGKILL) }

func sleepThenEcho(line string) string {
	return "(sleep 1; echo " + line + ") &"
}

func TestShellUnix(t *testing.T) {
	tests := []struct {
		line, want string
		code       int
	}{
		{`echo one && echo two`, "one\ntwo\n", 0},
		{`echo "a b"`, "a b\n", 0},
		{`exit 3`, "", 3},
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

func TestExitBySignal(t *testing.T) {
	p, journal := startFixture(t, Spec{})
	waitEvents(t, journal, "start", 1)
	if err := p.Signal(config.SignalTerm); err != nil {
		t.Fatal(err)
	}
	waitTree(t, p)
	if st := p.ExitStatus(); st.Code != -1 || st.Signal != "terminated" {
		t.Fatalf("exit = %+v", st)
	}
	// Signals to an empty group are not errors.
	if err := p.Signal(config.SignalInt); err != nil {
		t.Errorf("signal after exit: %v", err)
	}
}

func TestStatsUnsupported(t *testing.T) {
	p, _ := startFixture(t, Spec{})
	if _, err := p.Stats(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Stats = %v", err)
	}
}
