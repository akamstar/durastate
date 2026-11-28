package ipc

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// maxGroups bounds the group list of a peer (NGROUPS_MAX on Linux).
const maxGroups = 65536

// readPeerCred reads the credentials the peer had when it connected:
// SO_PEERCRED for uid, gid and pid, SO_PEERGROUPS for the supplementary
// groups. Kernels before 4.13 lack SO_PEERGROUPS: the groups are then read
// from /proc, after checking that the pid still runs as the same user.
func readPeerCred(fd int) (peerCred, error) {
	uc, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return peerCred{}, fmt.Errorf("SO_PEERCRED: %w", err)
	}
	c := peerCred{uid: uc.Uid, pid: int(uc.Pid), gids: []uint32{uc.Gid}}
	groups, err := peerGroups(fd)
	if errors.Is(err, unix.ENOPROTOOPT) || errors.Is(err, unix.ENOSYS) {
		groups, err = procGroups(c.pid, c.uid)
	}
	if err != nil {
		return c, fmt.Errorf("groups: %w", err)
	}
	c.gids = append(c.gids, groups...)
	return c, nil
}

// peerGroups reads SO_PEERGROUPS, which has no wrapper in x/sys/unix.
func peerGroups(fd int) ([]uint32, error) {
	n := 64
	for {
		buf := make([]uint32, n)
		size := uint32(n * 4) // socklen_t
		_, _, e := unix.Syscall6(unix.SYS_GETSOCKOPT, uintptr(fd), unix.SOL_SOCKET, unix.SO_PEERGROUPS,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0)
		switch {
		case e == 0:
			return buf[:size/4], nil
		case e == unix.ERANGE && int(size/4) > n && size/4 <= maxGroups:
			n = int(size / 4) // the kernel tells the size it needs
		default:
			return nil, fmt.Errorf("SO_PEERGROUPS: %w", e)
		}
	}
}

// procGroups reads the groups of pid from /proc. It fails when the process
// no longer runs with effective uid uid (it may have exited and its pid
// been reused).
func procGroups(pid int, uid uint32) ([]uint32, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return nil, err
	}
	euid, groups, err := parseProcStatus(b)
	if err != nil {
		return nil, fmt.Errorf("/proc/%d/status: %w", pid, err)
	}
	if euid != uid {
		return nil, fmt.Errorf("process %d changed user since it connected", pid)
	}
	return groups, nil
}

// parseProcStatus returns the effective uid ("Uid:" line, second field)
// and the supplementary groups ("Groups:" line) of a /proc status file.
func parseProcStatus(b []byte) (euid uint32, groups []uint32, err error) {
	var seenUID, seenGroups bool
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		key, val, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(val)
		switch key {
		case "Uid":
			if len(fields) < 2 {
				return 0, nil, fmt.Errorf("bad Uid line %q", sc.Text())
			}
			if euid, err = parseID(fields[1]); err != nil {
				return 0, nil, err
			}
			seenUID = true
		case "Groups":
			groups = make([]uint32, 0, len(fields))
			for _, f := range fields {
				g, err := parseID(f)
				if err != nil {
					return 0, nil, err
				}
				groups = append(groups, g)
			}
			seenGroups = true
		}
	}
	if err := sc.Err(); err != nil {
		return 0, nil, err
	}
	if !seenUID || !seenGroups {
		return 0, nil, errors.New("no Uid or Groups line")
	}
	return euid, groups, nil
}

func parseID(s string) (uint32, error) {
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("bad id %q", s)
	}
	return uint32(v), nil
}
