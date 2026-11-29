# 0004: IPC security and caller identification

- Status: accepted; Windows non-admin matrix pending (manual test)
- Risk addressed: R4
- Updated 2026-11-29 (plan 04): owner rule, narrower group rights, anonymous clients refused, Unix sockets. Protocol: ADR 0011.

## Decision

**Roles**

- `admin`: everything, `daemon.shutdown` included. `operator`: status, logs, events, start, stop, restart. `none`: the connection is refused.
- The role comes from the OS identity of the connection, read by the server once per connection, never from the payload.
- **Owner rule**: the account the daemon runs as is `admin`. It can already kill the daemon, so nothing new is granted. As a LocalSystem service that is SYSTEM; with `dstate run`, the user who started it. This replaces the dev option planned at first: there is no special mode.

**Windows**

- The pipe is created through `go-winio` with the SDDL `D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;<daemon account>)(A;;0x12008b;;;<dstate-users>)`. A missing group is left out (not installed yet, development run); the daemon account is left out when it is SYSTEM.
- The group gets read and `FILE_WRITE_DATA` (`0x12008b`), not `GRGW`: generic write on a pipe includes `FILE_CREATE_PIPE_INSTANCE`, which would let a member create instances of the pipe and pose as the daemon. The client asks for exactly these rights.
- The local group `dstate-users` is created at install time with `NetLocalGroupAdd`.
- Identification, after the first line is read: `ImpersonateNamedPipeClient` on a locked OS thread, `OpenThreadToken`, `RevertToSelf`. The role comes from the token: `admin` if SYSTEM, effective member of Administrators (not "deny only") or the daemon owner; `operator` if member of `dstate-users`; otherwise `none`.
- Owner guard: a client of the same account but with a **lower integrity level** than the daemon (a non-elevated shell facing an elevated `dstate run`) is not the owner, so the rule never bypasses UAC.
- The client connects with the **Identification** impersonation level (`DialPipeAccessImpLevel`): the server can read its token but cannot act on its behalf.
- **Anonymous clients are refused.** The first design fell back to the client process token (`GetNamedPipeClientProcessId`, `OpenProcessToken`), but the PID can be reused between the connection and the lookup, which could let a group member be identified as another process. Our client never connects anonymously.
- One daemon per name: the first pipe instance is exclusive; a second listener fails with `Access is denied`.

**Linux and macOS**

- Socket: `/run/dstate/dstate.sock` (Linux), `/var/run/dstate.sock` (macOS), `$DSTATE_HOME/dstate.sock` in portable mode. Parent directory created as `0755` if missing.
- Mode `0660` with the group `dstate` when it exists and the daemon can give the socket to it, `0600` otherwise (no error). The group is `dstate`, as `docker` or `libvirt`, not `dstate-users`; error messages name the right group for each OS.
- No `umask` (process wide, it would race with the log files): the socket is created in a private `0700` directory next to the address, gets its group and mode, then is renamed into place. There is no window with wrong rights.
- One daemon per address: a `flock` on `<address>.lock` is held while listening; the lock file is never removed (two daemons could otherwise lock two different files). With the lock held, an existing socket is probed: connection refused means stale (killed daemon), and it is replaced; an answer means another daemon, and startup fails. A file that is not a socket is never removed. Addresses too long for `connect` (104 or 108 bytes) are refused.
- Identification: Linux `SO_PEERCRED` (uid) and `SO_PEERGROUPS` (groups frozen at connect time, kernel 4.13+); older kernels fall back to `/proc/<pid>/status` with a check of the effective uid. macOS `LOCAL_PEERCRED` (`Xucred`). Role: `admin` for uid 0 or the daemon owner, `operator` for members of `dstate`, otherwise `none`.

**Second barrier**

- A caller with the role `none` that gets through (Unix socket with wrong rights) can only send `hello`, which answers `forbidden` and closes the connection. Rights are checked before the parameters are read. Refusals are written to the daemon log with the user and the PID.

## Consequences

- A **non-elevated** administrator (UAC) has Administrators as "deny only" and is treated as non-admin: `operator` if in the group, refused otherwise. Message: "access denied: run from an elevated terminal or add your account to the dstate-users group (then log off and on)". Unix: "run as root or add your account to the dstate group (then log in again)".
- Group membership only takes effect at the next logon (Windows) or login (Unix).
- macOS reports at most 16 groups through `LOCAL_PEERCRED`: a user in more groups may not be seen as a member of `dstate`.
- Open point for the Windows service (plan 07): with a delayed start, a local user can create `\\.\pipe\dstate` before the daemon and block the IPC, or answer clients in its place. Leads: the client checks the account of the server process (`GetNamedPipeServerProcessId`), the service retries and raises an alert.

## Evidence

PoC (`poc/pipe`), then plan 04 tests.

| Caller | Result |
|---|---|
| Elevated admin, daemon running as LocalSystem service | `role=admin`, admin action allowed (PoC) |
| Non-elevated admin, daemon of another account | `admin=false`, not admin (PoC) |
| Client at Anonymous level | refused (test) |
| Daemon owner, same integrity level | `admin` (test, Windows and Unix) |
| Unix group member, uid 0, other user | `operator`, `admin`, `none` (tests, as a user and as root) |
| Socket mode `0660` / `0600`, stale socket, second daemon | checked (tests, Linux and macOS) |
| Pipe DACL, second listener | `D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;<account>)(A;;0x12008b;;;<group>)`, second listener refused (test) |
| Non-admin member of `dstate-users` | to test manually |
| Non-elevated owner facing an elevated daemon | to test manually |
| User outside the group | to test manually |
