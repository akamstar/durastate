package logs_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/logs"
	"github.com/akamstar/durastate/internal/proc"
	"github.com/akamstar/durastate/internal/supervisor"
	"github.com/akamstar/durastate/internal/testutil/fixture"
)

func TestMain(m *testing.M) {
	fixture.RunIfRequested()
	os.Exit(m.Run())
}

// fixtureCommand renders a YAML flow list running the fixture with args.
func fixtureCommand(args ...string) string {
	var parts []string
	for _, a := range fixture.Command(args...) {
		parts = append(parts, "'"+strings.ReplaceAll(a, "'", "''")+"'")
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func loadConfig(t *testing.T, yaml string) *config.Config {
	t.Helper()
	t.Setenv(fixture.EnvVar, "1") // inherited by the services
	path := filepath.Join(t.TempDir(), "dstate.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path, config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestSupervisedOutput runs a crashing service and checks that its files
// hold the output of every run, with lifecycle markers.
func TestSupervisedOutput(t *testing.T) {
	cfg := loadConfig(t, `services:
  flaky:
    command: `+fixtureCommand("-stdout", "hello", "-stderr", "warn", "-exit-after", "50ms", "-code", "3", "-partial", "no newline")+`
    backoff: {initial: 100ms}
    logs: {timestamps: false}
`)
	dir := t.TempDir()
	lm := logs.NewManager(logs.Options{Dir: dir})
	lm.Configure(cfg)
	mgr, err := proc.NewManager()
	if err != nil {
		t.Fatal(err)
	}
	sup, err := supervisor.New(supervisor.Deps{Manager: mgr, Output: lm.Output}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	lm.Watch(sup.Bus())
	sup.StartAll()

	deadline := time.Now().Add(20 * time.Second)
	for countText(lm.Tail("flaky:1", 0, nil), "hello") < 2 || countText(lm.Tail("flaky:1", 0, nil), "crashed") < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("lines: %q", textsOf(lm.Tail("flaky:1", 0, nil)))
		}
		time.Sleep(10 * time.Millisecond)
	}
	sup.Shutdown(context.Background())
	lm.Close()

	out := read(t, filepath.Join(dir, "flaky", "1.out.log"))
	for _, want := range []string{"[dstate] started: pid ", "hello\n", "no newline\n", "[dstate] crashed: exit code 3"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout file misses %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "hello\n"); n < 2 {
		t.Errorf("%d runs in the stdout file, want at least 2", n)
	}
	if strings.Contains(out, "no newlinehello") {
		t.Error("the partial line of a run was glued to the next run")
	}
	if errs := read(t, filepath.Join(dir, "flaky", "1.err.log")); !strings.HasPrefix(errs, "warn\nwarn\n") {
		t.Errorf("stderr file %q", errs)
	}
}

func countText(lines []logs.Line, sub string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(string(l.Text), sub) {
			n++
		}
	}
	return n
}

func textsOf(lines []logs.Line) []string {
	var out []string
	for _, l := range lines {
		out = append(out, string(l.Text))
	}
	return out
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
