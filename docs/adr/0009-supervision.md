# 0009: Process interface and supervision rules

- Status: accepted (2026-11-15)

## Context

The supervisor turns the restart settings of `dstate.yaml` into behavior: when to restart, how fast, when to give up, how to stop. These rules are visible to users (in `status`, events and alerts), so they are recorded here. The process layer must also hide the OS (Job Objects on Windows, process groups on Unix) from the rest of the code.

## Decision

**Process interface (`internal/proc`)**

- A `Process` is the started command **and all its descendants**. Graceful stop is not a single call: the caller composes `Signal`, `WaitTree` and `Kill`, so business rules (`stop_command`, timeouts) stay out of the OS layer.
- `Done` (main process exited) and `WaitTree` (no process of the tree left) are distinct: intermediates such as `cmd.exe` or `npm` may exit before the real worker (ADR 0003).
- The executable is resolved with the `PATH` (and `PATHEXT`) of the instance, not the daemon's. Relative `PATH` entries and the working directory are never searched, as in `os/exec`.
- On Windows the instance environment is merged case-insensitively: a `PATH` set in the `env` block replaces the system `Path`.
- Shell commands run through `cmd.exe /d /s /c "<line>"` (raw command line) or `sh -c`.
- Unix support is minimal (process group, `Pdeathsig` on Linux) until the Linux and macOS port.

**Lifecycle**

- One goroutine per instance owns its state; commands, process exits, `wait_for` results and timers are handled in turn. Time and jitter are injected, so all rules are tested in simulated time.
- A crash is an exit code outside `success_exit_codes`, a death by signal, or a **launch failure** (missing executable, bad `cwd`). A launch failure goes through the backoff like any crash, instead of retrying in a tight loop.
- Backoff: `initial`, multiplied by `multiplier` at each crash, capped at `max`, with up to 10 % jitter that never exceeds `max`. Reset after `stable_after` of continuous run.
- Crash loop: more than `max_restarts` crashes within `restart_window`. The `crash_loop` event is sent once; retries then follow `crash_loop_retry` with a multiplier of 2 (5 min, 10 min, 20 min, 40 min, 1 h) and send no alertable event. A retry that stays up for `stable_after` sends `recovered` and resets the crash window.
- `restart: always` restarts at once after a successful exit (a worker reaching `--time-limit`), **unless the process ran for less than one second**: then the backoff applies, without counting a crash. This prevents a busy loop on a command that exits immediately.
- `wait_for` is checked before **every** start, including restarts: an application that crashed because its database went down waits for it before starting again. After `wait_for.timeout`, `wait_timeout` is sent once and waiting goes on.
- `start_delay` applies to the first start of an instance only.
- A manual start resets the backoff, the crash window and the crash loop, but keeps the time of the first crash so that `recovered` is still sent.
- Events are published after the status snapshot is refreshed: a subscriber that reads the status on an event sees the matching state.

**Stopping**

- Sequence (ADR 0003): `stop_command`, then `stop_signal`, then wait for the whole tree, all within **one** `stop_timeout` budget counted from the stop request; then kill. A failing or stuck `stop_command` does not prevent the rest; its outcome is reported in the `stopped` event.
- `stop_command` runs in its own process tree with the instance environment and working directory.
- When several instances of a service stop together (service stop, daemon shutdown, scale down), each distinct rendered `stop_command` runs **once**: `messenger:stop-workers` already stops every worker. The command only runs once every instance has joined the stop; otherwise an instance could restart a worker stopped by another instance's command, and that worker would be killed at `stop_timeout`.
- A rolling restart stops instances one at a time, each with its own `stop_command` (known limit for framework-wide commands, see `project.md` 7.4).
- Daemon shutdown stops every service in parallel; a forced shutdown (second Ctrl+C in `dstate run`) kills what is left.

## Consequences

- Scaling, hot updates of restart settings and rolling restarts are available to the reconciler (`apply`), which is planned separately with the runtime overrides and `state.json`.
- `dstate run` gives a usable foreground daemon before the IPC and the Windows service exist.
- On Linux, only the group leader dies with the daemon; on macOS nothing does. Both are addressed by the Unix port.

## Evidence

| Check | Result |
|---|---|
| Tree of 7 processes, `Kill` then `WaitTree` | no survivor (Windows, Linux) |
| Supervising process killed abruptly | whole tree gone on Windows; group leader gone on Linux |
| `cmd /c <worker>` with CTRL_BREAK | tree done only after the worker finished its graceful stop |
| 3 PHP-like replicas with a shared `stop_command`, workers up for 1 h | one command run, no worker restarted, 3 graceful stops |
| Supervisor test coverage | 96 % (state machine scenarios in simulated time) |
