"""CLI entrypoint for ssh-turbo (MCP server mode + local subcommands + offline demo)."""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import subprocess
import sys

from . import __version__
from .compressor import compress_output, strip_ansi
from .config import load_config, parse_ssh_config
from .mcp_server import run_stdio_server
from .ssh_runner import check_master_alive, exec_batch, exec_command, probe_host_facts
from .store import FactsCache, OutputStore


def _cmd_hosts(args: argparse.Namespace) -> int:
    cfg = load_config()
    hosts = parse_ssh_config()
    if not hosts:
        print("No se encontraron hosts concretos en ~/.ssh/config.")
        return 0
    print(f"Hosts detectados en ~/.ssh/config ({len(hosts)}):")
    for h in hosts:
        alias = h["alias"]
        target = h["hostname"] or alias
        user = f"{h['user']}@" if h["user"] else ""
        port = f":{h['port']}" if h["port"] else ""
        mux = " [ControlMaster ACTIVO]" if check_master_alive(alias, cfg) else ""
        print(f"  - {alias:<22} -> {user}{target}{port}{mux}")
    return 0


def _cmd_exec(args: argparse.Namespace) -> int:
    cfg = load_config()
    store = OutputStore()
    command = " ".join(args.command)
    res = exec_command(args.host, command, cfg=cfg, cwd=args.cwd, timeout=args.timeout)
    if res.blocked:
        print(res.stderr, file=sys.stderr)
        return 126
    combined = res.stdout
    if res.stderr.strip():
        combined = f"{combined}\n[stderr]\n{res.stderr}".strip()
    oid = store.save(args.host, command, strip_ansi(combined))
    comp = compress_output(
        combined,
        max_lines=0 if args.raw else args.max_lines,
        max_chars=0 if args.raw else args.max_chars,
        output_id=None if args.raw else oid,
    )
    print(
        f"[host={args.host} exit={res.exit_code} {res.duration_ms}ms "
        f"{'mux' if res.multiplexed else 'direct'} | "
        f"{comp.raw_tokens} -> {comp.out_tokens} tok ({comp.saved_pct}% ahorro)]"
    )
    print(comp.cleaned_text if args.raw else comp.text)
    return res.exit_code


def _cmd_batch(args: argparse.Namespace) -> int:
    cfg = load_config()
    store = OutputStore()
    res = exec_batch(args.host, args.commands, cfg=cfg, cwd=args.cwd)
    if res.blocked or (res.error and not res.items):
        print(res.error or "Error en batch", file=sys.stderr)
        return res.exit_code or 1
    raw_tok = 0
    out_tok = 0
    blocks: list[str] = []
    for item in res.items:
        oid = store.save(args.host, item.command, strip_ansi(item.output))
        comp = compress_output(item.output, max_lines=40, max_chars=2400, output_id=oid)
        raw_tok += comp.raw_tokens
        out_tok += comp.out_tokens
        blocks.append(f"=== {item.name} (exit={item.exit_code}) ===\n{comp.text or '(sin salida)'}")
    saved_pct = round(((raw_tok - out_tok) / raw_tok) * 100.0, 1) if raw_tok else 0.0
    print(
        f"[batch host={args.host} cmds={len(res.items)} {res.duration_ms}ms "
        f"{'mux' if res.multiplexed else 'direct'} | {raw_tok} -> {out_tok} tok ({saved_pct}% ahorro)]"
    )
    print("\n\n".join(blocks))
    return res.exit_code


def _cmd_info(args: argparse.Namespace) -> int:
    cfg = load_config()
    cache = FactsCache(ttl_seconds=cfg.facts_ttl_seconds)
    if not args.refresh:
        cached = cache.get(args.host)
        if cached is not None:
            print(json.dumps({"source": "cache", **cached}, indent=2, ensure_ascii=False))
            return 0
    facts, err = probe_host_facts(args.host, cfg)
    if facts is None:
        print(f"Error sondeando '{args.host}': {err}", file=sys.stderr)
        return 1
    saved = cache.set(args.host, facts)
    print(json.dumps({"source": "probed", **saved}, indent=2, ensure_ascii=False))
    return 0


def _cmd_demo(_args: argparse.Namespace) -> int:
    """Offline benchmark showing ANSI stripping, deduplication, truncation, and spillover grep."""
    store = OutputStore()

    # 1) Noisy deploy/docker log with ANSI colors, progress \r overwrites, and repeated warnings.
    progress = "\r".join(
        f"\x1b[36mDownloading layer {i}%\x1b[0m" for i in range(10, 101, 10)
    )
    repeated_warn = "\x1b[33mWARN[0042] upstream healthcheck retry timeout=2s\x1b[0m\n" * 48
    middle_logs = "\n".join(
        f"2026-12-10T18:00:{i:02d}Z INFO worker-{i % 4} processed job #{1000 + i}"
        for i in range(1, 95)
    )
    error_line = "2026-12-10T18:01:12Z \x1b[31mERROR\x1b[0m db_pool: connection refused on 127.0.0.1:5432\n"
    raw_log = (
        f"{progress}\n"
        "\x1b[32mStarting service api-gateway...\x1b[0m\n"
        f"{repeated_warn}"
        f"{middle_logs}\n"
        f"{error_line}"
        "2026-12-10T18:01:13Z INFO fallback cache enabled\n"
        "Service status: degraded\n"
    )

    oid = store.save("prod-vps", "journalctl -u api-gateway -n 200", strip_ansi(raw_log))
    comp = compress_output(raw_log, max_lines=20, max_chars=1200, output_id=oid)
    store.record_usage(comp.raw_tokens, comp.out_tokens)

    # 2) Simulated multi-command batch savings (5 diagnostics in 1 SSH round-trip).
    print("=== DEMO OFFLINE: ssh-turbo ===")
    print(
        f"1) Compresión de log ruidoso (ANSI + \\r + 48 líneas repetidas + 94 líneas INFO):\n"
        f"   Bruto:      {comp.raw_lines:>4} líneas | ~{comp.raw_tokens:>5} tokens ({comp.raw_chars} chars)\n"
        f"   Comprimido: {comp.out_lines:>4} líneas | ~{comp.out_tokens:>5} tokens ({comp.out_chars} chars)\n"
        f"   Ahorro:     ~{comp.saved_tokens} tokens ({comp.saved_pct}%)\n"
    )
    print("--- Salida enviada al agente ---")
    print(comp.text)
    print("\n--- Consulta spillover sin re-ejecutar SSH: ssh_output(output_id='o1', grep='ERROR') ---")
    grep_text, _ = store.query(oid, grep="ERROR")
    print(grep_text)
    print(
        "\n2) Batching (ssh_batch): 5 comandos de diagnóstico en 1 único round-trip SSH\n"
        "   y 1 único turno de agente (en lugar de 5 handshakes + 5 turnos de contexto)."
    )
    return 0


def _cmd_update(args: argparse.Namespace) -> int:
    """Safely fast-forward the ssh-turbo clone if clean."""
    repo_root = Path(__file__).resolve().parent.parent
    if not (repo_root / ".git").exists():
        if not args.quiet:
            print(f"No es un repositorio Git: {repo_root}", file=sys.stderr)
        return 1

    env = {
        **os.environ,
        "GIT_TERMINAL_PROMPT": "0",
        "GIT_SSH_COMMAND": "ssh -o BatchMode=yes -o ConnectTimeout=10",
    }

    status = subprocess.run(
        ["git", "-C", str(repo_root), "status", "--porcelain"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    if status.returncode != 0:
        if not args.quiet:
            print(status.stderr.strip() or "Error comprobando git status", file=sys.stderr)
        return status.returncode
    if status.stdout.strip():
        if not args.quiet:
            print("Actualización omitida: hay cambios locales sin commit.")
        return 0

    fetch = subprocess.run(
        ["git", "-C", str(repo_root), "fetch", "-q", "--prune"],
        capture_output=True,
        text=True,
        env=env,
        timeout=60,
        check=False,
    )
    if fetch.returncode != 0:
        if not args.quiet:
            print(fetch.stderr.strip() or "Error en git fetch", file=sys.stderr)
        return fetch.returncode

    head_before = subprocess.run(
        ["git", "-C", str(repo_root), "rev-parse", "HEAD"],
        capture_output=True,
        text=True,
        check=False,
    ).stdout.strip()

    pull = subprocess.run(
        ["git", "-C", str(repo_root), "pull", "--ff-only", "-q"],
        capture_output=True,
        text=True,
        env=env,
        timeout=60,
        check=False,
    )
    if pull.returncode != 0:
        err_msg = pull.stderr.strip()
        if "Not possible to fast-forward" in err_msg or "diverging" in err_msg.lower():
            if not args.quiet:
                print("Actualización omitida: la rama local ha divergido del remoto.")
            return 0
        if not args.quiet:
            print(err_msg or "Error en git pull --ff-only", file=sys.stderr)
        return pull.returncode

    head_after = subprocess.run(
        ["git", "-C", str(repo_root), "rev-parse", "HEAD"],
        capture_output=True,
        text=True,
        check=False,
    ).stdout.strip()

    if not args.quiet:
        if head_before == head_after:
            print("ssh-turbo ya está al día.")
        else:
            print(f"ssh-turbo actualizado: {head_before[:7]} -> {head_after[:7]}")
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="ssh-turbo",
        description="Optimizador SSH y servidor MCP sin dependencias externas.",
    )
    parser.add_argument("--version", action="version", version=f"%(prog)s {__version__}")
    sub = parser.add_subparsers(dest="subcommand")

    sub.add_parser("mcp", help="Inicia el servidor MCP por stdio (modo por defecto).")
    sub.add_parser("hosts", help="Lista hosts de ~/.ssh/config y sockets ControlMaster.")

    p_exec = sub.add_parser("exec", help="Ejecuta un comando SSH con compresión.")
    p_exec.add_argument("host")
    p_exec.add_argument("command", nargs=argparse.REMAINDER)
    p_exec.add_argument("--cwd", default=None)
    p_exec.add_argument("--max-lines", type=int, default=60)
    p_exec.add_argument("--max-chars", type=int, default=4000)
    p_exec.add_argument("--timeout", type=int, default=30)
    p_exec.add_argument("--raw", action="store_true")

    p_batch = sub.add_parser("batch", help="Ejecuta varios comandos en 1 round-trip SSH.")
    p_batch.add_argument("host")
    p_batch.add_argument("commands", nargs="+")
    p_batch.add_argument("--cwd", default=None)

    p_info = sub.add_parser("info", help="Muestra o sondea la ficha cacheada del host.")
    p_info.add_argument("host")
    p_info.add_argument("--refresh", action="store_true")

    sub.add_parser("demo", help="Benchmark offline de compresión y consulta spillover.")

    p_upd = sub.add_parser("update", help="Actualiza el repositorio local con git pull --ff-only.")
    p_upd.add_argument("--quiet", action="store_true", help="No imprime nada salvo errores.")
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    if args.subcommand in (None, "mcp"):
        return run_stdio_server()
    if args.subcommand == "hosts":
        return _cmd_hosts(args)
    if args.subcommand == "exec":
        if not args.command:
            parser.error("exec requiere al menos un comando")
        return _cmd_exec(args)
    if args.subcommand == "batch":
        return _cmd_batch(args)
    if args.subcommand == "info":
        return _cmd_info(args)
    if args.subcommand == "demo":
        return _cmd_demo(args)
    if args.subcommand == "update":
        return _cmd_update(args)
    return 1
