//go:build linux || darwin

package ipc

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"

	"github.com/akamstar/durastate/pkg/api"
)

// testSocket returns a socket path in a fresh short directory: socket
// paths are limited to about 100 bytes, and t.TempDir is long on macOS.
func testSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ds")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "d.sock")
}

// primaryGroup returns the name and gid of the primary group of the test
// process.
func primaryGroup(t *testing.T) (string, int) {
	t.Helper()
	g, err := user.LookupGroupId(strconv.Itoa(os.Getegid()))
	if err != nil {
		t.Skipf("primary group has no name: %v", err)
	}
	return g.Name, os.Getegid()
}

func TestUnixRole(t *testing.T) {
	const owner = 1000
	cases := []struct {
		name string
		c    peerCred
		gid  int
		want api.Role
	}{
		{"root", peerCred{uid: 0}, -1, api.RoleAdmin},
		{"owner", peerCred{uid: owner}, -1, api.RoleAdmin},
		{"primary group", peerCred{uid: 1001, gids: []uint32{50}}, 50, api.RoleOperator},
		{"supplementary group", peerCred{uid: 1001, gids: []uint32{1001, 7, 50}}, 50, api.RoleOperator},
		{"other user", peerCred{uid: 1001, gids: []uint32{1001, 7}}, 50, api.RoleNone},
		{"no group", peerCred{uid: 1001, gids: []uint32{0}}, -1, api.RoleNone},
	}
	for _, c := range cases {
		if got := unixRole(c.c, owner, c.gid); got != c.want {
			t.Errorf("%s: role %q, want %q", c.name, got, c.want)
		}
	}
}

// socketServer runs a Server on a real socket with the real identification.
func socketServer(t *testing.T, addr, group string) {
	t.Helper()
	l, identify, err := Listen(ListenConfig{Address: addr, Group: group})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(Options{
		Identify: identify,
		Version:  "dstate test",
		Log:      slog.New(slog.NewTextHandler(&syncBuffer{}, nil)),
		Methods: Methods{"whoami": {Role: api.RoleOperator, Call: func(c *Call) (any, error) {
			return c.Identity, nil
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		srv.Shutdown(ctx)
		if err := <-served; !errors.Is(err, ErrServerClosed) {
			t.Errorf("Serve = %v", err)
		}
	})
}

func TestSocketRoundTrip(t *testing.T) {
	addr := testSocket(t)
	socketServer(t, addr, "")
	c, err := Dial(context.Background(), Dialer(addr), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if c.Hello().Role != api.RoleAdmin {
		t.Errorf("hello role %q, want admin (owner rule)", c.Hello().Role)
	}
	var id Identity
	if err := c.Call(ctxTimeout(t), "whoami", nil, &id); err != nil {
		t.Fatal(err)
	}
	want := userName(uint32(os.Geteuid()))
	if id.PID != os.Getpid() || id.User != want || id.Role != api.RoleAdmin {
		t.Errorf("identity %+v, want pid %d user %s admin", id, os.Getpid(), want)
	}
}

// identifyOnce accepts one connection on a real socket and identifies it.
func identifyOnce(t *testing.T, identify IdentifyFunc) Identity {
	t.Helper()
	addr := testSocket(t)
	l, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	type result struct {
		id  Identity
		err error
	}
	ch := make(chan result, 1)
	go func() {
		nc, err := l.Accept()
		if err != nil {
			ch <- result{err: err}
			return
		}
		defer func() { _ = nc.Close() }()
		id, err := identify(nc)
		ch <- result{id, err}
	}()
	nc, err := net.Dial("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nc.Close() }()
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	return r.id
}

func TestIdentifyGroupMember(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root is always admin")
	}
	_, gid := primaryGroup(t)
	other := uint32(os.Geteuid()) + 1 // not the owner: the group decides
	if id := identifyOnce(t, newIdentifier(other, gid)); id.Role != api.RoleOperator {
		t.Errorf("member of the primary group: role %q, want operator", id.Role)
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if id := identifyOnce(t, newIdentifier(other, g)); id.Role != api.RoleOperator {
			t.Errorf("member of supplementary group %d: role %q, want operator", g, id.Role)
		}
	}
	missing := 2147483000 // a gid nobody has
	if id := identifyOnce(t, newIdentifier(other, missing)); id.Role != api.RoleNone {
		t.Errorf("not a member: role %q, want none", id.Role)
	}
	if id := identifyOnce(t, newIdentifier(other, -1)); id.Role != api.RoleNone {
		t.Errorf("no group: role %q, want none", id.Role)
	}
}

func TestIdentifyNotAUnixConn(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close(); _ = b.Close() }()
	id, err := newIdentifier(0, -1)(a)
	if err == nil || id.Role != api.RoleNone {
		t.Errorf("identity %+v, err %v", id, err)
	}
}

func socketMode(t *testing.T, addr string) (fs.FileMode, int) {
	t.Helper()
	fi, err := os.Lstat(addr)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&fs.ModeSocket == 0 {
		t.Fatalf("%s is not a socket: %v", addr, fi.Mode())
	}
	return fi.Mode().Perm(), int(fi.Sys().(*syscall.Stat_t).Gid)
}

// dirEntries lists a directory, to catch leftovers of the setup.
func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func TestSocketMode(t *testing.T) {
	name, gid := primaryGroup(t)
	addr := testSocket(t)
	l, _, err := Listen(ListenConfig{Address: addr, Group: name})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if mode, g := socketMode(t, addr); mode != 0o660 || g != gid {
		t.Errorf("with group: mode %o gid %d, want 660 gid %d", mode, g, gid)
	}
	if got, want := dirEntries(t, filepath.Dir(addr)), []string{"d.sock", "d.sock.lock"}; !slices.Equal(got, want) {
		t.Errorf("directory holds %v, want %v", got, want)
	}

	addr2 := testSocket(t)
	l2, _, err := Listen(ListenConfig{Address: addr2, Group: "dstate-no-such-group-for-tests"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l2.Close() }()
	if mode, _ := socketMode(t, addr2); mode != 0o600 {
		t.Errorf("without group: mode %o, want 600", mode)
	}
}

func TestSocketCreatesDir(t *testing.T) {
	addr := filepath.Join(filepath.Dir(testSocket(t)), "a", "b", "d.sock")
	l, _, err := Listen(ListenConfig{Address: addr})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	fi, err := os.Stat(filepath.Dir(addr))
	if err != nil {
		t.Fatal(err)
	}
	// The umask may remove bits, never add them.
	if fi.Mode().Perm()&^0o755 != 0 {
		t.Errorf("directory mode %o", fi.Mode().Perm())
	}
}

func TestSocketAddressInUse(t *testing.T) {
	addr := testSocket(t)
	socketServer(t, addr, "")
	_, _, err := Listen(ListenConfig{Address: addr})
	if !errors.Is(err, ErrAddressInUse) {
		t.Fatalf("second Listen = %v, want ErrAddressInUse", err)
	}
	// The refused daemon must leave the running one alone.
	c, err := Dial(context.Background(), Dialer(addr), "test")
	if err != nil {
		t.Fatalf("first daemon unreachable after the refusal: %v", err)
	}
	_ = c.Close()
}

// staleSocket leaves a socket file nobody listens on, as a killed daemon
// does.
func staleSocket(t *testing.T, addr string) {
	t.Helper()
	ul, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ul.SetUnlinkOnClose(false)
	_ = ul.Close()
}

func TestSocketStale(t *testing.T) {
	addr := testSocket(t)
	staleSocket(t, addr)
	if _, err := Dialer(addr)(ctxTimeout(t)); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("dial to a stale socket = %v, want ErrNotRunning", err)
	}
	socketServer(t, addr, "")
	c, err := Dial(context.Background(), Dialer(addr), "test")
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

func TestSocketForeignListener(t *testing.T) {
	// A live socket without our lock (another program, or a daemon whose
	// lock file was removed) is not replaced.
	addr := testSocket(t)
	l, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if _, _, err := Listen(ListenConfig{Address: addr}); !errors.Is(err, ErrAddressInUse) {
		t.Fatalf("Listen = %v, want ErrAddressInUse", err)
	}
	if _, err := os.Lstat(addr); err != nil {
		t.Errorf("foreign socket removed: %v", err)
	}
	// The lock was released: once the address is free, Listen works.
	_ = l.Close()
	l2, _, err := Listen(ListenConfig{Address: addr})
	if err != nil {
		t.Fatal(err)
	}
	_ = l2.Close()
}

func TestSocketNotASocket(t *testing.T) {
	addr := testSocket(t)
	if err := os.WriteFile(addr, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := Listen(ListenConfig{Address: addr})
	if err == nil || errors.Is(err, ErrAddressInUse) {
		t.Fatalf("Listen = %v, want a plain error", err)
	}
	if b, err := os.ReadFile(addr); err != nil || string(b) != "keep me" {
		t.Errorf("file changed: %q, %v", b, err)
	}
}

func TestSocketClose(t *testing.T) {
	addr := testSocket(t)
	l, _, err := Listen(ListenConfig{Address: addr})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(addr); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("socket left after Close: %v", err)
	}
	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after Close = %v, want net.ErrClosed", err)
	}
	if err := l.Close(); err != nil {
		t.Errorf("second Close = %v", err)
	}
	// The lock is released.
	l2, _, err := Listen(ListenConfig{Address: addr})
	if err != nil {
		t.Fatalf("Listen after Close = %v", err)
	}
	_ = l2.Close()
}

func TestSocketCloseRemovalError(t *testing.T) {
	// Close reports a failed removal instead of hiding it.
	addr := testSocket(t)
	l, _, err := Listen(ListenConfig{Address: addr})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(addr); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(addr, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(addr, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err == nil {
		t.Error("Close hid the failed removal")
	}
}

func TestSocketNotRunning(t *testing.T) {
	_, err := Dial(context.Background(), Dialer(testSocket(t)), "test")
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("err = %v, want ErrNotRunning", err)
	}
}

func TestSocketDialForbidden(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores socket permissions")
	}
	addr := testSocket(t)
	l, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := os.Chmod(addr, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := Dialer(addr)(ctxTimeout(t)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
}

func TestSocketBadAddresses(t *testing.T) {
	dir := filepath.Dir(testSocket(t))
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	long := filepath.Join(dir, fixedName(100))
	for _, addr := range []string{filepath.Join(file, "d.sock"), long} {
		if _, _, err := Listen(ListenConfig{Address: addr}); err == nil || errors.Is(err, ErrAddressInUse) {
			t.Errorf("Listen(%s) = %v", addr, err)
		}
		_, err := Dialer(addr)(ctxTimeout(t))
		if err == nil || errors.Is(err, ErrForbidden) {
			t.Errorf("Dial(%s) = %v", addr, err)
		}
	}
	// Nothing left behind by the failed setups.
	if got := dirEntries(t, dir); !slices.Equal(got, []string{"file"}) {
		t.Errorf("directory holds %v", got)
	}
}

func fixedName(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'a'
	}
	return string(b)
}

func TestLookupGroup(t *testing.T) {
	name, gid := primaryGroup(t)
	if got := lookupGroup(name); got != gid {
		t.Errorf("lookupGroup(%s) = %d, want %d", name, got, gid)
	}
	if got := lookupGroup("dstate-no-such-group-for-tests"); got != -1 {
		t.Errorf("missing group resolved to %d", got)
	}
}

func TestUserName(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	if got := userName(uint32(os.Geteuid())); got != u.Username {
		t.Errorf("userName = %q, want %q", got, u.Username)
	}
	if got := userName(2147483000); got != "2147483000" {
		t.Errorf("unknown uid shown as %q", got)
	}
}
