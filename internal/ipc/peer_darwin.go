package ipc

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// xucredVersion is XUCRED_VERSION of sys/ucred.h (not in x/sys/unix).
const xucredVersion = 0

// readPeerCred reads the credentials the peer had when it connected:
// LOCAL_PEERCRED for the uid and groups, LOCAL_PEERPID for the pid. The
// kernel reports at most 16 groups (the first is the effective gid): a
// user in more groups may not be seen as a member of the dstate group.
func readPeerCred(fd int) (peerCred, error) {
	xc, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return peerCred{}, fmt.Errorf("LOCAL_PEERCRED: %w", err)
	}
	if xc.Version != xucredVersion {
		return peerCred{}, fmt.Errorf("LOCAL_PEERCRED: unknown version %d", xc.Version)
	}
	n := min(max(int(xc.Ngroups), 0), len(xc.Groups))
	c := peerCred{uid: xc.Uid, gids: append([]uint32(nil), xc.Groups[:n]...)}
	if pid, err := unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID); err == nil {
		c.pid = pid
	}
	return c, nil
}
