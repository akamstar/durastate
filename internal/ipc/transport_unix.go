//go:build linux || darwin

package ipc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/akamstar/durastate/pkg/api"
	"golang.org/x/sys/unix"
)

// DefaultGroup is the group whose members get the operator role (Q3).
const DefaultGroup = "dstate"

const (
	socketDirMode   = 0o755
	socketModeGroup = 0o660 // owner and group
	socketModeAlone = 0o600 // no group, or the daemon cannot give it the socket
	probeTimeout    = time.Second
)

// Listen creates the daemon socket and returns it with the function that
// identifies its clients. A lock file next to the socket, held while the
// listener is open, keeps a second daemon out; a socket left by a killed
// daemon is replaced. The socket is set up in a private directory and then
// renamed into place, so it is never reachable with the wrong mode.
func Listen(cfg ListenConfig) (net.Listener, IdentifyFunc, error) {
	addr := cfg.Address
	// The socket is created under a short temporary name: check here that
	// clients will be able to connect to addr.
	if len(addr) >= len(unix.RawSockaddrUnix{}.Path) {
		return nil, nil, fmt.Errorf("socket path too long (%d bytes, at most %d): %s", len(addr), len(unix.RawSockaddrUnix{}.Path)-1, addr)
	}
	if err := os.MkdirAll(filepath.Dir(addr), socketDirMode); err != nil {
		return nil, nil, fmt.Errorf("cannot create the socket directory: %w", err)
	}
	lock, err := lockAddress(addr)
	if err != nil {
		return nil, nil, err
	}
	if err := checkExisting(addr); err != nil {
		_ = lock.Close()
		return nil, nil, err
	}
	gid := lookupGroup(cfg.group())
	ul, err := listenSocket(addr, gid)
	if err != nil {
		_ = lock.Close()
		return nil, nil, err
	}
	return &socketListener{UnixListener: ul, path: addr, lock: lock}, newIdentifier(uint32(os.Geteuid()), gid), nil
}

// lockAddress takes the lock of the daemon at addr. The lock file is never
// removed: two daemons could then lock two different files.
func lockAddress(addr string) (*os.File, error) {
	f, err := os.OpenFile(addr+".lock", os.O_RDWR|os.O_CREATE, socketModeAlone)
	if err != nil {
		return nil, fmt.Errorf("cannot open the lock of %s: %w", addr, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w on %s", ErrAddressInUse, addr)
		}
		return nil, fmt.Errorf("cannot lock %s: %w", addr, err)
	}
	return f, nil
}

// checkExisting accepts a missing path or a socket nobody answers on.
func checkExisting(addr string) error {
	fi, err := os.Lstat(addr)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("cannot check %s: %w", addr, err)
	case fi.Mode()&fs.ModeSocket == 0:
		return fmt.Errorf("%s exists and is not a socket: remove it or use another address", addr)
	}
	c, err := net.DialTimeout("unix", addr, probeTimeout)
	switch {
	case err == nil:
		_ = c.Close()
		return fmt.Errorf("%w on %s", ErrAddressInUse, addr)
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ENOENT):
		return nil // stale, replaced by the rename
	}
	return fmt.Errorf("%w on %s (it does not answer normally): %w", ErrAddressInUse, addr, err)
}

// listenSocket creates the socket in a private directory, sets its group
// and mode, then renames it to addr.
func listenSocket(addr string, gid int) (*net.UnixListener, error) {
	tmp, err := os.MkdirTemp(filepath.Dir(addr), ".dstate-") // mode 0700
	if err != nil {
		return nil, fmt.Errorf("cannot create the socket: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	path := filepath.Join(tmp, "s")
	ul, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("cannot listen on %s: %w", addr, err)
	}
	ul.SetUnlinkOnClose(false) // the path changes; socketListener removes it
	mode := os.FileMode(socketModeAlone)
	if gid >= 0 && os.Chown(path, -1, gid) == nil {
		mode = socketModeGroup
	}
	if err := os.Chmod(path, mode); err != nil {
		_ = ul.Close()
		return nil, fmt.Errorf("cannot set the socket mode: %w", err)
	}
	if err := os.Rename(path, addr); err != nil {
		_ = ul.Close()
		return nil, fmt.Errorf("cannot listen on %s: %w", addr, err)
	}
	return ul, nil
}

// socketListener removes the socket, then releases the lock, on Close.
type socketListener struct {
	*net.UnixListener
	path string
	lock *os.File

	once sync.Once
	err  error
}

func (l *socketListener) Close() error {
	l.once.Do(func() {
		l.err = l.UnixListener.Close()
		if err := os.Remove(l.path); err != nil && !errors.Is(err, fs.ErrNotExist) && l.err == nil {
			l.err = err
		}
		_ = l.lock.Close()
	})
	return l.err
}

// lookupGroup returns the gid of a group, or -1 when it does not exist.
func lookupGroup(name string) int {
	g, err := user.LookupGroup(name)
	if err != nil {
		return -1
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return -1
	}
	return gid
}

// peerCred is what the kernel tells about the process at the other end.
type peerCred struct {
	uid  uint32 // effective uid
	gids []uint32
	pid  int // 0 when unknown
}

// unixRole applies the rules of ADR 0004: root and the daemon account are
// admin, members of the group (gid -1: none) are operators.
func unixRole(c peerCred, ownerUID uint32, gid int) api.Role {
	switch {
	case c.uid == 0 || c.uid == ownerUID:
		return api.RoleAdmin
	case gid >= 0 && slices.Contains(c.gids, uint32(gid)):
		return api.RoleOperator
	}
	return api.RoleNone
}

// newIdentifier returns the function that identifies the client of a
// socket connection from its kernel credentials. On error the role is
// always none.
func newIdentifier(ownerUID uint32, gid int) IdentifyFunc {
	return func(nc net.Conn) (Identity, error) {
		id := Identity{Role: api.RoleNone}
		uc, ok := nc.(*net.UnixConn)
		if !ok {
			return id, errors.New("not a unix socket connection")
		}
		raw, err := uc.SyscallConn()
		if err != nil {
			return id, err
		}
		var c peerCred
		var cerr error
		if err := raw.Control(func(fd uintptr) { c, cerr = readPeerCred(int(fd)) }); err != nil {
			return id, err
		}
		id.PID = c.pid
		if cerr != nil {
			return id, fmt.Errorf("cannot read the client credentials: %w", cerr)
		}
		id.User = userName(c.uid)
		id.Role = unixRole(c, ownerUID, gid)
		return id, nil
	}
}

// userName returns the login name of uid, or the uid itself.
func userName(uid uint32) string {
	s := strconv.FormatUint(uint64(uid), 10)
	if u, err := user.LookupId(s); err == nil {
		return u.Username
	}
	return s
}

// Dialer returns the function that connects to the daemon socket at addr.
func Dialer(addr string) DialFunc {
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		c, err := d.DialContext(ctx, "unix", addr)
		switch {
		case err == nil:
			return c, nil
		case errors.Is(err, syscall.ENOENT):
			return nil, fmt.Errorf("%w (no socket %s)", ErrNotRunning, addr)
		case errors.Is(err, syscall.ECONNREFUSED):
			return nil, fmt.Errorf("%w (nobody listens on %s)", ErrNotRunning, addr)
		case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
			return nil, fmt.Errorf("%w to %s", ErrForbidden, addr)
		}
		return nil, fmt.Errorf("cannot connect to %s: %w", addr, err)
	}
}
