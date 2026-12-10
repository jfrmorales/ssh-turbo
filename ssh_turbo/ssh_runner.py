"""OpenSSH runner with safe ControlMaster multiplexing, batching, and read-only guard."""

from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path
import re
import secrets
import shlex
import subprocess
import time
from typing import Any

from .config import TurboConfig, control_socket_path, is_readonly_host

# Patterns that indicate mutating or destructive commands when readonly_hosts matches.
_READONLY_BLOCK_PATTERNS: list[tuple[re.Pattern[str], str]] = [
    (re.compile(r"(?:^|[;&|]\s*)(?:sudo\s+)?(?:rm|mv|cp|rmdir|mkdir|touch|chmod|chown|chgrp|ln|install|truncate|shred)\b"), "filesystem modification"),
    (re.compile(r"(?:^|[;&|]\s*)(?:sudo\s+)?(?:dd|mkfs(?:\.\w+)?|fdisk|parted|wipefs|mount|umount)\b"), "disk/mount operation"),
    (re.compile(r"(?:^|[;&|]\s*)(?:sudo\s+)?(?:shutdown|reboot|poweroff|halt|init\s+[06])\b"), "power/reboot operation"),
    (re.compile(r"(?:^|[;&|]\s*)(?:sudo\s+)?systemctl\s+(?:start|stop|restart|reload|enable|disable|mask|unmask|daemon-reload)\b"), "systemd state change"),
    (re.compile(r"(?:^|[;&|]\s*)(?:sudo\s+)?service\s+\S+\s+(?:start|stop|restart|reload)\b"), "service state change"),
    (re.compile(r"(?:^|[;&|]\s*)(?:sudo\s+)?(?:apt(?:-get)?|dnf|yum|pacman|zypper|apk|pip3?|npm)\s+(?:install|remove|purge|upgrade|dist-upgrade|autoremove|update)\b"), "package manager mutation"),
    (re.compile(r"(?:^|[;&|]\s*)(?:sudo\s+)?docker\s+(?:run|rm|rmi|stop|kill|restart|exec|compose\s+(?:up|down|restart|rm))\b"), "docker mutation"),
    (re.compile(r"(?:^|[;&|]\s*)sed\s+[^|;\n]*-i\b"), "in-place sed edit"),
    (re.compile(r"(?:^|[;&|]\s*)(?:sudo\s+)?tee\b"), "tee file write"),
    (re.compile(r"(?:>>?)\s*(?!&[0-9]|/dev/null)\S+"), "shell output redirection"),
]


@dataclass
class ExecResult:
    stdout: str
    stderr: str
    exit_code: int
    duration_ms: int
    multiplexed: bool
    blocked: bool = False


@dataclass
class BatchItemResult:
    index: int
    name: str
    command: str
    output: str
    exit_code: int | None


@dataclass
class BatchResult:
    items: list[BatchItemResult]
    exit_code: int
    duration_ms: int
    multiplexed: bool
    blocked: bool = False
    error: str | None = None


def check_readonly_command(host: str, command: str, cfg: TurboConfig) -> str | None:
    """Return an error reason if host is read-only and command looks mutating."""
    if not is_readonly_host(host, cfg.readonly_hosts):
        return None
    for pattern, label in _READONLY_BLOCK_PATTERNS:
        if pattern.search(command):
            return f"Blocked by read-only policy for host '{host}' ({label})."
    return None


def _base_ssh_args(cfg: TurboConfig) -> list[str]:
    return [
        cfg.ssh_binary,
        "-o",
        "BatchMode=yes",
        "-o",
        f"ConnectTimeout={cfg.connect_timeout}",
    ]


def check_master_alive(host: str, cfg: TurboConfig, sock_path: Path | None = None) -> bool:
    sock = sock_path if sock_path is not None else control_socket_path(host)
    if sock is None or not sock.exists():
        return False
    cmd = [cfg.ssh_binary, "-O", "check", "-S", str(sock), host]
    try:
        res = subprocess.run(
            cmd,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            timeout=5,
            check=False,
        )
        return res.returncode == 0
    except (OSError, subprocess.SubprocessError):
        return False


def _ensure_master(host: str, cfg: TurboConfig) -> tuple[Path | None, bool]:
    """Ensure a background ControlMaster exists without hanging child stdio pipes."""
    if cfg.control_persist <= 0:
        return None, False
    sock = control_socket_path(host)
    if sock is None:
        return None, False

    if check_master_alive(host, cfg, sock):
        return sock, True

    # Remove stale socket file if check failed.
    if sock.exists():
        try:
            sock.unlink()
        except OSError:
            pass

    cmd = [
        *_base_ssh_args(cfg),
        "-M",
        "-N",
        "-f",
        "-o",
        f"ControlPersist={cfg.control_persist}",
        "-S",
        str(sock),
        host,
    ]
    try:
        res = subprocess.run(
            cmd,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            timeout=max(5, cfg.connect_timeout + 5),
            check=False,
        )
        if res.returncode == 0:
            return sock, True
    except (OSError, subprocess.SubprocessError):
        pass
    return None, False


def _build_exec_ssh_cmd(host: str, cfg: TurboConfig, sock: Path | None) -> list[str]:
    args = _base_ssh_args(cfg)
    if sock is not None:
        args.extend(["-o", "ControlMaster=no", "-S", str(sock)])
    else:
        args.extend(["-o", "ControlMaster=no"])
    args.append(host)
    return args


def exec_command(
    host: str,
    command: str,
    cfg: TurboConfig,
    cwd: str | None = None,
    timeout: int | None = None,
) -> ExecResult:
    """Execute a single remote command over SSH, reusing ControlMaster when available."""
    blocked_reason = check_readonly_command(host, command, cfg)
    if blocked_reason:
        return ExecResult(
            stdout="",
            stderr=blocked_reason,
            exit_code=126,
            duration_ms=0,
            multiplexed=False,
            blocked=True,
        )

    effective_cmd = f"cd -- {shlex.quote(cwd)} && {command}" if cwd else command
    eff_timeout = timeout or cfg.default_timeout

    t0 = time.monotonic()
    sock, multiplexed = _ensure_master(host, cfg)
    ssh_cmd = [*_build_exec_ssh_cmd(host, cfg, sock), "--", effective_cmd]

    try:
        proc = subprocess.run(
            ssh_cmd,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            timeout=eff_timeout,
            check=False,
        )
        dur = int((time.monotonic() - t0) * 1000)
        return ExecResult(
            stdout=proc.stdout.decode("utf-8", errors="replace"),
            stderr=proc.stderr.decode("utf-8", errors="replace"),
            exit_code=proc.returncode,
            duration_ms=dur,
            multiplexed=multiplexed,
        )
    except subprocess.TimeoutExpired as exc:
        dur = int((time.monotonic() - t0) * 1000)
        out = exc.stdout.decode("utf-8", errors="replace") if isinstance(exc.stdout, bytes) else (exc.stdout or "")
        err = exc.stderr.decode("utf-8", errors="replace") if isinstance(exc.stderr, bytes) else (exc.stderr or "")
        msg = f"Command timed out after {eff_timeout}s."
        return ExecResult(
            stdout=out,
            stderr=f"{err}\n{msg}".strip(),
            exit_code=124,
            duration_ms=dur,
            multiplexed=multiplexed,
        )
    except OSError as exc:
        dur = int((time.monotonic() - t0) * 1000)
        return ExecResult(
            stdout="",
            stderr=f"Failed to run ssh binary '{cfg.ssh_binary}': {exc}",
            exit_code=127,
            duration_ms=dur,
            multiplexed=False,
        )


def build_batch_script(
    commands: list[tuple[str, str]],
    sentinel: str,
    cwd: str | None = None,
    stop_on_error: bool = False,
) -> str:
    """Build a POSIX /bin/sh script that runs multiple commands with framed output markers."""
    lines: list[str] = []
    if cwd:
        lines.append(f"cd -- {shlex.quote(cwd)} || exit $?")

    for idx, (_name, cmd) in enumerate(commands):
        lines.append(f"printf '%s\\n' {shlex.quote(f'{sentinel}:START:{idx}')}")
        lines.append("{")
        lines.append(cmd)
        lines.append("} 2>&1")
        lines.append("_ssht_rc=$?")
        lines.append(f"printf '\\n%s:%d\\n' {shlex.quote(f'{sentinel}:END:{idx}')} \"$_ssht_rc\"")
        if stop_on_error:
            lines.append('if [ "$_ssht_rc" -ne 0 ]; then exit "$_ssht_rc"; fi')
    return "\n".join(lines) + "\n"


def parse_batch_output(
    raw_stdout: str,
    commands: list[tuple[str, str]],
    sentinel: str,
) -> list[BatchItemResult]:
    """Split sentinel-framed batch stdout back into per-command results."""
    start_re = re.compile(rf"^{re.escape(sentinel)}:START:(\d+)$")
    end_re = re.compile(rf"^{re.escape(sentinel)}:END:(\d+):(-?\d+)$")

    sections: dict[int, list[str]] = {i: [] for i in range(len(commands))}
    codes: dict[int, int | None] = {i: None for i in range(len(commands))}
    current_idx: int | None = None

    for line in raw_stdout.splitlines():
        m_start = start_re.match(line)
        if m_start:
            current_idx = int(m_start.group(1))
            continue
        m_end = end_re.match(line)
        if m_end:
            idx = int(m_end.group(1))
            codes[idx] = int(m_end.group(2))
            if current_idx == idx:
                current_idx = None
            continue
        if current_idx is not None and current_idx in sections:
            sections[current_idx].append(line)

    results: list[BatchItemResult] = []
    for idx, (name, cmd) in enumerate(commands):
        body = "\n".join(sections[idx]).strip("\n")
        results.append(
            BatchItemResult(
                index=idx,
                name=name,
                command=cmd,
                output=body,
                exit_code=codes[idx],
            )
        )
    return results


def _normalize_batch_commands(commands: list[str | dict[str, Any]]) -> list[tuple[str, str]]:
    normalized: list[tuple[str, str]] = []
    for idx, item in enumerate(commands, start=1):
        if isinstance(item, str):
            cmd = item.strip()
            if cmd:
                normalized.append((f"cmd_{idx}", cmd))
        elif isinstance(item, dict):
            cmd = str(item.get("cmd") or item.get("command") or "").strip()
            name = str(item.get("name") or f"cmd_{idx}").strip()
            if cmd:
                normalized.append((name, cmd))
    return normalized


def exec_batch(
    host: str,
    commands: list[str | dict[str, Any]],
    cfg: TurboConfig,
    cwd: str | None = None,
    stop_on_error: bool = False,
    timeout: int | None = None,
) -> BatchResult:
    """Execute multiple commands in a single SSH round-trip via `sh -s`."""
    norm = _normalize_batch_commands(commands)
    if not norm:
        return BatchResult(
            items=[],
            exit_code=2,
            duration_ms=0,
            multiplexed=False,
            error="No valid commands provided.",
        )

    for _name, cmd in norm:
        blocked = check_readonly_command(host, cmd, cfg)
        if blocked:
            return BatchResult(
                items=[],
                exit_code=126,
                duration_ms=0,
                multiplexed=False,
                blocked=True,
                error=blocked,
            )

    sentinel = f"__SSHTURBO_{secrets.token_hex(8)}__"
    script = build_batch_script(norm, sentinel=sentinel, cwd=cwd, stop_on_error=stop_on_error)
    eff_timeout = timeout or max(cfg.default_timeout, 60)

    t0 = time.monotonic()
    sock, multiplexed = _ensure_master(host, cfg)
    ssh_cmd = [*_build_exec_ssh_cmd(host, cfg, sock), "--", "sh -s"]

    try:
        proc = subprocess.run(
            ssh_cmd,
            input=script.encode("utf-8"),
            capture_output=True,
            timeout=eff_timeout,
            check=False,
        )
        dur = int((time.monotonic() - t0) * 1000)
        stdout = proc.stdout.decode("utf-8", errors="replace")
        stderr = proc.stderr.decode("utf-8", errors="replace").strip()
        items = parse_batch_output(stdout, norm, sentinel)
        return BatchResult(
            items=items,
            exit_code=proc.returncode,
            duration_ms=dur,
            multiplexed=multiplexed,
            error=stderr or None,
        )
    except subprocess.TimeoutExpired as exc:
        dur = int((time.monotonic() - t0) * 1000)
        stdout = exc.stdout.decode("utf-8", errors="replace") if isinstance(exc.stdout, bytes) else ""
        items = parse_batch_output(stdout, norm, sentinel)
        return BatchResult(
            items=items,
            exit_code=124,
            duration_ms=dur,
            multiplexed=multiplexed,
            error=f"Batch timed out after {eff_timeout}s.",
        )
    except OSError as exc:
        dur = int((time.monotonic() - t0) * 1000)
        return BatchResult(
            items=[],
            exit_code=127,
            duration_ms=dur,
            multiplexed=False,
            error=f"Failed to run ssh binary '{cfg.ssh_binary}': {exc}",
        )


def read_remote_file(
    host: str,
    path: str,
    cfg: TurboConfig,
    start_line: int = 1,
    lines: int = 120,
    grep: str | None = None,
    timeout: int | None = None,
) -> ExecResult:
    """Filter or paginate a remote file on the server before transferring output."""
    q_path = shlex.quote(path)
    start = max(1, int(start_line))
    count = max(1, min(400, int(lines)))
    end = start + count - 1

    if grep:
        q_pat = shlex.quote(grep)
        remote_cmd = (
            f"if [ ! -f {q_path} ]; then echo 'File not found: '{q_path} >&2; exit 2; fi; "
            f"total=$(wc -l < {q_path} | tr -d ' '); "
            f"echo \"__META__:total=$total\"; "
            f"grep -nE -i -- {q_pat} {q_path} | sed -n '{start},{end}p'"
        )
    else:
        remote_cmd = (
            f"if [ ! -f {q_path} ]; then echo 'File not found: '{q_path} >&2; exit 2; fi; "
            f"total=$(wc -l < {q_path} | tr -d ' '); "
            f"echo \"__META__:total=$total\"; "
            f"nl -ba {q_path} | sed -n '{start},{end}p'"
        )

    return exec_command(host, remote_cmd, cfg=cfg, timeout=timeout)


def probe_host_facts(host: str, cfg: TurboConfig, timeout: int = 20) -> tuple[dict[str, Any] | None, str | None]:
    """Gather compact OS, CPU, RAM, disk, and tool availability in one SSH call."""
    probe_cmd = (
        'printf "uname=%s\\n" "$(uname -srm 2>/dev/null || echo unknown)"; '
        'if [ -r /etc/os-release ]; then '
        '. /etc/os-release 2>/dev/null; '
        'printf "os=%s\\nid=%s\\n" "${PRETTY_NAME:-unknown}" "${ID:-unknown}"; '
        'fi; '
        'printf "cpus=%s\\n" "$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo unknown)"; '
        'printf "mem=%s\\n" "$(free -h 2>/dev/null | awk \'NR==2{print $2" total, "$7" avail"}\' || echo unknown)"; '
        'printf "disk_root=%s\\n" "$(df -h / 2>/dev/null | awk \'NR==2{print $2" total, "$4" free ("$5" used)"}\' || echo unknown)"; '
        'tools=""; '
        'for t in docker podman systemctl git python3 apt dnf pacman nginx caddy; do '
        'command -v "$t" >/dev/null 2>&1 && tools="$tools $t"; '
        'done; '
        'printf "tools=%s\\n" "${tools# }"'
    )
    res = exec_command(host, probe_cmd, cfg=cfg, timeout=timeout)
    if res.exit_code != 0:
        err = res.stderr.strip() or res.stdout.strip() or f"ssh exited {res.exit_code}"
        return None, err

    facts: dict[str, Any] = {"host": host}
    for line in res.stdout.splitlines():
        if "=" in line:
            k, v = line.split("=", 1)
            facts[k.strip()] = v.strip()
    if "tools" in facts:
        facts["tools"] = [t for t in facts["tools"].split() if t]
    facts["multiplexed"] = res.multiplexed
    return facts, None
