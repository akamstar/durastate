package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/paths"
	"github.com/akamstar/durastate/internal/testutil/ipctest"
)

const logsConfig = `services:
  api:
    command: x
    replicas: 2
  plain:
    command: x
    logs: {timestamps: false, merge_stderr: true}
`

var logBase = time.Now().Add(-time.Hour).Truncate(time.Second)

func stamped(offset time.Duration, text string) string {
	return logBase.Add(offset).Local().Format("2006-01-02T15:04:05.000Z07:00") + " " + text
}

// logsFixture writes a config and log files: api:1 and api:2 interleaved
// on stdout, api:1 on stderr, and a merged file without timestamps.
func logsFixture(t *testing.T) (cfgPath, logDir string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath = writeFile(t, dir, "dstate.yaml", logsConfig)
	logDir = filepath.Join(dir, "logs")
	files := map[string][]string{
		"api/1.out.log": {stamped(0, "a1 first"), stamped(2*time.Second, "a1 second"), stamped(4*time.Second, "[dstate] stopped")},
		"api/1.err.log": {stamped(3*time.Second, "a1 error")},
		"api/2.out.log": {stamped(time.Second, "a2 first")},
		"plain/1.log":   {"no time 1", "no time 2"},
	}
	for name, lines := range files {
		p := filepath.Join(logDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Dir(p), filepath.Base(p), strings.Join(lines, "\n")+"\n")
	}
	return cfgPath, logDir
}

func TestLogsInstance(t *testing.T) {
	cfg, dir := logsFixture(t)
	r := runApp(t, nil, "logs", "api:1", "--stdout", "--config", cfg, "--log-dir", dir)
	if r.err != nil {
		t.Fatal(r.err)
	}
	want := stamped(0, "a1 first") + "\n" + stamped(2*time.Second, "a1 second") + "\n" + stamped(4*time.Second, "[dstate] stopped") + "\n"
	if r.stdout != want {
		t.Fatalf("got %q", r.stdout)
	}
	r = runApp(t, nil, "logs", "api:1", "-n", "1", "--stderr", "--config", cfg, "--log-dir", dir)
	if r.stdout != stamped(3*time.Second, "a1 error")+"\n" {
		t.Fatalf("stderr: %q", r.stdout)
	}
}

func TestLogsService(t *testing.T) {
	cfg, dir := logsFixture(t)
	r := runApp(t, nil, "logs", "api", "-n", "3", "--config", cfg, "--log-dir", dir)
	if r.err != nil {
		t.Fatal(r.err)
	}
	want := "[api:1] " + stamped(2*time.Second, "a1 second") + "\n" +
		"[api:1 stderr] " + stamped(3*time.Second, "a1 error") + "\n" +
		"[api:1] " + stamped(4*time.Second, "[dstate] stopped") + "\n"
	if r.stdout != want {
		t.Fatalf("got:\n%s\nwant:\n%s", r.stdout, want)
	}
}

func TestLogsFilters(t *testing.T) {
	cfg, dir := logsFixture(t)
	r := runApp(t, nil, "logs", "api", "--grep", "first$", "--config", cfg, "--log-dir", dir)
	if strings.Count(r.stdout, "\n") != 2 || !strings.Contains(r.stdout, "a2 first") {
		t.Fatalf("grep: %q", r.stdout)
	}
	since := logBase.Add(1500 * time.Millisecond).Format(time.RFC3339Nano)
	r = runApp(t, nil, "logs", "api", "--stdout", "--since", since, "--config", cfg, "--log-dir", dir)
	if r.err != nil || strings.Count(r.stdout, "\n") != 2 || strings.Contains(r.stdout, "first") {
		t.Fatalf("since: %q, %v", r.stdout, r.err)
	}
	r = runApp(t, nil, "logs", "api", "--since", "2h", "--config", cfg, "--log-dir", dir)
	if strings.Count(r.stdout, "\n") != 5 {
		t.Fatalf("since 2h: %q", r.stdout)
	}
}

func TestLogsJSON(t *testing.T) {
	cfg, dir := logsFixture(t)
	r := runApp(t, nil, "logs", "api:1", "--stderr", "--json", "--config", cfg, "--log-dir", dir)
	var rec jsonRecord
	if err := json.Unmarshal([]byte(r.stdout), &rec); err != nil {
		t.Fatalf("%q: %v", r.stdout, err)
	}
	if rec.Instance != "api:1" || rec.Stream != "stderr" || rec.Line != "a1 error" || rec.Time == nil || !rec.Time.Equal(logBase.Add(3*time.Second)) {
		t.Fatalf("record %+v", rec)
	}
	r = runApp(t, nil, "logs", "plain", "--json", "--config", cfg, "--log-dir", dir)
	if !strings.Contains(r.stdout, `{"instance":"plain:1","stream":"stdout","line":"no time 1"}`) {
		t.Fatalf("no timestamps: %q", r.stdout)
	}
}

func TestLogsMergedWithoutTimestamps(t *testing.T) {
	cfg, dir := logsFixture(t)
	r := runApp(t, nil, "logs", "plain:1", "--config", cfg, "--log-dir", dir)
	if r.stdout != "no time 1\nno time 2\n" {
		t.Fatalf("got %q", r.stdout)
	}
	r = runApp(t, nil, "logs", "plain", "--since", "1h", "--config", cfg, "--log-dir", dir)
	if r.err == nil || !strings.Contains(r.err.Error(), "timestamps") {
		t.Fatalf("since without timestamps: %v", r.err)
	}
}

func TestLogsErrors(t *testing.T) {
	cfg, dir := logsFixture(t)
	for _, args := range [][]string{
		{"logs", "nope"},
		{"logs", "api:3"},
		{"logs", "api:x"},
		{"logs", "api:0"},
		{"logs", "api", "--grep", "("},
		{"logs", "api", "--since", "yesterday"},
		{"logs", "api", "-n", "-1"},
		{"logs", "api", "--stdout", "--stderr"},
		{"logs"},
	} {
		if r := runApp(t, nil, append(args, "--config", cfg, "--log-dir", dir)...); r.err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	empty := t.TempDir()
	r := runApp(t, nil, "logs", "api", "--config", cfg, "--log-dir", empty)
	if r.err != nil || !strings.Contains(r.stderr, "no logs yet for api") {
		t.Fatalf("no logs: %q, %v", r.stderr, r.err)
	}
	bad := writeFile(t, t.TempDir(), "dstate.yaml", invalidSrc)
	if r := runApp(t, nil, "logs", "api", "--config", bad); ExitCode(r.err) != ExitInvalidConfig {
		t.Fatalf("invalid config: %v", r.err)
	}
}

func TestLogsDefaultDir(t *testing.T) {
	cfg, dir := logsFixture(t)
	r := runApp(t, map[string]string{paths.EnvLogDir: dir}, "logs", "plain:1", "--config", cfg)
	if r.stdout != "no time 1\nno time 2\n" {
		t.Fatalf("got %q, %v", r.stdout, r.err)
	}
}

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	if got, _ := parseSince("2d", now); !got.Equal(now.Add(-48 * time.Hour)) {
		t.Errorf("2d: %v", got)
	}
	if got, _ := parseSince("2026-11-22T10:00:00+01:00", now); !got.Equal(time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("date: %v", got)
	}
}

func TestLogsFollow(t *testing.T) {
	old := pollInterval
	pollInterval = 10 * time.Millisecond
	defer func() { pollInterval = old }()
	cfg, dir := logsFixture(t)
	sigs := make(chan os.Signal, 1)
	a := &app{
		paths:    paths.Resolver{GOOS: "linux", Getenv: func(string) string { return "" }},
		loadOpts: config.Options{GOOS: "linux"},
		signals:  func() (<-chan os.Signal, func()) { return sigs, func() {} },
	}
	var out, errOut syncBuffer
	cmd := newRootCmd(a)
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	// No daemon answers: the files are followed.
	cmd.SetArgs([]string{"logs", "plain:1", "-f", "-n", "1", "--config", cfg, "--log-dir", dir, "--ipc", ipctest.Address(t)})
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()

	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !strings.Contains(out.String(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("output misses %q: %q (%s)", want, out.String(), errOut.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor("no time 2\n")
	f, err := os.OpenFile(filepath.Join(dir, "plain", "1.log"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("live line\n")
	_ = f.Close()
	waitFor("live line\n")
	sigs <- os.Interrupt
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("follow did not stop on interrupt")
	}
	if got := out.String(); got != "no time 2\nlive line\n" {
		t.Fatalf("got %q", got)
	}
}

// TestLogsFollowRun follows an instance while "dstate run" supervises it.
func TestLogsFollowRun(t *testing.T) {
	old := pollInterval
	pollInterval = 10 * time.Millisecond
	defer func() { pollInterval = old }()
	r := startRun(t, `services:
  talker:
    command: `+fixtureCommand("-spam", "2KB", "-line-size", "50")+`
`, "--quiet")
	cfgPath := filepath.Join(filepath.Dir(r.logDir), "dstate.yaml")
	waitFile(t, filepath.Join(r.logDir, "talker", "1.out.log"), "spam ")

	sigs := make(chan os.Signal, 1)
	a := &app{paths: paths.Host(), signals: func() (<-chan os.Signal, func()) { return sigs, func() {} }}
	var out syncBuffer
	cmd := newRootCmd(a)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"logs", "talker:1", "-f", "-n", "0", "--config", cfgPath, "--log-dir", r.logDir})
	done := make(chan error, 1)
	// Lines written before the command starts are history; 20 more must
	// arrive live.
	before := strings.Count(readFile(t, filepath.Join(r.logDir, "talker", "1.out.log")), "spam ")
	go func() { done <- cmd.Execute() }()
	deadline := time.Now().Add(10 * time.Second)
	for strings.Count(out.String(), "spam ") < before+20 {
		if time.Now().After(deadline) {
			t.Fatalf("no live lines: %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	sigs <- os.Interrupt
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r.sigs <- os.Interrupt
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
}
