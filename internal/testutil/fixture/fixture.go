// Package fixture is a configurable test process: it sleeps, exits with a
// given code, spawns a process tree, handles stop signals, floods its
// output, and records what happens in a journal file.
//
// Test binaries run it by re-executing themselves:
//
//	func TestMain(m *testing.M) {
//		fixture.RunIfRequested()
//		os.Exit(m.Run())
//	}
//
// then start fixture.Command(args...) with fixture.Env() in the environment.
package fixture

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// EnvVar marks a process started as a fixture.
const EnvVar = "DSTATE_FIXTURE"

// Env returns the variable to add to a fixture environment.
func Env() string { return EnvVar + "=1" }

// RunIfRequested runs the fixture and exits when the current process was
// started as one. Call it first in TestMain.
func RunIfRequested() {
	if os.Getenv(EnvVar) == "" {
		return
	}
	os.Exit(Main(os.Args[1:], os.Stdout, os.Stderr))
}

// Command returns the argument list starting a fixture: the current
// executable followed by args.
func Command(args ...string) []string {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	return append([]string{exe}, args...)
}

type options struct {
	name      string
	sleep     time.Duration
	exitAfter time.Duration
	code      int
	children  int
	depth     int
	onSignal  string
	heartbeat string
	journal   string
	stdout    string
	stderr    string
	printEnv  bool
	printCwd  bool
	spam      int64 // bytes per second
	lineSize  int
	partial   string
}

// Main runs the fixture and returns its exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	o := &options{}
	fs := flag.NewFlagSet("fixture", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.name, "name", "root", "logical name, written in the journal")
	fs.DurationVar(&o.sleep, "sleep", time.Hour, "lifetime when nothing else happens")
	fs.DurationVar(&o.exitAfter, "exit-after", 0, "exit after this duration")
	fs.IntVar(&o.code, "code", 0, "exit code used by -exit-after")
	fs.IntVar(&o.children, "children", 0, "children per level")
	fs.IntVar(&o.depth, "depth", 0, "depth of the process tree")
	fs.StringVar(&o.onSignal, "on-signal", "default", "default | ignore | graceful:<duration>")
	fs.StringVar(&o.heartbeat, "heartbeat", "", "file updated every 100ms with the current time")
	fs.StringVar(&o.journal, "journal", "", "file recording events")
	fs.StringVar(&o.stdout, "stdout", "", "line written to stdout at start")
	fs.StringVar(&o.stderr, "stderr", "", "line written to stderr at start")
	fs.BoolVar(&o.printEnv, "print-env", false, "write the sorted environment to stdout")
	fs.BoolVar(&o.printCwd, "print-cwd", false, "write \"cwd=<dir>\" to stdout")
	spam := fs.String("spam", "", "write numbered lines to stdout at this rate per second (e.g. 20MB)")
	fs.IntVar(&o.lineSize, "line-size", 100, "size of a -spam line, newline included")
	fs.StringVar(&o.partial, "partial", "", "text written to stdout without newline before exiting")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *spam != "" {
		n, err := parseSize(*spam)
		if err != nil || n <= 0 || o.lineSize < 2 {
			_, _ = fmt.Fprintln(stderr, "invalid -spam or -line-size")
			return 2
		}
		o.spam = n
	}

	j := &journal{path: o.journal, name: o.name}
	done := make(chan int, 1)
	// Handlers first: once "start" is logged, the fixture handles signals.
	if err := handleSignals(o.onSignal, j, done); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	j.log("start", "ppid", os.Getppid(), "depth", o.depth)

	if o.stdout != "" {
		_, _ = fmt.Fprintln(stdout, o.stdout)
	}
	if o.stderr != "" {
		_, _ = fmt.Fprintln(stderr, o.stderr)
	}
	if o.printCwd {
		wd, _ := os.Getwd()
		_, _ = fmt.Fprintln(stdout, "cwd="+wd)
	}
	if o.printEnv {
		env := os.Environ()
		sort.Strings(env)
		for _, kv := range env {
			_, _ = fmt.Fprintln(stdout, kv)
		}
	}

	if o.depth > 0 && o.children > 0 {
		spawnChildren(o, j)
	}
	if o.heartbeat != "" {
		stop := heartbeat(o.heartbeat)
		defer stop()
	}
	var flood *spammer
	if o.spam > 0 {
		flood = startSpam(stdout, o.spam, o.lineSize)
	}
	if o.exitAfter > 0 {
		go func() {
			time.Sleep(o.exitAfter)
			done <- o.code
		}()
	}

	code := 0
	select {
	case code = <-done:
	case <-time.After(o.sleep):
	}
	if flood != nil {
		lines, block := flood.stop()
		j.log("spam-done", "lines", lines, "max-block-ms", block.Milliseconds())
	}
	if o.partial != "" {
		_, _ = io.WriteString(stdout, o.partial)
	}
	j.log("exit", "code", code)
	return code
}

// handleSignals installs the stop signal behavior. Go maps CTRL_BREAK and
// CTRL_C to os.Interrupt on Windows.
func handleSignals(mode string, j *journal, done chan<- int) error {
	switch {
	case mode == "default":
		return nil
	case mode == "ignore":
		c := make(chan os.Signal, 4)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)
		go func() {
			for s := range c {
				j.log("signal", "sig", sigName(s), "action", "ignore")
			}
		}()
		return nil
	case strings.HasPrefix(mode, "graceful:"):
		d, err := time.ParseDuration(strings.TrimPrefix(mode, "graceful:"))
		if err != nil {
			return fmt.Errorf("invalid -on-signal: %w", err)
		}
		c := make(chan os.Signal, 4)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)
		go func() {
			s := <-c
			j.log("signal", "sig", sigName(s), "action", "graceful")
			time.Sleep(d)
			j.log("graceful-done")
			done <- 0
		}()
		return nil
	}
	return fmt.Errorf("invalid -on-signal %q", mode)
}

func sigName(s os.Signal) string {
	if s == os.Interrupt {
		return "interrupt"
	}
	return strings.ReplaceAll(s.String(), " ", "-")
}

func spawnChildren(o *options, j *journal) {
	exe, err := os.Executable()
	if err != nil {
		j.log("child-error", "err", err)
		return
	}
	for i := 1; i <= o.children; i++ {
		args := []string{
			"-name", fmt.Sprintf("%s.%d", o.name, i),
			"-depth", strconv.Itoa(o.depth - 1),
			"-children", strconv.Itoa(o.children),
			"-on-signal", o.onSignal,
			"-sleep", o.sleep.String(),
			"-journal", o.journal,
		}
		cmd := exec.Command(exe, args...)
		cmd.Env = append(os.Environ(), Env())
		if err := cmd.Start(); err != nil {
			j.log("child-error", "err", err)
			continue
		}
		// Children outlive their parent on purpose: orphan tests need it.
		go func() { _ = cmd.Wait() }()
	}
}

// heartbeat writes the time to path every 100ms until the returned stop
// is called; stop waits for the last write, so tests running Main in
// process never race with it.
func heartbeat(path string) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			_ = os.WriteFile(path, []byte(time.Now().Format(time.RFC3339Nano)), 0o644)
			select {
			case <-quit:
				return
			case <-t.C:
			}
		}
	}()
	return func() { close(quit); <-done }
}

// journal appends one line per event: "pid=12 name=root event=start ppid=3".
type journal struct {
	mu   sync.Mutex
	path string
	name string
}

func (j *journal) log(event string, kv ...any) {
	if j.path == "" {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "pid=%d name=%s event=%s", os.Getpid(), j.name, event)
	for i := 0; i+1 < len(kv); i += 2 {
		v := strings.ReplaceAll(fmt.Sprint(kv[i+1]), " ", "_")
		fmt.Fprintf(&b, " %s=%s", kv[i], v)
	}
	b.WriteByte('\n')

	j.mu.Lock()
	defer j.mu.Unlock()
	f, err := os.OpenFile(j.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(b.String())
	_ = f.Close()
}
