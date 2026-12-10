# ssh-turbo

Zero-dependency **MCP (Model Context Protocol) server** and **CLI** shipped as a single static Go binary (Go standard library only; it shells out to your system OpenSSH `ssh`) built to accelerate SSH workflows for AI agents (**Claude Code**, **Antigravity CLI**, **Claude Desktop**, **Synara**, and any stdio MCP client) while drastically reducing token consumption and network round-trips.

- **Zero external dependencies**: one self-contained binary. No Python, `pip`, `npm`, or virtual environments; Go is only needed if you want to build from source.
- **Non-interactive by design**: always runs with `BatchMode=yes` so hung password prompts never stall an agent.
- **Drop-in MCP + CLI**: runs as a newline-delimited JSON-RPC 2.0 stdio server by default, or interactively from your terminal.

---

## Why `ssh-turbo`?

Standard SSH usage in AI agents is slow and token-expensive: every command pays a fresh TCP/TLS/SSH handshake, multi-step diagnostics burn multiple agent turns, and noisy command output (ANSI colors, progress bars, repeated warnings, huge logs) floods the context window.

`ssh-turbo` optimizes every stage:

1. **Automatic SSH Multiplexing (`ControlMaster`)**
   Spawns and reuses persistent background OpenSSH master connections (`ControlPersist`, default `300` seconds) using short SHA-256 socket paths (`<tempdir>/ssh-turbo-<uid>/<sha256[:16]>.sock`, safely under the POSIX 104-byte Unix socket path limit). Child stdio streams are detached (`/dev/null`) so background master processes never hang `stdout`/`stderr` pipes. Stale sockets are cleaned up automatically, and multiplexing degrades gracefully if disabled (`control_persist: 0`) or on Windows.

2. **Single Round-Trip Batching (`ssh_batch`)**
   Executes multiple commands over a single SSH session via `sh -s`, framing each command with randomized cryptographic sentinels (`__SSHTURBO_<hex>__`). Returns per-command output and exit codes in one network round-trip and one agent turn.

3. **Token-Aware Output Compression + Spillover Buffer (`ssh_output`)**
   - Strips ANSI escape sequences (CSI, OSC, and single-char ESC codes) and collapses `\r` progress-bar overwrites to the final line state.
   - Collapses 3 or more consecutive identical lines (`[... repeated N more times]`) and deduplicates consecutive blank lines.
   - Applies head + tail truncation (~65% head / ~35% tail, snapping to line boundaries when possible) within configurable line and character budgets, preserving errors and summaries that typically appear at the end of logs.
   - Stores the full ANSI-cleaned output in a bounded in-memory LRU buffer (50 entries, IDs `o1`, `o2`, …) so agents can `grep` or paginate via `ssh_output` without re-executing SSH.

4. **Cached Host Facts (`ssh_host_info`)**
   Probes OS (`/etc/os-release`), kernel (`uname -srm`), CPU count, memory, root filesystem disk usage, and installed tools (`docker`, `podman`, `systemctl`, `git`, `python3`, `apt`, `dnf`, `pacman`, `nginx`, `caddy`) in a single SSH call and caches them on disk in `~/.cache/ssh-turbo/facts.json` (respecting `XDG_CACHE_HOME`, default 24-hour TTL).

5. **Server-Side Remote File Filtering (`ssh_read`)**
   Runs `grep -nE -i` or line-range slicing (`nl -ba | sed`) directly on the remote host before transferring data over SSH, returning total line count metadata alongside the matched or paginated lines.

6. **Read-Only Host Guardrails**
   Glob-matched `readonly_hosts` policy blocks mutating or destructive commands locally (returning exit code `126`) before any SSH process is spawned.

---

## Example Token Savings & Typical Workflow

Running `ssh-turbo demo` demonstrates the offline compression pipeline on a 156-line noisy service log (containing ANSI colors, `\r` download progress updates, 48 repeated warning lines, 94 `INFO` lines, and a trailing `ERROR`):

```text
1) Noisy log compression (ANSI + \r + 48 repeated lines + 94 INFO lines):
   Raw:        156 lines | ~2,116 tokens (8,462 chars)
   Compressed:  21 lines | ~  278 tokens (1,109 chars)
   Saved:      ~1,838 tokens (86.9%)
```

The agent receives the compact head + tail preview (including the trailing `ERROR` line) plus a spillover hint:

```text
[truncated: raw=156L (~2116 tok) -> 20L (~242 tok, 88.6% saved) | id=o1 | use ssh_output(output_id="o1", grep=..., start_line=...) to inspect]
```

And can immediately query the buffered output without touching SSH again:

```text
ssh_output(output_id="o1", grep="ERROR")
->
[o1 | host=prod-vps | total=147L | grep='ERROR' matched 1 lines | showing 1]
145: 2026-12-10T18:01:12Z ERROR db_pool: connection refused on 127.0.0.1:5432
```

### Recommended Agent Workflow

1. `ssh_hosts` — discover host aliases configured in `~/.ssh/config` and see active multiplexed connections.
2. `ssh_host_info` — check cached OS, hardware, and installed tools without wasting commands probing.
3. `ssh_batch` / `ssh_exec` / `ssh_read` — gather diagnostics in one round-trip or filter remote files server-side.
4. `ssh_output` — search (`grep`) or paginate through truncated outputs locally using the returned `output_id`.

---

## Benchmarks

All numbers below were produced by [`benchmarks/`](benchmarks/main.go) (`go run ./benchmarks`) using `ssh-turbo`'s built-in token estimator (`~4 chars/token`) and **default MCP tool limits** (`ssh_exec`: `60` lines / `4,000` chars; `ssh_batch`: `40` lines / `2,400` chars per command). Token counts are measured end-to-end on the full MCP tool responses (including metadata headers).

### Token & Context Reduction

| Scenario | Tool | Raw Lines | Raw Tokens | Sent Tokens | Saved | SSH Calls |
| :--- | :--- | ---: | ---: | ---: | ---: | ---: |
| Noisy deploy / Docker log | `ssh_exec` | 294 | 4,787 | 1,035 | **78.4%** | 1 |
| Large `journalctl` log (1,000 lines) | `ssh_exec` | 1,000 | 21,733 | 1,036 | **95.2%** | 1 |
| Verbose build / test output | `ssh_exec` | 520 | 7,632 | 632 | **91.7%** | 1 |
| Spillover grep on buffered log | `ssh_output` | 1,000 | 21,733 | 39 | **99.8%** | 0 |
| Server-side grep on 5,000-line file | `ssh_read` | 5,000 | 98,450 | 164 | **99.8%** | 1 |
| 5-command diagnostic bundle | `ssh_batch` | 325 | 6,436 | 1,381 | **78.5%** | 1 |

### Round-Trip & Agent Turn Reduction

| Workflow | Standard SSH | `ssh-turbo` (`ControlMaster` + `ssh_exec`) | `ssh-turbo` (`ControlMaster` + `ssh_batch` / cache) |
| :--- | :--- | :--- | :--- |
| 5-command host check | 5 handshakes, 5 agent turns | 1 handshake + 4 mux calls, 5 turns | **1 mux round-trip, 1 agent turn** |
| 10-command diagnostics | 10 handshakes, 10 agent turns | 1 handshake + 9 mux calls, 10 turns | **1 mux round-trip, 1 agent turn** |
| Follow-up `grep` on a truncated log | Re-run SSH (1 handshake, 1 turn) | `ssh_output`: **0 SSH calls** | `ssh_output`: **0 SSH calls** |
| Repeated host OS/tool discovery | Re-probe via SSH each session | `ssh_host_info`: **1 probe per 24h TTL** | **Local cache hit (~0.01 ms)** |

### Local Processing Overhead

Measured on Go `1.27.3` (`Linux x86_64`, 50 iterations per operation):

| Operation | Iterations | Median | p95 |
| :--- | ---: | ---: | ---: |
| `Compress() (1,000-line log)` | 50 | 0.369 ms | 0.863 ms |
| `OutputStore.Query(grep='ERROR') (1,000 lines)` | 50 | 0.145 ms | 0.187 ms |
| `FactsCache.Get() (warm JSON cache hit)` | 50 | 0.007 ms | 0.010 ms |
| `ParseSSHConfig() (50 hosts + Include)` | 50 | 0.091 ms | 0.182 ms |

Process start-up is effectively instant: `ssh-turbo --help` takes about 2 ms and ~6 MB of RSS (the previous Python implementation needed ~50 ms and ~20 MB).

### Reproducing & Live SSH Latency Benchmarks

Run the offline suite in table, Markdown, or JSON format:

```bash
go run ./benchmarks
go run ./benchmarks --format markdown
go run ./benchmarks --format json
make bench              # same thing through the Makefile
make bench-go           # testing.B micro-benchmarks (compress, store query, facts cache, ssh config parse)
```

To also measure real end-to-end SSH latency (Direct SSH vs warm `ControlMaster` vs `ssh_batch` vs `ssh_host_info` cold/cached) against one of your own hosts using safe read-only commands (`uname -sr`, `uptime`, `df -h /`, `free -h`, `id`):

```bash
go run ./benchmarks --host my-server --runs 5
```

---

## Installation

### Requirements

- OpenSSH client (`ssh`)
- `curl` or `wget` (installer only)
- Ensure `~/.local/bin` is in your `PATH`.

No Python, `pip`, `npm`, or `git` is needed. Go (1.27+) is only required to build from source.

### One-Line Install (New Machine)

```bash
curl -fsSL https://raw.githubusercontent.com/jfrmorales/ssh-turbo/main/install.sh | bash
```

This downloads the binary of the latest GitHub Release for your OS and architecture (Linux or macOS, `amd64` or `arm64`) into `~/.local/bin/ssh-turbo`, verifying its sha256 against the release's `checksums.txt`.

To pin a version, use a mirror, or install into another directory:

```bash
curl -fsSL https://raw.githubusercontent.com/jfrmorales/ssh-turbo/main/install.sh \
  | SSH_TURBO_VERSION=v0.2.0 SSH_TURBO_BASE_URL="https://mirror.example/ssh-turbo/releases" \
    bash -s -- --dir "$HOME/bin"
```

A mirror must serve `<base>/latest/download/<asset>` (or `<base>/download/<version>/<asset>` when pinned) plus `checksums.txt`, like GitHub Releases does.

### From an Existing Local Clone (build from source)

```bash
git clone https://github.com/jfrmorales/ssh-turbo.git
cd ssh-turbo
./install.sh               # builds with Go if it is installed, otherwise downloads the release
./install.sh --from-source # force a source build (requires Go)
```

A source build made from an untagged commit reports version `dev`; such a build cannot self-update (see [Updating](#updating--uninstalling)) and the auto-update timer is skipped.

### What `install.sh` Does

`install.sh` is idempotent and safe to re-run:

- Installs the binary atomically at `~/.local/bin/ssh-turbo`.
- Automatically registers `ssh-turbo` in any detected MCP client, pointing at the binary directly:
  - **Claude Code**: `claude mcp add -s user ssh-turbo -- ~/.local/bin/ssh-turbo`
  - **Antigravity CLI**: `agy mcp add ssh-turbo ~/.local/bin/ssh-turbo`
  - **Claude Desktop**: updates `claude_desktop_config.json` (on Linux and macOS) if its config directory exists.
- Enables a `systemd --user` timer (`ssh-turbo-update.timer`, firing 5 minutes after boot and every 6 hours, `Persistent=true`) that runs `ssh-turbo update --quiet`. On systems without `systemd --user` (such as macOS), it prints an equivalent `crontab` entry.

#### Installer Options

| Flag | Description |
| :--- | :--- |
| `--dir <path>` | Directory to install the binary into (defaults to `~/.local/bin`). |
| `--from-source` | Build from the local clone with Go instead of downloading a release. |
| `--no-mcp` | Skip registering `ssh-turbo` in Claude Code, Antigravity CLI, and Claude Desktop. |
| `--no-timer` | Skip configuring the periodic auto-update `systemd --user` timer. |
| `--uninstall` | Disable and remove the `systemd --user` timer, delete the installed binary, and remove MCP registrations. |
| `-h`, `--help` | Show installer usage help. |

### Manual Install (any platform, including Windows)

Download `ssh-turbo_<os>_<arch>[.exe]` and `checksums.txt` from the [Releases page](https://github.com/jfrmorales/ssh-turbo/releases), verify the checksum, make the file executable, and put it anywhere on your `PATH`. Windows runs in direct (non-multiplexed) SSH mode.

### Manual MCP Client Configuration (Synara, Cursor, etc.)

Add the following entry to your client's `mcpServers` configuration:

```json
{
  "mcpServers": {
    "ssh-turbo": {
      "command": "/path/to/.local/bin/ssh-turbo",
      "args": []
    }
  }
}
```

### Updating & Uninstalling

ssh-turbo updates itself from GitHub Releases (no `git pull`):

```bash
ssh-turbo update            # download, verify sha256 and atomically replace the running binary
ssh-turbo update --check    # only report whether a newer release exists
ssh-turbo update --quiet    # silent unless an error occurs (what the timer runs)
```

`update` queries `https://api.github.com/repos/jfrmorales/ssh-turbo/releases/latest` (override with `SSH_TURBO_RELEASE_URL` for a mirror), downloads the asset matching your OS/architecture, checks it against `checksums.txt`, writes a temporary file next to the binary and renames it into place. It never downgrades. A binary built from source without a version tag (`dev`) refuses to update and says so.

Uninstall binary, timer, and MCP entries:

```bash
./install.sh --uninstall
```

---

## MCP Tools Reference

`ssh-turbo` communicates over stdio using newline-delimited JSON-RPC 2.0 and supports MCP protocol versions `2025-03-26` and `2024-11-05`.

### 1. `ssh_hosts`

Lists concrete host aliases parsed from `~/.ssh/config` (including `Include` directives; ignores wildcard `Host` patterns and `Match` blocks) and marks hosts with an active `ControlMaster` socket (`[mux:active]`).

| Parameter | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `refresh` | `boolean` | `true` | Re-read `~/.ssh/config` from disk. |

### 2. `ssh_host_info`

Returns compact cached facts for a host (`host`, `uname`, `os`, `id`, `cpus`, `mem`, `disk_root`, `tools`, `multiplexed`, `cached_at`). Probes once via SSH and caches locally.

| Parameter | Type | Required | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `host` | `string` | Yes | — | SSH host alias or `user@host`. |
| `refresh` | `boolean` | No | `false` | Bypass the local cache and probe the host again. |

### 3. `ssh_exec`

Runs a single remote shell command over multiplexed SSH with ANSI stripping, repetition collapsing, and head+tail truncation.

| Parameter | Type | Required | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `host` | `string` | Yes | — | SSH host alias or `user@host`. |
| `command` | `string` | Yes | — | Shell command to run remotely. |
| `cwd` | `string` | No | `null` | Optional remote working directory (`cd -- <cwd> && <command>`). |
| `max_lines` | `integer` | No | `60` | Maximum output lines before head+tail truncation (`default_max_lines`). |
| `max_chars` | `integer` | No | `4000` | Maximum output characters before truncation (`default_max_chars`). |
| `timeout` | `integer` | No | `30` | Command timeout in seconds (`default_timeout`). |
| `raw` | `boolean` | No | `false` | Return full ANSI-cleaned output without truncation or saving to spillover buffer. |

Responses include a compact metadata header:

```text
[host=prod-vps exit=0 42ms mux tokens=2116->278]
```

### 4. `ssh_batch`

Runs multiple commands on a host in a **single SSH round-trip** (`sh -s`) and returns compact per-command sections.

| Parameter | Type | Required | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `host` | `string` | Yes | — | SSH host alias or `user@host`. |
| `commands` | `array` | Yes | — | List of command strings or `{"name": "...", "cmd": "..."}` objects. |
| `cwd` | `string` | No | `null` | Optional remote working directory for the batch script. |
| `stop_on_error` | `boolean` | No | `false` | Stop executing remaining commands on the first non-zero exit code. |
| `max_lines_per_cmd` | `integer` | No | `40` | Maximum lines per command section before truncation. |
| `max_chars_per_cmd` | `integer` | No | `2400` | Maximum characters per command section before truncation. |
| `timeout` | `integer` | No | `60` | Batch timeout in seconds (`max(default_timeout, 60)` when omitted). |

### 5. `ssh_read`

Reads a line range or regex match from a remote file, filtering on the server before transferring output.

| Parameter | Type | Required | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `host` | `string` | Yes | — | SSH host alias or `user@host`. |
| `path` | `string` | Yes | — | Remote file path. |
| `start_line` | `integer` | No | `1` | 1-based start line (or match offset when `grep` is set). |
| `lines` | `integer` | No | `120` | Number of lines to return (clamped to `1..400`). |
| `grep` | `string` | No | `null` | Optional extended regex (`grep -nE -i`) to filter lines remotely. |
| `timeout` | `integer` | No | `30` | Timeout in seconds (`default_timeout`). |

### 6. `ssh_output`

Queries a previously truncated `ssh_exec` or `ssh_batch` output stored in memory by `output_id` without re-running SSH.

| Parameter | Type | Required | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `output_id` | `string` | Yes | — | Output ID from a truncation hint (e.g. `"o1"`). |
| `grep` | `string` | No | `null` | Optional regex (falls back to literal substring if invalid regex). |
| `start_line` | `integer` | No | `1` | 1-based line number or match offset. |
| `lines` | `integer` | No | `80` | Number of lines to return (clamped to `1..400`). |
| `ignore_case` | `boolean` | No | `true` | Case-insensitive `grep` matching. |

---

## CLI Usage

Running `ssh-turbo` with no subcommand (or `ssh-turbo mcp`) starts the stdio MCP server. All other subcommands run directly in your terminal:

```bash
# Show version
ssh-turbo --version

# List hosts from ~/.ssh/config and active ControlMaster sockets
ssh-turbo hosts

# Show cached host facts (or probe again with --refresh)
ssh-turbo info my-server
ssh-turbo info my-server --refresh

# Execute a single command with compression
ssh-turbo exec my-server "journalctl -n 200 --no-pager"
ssh-turbo exec my-server --cwd /srv/app --max-lines 100 --timeout 60 "git status"
ssh-turbo exec my-server --raw "cat /etc/os-release"

# Execute multiple commands in one SSH round-trip
ssh-turbo batch my-server "uptime" "df -h /" "free -h"
ssh-turbo batch my-server --cwd /srv/app "git rev-parse --short HEAD" "docker compose ps"

# Run the offline compression & spillover grep demo
ssh-turbo demo

# Update to the latest release (or just check)
ssh-turbo update [--quiet] [--check]
```

### CLI Options Summary

- `exec <host> <command...>`: `--cwd DIR`, `--max-lines N` (default `60`), `--max-chars N` (default `4000`), `--timeout SEC` (default `30`), `--raw`
- `batch <host> <commands...>`: `--cwd DIR`
- `info <host>`: `--refresh`
- `update`: `--quiet`, `--check`

For `exec`, options may appear before the host or between the host and the command; everything from the first non-option token after the host is the remote command, passed through verbatim.

---

## Configuration & Environment Variables

Create `~/.config/ssh-turbo/config.json` (or `$XDG_CONFIG_HOME/ssh-turbo/config.json`) to override defaults:

```json
{
  "control_persist": 300,
  "connect_timeout": 10,
  "default_timeout": 30,
  "default_max_lines": 60,
  "default_max_chars": 4000,
  "facts_ttl_seconds": 86400,
  "readonly_hosts": ["prod-*", "*.prod"],
  "ssh_binary": "ssh"
}
```

### Configuration Keys

| Key | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `control_persist` | `int` | `300` | OpenSSH `ControlPersist` lifetime in seconds (`0` disables multiplexing). |
| `connect_timeout` | `int` | `10` | SSH `ConnectTimeout` in seconds. |
| `default_timeout` | `int` | `30` | Default command timeout in seconds for `ssh_exec` / `ssh_read`. |
| `default_max_lines` | `int` | `60` | Default maximum output lines for `ssh_exec`. |
| `default_max_chars` | `int` | `4000` | Default maximum output characters for `ssh_exec`. |
| `facts_ttl_seconds` | `int` | `86400` | Host facts cache TTL in seconds (`0` disables expiration). |
| `readonly_hosts` | `list[str]` | `[]` | Case-sensitive shell-style glob patterns (`*`, `?`, `[seq]`) for read-only hosts. |
| `ssh_binary` | `str` | `"ssh"` | Path or name of the SSH executable to invoke. |

### Environment Variables

| Variable | Scope | Description |
| :--- | :--- | :--- |
| `SSH_TURBO_READONLY_HOSTS` | Runtime | Comma-separated glob patterns appended to `readonly_hosts` (e.g., `"prod-*,db-*"`). |
| `SSH_TURBO_CONTROL_PERSIST` | Runtime | Overrides `control_persist` in seconds (`0` disables multiplexing). |
| `SSH_TURBO_SSH_BIN` | Runtime | Overrides `ssh_binary`. |
| `XDG_CONFIG_HOME` | Runtime | Base directory for `ssh-turbo/config.json` (defaults to `~/.config`). |
| `XDG_CACHE_HOME` | Runtime | Base directory for `ssh-turbo/facts.json` (defaults to `~/.cache`). |
| `SSH_TURBO_RELEASE_URL` | Runtime (`update`) | Release metadata endpoint used by `ssh-turbo update` (defaults to the GitHub API `releases/latest` URL). |
| `SSH_TURBO_VERSION` | Installer | Pin `install.sh` to a release tag (e.g. `v0.2.0`) instead of the latest. |
| `SSH_TURBO_BASE_URL` | Installer | Base URL of the releases (mirror) used by `install.sh`. |
| `SSH_TURBO_DIR` | Installer | Install directory for `install.sh` (same as `--dir`, defaults to `~/.local/bin`). |

### File Locations

| Path | Purpose |
| :--- | :--- |
| `~/.config/ssh-turbo/config.json` | Optional runtime configuration file. |
| `~/.cache/ssh-turbo/facts.json` | Persistent host facts cache (`0700` directory). |
| `<tempdir>/ssh-turbo-<uid>/<sha256[:16]>.sock` | OpenSSH `ControlMaster` Unix domain sockets (`0700` directory). |
| `~/.local/bin/ssh-turbo` | Binary installed by `install.sh` (and replaced in place by `ssh-turbo update`). |

---

## Read-Only Guardrails & Security Notes

When a target `host` matches any pattern in `readonly_hosts` (e.g., `prod-*`, `*.prod`, `db-?`), `ssh-turbo` checks every command in `ssh_exec` and every item in `ssh_batch` **before** running `ssh`. Commands containing any of the following patterns (including prefixed with `sudo` or chained via `;`, `&`, or `|`) are rejected locally with exit code `126`:

- **Filesystem modifications**: `rm`, `mv`, `cp`, `rmdir`, `mkdir`, `touch`, `chmod`, `chown`, `chgrp`, `ln`, `install`, `truncate`, `shred`
- **Disk & mount operations**: `dd`, `mkfs*`, `fdisk`, `parted`, `wipefs`, `mount`, `umount`
- **Power / reboot**: `shutdown`, `reboot`, `poweroff`, `halt`, `init 0`, `init 6`
- **Service state changes**: `systemctl start|stop|restart|reload|enable|disable|mask|unmask|daemon-reload`, `service <name> start|stop|restart|reload`
- **Package manager mutations**: `apt`, `apt-get`, `dnf`, `yum`, `pacman`, `zypper`, `apk`, `pip`, `pip3`, `npm` (`install`, `remove`, `purge`, `upgrade`, `dist-upgrade`, `autoremove`, `update`)
- **Docker mutations**: `docker run|rm|rmi|stop|kill|restart|exec`, `docker compose up|down|restart|rm`
- **In-place edits & file writes**: `sed -i`, `tee`, and shell output redirections (`>` / `>>`) other than file descriptor redirects (`>&2`) or `/dev/null`

> [!NOTE]
> `readonly_hosts` is a client-side safety guardrail to prevent accidental agent mutations—it is **not** a substitute for server-side OS permissions, `sudoers` rules, or restricted SSH keys.

Additional security practices:
- Runs `ssh` with `BatchMode=yes` using your existing `~/.ssh/config`, keys, and `ssh-agent`.
- Creates cache and control socket directories with `0700` permissions.
- `ssh_batch` uses a fresh `crypto/rand` 8-byte hex sentinel per invocation to isolate command boundaries.

---

## Architecture & Development

### Repository Layout

```text
go.mod                         # module github.com/jfrmorales/ssh-turbo (standard library only)
cmd/ssh-turbo/main.go          # entrypoint
internal/
  ├── cli/                     # subcommands, argument parsing, demo, update wiring
  ├── mcp/                     # JSON-RPC 2.0 stdio MCP server, tool handlers & schemas
  ├── sshrunner/               # ControlMaster lifecycle, exec, batching, remote read, host probe, read-only guard
  ├── compressor/              # ANSI/CR stripping, line deduplication, head+tail truncation
  ├── store/                   # Bounded LRU spillover OutputStore & disk-backed FactsCache
  ├── config/                  # Config/env loading, ~/.ssh/config parser, socket paths
  ├── update/                  # Release check, sha256 verification, atomic self-replacement
  ├── version/                 # Version string injected with -ldflags
  └── pycompat, jsonx, testutil  # small helpers (text semantics, ordered JSON, test ssh stub)
benchmarks/main.go             # Offline & optional live SSH benchmark suite
scripts/                       # release.sh (tag + push), publish-release.sh (build + GitHub Release)
install.sh                     # Idempotent installer, MCP registrar, and systemd timer setup
Makefile                       # build / test / bench / lint / dist / release
.forgejo/workflows/            # CI and release pipelines
```

See [DEVELOPMENT.md](DEVELOPMENT.md) for design decisions and the release procedure.

### Platform Support

- **Linux & macOS**: Full support including `ControlMaster` connection multiplexing (`systemd --user` auto-update timer on Linux; `crontab` hint on macOS).
- **Windows**: Runs in direct (non-multiplexed) SSH mode automatically (multiplexing is disabled when no socket path is available).

### Building & Running Tests

```bash
make build        # ./bin/ssh-turbo (version "dev")
make test         # go test -vet=all ./...
make race         # go test -race ./...
make lint         # gofmt + go vet + shellcheck
./bin/ssh-turbo demo
```

---

## License

[MIT License](LICENSE)
