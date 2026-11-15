//go:build unix

package proc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, path string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLookPathUnix(t *testing.T) {
	root := t.TempDir()
	bin1 := filepath.Join(root, "bin1")
	bin2 := filepath.Join(root, "bin2")
	cwd := filepath.Join(root, "app")
	writeFile(t, filepath.Join(bin1, "tool"), 0o644) // not executable
	tool := writeFile(t, filepath.Join(bin2, "tool"), 0o755)
	local := writeFile(t, filepath.Join(cwd, "run.sh"), 0o755)
	writeFile(t, filepath.Join(cwd, "tool"), 0o755) // never found through PATH
	if err := os.MkdirAll(filepath.Join(bin1, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	env := []string{"PATH=relative:" + bin1 + "::" + bin2}
	tests := []struct {
		file, want string
	}{
		{"tool", tool},
		{"./run.sh", local},
		{"run.sh/../run.sh", local},
		{local, local},
	}
	for _, tt := range tests {
		got, err := lookPath(tt.file, cwd, env)
		if err != nil || got != tt.want {
			t.Errorf("lookPath(%q) = %q, %v; want %q", tt.file, got, err, tt.want)
		}
	}

	for _, file := range []string{"", "missing", "dir", "./missing", filepath.Join(bin1, "tool")} {
		_, err := lookPath(file, cwd, env)
		var nf *NotFoundError
		if !errors.Is(err, ErrNotFound) || !errors.As(err, &nf) {
			t.Errorf("lookPath(%q): err = %v, want ErrNotFound", file, err)
		}
	}
}

func TestLookPathUsesInstancePath(t *testing.T) {
	dir := t.TempDir()
	tool := writeFile(t, filepath.Join(dir, "only-here"), 0o755)
	if got, err := lookPath("only-here", "/", []string{"PATH=" + dir}); err != nil || got != tool {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := lookPath("only-here", "/", []string{"PATH=/nonexistent"}); err == nil {
		t.Fatal("found outside the instance PATH")
	}
}
