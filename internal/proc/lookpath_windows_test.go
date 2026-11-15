package proc

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func touch(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLookPathWindows(t *testing.T) {
	root := t.TempDir()
	bin1 := filepath.Join(root, "bin1")
	bin2 := filepath.Join(root, "bin2")
	cwd := filepath.Join(root, "app")
	touch(t, filepath.Join(bin1, "tool")) // no extension: not an executable
	toolCmd := touch(t, filepath.Join(bin1, "tool.cmd"))
	toolExe := touch(t, filepath.Join(bin2, "tool.exe"))
	other := touch(t, filepath.Join(bin2, "other.bat"))
	local := touch(t, filepath.Join(cwd, "scripts", "run.bat"))
	touch(t, filepath.Join(cwd, "cwdonly.exe")) // never found through PATH
	if err := os.MkdirAll(filepath.Join(bin1, "dir.exe"), 0o755); err != nil {
		t.Fatal(err)
	}

	env := []string{
		"Path=relative;" + bin1 + ";;" + bin2,
		"PATHEXT=.EXE;CMD;.BAT",
	}
	tests := []struct {
		file, want string
	}{
		{"tool", toolCmd},     // PATH order wins over PATHEXT order
		{"tool.exe", toolExe}, // explicit extension
		{"other", other},
		{`scripts\run`, local},
		{`scripts/run.bat`, local},
		{local, local},
		{strings.TrimSuffix(local, ".bat"), local},
	}
	for _, tt := range tests {
		got, err := lookPath(tt.file, cwd, env)
		if err != nil || !strings.EqualFold(got, tt.want) {
			t.Errorf("lookPath(%q) = %q, %v; want %q", tt.file, got, err, tt.want)
		}
	}

	for _, file := range []string{"", "missing", "cwdonly", "dir", `scripts\missing`} {
		_, err := lookPath(file, cwd, env)
		var nf *NotFoundError
		if !errors.Is(err, ErrNotFound) || !errors.As(err, &nf) {
			t.Errorf("lookPath(%q): err = %v, want ErrNotFound", file, err)
		}
	}
}

func TestPathExts(t *testing.T) {
	if got := pathExts(nil); !reflect.DeepEqual(got, []string{".com", ".exe", ".bat", ".cmd"}) {
		t.Errorf("default = %q", got)
	}
	if got := pathExts([]string{"pathext=.EXE;;PS1"}); !reflect.DeepEqual(got, []string{".exe", ".ps1"}) {
		t.Errorf("custom = %q", got)
	}
}

func TestLookPathSystem(t *testing.T) {
	got, err := lookPath("cmd", `C:\`, os.Environ())
	if err != nil || !strings.EqualFold(filepath.Base(got), "cmd.exe") {
		t.Fatalf("got %q, %v", got, err)
	}
}
