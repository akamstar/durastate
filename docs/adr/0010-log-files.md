# 0010: Log files, rotation and tailing

- Status: accepted (2026-11-22)
- Builds on: ADR 0006 (non-blocking capture)

## Context

ADR 0006 settled how output is captured without blocking the child. This record covers what happens next: how lines are written, rotated, kept in memory and read back. The file format is visible to users (they read and grep the files), and the rotation behavior matters on Windows, where an open file cannot always be renamed.

## Decision

**Writing**

- Each line is stamped when it is read from the pipe, not when it is written: a writer that falls behind does not shift times. Format: local time with offset and milliseconds (`2026-11-22T18:30:01.123+01:00 <text>`), or the raw text with `timestamps: false`.
- Files: `<log dir>/<service>/<n>.out.log` and `<n>.err.log`, or a single `<n>.log` with `merge_stderr`. Lifecycle events are written in the stdout file as `[dstate] started: pid 1234`, `[dstate] crashed: exit code 3`, so a file covering several runs can be read.
- The queue between the reader and the writer is bounded in bytes (1 MB per file), not in lines. The writer takes everything queued and writes it in blocks of up to 64 KB, flushing as soon as the queue is empty: lines show up at once at low rates, and in large writes at high rates.
- A full queue drops the line; the count is written as `[dstate] N lines dropped (log writer too slow)` once the writer catches up. Write errors (disk full) lose lines the same way; the first error and the recovery go to the daemon log, and the loss is marked in the file.
- Each process start gets a new line splitter: a partial line from a process that died is never glued to the next run. A last line without newline is written when the stream ends.

**Rotation**

- Built in, without `lumberjack`: it cannot open files with delete sharing on Windows, cannot use an injected clock, and keeps a goroutine per logger after `Close`.
- A file is renamed to `<n>.out-20261122T183001.123.log` (local time) before a write would take it past `max_size`; a line is never split between two files. Archives are kept by count (`max_files`) and age (`max_age`, read from the name), and gzipped through a temporary file so that a crash never leaves a truncated archive.
- On Windows, log files are opened with `FILE_SHARE_DELETE`, so `dstate logs -f` never blocks a rotation. When another program holds the file without that sharing (some editors), writing goes on in the current file and the rotation is retried every 10 s; there is no copy-truncate.
- Rotation settings, `timestamps` and `merge_stderr` apply to running instances without restart.

**Memory and tailing**

- Each instance keeps its last 1000 lines (1 MB at most) for live views. Subscriptions never block: a slow reader misses lines, which are counted.
- `dstate logs` reads the files directly (current file, then archives, gzipped or not, only as far as needed). `-f` polls the files and follows rotations. It will use the IPC when the daemon has one, files staying the fallback.

**Daemon log**

- `dstate.log` in the log directory: one JSON record per line (`log/slog`), fixed rotation at 10 MB with 5 compressed archives, level set by `--log-level` or `DSTATE_LOG_LEVEL`.
- The log directory is `DSTATE_LOG_DIR`, `$DSTATE_HOME/logs` when `DSTATE_HOME` is set, or the OS default (`C:\ProgramData\dstate\logs`, `/var/log/dstate`, `/Library/Logs/dstate`).

## Consequences

- Memory per instance is bounded at about 3 MB in the worst case (two queues and the ring), whatever the output rate or line length.
- Lines can still be dropped under extreme load or on a very slow disk; this is always written in the file.
- A line written between the history and the start of `dstate logs -f` may be printed twice, never lost.

## Evidence

| Check | Result |
|---|---|
| 20 MB/s of 100-byte lines for 5 s, real disk, two rotations with gzip (Windows 11) | 1,044,306 lines, **0 dropped**, longest blocked write 2 ms, heap 3 MB |
| Same on Linux (WSL) | 0 dropped |
| Disk slowed to 5 ms per write, 20 MB/s for 2 s | 56 % dropped, all reported; longest blocked write 1 ms |
| PoC E6 (line by line writer) for comparison | 1.1 % dropped at 20 MB/s |

A first measurement found 0.8 % dropped, all at startup: the first use of the local time zone reads the registry on Windows (about 40 ms), long enough to fill the queue. The time zone is now loaded when a log file is opened.
