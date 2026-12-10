#!/usr/bin/env python3
"""Reproducible, zero-dependency benchmark suite for ssh-turbo."""

from __future__ import annotations

import argparse
import json
import math
from pathlib import Path
import platform
import re
import shlex
import stat
import statistics
import subprocess
import sys
import tempfile
import time
from typing import Any

REPO_ROOT = Path(__file__).resolve().parent.parent
if str(REPO_ROOT) not in sys.path:
    sys.path.insert(0, str(REPO_ROOT))

from ssh_turbo.compressor import compress_output, estimate_tokens  # noqa: E402
from ssh_turbo.config import TurboConfig, parse_ssh_config  # noqa: E402
from ssh_turbo.mcp_server import TurboMCPHandler  # noqa: E402
from ssh_turbo.ssh_runner import exec_batch, exec_command, probe_host_facts  # noqa: E402
from ssh_turbo.store import FactsCache, OutputStore  # noqa: E402


def _create_stub_ssh(tmp_path: Path) -> Path:
    """Create a local stub `ssh` binary that delegates to POSIX `sh`."""
    stub = tmp_path / "ssh"
    stub.write_text(
        "#!/usr/bin/env python3\n"
        "import subprocess, sys\n"
        "args = sys.argv[1:]\n"
        "if '-O' in args or '-M' in args:\n"
        "    sys.exit(1)\n"
        "if '--' in args:\n"
        "    idx = args.index('--')\n"
        "    cmd = ' '.join(args[idx + 1:])\n"
        "    if cmd.strip() == 'sh -s':\n"
        "        p = subprocess.run(['sh', '-s'], input=sys.stdin.read(), text=True)\n"
        "        sys.exit(p.returncode)\n"
        "    p = subprocess.run(['sh', '-c', cmd])\n"
        "    sys.exit(p.returncode)\n"
        "sys.exit(0)\n",
        encoding="utf-8",
    )
    stub.chmod(stub.stat().st_mode | stat.S_IEXEC)
    return stub


def _build_deploy_log() -> str:
    """~286 lines: ANSI colors, \\r progress overwrites, 80 repeated warnings, 200 info lines, 1 error."""
    progress = "\r".join(f"\x1b[36mDownloading layer {i}%\x1b[0m" for i in range(10, 101, 10))
    repeated_warn = "\x1b[33mWARN[0042] upstream healthcheck retry timeout=2s\x1b[0m\n" * 80
    info_lines = "\n".join(
        f"2026-12-10T18:00:{i % 60:02d}Z INFO worker-{i % 4} processed job #{1000 + i} duration_ms={12 + (i % 9)}"
        for i in range(1, 201)
    )
    return (
        f"{progress}\n"
        "\x1b[32mStarting service api-gateway...\x1b[0m\n"
        f"{repeated_warn}"
        f"{info_lines}\n"
        "2026-12-10T18:04:12Z \x1b[31mERROR\x1b[0m db_pool: connection refused on 127.0.0.1:5432\n"
        "2026-12-10T18:04:13Z INFO fallback cache enabled\n"
        "Service status: degraded\n"
    )


def _build_journalctl_log(lines: int = 1000) -> str:
    """1,000-line systemd/journalctl log with repeated healthcheck bursts and a trailing error."""
    out: list[str] = []
    for i in range(1, lines - 2):
        if 100 <= i < 250:
            out.append("Dec 10 18:01:02 prod-api systemd[1]: \x1b[33mHealthcheck probe slow (204ms)\x1b[0m")
        elif 500 <= i < 620:
            out.append("Dec 10 18:02:19 prod-api nginx[812]: GET /healthz 200 OK")
        else:
            out.append(
                f"Dec 10 18:{(i // 60) % 60:02d}:{i % 60:02d} prod-api api[1204]: "
                f"\x1b[32mINFO\x1b[0m request_id=req-{i:04d} status=200 latency={8 + (i % 25)}ms"
            )
    out.append("Dec 10 18:19:58 prod-api api[1204]: \x1b[31mERROR\x1b[0m OOM killer triggered on worker-3")
    out.append("Dec 10 18:19:59 prod-api systemd[1]: api.service: Main process exited, code=killed, status=9/KILL")
    out.append("Dec 10 18:20:00 prod-api systemd[1]: api.service: Failed with result 'signal'.")
    return "\n".join(out) + "\n"


def _build_verbose_build_output() -> str:
    """~500 lines: ANSI color codes, \\r progress updates, repeated compiler warnings, and failure summary."""
    lines: list[str] = ["\x1b[1mCompiling workspace v0.14.2\x1b[0m"]
    for pct in range(5, 101, 5):
        lines.append(f"\r\x1b[34mBuilding crates [{pct:3d}%]\x1b[0m")
    for _ in range(90):
        lines.append("\x1b[33mwarning: unused import `std::collections::HashMap` in src/router.rs:14\x1b[0m")
    for i in range(1, 385):
        lines.append(f"test integration::suite_{i // 40}::case_{i:03d} ... \x1b[32mok\x1b[0m ({(i % 15) + 1}ms)")
    lines.extend(
        [
            "test integration::suite_9::case_385 ... \x1b[31mFAILED\x1b[0m",
            "",
            "failures:",
            "    integration::suite_9::case_385 - assertion failed: expected 200, got 503",
            "test result: \x1b[31mFAILED\x1b[0m. 384 passed; 1 failed; 0 ignored",
        ]
    )
    return "\n".join(lines) + "\n"


def _build_5k_log_file() -> str:
    """5,000-line log file with 8 ERROR lines spread across the file."""
    error_indices = {240, 890, 1450, 2100, 2980, 3550, 4210, 4875}
    lines: list[str] = []
    for i in range(1, 5001):
        if i in error_indices:
            lines.append(f"2026-12-10T18:10:{i % 60:02d}Z ERROR upstream timeout on shard-{i % 8} (attempt 3)")
        else:
            lines.append(f"2026-12-10T18:10:{i % 60:02d}Z INFO request completed path=/api/v1/items/{i} status=200")
    return "\n".join(lines) + "\n"


def _percentile(sorted_vals: list[float], pct: float) -> float:
    if not sorted_vals:
        return 0.0
    if len(sorted_vals) == 1:
        return sorted_vals[0]
    rank = (pct / 100.0) * (len(sorted_vals) - 1)
    lo = math.floor(rank)
    hi = math.ceil(rank)
    if lo == hi:
        return sorted_vals[lo]
    return sorted_vals[lo] + (sorted_vals[hi] - sorted_vals[lo]) * (rank - lo)


def _saved_pct(raw_tokens: int, sent_tokens: int) -> float:
    if raw_tokens <= 0:
        return 0.0
    return round((max(0, raw_tokens - sent_tokens) / raw_tokens) * 100.0, 1)


def run_token_benchmarks() -> list[dict[str, Any]]:
    """Run deterministic offline token-compression benchmarks through TurboMCPHandler."""
    results: list[dict[str, Any]] = []

    with tempfile.TemporaryDirectory(prefix="sshturbo-bench-") as tmp:
        tmp_path = Path(tmp)
        stub_ssh = _create_stub_ssh(tmp_path)
        cfg = TurboConfig(ssh_binary=str(stub_ssh), control_persist=0)
        facts_cache = FactsCache(path=tmp_path / "facts.json", ttl_seconds=86400)

        # 1. Noisy deploy / Docker log (ssh_exec)
        deploy_raw = _build_deploy_log()
        deploy_file = tmp_path / "deploy.log"
        deploy_file.write_text(deploy_raw, encoding="utf-8")
        h1 = TurboMCPHandler(cfg=cfg, facts_cache=facts_cache)
        r1 = h1.call_tool("ssh_exec", {"host": "bench", "command": f"cat {shlex.quote(str(deploy_file))}"})
        sent1 = estimate_tokens(r1["content"][0]["text"])
        raw1 = estimate_tokens(deploy_raw)
        results.append(
            {
                "scenario": "Noisy deploy / Docker log",
                "tool": "ssh_exec",
                "raw_lines": len(deploy_raw.splitlines()),
                "raw_tokens": raw1,
                "sent_tokens": sent1,
                "saved_pct": _saved_pct(raw1, sent1),
                "ssh_calls": 1,
            }
        )

        # 2. Large journalctl log (ssh_exec)
        journal_raw = _build_journalctl_log(1000)
        journal_file = tmp_path / "journal.log"
        journal_file.write_text(journal_raw, encoding="utf-8")
        h2 = TurboMCPHandler(cfg=cfg, facts_cache=facts_cache)
        r2 = h2.call_tool("ssh_exec", {"host": "bench", "command": f"cat {shlex.quote(str(journal_file))}"})
        text2 = r2["content"][0]["text"]
        sent2 = estimate_tokens(text2)
        raw2 = estimate_tokens(journal_raw)
        results.append(
            {
                "scenario": "Large journalctl log (1,000 lines)",
                "tool": "ssh_exec",
                "raw_lines": len(journal_raw.splitlines()),
                "raw_tokens": raw2,
                "sent_tokens": sent2,
                "saved_pct": _saved_pct(raw2, sent2),
                "ssh_calls": 1,
            }
        )

        # 3. Verbose build / test output (ssh_exec)
        build_raw = _build_verbose_build_output()
        build_file = tmp_path / "build.log"
        build_file.write_text(build_raw, encoding="utf-8")
        h3 = TurboMCPHandler(cfg=cfg, facts_cache=facts_cache)
        r3 = h3.call_tool("ssh_exec", {"host": "bench", "command": f"cat {shlex.quote(str(build_file))}"})
        sent3 = estimate_tokens(r3["content"][0]["text"])
        raw3 = estimate_tokens(build_raw)
        results.append(
            {
                "scenario": "Verbose build / test output",
                "tool": "ssh_exec",
                "raw_lines": len(build_raw.splitlines()),
                "raw_tokens": raw3,
                "sent_tokens": sent3,
                "saved_pct": _saved_pct(raw3, sent3),
                "ssh_calls": 1,
            }
        )

        # 4. Spillover log grep on the buffered 1,000-line journalctl output (ssh_output)
        m_oid = re.search(r"id=(o\d+)", text2)
        oid = m_oid.group(1) if m_oid else "o1"
        r4 = h2.call_tool("ssh_output", {"output_id": oid, "grep": "ERROR"})
        sent4 = estimate_tokens(r4["content"][0]["text"])
        results.append(
            {
                "scenario": "Spillover grep on buffered log",
                "tool": "ssh_output",
                "raw_lines": len(journal_raw.splitlines()),
                "raw_tokens": raw2,
                "sent_tokens": sent4,
                "saved_pct": _saved_pct(raw2, sent4),
                "ssh_calls": 0,
            }
        )

        # 5. Server-side remote file filter on 5,000-line log (ssh_read)
        big_raw = _build_5k_log_file()
        big_file = tmp_path / "app-5k.log"
        big_file.write_text(big_raw, encoding="utf-8")
        h5 = TurboMCPHandler(cfg=cfg, facts_cache=facts_cache)
        r5 = h5.call_tool("ssh_read", {"host": "bench", "path": str(big_file), "grep": "ERROR"})
        sent5 = estimate_tokens(r5["content"][0]["text"])
        raw5 = estimate_tokens(big_raw)
        results.append(
            {
                "scenario": "Server-side grep on 5,000-line file",
                "tool": "ssh_read",
                "raw_lines": len(big_raw.splitlines()),
                "raw_tokens": raw5,
                "sent_tokens": sent5,
                "saved_pct": _saved_pct(raw5, sent5),
                "ssh_calls": 1,
            }
        )

        # 6. 5-command diagnostic bundle in 1 round-trip (ssh_batch)
        svc_raw = "\n".join(
            f"unit-{i:03d}.service loaded active running Background worker #{i}" for i in range(1, 121)
        )
        proc_raw = "\n".join(
            f"deploy   {1000 + i}  0.1  0.3 128400 24500 ?        S    18:00   0:01 python3 worker.py --id {i}"
            for i in range(1, 201)
        )
        uptime_raw = " 19:05:00 up 42 days,  3:14,  1 user,  load average: 0.24, 0.31, 0.28"
        df_raw = "Filesystem      Size  Used Avail Use% Mounted on\n/dev/vda1        80G   29G   48G  38% /"
        free_raw = "               total        used        free      shared  buff/cache   available\nMem:            15Gi       4.2Gi       6.1Gi       120Mi       5.2Gi        11Gi"

        (tmp_path / "svc.txt").write_text(svc_raw + "\n", encoding="utf-8")
        (tmp_path / "proc.txt").write_text(proc_raw + "\n", encoding="utf-8")
        (tmp_path / "uptime.txt").write_text(uptime_raw + "\n", encoding="utf-8")
        (tmp_path / "df.txt").write_text(df_raw + "\n", encoding="utf-8")
        (tmp_path / "free.txt").write_text(free_raw + "\n", encoding="utf-8")

        raw_bundle = "\n".join([uptime_raw, df_raw, free_raw, svc_raw, proc_raw])
        raw6 = estimate_tokens(raw_bundle)
        h6 = TurboMCPHandler(cfg=cfg, facts_cache=facts_cache)
        r6 = h6.call_tool(
            "ssh_batch",
            {
                "host": "bench",
                "commands": [
                    {"name": "uptime", "cmd": f"cat {shlex.quote(str(tmp_path / 'uptime.txt'))}"},
                    {"name": "disk", "cmd": f"cat {shlex.quote(str(tmp_path / 'df.txt'))}"},
                    {"name": "memory", "cmd": f"cat {shlex.quote(str(tmp_path / 'free.txt'))}"},
                    {"name": "services", "cmd": f"cat {shlex.quote(str(tmp_path / 'svc.txt'))}"},
                    {"name": "processes", "cmd": f"cat {shlex.quote(str(tmp_path / 'proc.txt'))}"},
                ],
            },
        )
        sent6 = estimate_tokens(r6["content"][0]["text"])
        results.append(
            {
                "scenario": "5-command diagnostic bundle",
                "tool": "ssh_batch",
                "raw_lines": len(raw_bundle.splitlines()),
                "raw_tokens": raw6,
                "sent_tokens": sent6,
                "saved_pct": _saved_pct(raw6, sent6),
                "ssh_calls": 1,
            }
        )

    return results


def _measure_ms(fn: Any, iterations: int) -> dict[str, float]:
    # Warmup once
    fn()
    samples: list[float] = []
    for _ in range(iterations):
        t0 = time.perf_counter()
        fn()
        samples.append((time.perf_counter() - t0) * 1000.0)
    samples.sort()
    return {
        "median_ms": round(statistics.median(samples), 3),
        "p95_ms": round(_percentile(samples, 95.0), 3),
        "min_ms": round(samples[0], 3),
        "max_ms": round(samples[-1], 3),
    }


def run_overhead_benchmarks(iterations: int) -> list[dict[str, Any]]:
    """Measure local CPU/disk overhead of ssh-turbo internals."""
    journal_raw = _build_journalctl_log(1000)
    store = OutputStore()
    oid = store.save("bench", "journalctl -n 1000", journal_raw)

    with tempfile.TemporaryDirectory(prefix="sshturbo-micro-") as tmp:
        tmp_path = Path(tmp)
        cache = FactsCache(path=tmp_path / "facts.json", ttl_seconds=86400)
        cache.set(
            "prod-web-01",
            {
                "host": "prod-web-01",
                "os": "Ubuntu 24.04 LTS",
                "uname": "Linux 6.8.0 x86_64",
                "cpus": "4",
                "tools": ["docker", "systemctl", "git", "python3", "nginx"],
            },
        )

        conf_d = tmp_path / "conf.d"
        conf_d.mkdir()
        inc_lines = []
        for i in range(1, 26):
            inc_lines.append(
                f"Host edge-{i:02d}\n"
                f"  HostName 10.10.0.{i}\n"
                f"  User deploy\n"
                f"  Port 2222\n"
                f"  IdentityFile ~/.ssh/id_ed25519\n"
            )
        (conf_d / "edge.conf").write_text("\n".join(inc_lines), encoding="utf-8")

        main_lines = ["Include conf.d/*.conf\n"]
        for i in range(1, 26):
            main_lines.append(
                f"Host app-{i:02d}\n"
                f"  HostName 192.168.1.{i}\n"
                f"  User ops\n"
            )
        main_lines.append("Host *\n  ServerAliveInterval 60\n")
        ssh_cfg_path = tmp_path / "config"
        ssh_cfg_path.write_text("\n".join(main_lines), encoding="utf-8")

        benches = [
            (
                "compress_output() (1,000-line log)",
                lambda: compress_output(journal_raw, max_lines=60, max_chars=4000, output_id=oid),
            ),
            (
                "OutputStore.query(grep='ERROR') (1,000 lines)",
                lambda: store.query(oid, grep="ERROR"),
            ),
            (
                "FactsCache.get() (warm JSON cache hit)",
                lambda: cache.get("prod-web-01"),
            ),
            (
                "parse_ssh_config() (50 hosts + Include)",
                lambda: parse_ssh_config(ssh_cfg_path),
            ),
        ]

        rows: list[dict[str, Any]] = []
        for name, fn in benches:
            stats = _measure_ms(fn, iterations)
            rows.append({"operation": name, "iterations": iterations, **stats})
        return rows


def run_live_ssh_benchmarks(host: str, runs: int) -> dict[str, Any]:
    """Measure end-to-end SSH latency against a live host (read-only commands only)."""
    commands = ["uname -sr", "uptime", "df -h /", "free -h", "id"]

    direct_cfg = TurboConfig(control_persist=0)
    mux_cfg = TurboConfig(control_persist=300)

    # 1. Direct SSH (no multiplexing): 5 sequential commands
    direct_samples: list[float] = []
    for _ in range(runs):
        t0 = time.perf_counter()
        for cmd in commands:
            res = exec_command(host, cmd, cfg=direct_cfg)
            if res.exit_code != 0:
                raise RuntimeError(f"Direct SSH failed on '{host}' ({cmd}): {res.stderr.strip()}")
        direct_samples.append((time.perf_counter() - t0) * 1000.0)

    # 2. Warmup ControlMaster once, then 5 sequential multiplexed calls
    warm = exec_command(host, "true", cfg=mux_cfg)
    if warm.exit_code != 0:
        raise RuntimeError(f"Multiplexed SSH warmup failed on '{host}': {warm.stderr.strip()}")

    mux_samples: list[float] = []
    for _ in range(runs):
        t0 = time.perf_counter()
        for cmd in commands:
            res = exec_command(host, cmd, cfg=mux_cfg)
            if res.exit_code != 0:
                raise RuntimeError(f"Multiplexed SSH failed on '{host}' ({cmd}): {res.stderr.strip()}")
        mux_samples.append((time.perf_counter() - t0) * 1000.0)

    # 3. Single round-trip ssh_batch over warm ControlMaster
    batch_samples: list[float] = []
    for _ in range(runs):
        t0 = time.perf_counter()
        bres = exec_batch(host, commands, cfg=mux_cfg)
        if bres.exit_code != 0:
            raise RuntimeError(f"ssh_batch failed on '{host}': {bres.error or 'non-zero exit'}")
        batch_samples.append((time.perf_counter() - t0) * 1000.0)

    # 4. ssh_host_info cold probe vs temp disk cache hit (never touches ~/.cache/ssh-turbo/facts.json)
    with tempfile.TemporaryDirectory(prefix="sshturbo-live-cache-") as tmp:
        temp_cache = FactsCache(path=Path(tmp) / "facts.json", ttl_seconds=86400)
        t0 = time.perf_counter()
        facts, err = probe_host_facts(host, cfg=mux_cfg)
        if facts is None:
            raise RuntimeError(f"probe_host_facts failed on '{host}': {err}")
        temp_cache.set(host, facts)
        probe_cold_ms = round((time.perf_counter() - t0) * 1000.0, 2)

        cache_stats = _measure_ms(lambda: temp_cache.get(host), max(10, runs * 4))

    direct_med = round(statistics.median(direct_samples), 1)
    mux_med = round(statistics.median(mux_samples), 1)
    batch_med = round(statistics.median(batch_samples), 1)

    return {
        "host": host,
        "runs": runs,
        "commands_per_run": len(commands),
        "direct_5_cmds_median_ms": direct_med,
        "mux_5_cmds_median_ms": mux_med,
        "batch_5_cmds_median_ms": batch_med,
        "mux_speedup_x": round(direct_med / mux_med, 2) if mux_med > 0 else 0.0,
        "batch_speedup_x": round(direct_med / batch_med, 2) if batch_med > 0 else 0.0,
        "host_info_cold_probe_ms": probe_cold_ms,
        "host_info_cached_median_ms": cache_stats["median_ms"],
    }


def _render_table(payload: dict[str, Any]) -> str:
    lines: list[str] = []
    env = payload["environment"]
    lines.append(
        f"ssh-turbo benchmarks | Python {env['python']} | {env['system']} {env['machine']}"
    )
    lines.append("")
    lines.append("1) Token & Context Reduction (default MCP tool limits)")
    header = (
        f"{'Scenario':<38} {'Tool':<11} {'Raw L':>6} {'Raw Tok':>8} "
        f"{'Sent Tok':>9} {'Saved':>7} {'SSH':>4}"
    )
    lines.append(header)
    lines.append("-" * len(header))
    for row in payload["token_benchmarks"]:
        lines.append(
            f"{row['scenario']:<38} {row['tool']:<11} {row['raw_lines']:>6} "
            f"{row['raw_tokens']:>8} {row['sent_tokens']:>9} {row['saved_pct']:>6.1f}% {row['ssh_calls']:>4}"
        )

    lines.append("")
    lines.append("2) Local Processing Overhead")
    oh_header = f"{'Operation':<44} {'Runs':>5} {'Median (ms)':>12} {'p95 (ms)':>10}"
    lines.append(oh_header)
    lines.append("-" * len(oh_header))
    for row in payload["overhead_benchmarks"]:
        lines.append(
            f"{row['operation']:<44} {row['iterations']:>5} "
            f"{row['median_ms']:>12.3f} {row['p95_ms']:>10.3f}"
        )

    live = payload.get("live_ssh")
    if live:
        lines.append("")
        lines.append(
            f"3) Live SSH Latency (host={live['host']}, {live['runs']} runs x {live['commands_per_run']} commands)"
        )
        lines.append(f"   Direct SSH (5 sequential calls):      {live['direct_5_cmds_median_ms']:>8.1f} ms (1.00x)")
        lines.append(
            f"   ControlMaster (5 sequential calls):   {live['mux_5_cmds_median_ms']:>8.1f} ms ({live['mux_speedup_x']:.2f}x faster)"
        )
        lines.append(
            f"   ssh_batch (1 round-trip over mux):    {live['batch_5_cmds_median_ms']:>8.1f} ms ({live['batch_speedup_x']:.2f}x faster)"
        )
        lines.append(
            f"   ssh_host_info cold probe vs cached:   {live['host_info_cold_probe_ms']:>8.1f} ms -> {live['host_info_cached_median_ms']:.3f} ms"
        )
    return "\n".join(lines)


def _render_markdown(payload: dict[str, Any]) -> str:
    env = payload["environment"]
    lines: list[str] = [
        f"Environment: Python `{env['python']}` on `{env['system']} ({env['machine']})`",
        "",
        "### Token & Context Reduction",
        "",
        "| Scenario | Tool | Raw Lines | Raw Tokens | Sent Tokens | Saved | SSH Calls |",
        "| :--- | :--- | ---: | ---: | ---: | ---: | ---: |",
    ]
    for row in payload["token_benchmarks"]:
        lines.append(
            f"| {row['scenario']} | `{row['tool']}` | {row['raw_lines']:,} | "
            f"{row['raw_tokens']:,} | {row['sent_tokens']:,} | **{row['saved_pct']:.1f}%** | {row['ssh_calls']} |"
        )

    lines.extend(
        [
            "",
            "### Local Processing Overhead",
            "",
            "| Operation | Iterations | Median | p95 |",
            "| :--- | ---: | ---: | ---: |",
        ]
    )
    for row in payload["overhead_benchmarks"]:
        lines.append(
            f"| `{row['operation']}` | {row['iterations']} | {row['median_ms']:.3f} ms | {row['p95_ms']:.3f} ms |"
        )

    live = payload.get("live_ssh")
    if live:
        lines.extend(
            [
                "",
                f"### Live SSH Latency (`{live['host']}`, {live['runs']} runs × {live['commands_per_run']} commands)",
                "",
                "| Mode | Median Total Time | Speedup | SSH Round-Trips |",
                "| :--- | ---: | ---: | ---: |",
                f"| Direct SSH (no multiplexing) | {live['direct_5_cmds_median_ms']:.1f} ms | 1.00x | {live['commands_per_run']} |",
                f"| `ControlMaster` (5 sequential calls) | {live['mux_5_cmds_median_ms']:.1f} ms | {live['mux_speedup_x']:.2f}x | {live['commands_per_run']} |",
                f"| `ssh_batch` (warm `ControlMaster`) | {live['batch_5_cmds_median_ms']:.1f} ms | {live['batch_speedup_x']:.2f}x | 1 |",
                f"| `ssh_host_info` cold probe → cached | {live['host_info_cold_probe_ms']:.1f} ms → {live['host_info_cached_median_ms']:.3f} ms | — | 1 → 0 |",
            ]
        )
    return "\n".join(lines)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description="Run reproducible benchmarks for ssh-turbo.")
    parser.add_argument(
        "--host",
        default=None,
        help="Optional SSH host alias (or user@host) for live SSH latency benchmarks.",
    )
    parser.add_argument(
        "--runs",
        type=int,
        default=5,
        help="Number of iterations for live SSH benchmarks (default: 5).",
    )
    parser.add_argument(
        "--micro-runs",
        type=int,
        default=50,
        help="Number of iterations for local overhead microbenchmarks (default: 50).",
    )
    parser.add_argument(
        "--format",
        choices=("table", "markdown", "json"),
        default="table",
        help="Output format (default: table).",
    )
    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    micro_runs = max(1, args.micro_runs)
    live_runs = max(1, args.runs)

    payload: dict[str, Any] = {
        "environment": {
            "python": platform.python_version(),
            "system": platform.system(),
            "machine": platform.machine(),
        },
        "token_benchmarks": run_token_benchmarks(),
        "overhead_benchmarks": run_overhead_benchmarks(micro_runs),
    }
    if args.host:
        payload["live_ssh"] = run_live_ssh_benchmarks(args.host, live_runs)

    if args.format == "json":
        print(json.dumps(payload, indent=2))
    elif args.format == "markdown":
        print(_render_markdown(payload))
    else:
        print(_render_table(payload))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
