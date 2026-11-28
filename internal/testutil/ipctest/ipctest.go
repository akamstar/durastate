// Package ipctest gives tests a daemon address of their own.
package ipctest

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
)

var seq atomic.Int64

// Address returns an IPC address unique to the test: a pipe name on
// Windows, a socket in a short temporary directory elsewhere (socket paths
// are limited to about 100 bytes, and t.TempDir is long on macOS).
func Address(t testing.TB) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`\\.\pipe\dstate-test-%d-%d`, os.Getpid(), seq.Add(1))
	}
	dir, err := os.MkdirTemp("", "ds")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "d.sock")
}
