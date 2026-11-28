//go:build !windows && !linux && !darwin

package ipc

import (
	"context"
	"fmt"
	"net"
	"runtime"
)

// DefaultGroup is the group whose members get the operator role.
const DefaultGroup = "dstate"

var errNoTransport = fmt.Errorf("ipc: no transport on %s", runtime.GOOS)

// Listen is not supported on this OS.
func Listen(ListenConfig) (net.Listener, IdentifyFunc, error) {
	return nil, nil, errNoTransport
}

// Dialer is not supported on this OS.
func Dialer(string) DialFunc {
	return func(context.Context) (net.Conn, error) { return nil, errNoTransport }
}
