//go:build windows

package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// DefaultGroup is the local group whose members get the operator role
// (created by "dstate install").
const DefaultGroup = "dstate-users"

// clientAccess is what clients may do on the pipe, and what they ask for:
// read, and write data. GENERIC_WRITE is avoided on purpose: on a pipe it
// includes FILE_CREATE_PIPE_INSTANCE, which would let a group member
// create instances of the pipe and pose as the daemon.
const clientAccess = windows.FILE_GENERIC_READ | windows.FILE_WRITE_DATA

const pipeBufferSize = 64 << 10

// pipeSDDL returns the security descriptor of the pipe (ADR 0004): full
// access for SYSTEM, Administrators and the daemon account, client access
// for the group. Empty SIDs are left out.
func pipeSDDL(ownerSID, groupSID string) string {
	sd := "D:P(A;;GA;;;SY)(A;;GA;;;BA)"
	if ownerSID != "" && ownerSID != localSystemSID {
		sd += fmt.Sprintf("(A;;GA;;;%s)", ownerSID)
	}
	if groupSID != "" {
		sd += fmt.Sprintf("(A;;0x%x;;;%s)", uint32(clientAccess), groupSID)
	}
	return sd
}

const localSystemSID = "S-1-5-18"

// Listen creates the daemon pipe and returns it with the function that
// identifies its clients. A missing group is not an error: nobody gets the
// operator role until it exists and the daemon restarts.
func Listen(cfg ListenConfig) (net.Listener, IdentifyFunc, error) {
	own, err := currentOwner()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read the daemon account: %w", err)
	}
	group := lookupGroup(cfg.group())
	groupSID := ""
	if group != nil {
		groupSID = group.String()
	}
	l, err := winio.ListenPipe(cfg.Address, &winio.PipeConfig{
		SecurityDescriptor: pipeSDDL(own.sid, groupSID),
		InputBufferSize:    pipeBufferSize,
		OutputBufferSize:   pipeBufferSize,
	})
	if err != nil {
		if pipeExists(err) {
			return nil, nil, fmt.Errorf("%w on %s (or another program uses this name): %w", ErrAddressInUse, cfg.Address, err)
		}
		return nil, nil, fmt.Errorf("cannot listen on %s: %w", cfg.Address, err)
	}
	return l, newIdentifier(own, group), nil
}

func (cfg ListenConfig) group() string {
	if cfg.Group == "" {
		return DefaultGroup
	}
	return cfg.Group
}

// lookupGroup returns the SID of a local or domain group, or nil when no
// group has this name (an account that is not a group does not count).
func lookupGroup(name string) *windows.SID {
	sid, _, typ, err := windows.LookupSID("", name)
	if err != nil {
		return nil
	}
	switch typ {
	case windows.SidTypeGroup, windows.SidTypeAlias, windows.SidTypeWellKnownGroup:
		return sid
	}
	return nil
}

// pipeExists reports whether creating the first instance failed because
// the name is taken. Windows answers "access denied" (observed on Windows
// 11); "already exists" is kept for other versions.
func pipeExists(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_ALREADY_EXISTS)
}

// Dialer returns the function that connects to the daemon pipe at addr,
// at the Identification level: the daemon can read the client token but
// cannot act on its behalf (ADR 0004).
func Dialer(addr string) DialFunc {
	return func(ctx context.Context) (net.Conn, error) {
		c, err := winio.DialPipeAccessImpLevel(ctx, addr, clientAccess, winio.PipeImpLevelIdentification)
		switch {
		case err == nil:
			return c, nil
		case errors.Is(err, windows.ERROR_FILE_NOT_FOUND):
			return nil, fmt.Errorf("%w (no pipe %s)", ErrNotRunning, addr)
		case errors.Is(err, windows.ERROR_ACCESS_DENIED):
			return nil, fmt.Errorf("%w to %s", ErrForbidden, addr)
		}
		return nil, fmt.Errorf("cannot connect to %s: %w", addr, err)
	}
}
