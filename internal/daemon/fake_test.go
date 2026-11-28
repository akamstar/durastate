package daemon

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/proc"
)

const wait = 10 * time.Second

// fakeManager starts fake processes scripted by their arguments:
//
//	out:TEXT    writes a stdout line at start
//	err:TEXT    writes a stderr line at start
//	exit:N      exits with code N after 20ms
//	stop:D      exits D after the graceful signal (default: at once)
//	ignore      ignores the graceful signal
type fakeManager struct {
	mu     sync.Mutex
	starts int
	procs  []*fakeProc
}

func (m *fakeManager) Start(spec proc.Spec) (proc.Process, error) {
	m.mu.Lock()
	m.starts++
	p := &fakeProc{pid: 1000 + m.starts, done: make(chan struct{})}
	m.procs = append(m.procs, p)
	m.mu.Unlock()
	for _, a := range spec.Args[1:] {
		key, val, _ := strings.Cut(a, ":")
		switch key {
		case "out":
			writeLine(spec.Stdout, val)
		case "err":
			writeLine(spec.Stderr, val)
		case "exit":
			code, _ := strconv.Atoi(val)
			time.AfterFunc(20*time.Millisecond, func() { p.exit(code) })
		case "stop":
			p.stopDelay, _ = time.ParseDuration(val)
		case "ignore":
			p.ignore = true
		}
	}
	return p, nil
}

func writeLine(w io.Writer, s string) {
	if w != nil {
		_, _ = io.WriteString(w, s+"\n")
	}
}

func (m *fakeManager) startCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.starts
}

func (m *fakeManager) killed() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, p := range m.procs {
		if p.wasKilled() {
			n++
		}
	}
	return n
}

type fakeProc struct {
	pid       int
	done      chan struct{}
	stopDelay time.Duration
	ignore    bool

	mu     sync.Mutex
	code   int
	killed bool
	once   sync.Once
}

func (p *fakeProc) exit(code int) {
	p.once.Do(func() {
		p.mu.Lock()
		p.code = code
		p.mu.Unlock()
		close(p.done)
	})
}

func (p *fakeProc) wasKilled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.killed
}

func (p *fakeProc) PID() int              { return p.pid }
func (p *fakeProc) Done() <-chan struct{} { return p.done }

func (p *fakeProc) ExitStatus() proc.ExitStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return proc.ExitStatus{Code: p.code}
}

func (p *fakeProc) Signal(config.StopSignal) error {
	if !p.ignore {
		time.AfterFunc(p.stopDelay, func() { p.exit(0) })
	}
	return nil
}

func (p *fakeProc) WaitTree(ctx context.Context) error {
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *fakeProc) Kill() error {
	p.mu.Lock()
	select {
	case <-p.done:
	default:
		p.killed = true
	}
	p.mu.Unlock()
	p.exit(-1)
	return nil
}

func (p *fakeProc) Stats() (proc.Stats, error) { return proc.Stats{}, errors.ErrUnsupported }
func (p *fakeProc) Close() error               { return p.Kill() }

// loadConfig writes yaml to a file and loads it.
func loadConfig(t *testing.T, yaml string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dstate.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path, config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func ctxTimeout(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	t.Cleanup(cancel)
	return ctx
}

// eventually polls cond until it holds or the wait ends.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
