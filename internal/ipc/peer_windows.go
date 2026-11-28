//go:build windows

package ipc

import (
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"strings"
	"unsafe"

	"github.com/akamstar/durastate/pkg/api"
	"golang.org/x/sys/windows"
)

var procImpersonateNamedPipeClient = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateNamedPipeClient")

// owner is the account the daemon runs as.
type owner struct {
	sid       string
	integrity uint32 // mandatory integrity level RID
}

// tokenFacts is what the role depends on, read from a client token.
type tokenFacts struct {
	sid       string
	user      string // DOMAIN\name, or the SID when it cannot be resolved
	system    bool
	admin     bool // effective member of Administrators ("deny only" does not count)
	inGroup   bool
	integrity uint32
}

// roleOf applies the rules of ADR 0004. The daemon account is admin (it can
// kill the daemon anyway), unless the client runs at a lower integrity
// level: a non elevated process must not drive an elevated "dstate run".
func roleOf(f tokenFacts, own owner) api.Role {
	switch {
	case f.system || f.admin:
		return api.RoleAdmin
	case f.sid != "" && f.sid == own.sid && f.integrity >= own.integrity:
		return api.RoleAdmin
	case f.inGroup:
		return api.RoleOperator
	}
	return api.RoleNone
}

func currentOwner() (owner, error) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return owner{}, err
	}
	defer func() { _ = tok.Close() }()
	u, err := tok.GetTokenUser()
	if err != nil {
		return owner{}, err
	}
	il, err := integrityLevel(tok)
	if err != nil {
		return owner{}, err
	}
	return owner{sid: u.User.Sid.String(), integrity: il}, nil
}

// newIdentifier returns the function that identifies the client of a pipe
// connection from its token. On error the role is always none.
func newIdentifier(own owner, group *windows.SID) IdentifyFunc {
	return func(nc net.Conn) (Identity, error) {
		id := Identity{Role: api.RoleNone}
		f, ok := nc.(interface{ Fd() uintptr })
		if !ok {
			return id, errors.New("not a named pipe connection")
		}
		h := windows.Handle(f.Fd())
		var pid uint32
		if err := windows.GetNamedPipeClientProcessId(h, &pid); err == nil {
			id.PID = int(pid)
		}
		tok, err := clientToken(h)
		if err != nil {
			if errors.Is(err, windows.ERROR_CANT_OPEN_ANONYMOUS) {
				return id, errors.New("anonymous client refused: connect at the Identification impersonation level")
			}
			return id, fmt.Errorf("cannot read the client token: %w", err)
		}
		defer func() { _ = tok.Close() }()
		facts, err := readFacts(tok, group)
		if err != nil {
			return id, err
		}
		id.User = facts.user
		id.Role = roleOf(facts, own)
		return id, nil
	}
}

// clientToken returns the token of the pipe client, by impersonation. It
// runs on a dedicated, locked thread: if RevertToSelf failed, the thread
// would keep the client identity, so it is left locked and dies with its
// goroutine instead of going back to the scheduler.
func clientToken(h windows.Handle) (windows.Token, error) {
	type result struct {
		tok windows.Token
		err error
	}
	ch := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		if r, _, err := procImpersonateNamedPipeClient.Call(uintptr(h)); r == 0 {
			runtime.UnlockOSThread()
			ch <- result{err: fmt.Errorf("ImpersonateNamedPipeClient: %w", err)}
			return
		}
		var tok windows.Token
		err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &tok)
		if rerr := windows.RevertToSelf(); rerr != nil {
			if err == nil {
				_ = tok.Close()
			}
			ch <- result{err: fmt.Errorf("RevertToSelf: %w", rerr)}
			return // the thread stays locked and is destroyed
		}
		runtime.UnlockOSThread()
		ch <- result{tok: tok, err: err}
	}()
	r := <-ch
	return r.tok, r.err
}

// readFacts reads the role inputs from an impersonation token. Any error
// is returned: identification fails closed.
func readFacts(tok windows.Token, group *windows.SID) (tokenFacts, error) {
	var f tokenFacts
	u, err := tok.GetTokenUser()
	if err != nil {
		return f, fmt.Errorf("token user: %w", err)
	}
	sid := u.User.Sid
	f.sid = sid.String()
	f.user = accountName(sid)
	f.system = sid.IsWellKnown(windows.WinLocalSystemSid)
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return f, err
	}
	if f.admin, err = tok.IsMember(admins); err != nil {
		return f, fmt.Errorf("administrators membership: %w", err)
	}
	if group != nil {
		if f.inGroup, err = tok.IsMember(group); err != nil {
			return f, fmt.Errorf("group membership: %w", err)
		}
	}
	if f.integrity, err = integrityLevel(tok); err != nil {
		return f, fmt.Errorf("integrity level: %w", err)
	}
	return f, nil
}

func accountName(sid *windows.SID) string {
	acc, dom, _, err := sid.LookupAccount("")
	switch {
	case err != nil:
		return sid.String()
	case dom == "":
		return acc
	}
	return dom + `\` + acc
}

// integrityLevel returns the mandatory integrity RID of a token, e.g.
// 0x2000 (medium) or 0x3000 (high, elevated).
func integrityLevel(tok windows.Token) (uint32, error) {
	var n uint32
	err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, nil, 0, &n)
	if n == 0 {
		return 0, err
	}
	buf := make([]byte, n)
	if err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, &buf[0], n, &n); err != nil {
		return 0, err
	}
	label := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0]))
	return integrityRID(label.Label.Sid.String())
}

// integrityRID returns the last sub-authority of a mandatory label SID
// ("S-1-16-12288" is 0x3000). The string form avoids SID.SubAuthority,
// whose pointer arithmetic fails checkptr on Go-allocated buffers.
func integrityRID(sid string) (uint32, error) {
	if !strings.HasPrefix(sid, "S-1-16-") {
		return 0, fmt.Errorf("not an integrity label: %q", sid)
	}
	rid, err := strconv.ParseUint(sid[len("S-1-16-"):], 10, 32)
	if err != nil {
		return 0, fmt.Errorf("integrity label %q: %w", sid, err)
	}
	return uint32(rid), nil
}
