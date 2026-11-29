# 0011: IPC protocol between the daemon and its clients

- Status: accepted (2026-11-29)
- Builds on: ADR 0004 (transport security and caller identification)

## Context

The CLI, then the TUI and the REST API, drive and observe the daemon. They need quick calls (`status`, `stop`) and long streams (`logs -f`, `events -f`, sometimes open for days), often at the same time from one client. The protocol is public (`pkg/api`): other tools may speak it, so it must be simple, versioned and safe against a misbehaving client.

## Decision

**Transport**

- Windows: the named pipe `\\.\pipe\dstate`. Linux: `/run/dstate/dstate.sock`; macOS: `/var/run/dstate.sock`; Unix with `DSTATE_HOME`: `$DSTATE_HOME/dstate.sock`. No network port.
- `--ipc` or `DSTATE_IPC` selects another address, for the daemon and the clients alike (a test daemon next to the installed one).
- One daemon per address: on Windows the first pipe instance is exclusive; on Unix a `flock` on `<address>.lock` is held while listening. A socket left by a killed daemon (connection refused) is replaced; a file that is not a socket is never removed.

**Framing and messages**

- One JSON object per line, UTF-8, `\n` terminated. Requests are at most 1 MiB, responses at most 16 MiB. Unknown fields are ignored on both sides.
- Request: `{"id": 7, "method": "status", "params": {...}}`. The `id` is chosen by the client, positive, unique among its requests in flight.
- Response to a call: `{"id": 7, "result": ...}` or `{"id": 7, "error": {"code": "not_found", "message": "..."}}`.
- Stream: items `{"id": 7, "stream": ...}`, counts `{"id": 7, "dropped": 12}` when the client reads too slowly, then `{"id": 7, "end": true}` or a final error. `cancel {"id": 7}` stops a stream of the same connection.
- Error codes are stable (`bad_request`, `unknown_method`, `forbidden`, `not_found`, `unsupported_version`, `unavailable`, `internal`). Clients choose their message and exit code from the code, never from the text.

**Session**

- `hello {"protocol_version": 1, "client": "dstate 0.4.0"}` must be the first request, within 5 s. The daemon answers with its version, the role it gave the caller and the user name. The role comes from the OS identity of the connection (ADR 0004), never from the payload; `none` gets `forbidden` and the connection is closed.
- Versioning: one integer. Adding a method or a field keeps the version; removing a field or changing its meaning bumps it. A daemon accepts every version up to its own.
- Requests are multiplexed: each runs in its own goroutine, responses come back in any order, matched by `id`. A slow call never delays another one of the same connection.

**Methods (version 1)**

| Method | Role | Answer |
|---|---|---|
| `status {service?}` | operator | instances: state, pid, uptime, restarts, last exit, stop timeout |
| `service.start {name \| all}` | operator | `ok` once the start is requested |
| `service.stop {name \| all}` | operator | one stop report per instance, when done |
| `service.restart {name \| all, rolling}` | operator | stop reports, when done |
| `logs.tail {target, n, stdout, stderr}` | operator | last lines in memory (8 MiB at most) |
| `logs.follow {target, stdout, stderr, since?}` | operator | stream of lines, replaying those kept since `since` |
| `events.list {n, since?}` | operator | last events (1000 kept in memory) |
| `events.follow {history, n, since?}` | operator | stream of events, history first with no gap |
| `daemon.info` | operator | versions, pid, start time, config file, log directory, address |
| `daemon.shutdown` | admin | `ok`, then a graceful stop as on Ctrl+C |

- A stop runs to its end even if the client goes away: it uses the daemon context, not the request context, so a client that quits never turns a graceful stop into a kill.
- During a daemon shutdown, methods that change state answer `unavailable`; reads and streams are served until the services are stopped, then streams end.

**Limits**

- 64 connections (more get `unavailable`), 32 requests in flight per connection, 4 MiB write queue per connection. Stream items use at most three quarters of it, so that the `end` of a stream always fits.
- A slow stream reader misses items, which are counted and reported (`dropped`), as everywhere else in dstate; the supervisor and the log writers never wait for a client. A plain response that does not fit in the queue closes the connection.
- No idle timeout after `hello`. A panic in a handler answers `internal` and is logged; the daemon goes on.

## Consequences

- One connection serves a whole TUI (status, logs and events at once). The cost is a goroutine per request and a bounded queue per connection.
- `dstate logs -f` reads the history from the files, then follows through `logs.follow {since}`: a line may show twice, none is missed while fewer than 1000 lines per instance are written during the read. Without a daemon, it polls the files.
- A frozen daemon cannot be interrupted while a client writes to it: the CLI bounds every call (30 s, or the largest `stop_timeout` plus 10 s for stops).
- Plan 02b adds `apply` and persistent overrides on this protocol without changing its version.

## Evidence

- Unit tests on an in-memory transport: rights matrix built from the method table (a method added without a role fails), multiplexing, cancel, slow reader, write queue overflow, limits, shutdown, handler panic, no goroutine leak. The request decoder is fuzzed.
- Integration tests with real services, on Windows, Linux (as a user and as root) and macOS in CI: `status`, `stop`, `start`, `restart --rolling`, `events -f` receiving a crash, `logs -f` through the daemon, `daemon.shutdown`, second daemon refused, restart after a killed daemon (stale socket replaced).
