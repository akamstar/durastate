package ipctest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/pkg/api"
)

// Listener hands out in-memory connections. Each one carries the role its
// client asked for, read back by Identify: tests cover every role without
// other OS accounts.
type Listener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

type roleConn struct {
	net.Conn
	role api.Role
}

// NewListener returns an open Listener.
func NewListener() *Listener {
	return &Listener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

// Accept waits for a connection made by a Dialer.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// Close stops Accept; later dials fail with ipc.ErrNotRunning.
func (l *Listener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// Addr returns a placeholder address.
func (l *Listener) Addr() net.Addr { return addr{} }

type addr struct{}

func (addr) Network() string { return "memory" }
func (addr) String() string  { return "memory" }

// Dialer returns a dial function whose connections get role.
func (l *Listener) Dialer(role api.Role) ipc.DialFunc {
	return func(ctx context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		select {
		case l.conns <- roleConn{Conn: b, role: role}:
			return a, nil
		case <-l.closed:
			return nil, fmt.Errorf("%w: listener closed", ipc.ErrNotRunning)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Identify is the ipc.IdentifyFunc of a Listener: user "tester", pid 42,
// and the role of the Dialer.
func Identify(nc net.Conn) (ipc.Identity, error) {
	rc, ok := nc.(roleConn)
	if !ok {
		return ipc.Identity{Role: api.RoleNone}, errors.New("not an ipctest connection")
	}
	return ipc.Identity{User: "tester", PID: 42, Role: rc.role}, nil
}
