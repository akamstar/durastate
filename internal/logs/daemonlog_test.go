package logs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDaemonLog(t *testing.T) {
	dir := t.TempDir()
	d, err := OpenDaemonLog(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(d.Handler(slog.LevelInfo))
	log.Debug("hidden")
	log.Info("daemon_started", "file", `C:\dstate\dstate.yaml`)
	log.With("instance", "api:1").Warn("crashed", "detail", "exit code 3\nsecond line")
	d.Close()
	b, err := os.ReadFile(filepath.Join(dir, DaemonLogName))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d lines: %q", len(lines), b)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &rec); err != nil {
		t.Fatalf("not JSON: %q", lines[1])
	}
	if rec["msg"] != "crashed" || rec["instance"] != "api:1" || rec["level"] != "WARN" || rec["detail"] != "exit code 3\nsecond line" {
		t.Fatalf("record %v", rec)
	}
}

func TestDaemonLogWriteSeveralRecords(t *testing.T) {
	dir := t.TempDir()
	d, err := OpenDaemonLog(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := d.Write([]byte("a\nb\n")); n != 4 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	d.Close()
	if b, _ := os.ReadFile(filepath.Join(dir, DaemonLogName)); string(b) != "a\nb\n" {
		t.Fatalf("got %q", b)
	}
}

func TestOpenDaemonLogError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDaemonLog(file, nil, nil); err == nil {
		t.Fatal("no error")
	}
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]slog.Level{"debug": slog.LevelDebug, "INFO": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError} {
		if got, err := ParseLevel(in); err != nil || got != want {
			t.Errorf("%s: %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "verbose", "info+2", "warn-1"} {
		if _, err := ParseLevel(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

type failHandler struct{ slog.Handler }

func (failHandler) Handle(context.Context, slog.Record) error { return errors.New("broken") }

func TestTee(t *testing.T) {
	var a, b bytes.Buffer
	h := Tee(slog.NewTextHandler(&a, &slog.HandlerOptions{Level: slog.LevelDebug}),
		slog.NewJSONHandler(&b, &slog.HandlerOptions{Level: slog.LevelWarn}))
	log := slog.New(h).With("k", "v").WithGroup("g")
	log.Debug("only text")
	log.Warn("both", "x", 1)
	if !strings.Contains(a.String(), "only text") || !strings.Contains(a.String(), "k=v g.x=1") {
		t.Errorf("text %q", a.String())
	}
	if strings.Contains(b.String(), "only text") || !strings.Contains(b.String(), `"k":"v","g":{"x":1}`) {
		t.Errorf("json %q", b.String())
	}
	if h.Enabled(context.Background(), slog.LevelDebug-1) {
		t.Error("enabled below every level")
	}
	ft := Tee(failHandler{slog.NewTextHandler(&a, nil)})
	if err := ft.Handle(context.Background(), slog.Record{Level: slog.LevelError}); err == nil {
		t.Error("error lost")
	}
}
