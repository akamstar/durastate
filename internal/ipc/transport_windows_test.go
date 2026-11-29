//go:build windows

package ipc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/akamstar/durastate/pkg/api"
	"golang.org/x/sys/windows"
)

const usersSID = "S-1-5-32-545" // BUILTIN\Users: every interactive user

var pipeSeq atomic.Int64

func testPipe() string {
	return fmt.Sprintf(`\\.\pipe\dstate-test-%d-%d`, os.Getpid(), pipeSeq.Add(1))
}

func TestPipeSDDL(t *testing.T) {
	cases := []struct {
		owner, group, want string
	}{
		{"S-1-5-21-1-2-3-1001", "S-1-5-21-1-2-3-1010",
			"D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;S-1-5-21-1-2-3-1001)(A;;0x12008b;;;S-1-5-21-1-2-3-1010)"},
		{"S-1-5-18", "S-1-5-21-1-2-3-1010", "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x12008b;;;S-1-5-21-1-2-3-1010)"},
		{"S-1-5-21-1-2-3-1001", "", "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;S-1-5-21-1-2-3-1001)"},
		{"", "", "D:P(A;;GA;;;SY)(A;;GA;;;BA)"},
	}
	for _, c := range cases {
		if got := pipeSDDL(c.owner, c.group); got != c.want {
			t.Errorf("pipeSDDL(%q, %q) =\n%s\nwant\n%s", c.owner, c.group, got, c.want)
		}
	}
	// Clients must not get FILE_CREATE_PIPE_INSTANCE (FILE_APPEND_DATA).
	if clientAccess&windows.FILE_APPEND_DATA != 0 {
		t.Error("client access includes FILE_CREATE_PIPE_INSTANCE")
	}
}

func TestRoleOf(t *testing.T) {
	const (
		medium = 0x2000
		high   = 0x3000
	)
	own := owner{sid: "S-owner", integrity: high}
	cases := []struct {
		name string
		f    tokenFacts
		want api.Role
	}{
		{"system", tokenFacts{sid: "S-1-5-18", system: true, integrity: 0x4000}, api.RoleAdmin},
		{"elevated admin", tokenFacts{sid: "S-other", admin: true, integrity: high}, api.RoleAdmin},
		{"owner", tokenFacts{sid: "S-owner", integrity: high}, api.RoleAdmin},
		{"owner higher integrity", tokenFacts{sid: "S-owner", integrity: 0x4000}, api.RoleAdmin},
		{"owner not elevated", tokenFacts{sid: "S-owner", integrity: medium}, api.RoleNone},
		{"owner not elevated in group", tokenFacts{sid: "S-owner", integrity: medium, inGroup: true}, api.RoleOperator},
		{"group member", tokenFacts{sid: "S-other", integrity: medium, inGroup: true}, api.RoleOperator},
		{"other user", tokenFacts{sid: "S-other", integrity: high}, api.RoleNone},
	}
	for _, c := range cases {
		if got := roleOf(c.f, own); got != c.want {
			t.Errorf("%s: role %q, want %q", c.name, got, c.want)
		}
	}
	// An unknown SID never matches an unknown owner.
	if got := roleOf(tokenFacts{}, owner{}); got != api.RoleNone {
		t.Errorf("empty facts: role %q", got)
	}
}

// ownImpersonationToken returns the token of this process as an
// impersonation token, the kind clientToken returns.
func ownImpersonationToken(t *testing.T) windows.Token {
	t.Helper()
	var ptok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &ptok); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ptok.Close() }()
	var tok windows.Token
	if err := windows.DuplicateTokenEx(ptok, windows.TOKEN_QUERY, nil, windows.SecurityIdentification, windows.TokenImpersonation, &tok); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tok.Close() })
	return tok
}

func TestReadFactsOwnToken(t *testing.T) {
	own, err := currentOwner()
	if err != nil {
		t.Fatal(err)
	}
	if own.integrity < 0x2000 { // SECURITY_MANDATORY_MEDIUM_RID
		t.Errorf("owner integrity 0x%x below medium", own.integrity)
	}
	users, err := windows.StringToSid(usersSID)
	if err != nil {
		t.Fatal(err)
	}
	tok := ownImpersonationToken(t)

	f, err := readFacts(tok, users)
	if err != nil {
		t.Fatal(err)
	}
	if f.sid != own.sid || f.integrity != own.integrity {
		t.Errorf("facts %+v do not match the owner %+v", f, own)
	}
	if !f.inGroup {
		t.Error("not seen as a member of BUILTIN\\Users")
	}
	if !strings.Contains(f.user, `\`) {
		t.Errorf("user %q is not DOMAIN\\name", f.user)
	}
	if roleOf(f, own) != api.RoleAdmin {
		t.Errorf("own token role %q, want admin (owner rule)", roleOf(f, own))
	}

	f, err = readFacts(tok, nil)
	if err != nil || f.inGroup {
		t.Errorf("without group: inGroup %v, err %v", f.inGroup, err)
	}

	// A primary token is refused, not misread.
	var ptok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &ptok); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ptok.Close() }()
	if _, err := readFacts(ptok, nil); err == nil {
		t.Error("readFacts accepted a primary token")
	}
}

func TestIntegrityRID(t *testing.T) {
	for sid, want := range map[string]uint32{"S-1-16-8192": 0x2000, "S-1-16-12288": 0x3000, "S-1-16-16384": 0x4000} {
		if got, err := integrityRID(sid); err != nil || got != want {
			t.Errorf("integrityRID(%s) = 0x%x, %v", sid, got, err)
		}
	}
	for _, sid := range []string{"S-1-5-18", "S-1-16-", "S-1-16-x", "S-1-16-99999999999"} {
		if _, err := integrityRID(sid); err == nil {
			t.Errorf("integrityRID(%s) accepted", sid)
		}
	}
}

func TestLookupGroup(t *testing.T) {
	users, _ := windows.StringToSid(usersSID)
	name, dom, _, err := users.LookupAccount("") // localized name
	if err != nil {
		t.Fatal(err)
	}
	if got := lookupGroup(dom + `\` + name); got == nil || got.String() != usersSID {
		t.Errorf("lookupGroup(%s\\%s) = %v", dom, name, got)
	}
	if got := lookupGroup("dstate-no-such-group-for-tests"); got != nil {
		t.Errorf("missing group resolved to %v", got)
	}
	own, _ := currentOwner()
	sid, _ := windows.StringToSid(own.sid)
	if got := lookupGroup(accountName(sid)); got != nil {
		t.Errorf("a user account was accepted as a group: %v", got)
	}
}

// pipeServer runs a Server on a real pipe with the real identification.
func pipeServer(t *testing.T, group string) (addr string, logs *syncBuffer) {
	t.Helper()
	addr = testPipe()
	l, identify, err := Listen(ListenConfig{Address: addr, Group: group})
	if err != nil {
		t.Fatal(err)
	}
	logs = &syncBuffer{}
	srv, err := NewServer(Options{
		Identify: identify,
		Version:  "dstate test",
		Log:      slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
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
	return addr, logs
}

func TestPipeRoundTrip(t *testing.T) {
	addr, _ := pipeServer(t, usersSIDName(t))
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
	own, _ := currentOwner()
	sid, _ := windows.StringToSid(own.sid)
	if id.PID != os.Getpid() || id.User != accountName(sid) || id.Role != api.RoleAdmin {
		t.Errorf("identity %+v, want pid %d user %s admin", id, os.Getpid(), accountName(sid))
	}
}

// usersSIDName returns the localized DOMAIN\name of BUILTIN\Users.
func usersSIDName(t *testing.T) string {
	t.Helper()
	users, _ := windows.StringToSid(usersSID)
	name, dom, _, err := users.LookupAccount("")
	if err != nil {
		t.Fatal(err)
	}
	return dom + `\` + name
}

func TestPipeSecurityDescriptor(t *testing.T) {
	addr, _ := pipeServer(t, usersSIDName(t))
	nc, err := Dialer(addr)(ctxTimeout(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nc.Close() }()
	h := windows.Handle(nc.(interface{ Fd() uintptr }).Fd())
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	got := sd.String()
	t.Logf("pipe DACL: %s", got)
	own, _ := currentOwner()
	for _, want := range []string{";;;SY)", ";;;BA)", ";;;" + sddlTrustee(t, own.sid) + ")", "(A;;0x12008b;;;BU)"} {
		if !strings.Contains(got, want) {
			t.Errorf("DACL %s lacks %s", got, want)
		}
	}
}

// sddlTrustee returns how SDDL writes a SID: an alias for well-known
// accounts ("LA" for the built-in Administrator of CI runners), the SID
// string otherwise.
func sddlTrustee(t *testing.T, sid string) string {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString("D:(A;;FA;;;" + sid + ")")
	if err != nil {
		t.Fatal(err)
	}
	s := sd.String()
	return strings.TrimSuffix(s[strings.LastIndex(s, ";")+1:], ")")
}

func TestSDDLTrustee(t *testing.T) {
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	machine, _, _, err := windows.LookupSID("", host) // the local account domain
	if err != nil {
		t.Fatal(err)
	}
	if got := sddlTrustee(t, machine.String()+"-500"); got != "LA" {
		t.Errorf("built-in Administrator: %q", got)
	}
	if got := sddlTrustee(t, "S-1-5-21-1-2-3-1001"); got != "S-1-5-21-1-2-3-1001" {
		t.Errorf("plain account: %q", got)
	}
}

func TestPipeAddressInUse(t *testing.T) {
	addr, _ := pipeServer(t, "")
	_, _, err := Listen(ListenConfig{Address: addr})
	if !errors.Is(err, ErrAddressInUse) {
		t.Fatalf("second Listen = %v, want ErrAddressInUse", err)
	}
	t.Logf("second Listen: %v", err)
}

func TestPipeNotRunning(t *testing.T) {
	_, err := Dial(context.Background(), Dialer(testPipe()), "test")
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("err = %v, want ErrNotRunning", err)
	}
}

func TestPipeAnonymousClientRefused(t *testing.T) {
	addr, logs := pipeServer(t, "")
	nc, err := winio.DialPipe(addr, nil) // Anonymous level by default
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nc.Close() }()
	if _, err := io.WriteString(nc, `{"id":1,"method":"hello","params":{"protocol_version":1}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	_ = nc.SetReadDeadline(time.Now().Add(wait))
	line, err := newLineReader(nc, MaxResponseSize).next()
	if err != nil {
		t.Fatal(err)
	}
	r, _ := decodeResponse(line)
	if r.Error == nil || r.Error.Code != api.CodeForbidden {
		t.Fatalf("response %s, want forbidden", line)
	}
	if !strings.Contains(logs.String(), "anonymous client refused") {
		t.Errorf("refusal reason not logged:\n%s", logs)
	}
}

func TestPipeListenerClose(t *testing.T) {
	l, _, err := Listen(ListenConfig{Address: testPipe()})
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after Close = %v, want net.ErrClosed", err)
	}
}

func TestIdentifyNotAPipe(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close(); _ = b.Close() }()
	id, err := newIdentifier(owner{}, nil)(a)
	if err == nil || id.Role != api.RoleNone {
		t.Errorf("identity %+v, err %v", id, err)
	}
}

func TestPipeDialForbidden(t *testing.T) {
	// A pipe only SYSTEM may open: the dial is refused by its DACL.
	addr := testPipe()
	l, err := winio.ListenPipe(addr, &winio.PipeConfig{SecurityDescriptor: "D:P(A;;GA;;;SY)"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if isSystem(t) {
		t.Skip("running as SYSTEM")
	}
	_, err = Dialer(addr)(ctxTimeout(t))
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
}

func isSystem(t *testing.T) bool {
	own, err := currentOwner()
	if err != nil {
		t.Fatal(err)
	}
	return own.sid == localSystemSID
}

func TestBadAddresses(t *testing.T) {
	bad := `\.\notapipe\dstate`
	if _, _, err := Listen(ListenConfig{Address: bad}); err == nil || errors.Is(err, ErrAddressInUse) {
		t.Errorf("Listen(%s) = %v", bad, err)
	}
	_, err := Dialer(bad)(ctxTimeout(t))
	if err == nil || errors.Is(err, ErrNotRunning) || errors.Is(err, ErrForbidden) {
		t.Errorf("Dial(%s) = %v, want a plain connection error", bad, err)
	}
}

// handleConn is a net.Conn whose handle is not a pipe.
type handleConn struct {
	net.Conn
	h windows.Handle
}

func (c handleConn) Fd() uintptr { return uintptr(c.h) }

func TestIdentifyBadHandle(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close(); _ = b.Close() }()
	id, err := newIdentifier(owner{}, nil)(handleConn{Conn: a, h: windows.InvalidHandle})
	if err == nil || id.Role != api.RoleNone || !strings.Contains(err.Error(), "client token") {
		t.Errorf("identity %+v, err %v", id, err)
	}
	if _, err := clientToken(windows.InvalidHandle); err == nil {
		t.Error("clientToken accepted an invalid handle")
	}
}

func TestAccountName(t *testing.T) {
	unknown, _ := windows.StringToSid("S-1-5-21-1-2-3-4242")
	if got := accountName(unknown); got != "S-1-5-21-1-2-3-4242" {
		t.Errorf("unresolvable SID shown as %q", got)
	}
	everyone, _ := windows.StringToSid("S-1-1-0") // no domain part
	if got := accountName(everyone); got == "" || strings.Contains(got, `\`) {
		t.Errorf("Everyone shown as %q", got)
	}
}
