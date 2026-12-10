# Development notes

## Python to Go migration

ssh-turbo started as a zero-dependency Python 3 program. It is now a single
static Go binary (Go standard library only, still shelling out to the system
OpenSSH `ssh`). The goals were: no runtime to install on the target machine,
faster start-up (about 2 ms and 6 MB RSS instead of about 50 ms and 20 MB),
and a distribution model based on verified release binaries instead of
`git pull`.

### Decisions

- **Standard library only.** No `go.sum`, no third-party modules. SSH is done by
  executing `ssh`, never `x/crypto/ssh`, so `~/.ssh/config`, agents, jump hosts
  and `ControlMaster` behave exactly as they do for the user.
- **Behavioural parity first.** MCP tool names, schemas (including key order),
  descriptions, defaults, response texts, hint strings, socket paths
  (`<tempdir>/ssh-turbo-<uid>/<sha256[:16]>.sock`), facts cache path/JSON layout,
  `o1..oN` output ids (50 entries, LRU), exit codes (`126` read-only block,
  `124` timeout, `127` missing ssh binary) were ported verbatim. The offline
  `demo` output and the six token-benchmark rows were diffed against the Python
  output and are identical (the only drift is a 1-token difference in two rows
  caused by the shorter `NNNms` duration in the response header).
- **Python text semantics reproduced** in `internal/pycompat`: `str.splitlines`,
  `str.strip`, `shlex.quote/split`, `fnmatch`, `repr`, `round(x, 1)`, code-point
  based lengths and slicing (the compressor works on runes, not bytes), and
  invalid-UTF-8 replacement per byte.
- **Ordered JSON** (`internal/jsonx`): host facts keep insertion order when
  freshly probed and sorted order when read back from the cache, and are
  printed with `json.dumps` separators, exactly like before.
- **Lookahead emulation.** Go's RE2 has no lookahead, so the last read-only
  pattern (`>`/`>>` redirection except `>&N` and `/dev/null`) is evaluated by a
  small function that reproduces the original regex including its
  backtracking behaviour (for instance `>> /dev/null` is still blocked).
- **Hand-written ANSI scanner** replaces three regexes in `StripANSI`; a
  randomised differential test keeps it equivalent to the reference regexes.
- **Concurrency.** `exec.CommandContext` with a deadline replaces Python's
  `subprocess.run(timeout=...)`, stdout/stderr are drained concurrently and
  `WaitDelay` prevents a grandchild holding a pipe from hanging the call.
  `ssh_hosts` checks all ControlMaster sockets in parallel. Requests on the
  MCP stdio stream are still processed sequentially, so ordering is unchanged.
- **Version injection.** `internal/version.Version` defaults to `dev` and is set
  with `-ldflags "-X github.com/jfrmorales/ssh-turbo/internal/version.Version=vX.Y.Z"`.
  It is reported by `--version` and in the MCP `serverInfo`.

### Layout

See the repository layout in the README. Tests live next to the code
(`*_test.go`); `cmd/ssh-turbo/main_test.go` builds the real binary and drives it
over stdio, through a symlink, and checks `bash -n install.sh`.
`internal/testutil` holds a POSIX-`sh` stand-in for `ssh` (the Python tests used
a Python stub), shared by the tests and the benchmark tool.

### Deviations from the Python version

| Area | Change | Why |
| :--- | :--- | :--- |
| `update` | Downloads and verifies a release binary instead of `git pull --ff-only`; new `--check`; errors are printed even with `--quiet`; `dev` builds refuse to update | New distribution model; the old help text already promised "nothing but errors" |
| `install.sh` | Installs a binary (download + sha256, or `go build`); `--dir` is now the binary directory; new `--from-source`; Claude Desktop JSON is edited by the hidden helper `ssh-turbo register-desktop` instead of `python3` | No Python dependency; no `jq` requirement |
| `exec` argument parsing | `exec host --cwd /x ls` now parses `--cwd` as an option (argparse `REMAINDER` swallowed it into the command, so the documented examples never worked) | Fixes a latent bug; everything from the first non-option token after the host is still the verbatim command |
| `--help` text | Hand-written, Spanish like before, not byte-identical to argparse output; no unique-prefix abbreviation of long options | argparse is not available |
| Invalid numeric tool arguments (`"timeout": "abc"`) | Returned as a tool error instead of crashing the server loop | Robustness |
| Regex flavour | `ssh_output` grep and `readonly_hosts` use RE2/fnmatch; lookahead and backreferences in a grep fall back to a literal substring search | Go has no PCRE-style regex |
| Messages from the OS | `Failed to run ssh binary '...'` and JSON parse errors carry Go's error text instead of Python's | Different runtime |
| JSON whitespace | MCP responses use compact separators (`{"a":1}`); host facts keep the `json.dumps` style | Whitespace is not significant in JSON-RPC |
| `serverInfo.version` | `dev` / the release tag instead of `0.1.0` | Single source of truth is the build |

## Releasing

CI runs on the self-hosted Forgejo (Forgejo Actions); the GitHub repository only
receives Releases and never executes anything. There is deliberately no
`.github/` directory.

- `.forgejo/workflows/ci.yml` (push to `main` and pull requests): gofmt check,
  `go test -vet=all ./...`, `bash -n` of the shell scripts, and a build of
  every release target.
- `.forgejo/workflows/release.yml` (tag `v*`): runs the tests and then
  `scripts/publish-release.sh "$GITHUB_REF_NAME"`, which cross-compiles
  `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64` and
  `windows/amd64` (`CGO_ENABLED=0 -trimpath -ldflags "-s -w -X ...Version=<tag>"`),
  writes `checksums.txt` (sha256), waits until GitHub has the tag, creates the
  GitHub Release and uploads `ssh-turbo_<os>_<arch>[.exe]` plus
  `checksums.txt`. Re-running the job replaces existing assets instead of
  failing.
- Both workflows run in `docker.io/library/golang:1.27.4`, clone with plain git
  (no `actions/checkout`, the image has no node) and mount the named volumes
  `ssh-turbo-ci-gomod` and `ssh-turbo-ci-gocache` as Go caches. The runner only
  accepts volumes with that prefix.

### One-time setup of the release token

The Forgejo repository `utils/ssh-turbo` has the secret `GH_RELEASE_TOKEN`
(set 2026-12-10). Its value is the `gh` CLI OAuth token of `jfrmorales`
(`gh auth token`, scopes `repo`, `workflow`, `gist`, `read:org`), so it can
write to every GitHub repository of the account, not only this one.

- If `gh` is logged out or its token refreshed, the old token is revoked and
  the release job fails. Upload the new one with the Forgejo API
  (`PUT /api/v1/repos/utils/ssh-turbo/actions/secrets/GH_RELEASE_TOKEN`,
  body `{"data": "<token>"}`) or from **Settings, Actions, Secrets**.
- Narrower alternative: a fine-grained token restricted to
  `jfrmorales/ssh-turbo` with **Contents: Read and write** (GitHub only lets
  you create those from the web UI). The secret cannot be called `GITHUB_*`:
  Forgejo reserves that prefix.

If the secret is missing the release job fails saying so; the tag and the code
are already published, so set the secret and re-run the job.

### Cutting a release

```sh
make release V=0.2.0
```

`scripts/release.sh` checks you are on a clean `main`, runs gofmt and the
tests, creates the annotated tag `v0.2.0` and pushes it to every remote
(GitHub first, so the release job finds the tag there). Pushing the tag is what
starts the Forgejo pipeline. Before the push everything is undone on failure;
after it, nothing is rewritten and the script reports which remote needs the tag.

To try the publishing script without a real release:

```sh
GH_TOKEN=... scripts/publish-release.sh v9.9.9
```

(`GH_REPO`, `GH_API_URL` and `GH_UPLOAD_URL` override the target, which is how it
was tested against a fake API.)

### Self-update contract

`ssh-turbo update` reads the release JSON from `SSH_TURBO_RELEASE_URL` (default
the GitHub API `releases/latest`), looks for the asset named
`ssh-turbo_<GOOS>_<GOARCH>[.exe]` and for `checksums.txt` in `assets[]`, verifies
the sha256 and replaces the executable (temporary file in the same directory,
`0755`, `rename`; on Windows the running `.exe` is renamed to `.old` first).
Tags must look like `vX.Y.Z`. `install.sh` uses the stable
`<releases>/latest/download/<asset>` URLs, so it needs no JSON parsing.

## Problems found along the way

- `argparse.REMAINDER` made `exec host --cwd DIR cmd` run the command
  `--cwd DIR cmd`; fixed (see deviations).
- RE2 has no lookahead; the redirection guard is hand-coded and unit tested
  against the original semantics.
- A timed-out command can leave a grandchild holding the pipes open; handled
  with `WaitDelay` (the tests take a few seconds because of the `sleep` they use).
- Regex-based ANSI stripping was twice as slow as the Python version; the
  scanner brought `Compress()` on a 1,000-line log from about 1 ms to 0.4 ms.
- `go test` of `cmd/ssh-turbo` shells out to `go build`; it needs `go` in `PATH`
  (always true under `go test`).

## TODO

- Verify the Forgejo workflows on a real runner (the YAML mirrors the working
  deckman pipeline but has not run yet).
- Publish the first tagged release (`make release V=0.1.0`) so `install.sh` and
  `ssh-turbo update` have something to download; until then `install.sh` falls
  back to building from a clone.
- Optional: sign `checksums.txt` (the sha256 list protects against corruption,
  not against someone who can replace both files).
- Optional: unique-prefix abbreviation of long CLI options and byte-exact
  `--help` output, if anyone relies on them.
- Windows: no installer script; binaries are available from the Releases page.
