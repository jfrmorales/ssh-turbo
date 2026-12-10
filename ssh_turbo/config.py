"""Configuration, ~/.ssh/config parsing, and portable socket/cache paths."""

from __future__ import annotations

from dataclasses import dataclass, field
import fnmatch
import glob
import hashlib
import json
import os
from pathlib import Path
import shlex
import tempfile
from typing import Any


@dataclass
class TurboConfig:
    """Runtime settings loaded from ~/.config/ssh-turbo/config.json and env vars."""

    control_persist: int = 300
    connect_timeout: int = 10
    default_timeout: int = 30
    default_max_lines: int = 60
    default_max_chars: int = 4000
    facts_ttl_seconds: int = 86400
    readonly_hosts: list[str] = field(default_factory=list)
    ssh_binary: str = "ssh"


def config_dir() -> Path:
    base = Path(os.environ.get("XDG_CONFIG_HOME") or (Path.home() / ".config"))
    return base / "ssh-turbo"


def cache_dir() -> Path:
    base = Path(os.environ.get("XDG_CACHE_HOME") or (Path.home() / ".cache"))
    path = base / "ssh-turbo"
    path.mkdir(parents=True, exist_ok=True, mode=0o700)
    try:
        os.chmod(path, 0o700)
    except OSError:
        pass
    return path


def load_config(config_path: Path | None = None) -> TurboConfig:
    """Load config from JSON file and apply environment variable overrides."""
    cfg = TurboConfig()
    path = config_path or (config_dir() / "config.json")
    if path.is_file():
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            data = {}
        if isinstance(data, dict):
            for key in (
                "control_persist",
                "connect_timeout",
                "default_timeout",
                "default_max_lines",
                "default_max_chars",
                "facts_ttl_seconds",
            ):
                if key in data and isinstance(data[key], (int, float)):
                    setattr(cfg, key, int(data[key]))
            if isinstance(data.get("readonly_hosts"), list):
                cfg.readonly_hosts = [str(x) for x in data["readonly_hosts"] if str(x).strip()]
            if isinstance(data.get("ssh_binary"), str) and data["ssh_binary"].strip():
                cfg.ssh_binary = data["ssh_binary"].strip()

    env_readonly = os.environ.get("SSH_TURBO_READONLY_HOSTS", "").strip()
    if env_readonly:
        extra = [item.strip() for item in env_readonly.split(",") if item.strip()]
        cfg.readonly_hosts = list(dict.fromkeys([*cfg.readonly_hosts, *extra]))

    env_persist = os.environ.get("SSH_TURBO_CONTROL_PERSIST", "").strip()
    if env_persist:
        try:
            cfg.control_persist = max(0, int(env_persist))
        except ValueError:
            pass

    env_ssh = os.environ.get("SSH_TURBO_SSH_BIN", "").strip()
    if env_ssh:
        cfg.ssh_binary = env_ssh

    return cfg


def control_socket_path(host: str) -> Path | None:
    """Return a short POSIX ControlPath socket path (<104 bytes), or None on Windows."""
    if os.name == "nt":
        return None
    uid = os.getuid() if hasattr(os, "getuid") else 0
    sock_dir = Path(tempfile.gettempdir()) / f"ssh-turbo-{uid}"
    sock_dir.mkdir(parents=True, exist_ok=True, mode=0o700)
    try:
        os.chmod(sock_dir, 0o700)
    except OSError:
        pass
    digest = hashlib.sha256(host.encode("utf-8")).hexdigest()[:16]
    return sock_dir / f"{digest}.sock"


def is_readonly_host(host: str, patterns: list[str]) -> bool:
    """Return True if host matches any glob pattern in readonly_hosts."""
    return any(fnmatch.fnmatchcase(host, pat) for pat in patterns)


def _strip_ssh_comment(line: str) -> str:
    in_quote: str | None = None
    out: list[str] = []
    for ch in line:
        if in_quote:
            if ch == in_quote:
                in_quote = None
            out.append(ch)
        else:
            if ch in ('"', "'"):
                in_quote = ch
                out.append(ch)
            elif ch == "#":
                break
            else:
                out.append(ch)
    return "".join(out).strip()


def _tokenize_ssh_line(line: str) -> tuple[str, list[str]] | None:
    cleaned = _strip_ssh_comment(line)
    if not cleaned:
        return None
    try:
        tokens = shlex.split(cleaned)
    except ValueError:
        tokens = cleaned.split()
    if not tokens:
        return None
    first = tokens[0]
    if "=" in first and len(tokens) == 1:
        key, val = first.split("=", 1)
        return key.lower(), [val]
    if "=" in first:
        key, val = first.split("=", 1)
        return key.lower(), [val, *tokens[1:]]
    key = first.lower()
    rest = tokens[1:]
    if rest and rest[0] == "=":
        rest = rest[1:]
    return key, rest


def _has_wildcard(pattern: str) -> bool:
    return any(ch in pattern for ch in ("*", "?", "!"))


def parse_ssh_config(path: Path | None = None) -> list[dict[str, Any]]:
    """Parse ~/.ssh/config (including Include files) and return concrete Host entries."""
    root_path = (path or (Path.home() / ".ssh" / "config")).expanduser()
    ssh_base = root_path.parent
    visited: set[Path] = set()
    entries: dict[str, dict[str, Any]] = {}

    def _walk(file_path: Path) -> None:
        try:
            resolved = file_path.resolve()
        except OSError:
            return
        if resolved in visited or not resolved.is_file():
            return
        visited.add(resolved)

        try:
            lines = resolved.read_text(encoding="utf-8", errors="replace").splitlines()
        except OSError:
            return

        active_hosts: list[str] = []
        in_match_block = False

        for raw_line in lines:
            parsed = _tokenize_ssh_line(raw_line)
            if not parsed:
                continue
            key, vals = parsed
            if not vals:
                continue

            if key == "include":
                for pattern in vals:
                    expanded = os.path.expanduser(pattern)
                    if not os.path.isabs(expanded):
                        expanded = str(ssh_base / expanded)
                    for match in sorted(glob.glob(expanded)):
                        _walk(Path(match))
                continue

            if key == "match":
                in_match_block = True
                active_hosts = []
                continue

            if key == "host":
                in_match_block = False
                active_hosts = [v for v in vals if not _has_wildcard(v)]
                for alias in active_hosts:
                    entries.setdefault(
                        alias,
                        {
                            "alias": alias,
                            "hostname": None,
                            "user": None,
                            "port": None,
                            "has_identity_file": False,
                        },
                    )
                continue

            if in_match_block or not active_hosts:
                continue

            for alias in active_hosts:
                rec = entries[alias]
                if key == "hostname" and rec["hostname"] is None:
                    rec["hostname"] = vals[0]
                elif key == "user" and rec["user"] is None:
                    rec["user"] = vals[0]
                elif key == "port" and rec["port"] is None:
                    try:
                        rec["port"] = int(vals[0])
                    except ValueError:
                        pass
                elif key == "identityfile":
                    rec["has_identity_file"] = True

    _walk(root_path)
    return [entries[k] for k in sorted(entries)]
