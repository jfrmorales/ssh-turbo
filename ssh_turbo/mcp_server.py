"""Zero-dependency JSON-RPC 2.0 MCP server over stdio."""

from __future__ import annotations

import json
import sys
from typing import Any

from . import __version__
from .compressor import compress_output, strip_ansi
from .config import TurboConfig, load_config, parse_ssh_config
from .ssh_runner import (
    check_master_alive,
    exec_batch,
    exec_command,
    probe_host_facts,
    read_remote_file,
)
from .store import FactsCache, OutputStore

_SUPPORTED_PROTOCOLS = ("2025-03-26", "2024-11-05")

_SERVER_INSTRUCTIONS = (
    "Use ssh_hosts to discover SSH aliases, ssh_host_info to get cached OS/tools facts without "
    "probing commands, ssh_batch to run multiple diagnostic commands in a single round-trip, "
    "ssh_read to filter/paginate remote files server-side, and ssh_output to grep or paginate "
    "truncated command outputs by output_id without re-executing SSH."
)

TOOLS_SCHEMA: list[dict[str, Any]] = [
    {
        "name": "ssh_hosts",
        "description": "List SSH host aliases configured in ~/.ssh/config and active ControlMaster sockets.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "refresh": {
                    "type": "boolean",
                    "description": "Re-read ~/.ssh/config from disk (default true).",
                }
            },
        },
    },
    {
        "name": "ssh_host_info",
        "description": "Return cached compact host facts (OS, kernel, CPUs, RAM, disk, installed tools). Probes once via SSH and caches locally.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "host": {"type": "string", "description": "SSH host alias or user@host."},
                "refresh": {"type": "boolean", "description": "Bypass cache and probe host again."},
            },
            "required": ["host"],
        },
    },
    {
        "name": "ssh_exec",
        "description": "Run a single remote command over multiplexed SSH with automatic ANSI stripping, deduplication, and token-saving truncation.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "host": {"type": "string", "description": "SSH host alias or user@host."},
                "command": {"type": "string", "description": "Shell command to run remotely."},
                "cwd": {"type": "string", "description": "Optional remote working directory."},
                "max_lines": {"type": "integer", "description": "Max output lines before head+tail truncation (default 60)."},
                "max_chars": {"type": "integer", "description": "Max output chars before truncation (default 4000)."},
                "timeout": {"type": "integer", "description": "Timeout in seconds (default 30)."},
                "raw": {"type": "boolean", "description": "Return full cleaned output without truncation."},
            },
            "required": ["host", "command"],
        },
    },
    {
        "name": "ssh_batch",
        "description": "Run multiple commands on a host in a SINGLE SSH round-trip, returning compact per-command sections.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "host": {"type": "string", "description": "SSH host alias or user@host."},
                "commands": {
                    "type": "array",
                    "description": "List of commands (strings or {name, cmd} objects).",
                    "items": {
                        "oneOf": [
                            {"type": "string"},
                            {
                                "type": "object",
                                "properties": {
                                    "name": {"type": "string"},
                                    "cmd": {"type": "string"},
                                },
                                "required": ["cmd"],
                            },
                        ]
                    },
                },
                "cwd": {"type": "string", "description": "Optional remote working directory."},
                "stop_on_error": {"type": "boolean", "description": "Stop executing remaining commands on first non-zero exit."},
                "max_lines_per_cmd": {"type": "integer", "description": "Max lines per command section (default 40)."},
                "max_chars_per_cmd": {"type": "integer", "description": "Max chars per command section (default 2400)."},
                "timeout": {"type": "integer", "description": "Timeout in seconds (default 60)."},
            },
            "required": ["host", "commands"],
        },
    },
    {
        "name": "ssh_read",
        "description": "Read a line range or regex grep match from a remote file, filtering server-side before transferring.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "host": {"type": "string", "description": "SSH host alias or user@host."},
                "path": {"type": "string", "description": "Remote file path."},
                "start_line": {"type": "integer", "description": "1-based start line or match offset (default 1)."},
                "lines": {"type": "integer", "description": "Number of lines to return (default 120, max 400)."},
                "grep": {"type": "string", "description": "Optional extended regex to filter lines remotely."},
                "timeout": {"type": "integer", "description": "Timeout in seconds (default 30)."},
            },
            "required": ["host", "path"],
        },
    },
    {
        "name": "ssh_output",
        "description": "Inspect a previously truncated ssh_exec/ssh_batch output by output_id (grep or paginate) without re-running SSH.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "output_id": {"type": "string", "description": "Output ID from truncation hint (e.g. 'o1')."},
                "grep": {"type": "string", "description": "Optional regex/substring filter."},
                "start_line": {"type": "integer", "description": "1-based line or match offset (default 1)."},
                "lines": {"type": "integer", "description": "Number of lines to return (default 80, max 400)."},
                "ignore_case": {"type": "boolean", "description": "Case-insensitive grep (default true)."},
            },
            "required": ["output_id"],
        },
    },
]


class TurboMCPHandler:
    """Handles MCP JSON-RPC requests using ssh_runner, compressor, and OutputStore."""

    def __init__(
        self,
        cfg: TurboConfig | None = None,
        store: OutputStore | None = None,
        facts_cache: FactsCache | None = None,
    ) -> None:
        self.cfg = cfg or load_config()
        self.store = store or OutputStore()
        self.facts_cache = facts_cache or FactsCache(ttl_seconds=self.cfg.facts_ttl_seconds)

    def _tool_result(self, text: str, is_error: bool = False) -> dict[str, Any]:
        return {
            "content": [{"type": "text", "text": text}],
            "isError": is_error,
        }

    def call_tool(self, name: str, args: dict[str, Any] | None) -> dict[str, Any]:
        params = args or {}
        if name == "ssh_hosts":
            return self._handle_hosts(params)
        if name == "ssh_host_info":
            return self._handle_host_info(params)
        if name == "ssh_exec":
            return self._handle_exec(params)
        if name == "ssh_batch":
            return self._handle_batch(params)
        if name == "ssh_read":
            return self._handle_read(params)
        if name == "ssh_output":
            return self._handle_output(params)
        return self._tool_result(f"Unknown tool: {name}", is_error=True)

    def _handle_hosts(self, _params: dict[str, Any]) -> dict[str, Any]:
        hosts = parse_ssh_config()
        if not hosts:
            return self._tool_result("No concrete hosts found in ~/.ssh/config.")
        lines = [f"Discovered {len(hosts)} SSH host(s):"]
        for h in hosts:
            alias = h["alias"]
            target = h["hostname"] or alias
            user_part = f"{h['user']}@" if h["user"] else ""
            port_part = f":{h['port']}" if h["port"] else ""
            mux = " [mux:active]" if check_master_alive(alias, self.cfg) else ""
            lines.append(f"- {alias} -> {user_part}{target}{port_part}{mux}")
        return self._tool_result("\n".join(lines))

    def _handle_host_info(self, params: dict[str, Any]) -> dict[str, Any]:
        host = str(params.get("host") or "").strip()
        if not host:
            return self._tool_result("Missing required argument: host", is_error=True)
        refresh = bool(params.get("refresh", False))

        if not refresh:
            cached = self.facts_cache.get(host)
            if cached is not None:
                return self._tool_result(
                    f"[cached] {json.dumps(cached, ensure_ascii=False)}"
                )

        facts, err = probe_host_facts(host, self.cfg)
        if facts is None:
            return self._tool_result(f"Failed to probe host '{host}': {err}", is_error=True)
        saved = self.facts_cache.set(host, facts)
        return self._tool_result(f"[probed] {json.dumps(saved, ensure_ascii=False)}")

    def _handle_exec(self, params: dict[str, Any]) -> dict[str, Any]:
        host = str(params.get("host") or "").strip()
        command = str(params.get("command") or "").strip()
        if not host or not command:
            return self._tool_result("Missing required arguments: host and command", is_error=True)

        cwd = params.get("cwd")
        max_lines = int(params.get("max_lines") or self.cfg.default_max_lines)
        max_chars = int(params.get("max_chars") or self.cfg.default_max_chars)
        timeout = int(params.get("timeout") or self.cfg.default_timeout)
        raw_mode = bool(params.get("raw", False))

        res = exec_command(host, command, cfg=self.cfg, cwd=cwd, timeout=timeout)
        if res.blocked:
            return self._tool_result(res.stderr, is_error=True)

        combined_raw = res.stdout
        if res.stderr.strip():
            combined_raw = f"{combined_raw}\n[stderr]\n{res.stderr}".strip() if combined_raw else f"[stderr]\n{res.stderr.strip()}"

        if raw_mode:
            comp = compress_output(combined_raw, max_lines=0, max_chars=0, output_id=None)
            body = comp.cleaned_text
            self.store.record_usage(comp.raw_tokens, comp.out_tokens)
        else:
            cleaned_full = strip_ansi(combined_raw)
            output_id = self.store.save(host, command, cleaned_full)
            comp = compress_output(
                combined_raw,
                max_lines=max_lines,
                max_chars=max_chars,
                output_id=output_id,
            )
            body = comp.text
            self.store.record_usage(comp.raw_tokens, comp.out_tokens)

        mux_tag = "mux" if res.multiplexed else "direct"
        header = (
            f"[host={host} exit={res.exit_code} {res.duration_ms}ms {mux_tag} "
            f"tokens={comp.raw_tokens}->{comp.out_tokens}]"
        )
        text = f"{header}\n{body}" if body else f"{header}\n(no output)"
        return self._tool_result(text, is_error=res.exit_code != 0 and not res.stdout.strip())

    def _handle_batch(self, params: dict[str, Any]) -> dict[str, Any]:
        host = str(params.get("host") or "").strip()
        commands = params.get("commands")
        if not host or not isinstance(commands, list) or not commands:
            return self._tool_result("Missing required arguments: host and non-empty commands list", is_error=True)

        cwd = params.get("cwd")
        stop_on_error = bool(params.get("stop_on_error", False))
        max_lines_per_cmd = int(params.get("max_lines_per_cmd") or 40)
        max_chars_per_cmd = int(params.get("max_chars_per_cmd") or 2400)
        timeout = int(params.get("timeout") or max(self.cfg.default_timeout, 60))

        res = exec_batch(
            host,
            commands,
            cfg=self.cfg,
            cwd=cwd,
            stop_on_error=stop_on_error,
            timeout=timeout,
        )
        if res.blocked or (res.error and not res.items):
            return self._tool_result(res.error or "Batch failed", is_error=True)

        sections: list[str] = []
        raw_tok_sum = 0
        out_tok_sum = 0
        for item in res.items:
            oid = self.store.save(host, item.command, strip_ansi(item.output))
            comp = compress_output(
                item.output,
                max_lines=max_lines_per_cmd,
                max_chars=max_chars_per_cmd,
                output_id=oid,
            )
            raw_tok_sum += comp.raw_tokens
            out_tok_sum += comp.out_tokens
            rc_str = str(item.exit_code) if item.exit_code is not None else "skipped"
            sec_body = comp.text if comp.text else "(no output)"
            sections.append(f"## {item.name} (exit={rc_str})\n{sec_body}")

        self.store.record_usage(raw_tok_sum, out_tok_sum, batch_cmds=len(res.items))
        mux_tag = "mux" if res.multiplexed else "direct"
        header = (
            f"[batch host={host} cmds={len(res.items)} exit={res.exit_code} "
            f"{res.duration_ms}ms {mux_tag} tokens={raw_tok_sum}->{out_tok_sum}]"
        )
        if res.error:
            sections.append(f"[stderr]\n{res.error}")
        return self._tool_result(f"{header}\n" + "\n\n".join(sections))

    def _handle_read(self, params: dict[str, Any]) -> dict[str, Any]:
        host = str(params.get("host") or "").strip()
        path = str(params.get("path") or "").strip()
        if not host or not path:
            return self._tool_result("Missing required arguments: host and path", is_error=True)

        start_line = int(params.get("start_line") or 1)
        lines = int(params.get("lines") or 120)
        grep = params.get("grep")
        timeout = int(params.get("timeout") or self.cfg.default_timeout)

        res = read_remote_file(
            host,
            path,
            cfg=self.cfg,
            start_line=start_line,
            lines=lines,
            grep=str(grep) if grep else None,
            timeout=timeout,
        )
        if res.exit_code != 0 and not res.stdout.strip():
            return self._tool_result(res.stderr.strip() or f"ssh exited {res.exit_code}", is_error=True)

        out_lines = res.stdout.splitlines()
        total_info = ""
        if out_lines and out_lines[0].startswith("__META__:total="):
            total_info = out_lines[0].split("=", 1)[1]
            out_lines = out_lines[1:]
        body = "\n".join(out_lines)
        header = f"[host={host} file={path} total_lines={total_info or '?'} {res.duration_ms}ms]"
        return self._tool_result(f"{header}\n{body}" if body else f"{header}\n(no lines matched)")

    def _handle_output(self, params: dict[str, Any]) -> dict[str, Any]:
        output_id = str(params.get("output_id") or "").strip()
        if not output_id:
            return self._tool_result("Missing required argument: output_id", is_error=True)
        grep = params.get("grep")
        start_line = int(params.get("start_line") or 1)
        lines = int(params.get("lines") or 80)
        ignore_case = bool(params.get("ignore_case", True))

        text, is_err = self.store.query(
            output_id=output_id,
            grep=str(grep) if grep else None,
            start_line=start_line,
            lines=lines,
            ignore_case=ignore_case,
        )
        return self._tool_result(text, is_error=is_err)

    def handle_message(self, msg: dict[str, Any]) -> dict[str, Any] | None:
        """Process a single JSON-RPC 2.0 request or notification."""
        method = msg.get("method")
        req_id = msg.get("id")
        params = msg.get("params") or {}

        # Notifications have no id and expect no response.
        if req_id is None:
            return None

        if method == "initialize":
            client_proto = str(params.get("protocolVersion") or "2024-11-05")
            proto = client_proto if client_proto in _SUPPORTED_PROTOCOLS else "2024-11-05"
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "protocolVersion": proto,
                    "capabilities": {"tools": {}},
                    "serverInfo": {"name": "ssh-turbo", "version": __version__},
                    "instructions": _SERVER_INSTRUCTIONS,
                },
            }

        if method == "ping":
            return {"jsonrpc": "2.0", "id": req_id, "result": {}}

        if method == "tools/list":
            return {"jsonrpc": "2.0", "id": req_id, "result": {"tools": TOOLS_SCHEMA}}

        if method == "tools/call":
            tool_name = str(params.get("name") or "")
            tool_args = params.get("arguments")
            result = self.call_tool(tool_name, tool_args if isinstance(tool_args, dict) else {})
            return {"jsonrpc": "2.0", "id": req_id, "result": result}

        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "error": {"code": -32601, "message": f"Method not found: {method}"},
        }


def run_stdio_server(cfg: TurboConfig | None = None) -> int:
    """Run newline-delimited JSON-RPC MCP loop on stdin/stdout."""
    handler = TurboMCPHandler(cfg=cfg)
    for raw_line in sys.stdin:
        line = raw_line.strip()
        if not line:
            continue
        try:
            msg = json.loads(line)
        except ValueError as exc:
            err_resp = {
                "jsonrpc": "2.0",
                "id": None,
                "error": {"code": -32700, "message": f"Parse error: {exc}"},
            }
            sys.stdout.write(json.dumps(err_resp, ensure_ascii=False) + "\n")
            sys.stdout.flush()
            continue

        if not isinstance(msg, dict):
            continue
        response = handler.handle_message(msg)
        if response is not None:
            sys.stdout.write(json.dumps(response, ensure_ascii=False) + "\n")
            sys.stdout.flush()
    return 0
