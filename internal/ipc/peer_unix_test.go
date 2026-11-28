//go:build linux || darwin

package ipc

import (
	"os"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// socketPair returns both ends of a connected unix socket pair.
func socketPair(t *testing.T) (int, int) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fds[0]); _ = unix.Close(fds[1]) })
	return fds[0], fds[1]
}

func TestReadPeerCred(t *testing.T) {
	a, _ := socketPair(t)
	c, err := readPeerCred(a)
	if err != nil {
		t.Fatal(err)
	}
	if c.uid != uint32(os.Geteuid()) || c.pid != os.Getpid() {
		t.Errorf("cred %+v, want uid %d pid %d", c, os.Geteuid(), os.Getpid())
	}
	if !slices.Contains(c.gids, uint32(os.Getegid())) {
		t.Errorf("gids %v lack the effective gid %d", c.gids, os.Getegid())
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) > 15 {
		t.Skipf("%d groups: macOS reports 16 at most", len(groups))
	}
	for _, g := range groups {
		if !slices.Contains(c.gids, uint32(g)) {
			t.Errorf("gids %v lack group %d", c.gids, g)
		}
	}
}

func TestReadPeerCredNotASocket(t *testing.T) {
	f, err := os.CreateTemp("", "ds")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if _, err := readPeerCred(int(f.Fd())); err == nil {
		t.Error("readPeerCred accepted a regular file")
	}
}
