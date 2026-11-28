package ipc

import (
	"os"
	"slices"
	"testing"
)

func TestParseProcStatus(t *testing.T) {
	const ok = "Name:\tcat\nUid:\t1000\t1001\t1000\t1000\nGid:\t100\t100\t100\t100\nGroups:\t4 24 27 \n"
	euid, groups, err := parseProcStatus([]byte(ok))
	if err != nil || euid != 1001 || !slices.Equal(groups, []uint32{4, 24, 27}) {
		t.Errorf("got euid %d groups %v err %v", euid, groups, err)
	}
	euid, groups, err = parseProcStatus([]byte("Uid:\t0\t0\t0\t0\nGroups:\n"))
	if err != nil || euid != 0 || len(groups) != 0 {
		t.Errorf("no groups: got euid %d groups %v err %v", euid, groups, err)
	}
	for _, bad := range []string{
		"",
		"Uid:\t1000\t1000\t1000\t1000\n",        // no Groups
		"Groups:\t4\n",                          // no Uid
		"Uid:\t1000\nGroups:\t4\n",              // short Uid
		"Uid:\t1000\tx\t0\t0\nGroups:\t4\n",     // bad uid
		"Uid:\t1\t1\t1\t1\nGroups:\t4 -1\n",     // bad group
		"Uid:\t1\t99999999999\t1\t1\nGroups:\n", // out of range
	} {
		if _, _, err := parseProcStatus([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestProcGroups(t *testing.T) {
	groups, err := procGroups(os.Getpid(), uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range want {
		if !slices.Contains(groups, uint32(g)) {
			t.Errorf("groups %v lack %d", groups, g)
		}
	}
	// The pid now belongs to another user: refused.
	if _, err := procGroups(os.Getpid(), uint32(os.Geteuid())+1); err == nil {
		t.Error("uid mismatch accepted")
	}
	if _, err := procGroups(0, 0); err == nil {
		t.Error("pid 0 accepted")
	}
}

func TestPeerGroups(t *testing.T) {
	a, _ := socketPair(t)
	groups, err := peerGroups(a)
	if err != nil {
		t.Skipf("SO_PEERGROUPS unavailable (kernel before 4.13?): %v", err)
	}
	want, _ := procGroups(os.Getpid(), uint32(os.Geteuid()))
	slices.Sort(groups)
	slices.Sort(want)
	if !slices.Equal(groups, want) {
		t.Errorf("SO_PEERGROUPS %v, /proc %v", groups, want)
	}
}
