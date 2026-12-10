"""Unit and end-to-end tests for ssh-turbo."""

from __future__ import annotations

import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO_ROOT))

from ssh_turbo.compressor import collapse_repeated_lines, compress_output, estimate_tokens, strip_ansi
from ssh_turbo.config import TurboConfig, control_socket_path, is_readonly_host, parse_ssh_config
from ssh_turbo.mcp_server import TurboMCPHandler
from ssh_turbo.ssh_runner import (
    build_batch_script,
    check_readonly_command,
    exec_batch,
    exec_command,
    parse_batch_output,
    probe_host_facts,
    read_remote_file,
)
from ssh_turbo.store import FactsCache, OutputStore


class CompressorTests(unittest.TestCase):
    def test_strip_ansi_and_progress_overwrites(self) -> None:
        raw = "\x1b[31mError\x1b[0m\nDownloading 10%\rDownloading 50%\rDownloading 100%\n\x1b]0;title\x07ok\n"
        cleaned = strip_ansi(raw)
        self.assertEqual(cleaned, "Error\nDownloading 100%\nok\n")

    def test_collapse_repeated_lines(self) -> None:
        lines = ["a", "a", "a", "a", "", "", "", "b", "b", "c"]
        collapsed = collapse_repeated_lines(lines)
        self.assertEqual(
            collapsed,
            ["a", "[... repeated 3 more times]", "", "b", "b", "c"],
        )

    def test_compress_output_head_tail_and_hint(self) -> None:
        raw = "\n".join(f"line {i:03d} payload data here" for i in range(1, 151))
        res = compress_output(raw, max_lines=20, max_chars=900, output_id="o7")
        self.assertTrue(res.truncated)
        self.assertLess(res.out_tokens, res.raw_tokens)
        self.assertIn("line 001", res.text)
        self.assertIn("line 150", res.text)
        self.assertIn("id=o7", res.text)
        self.assertIn("ssh_output", res.text)
        self.assertGreater(res.saved_pct, 50.0)

    def test_estimate_tokens(self) -> None:
        self.assertEqual(estimate_tokens(""), 0)
        self.assertEqual(estimate_tokens("abcd"), 1)
        self.assertEqual(estimate_tokens("abcde"), 2)


class StoreAndCacheTests(unittest.TestCase):
    def test_output_store_grep_pagination_and_eviction(self) -> None:
        store = OutputStore(max_entries=2)
        id1 = store.save("h1", "cmd1", "alpha\nbeta ERROR 1\ngamma\ndelta error 2")
        id2 = store.save("h1", "cmd2", "line1\nline2\nline3")
        id3 = store.save("h1", "cmd3", "only")

        # id1 should have been evicted because max_entries=2
        msg_missing, is_err = store.query(id1)
        self.assertTrue(is_err)
        self.assertIn("not found", msg_missing)

        page_out, is_err = store.query(id2, start_line=2, lines=2)
        self.assertFalse(is_err)
        self.assertIn("2: line2", page_out)
        self.assertIn("3: line3", page_out)
        self.assertNotIn("1: line1", page_out)
        self.assertEqual(id3, "o3")

        # Save a larger entry for grep checks
        id4 = store.save("h2", "logs", "ok 1\nERROR boom\nok 2\nerror second\nok 3")
        grep_out, is_err = store.query(id4, grep="error", ignore_case=True)
        self.assertFalse(is_err)
        self.assertIn("2: ERROR boom", grep_out)
        self.assertIn("4: error second", grep_out)
        self.assertNotIn("ok 1", grep_out)

    def test_facts_cache_roundtrip_and_ttl(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cache_path = Path(tmp) / "facts.json"
            cache = FactsCache(path=cache_path, ttl_seconds=60)
            self.assertIsNone(cache.get("vps1"))
            cache.set("vps1", {"os": "Ubuntu 24.04", "cpus": "4"})
            got = cache.get("vps1")
            self.assertIsNotNone(got)
            self.assertEqual(got["os"], "Ubuntu 24.04")

            # Corrupt JSON should degrade cleanly
            cache_path.write_text("{bad json", encoding="utf-8")
            self.assertIsNone(cache.get("vps1"))


class ConfigTests(unittest.TestCase):
    def test_parse_ssh_config_with_includes_and_wildcards(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ssh_dir = Path(tmp)
            conf_d = ssh_dir / "conf.d"
            conf_d.mkdir()
            (conf_d / "homelab.conf").write_text(
                "Host nas-01\n"
                "  HostName 10.0.0.10\n"
                "  User admin\n"
                "  Port 2222\n"
                "  IdentityFile ~/.ssh/id_ed25519\n",
                encoding="utf-8",
            )
            main_cfg = ssh_dir / "config"
            main_cfg.write_text(
                "Include conf.d/*.conf\n\n"
                "Host prod-web prod-api\n"
                "  HostName 203.0.113.5\n"
                "  User deploy\n\n"
                "Host *\n"
                "  ServerAliveInterval 60\n",
                encoding="utf-8",
            )
            hosts = parse_ssh_config(main_cfg)
            aliases = [h["alias"] for h in hosts]
            self.assertEqual(aliases, ["nas-01", "prod-api", "prod-web"])
            nas = next(h for h in hosts if h["alias"] == "nas-01")
            self.assertEqual(nas["hostname"], "10.0.0.10")
            self.assertEqual(nas["user"], "admin")
            self.assertEqual(nas["port"], 2222)
            self.assertTrue(nas["has_identity_file"])

    def test_socket_path_length_and_readonly_glob(self) -> None:
        sock = control_socket_path("very-long-hostname.internal.cluster.example.com")
        if os.name != "nt":
            self.assertIsNotNone(sock)
            self.assertLess(len(str(sock)), 100)
        self.assertTrue(is_readonly_host("prod-api", ["prod-*", "db-?"]))
        self.assertFalse(is_readonly_host("staging-api", ["prod-*"]))


class RunnerTests(unittest.TestCase):
    def test_readonly_guard(self) -> None:
        cfg = TurboConfig(readonly_hosts=["prod-*"])
        self.assertIsNotNone(check_readonly_command("prod-1", "rm -rf /tmp/foo", cfg))
        self.assertIsNotNone(check_readonly_command("prod-1", "systemctl restart nginx", cfg))
        self.assertIsNotNone(check_readonly_command("prod-1", "echo hi > /etc/hosts", cfg))
        self.assertIsNone(check_readonly_command("prod-1", "journalctl -u nginx -n 50", cfg))
        self.assertIsNone(check_readonly_command("dev-1", "rm -rf /tmp/foo", cfg))

    def test_batch_script_executed_via_local_sh(self) -> None:
        commands = [("hello", "echo hi"), ("fail", "false"), ("after", "echo still_runs")]
        sentinel = "__TEST_SENTINEL__"
        script = build_batch_script(commands, sentinel=sentinel, stop_on_error=False)
        proc = subprocess.run(["sh", "-s"], input=script, text=True, capture_output=True, check=False)
        items = parse_batch_output(proc.stdout, commands, sentinel)
        self.assertEqual(len(items), 3)
        self.assertEqual(items[0].output, "hi")
        self.assertEqual(items[0].exit_code, 0)
        self.assertEqual(items[1].exit_code, 1)
        self.assertEqual(items[2].output, "still_runs")
        self.assertEqual(items[2].exit_code, 0)

    def test_runner_with_stub_ssh_binary(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            target_file = tmp_path / "sample.log"
            target_file.write_text("line one\nERROR critical\nline three\n", encoding="utf-8")

            # Minimal stub ssh that executes the remote command locally via `sh -c` or `sh -s`.
            stub_ssh = tmp_path / "ssh"
            stub_ssh.write_text(
                "#!/usr/bin/env python3\n"
                "import sys, subprocess\n"
                "args = sys.argv[1:]\n"
                "if '-O' in args:\n"
                "    sys.exit(1)\n"
                "if '-M' in args:\n"
                "    sys.exit(1)\n"
                "if '--' in args:\n"
                "    idx = args.index('--')\n"
                "    cmd = ' '.join(args[idx+1:])\n"
                "    if cmd.strip() == 'sh -s':\n"
                "        p = subprocess.run(['sh', '-s'], input=sys.stdin.read(), text=True)\n"
                "        sys.exit(p.returncode)\n"
                "    p = subprocess.run(['sh', '-c', cmd])\n"
                "    sys.exit(p.returncode)\n"
                "sys.exit(0)\n",
                encoding="utf-8",
            )
            stub_ssh.chmod(stub_ssh.stat().st_mode | stat.S_IEXEC)

            cfg = TurboConfig(ssh_binary=str(stub_ssh), control_persist=0)
            res = exec_command("localstub", "echo hello_stub", cfg=cfg)
            self.assertEqual(res.exit_code, 0)
            self.assertEqual(res.stdout.strip(), "hello_stub")

            batch = exec_batch("localstub", ["echo one", {"name": "two", "cmd": "echo two"}], cfg=cfg)
            self.assertEqual(len(batch.items), 2)
            self.assertEqual(batch.items[0].output, "one")
            self.assertEqual(batch.items[1].name, "two")
            self.assertEqual(batch.items[1].output, "two")

            read_res = read_remote_file("localstub", str(target_file), cfg=cfg, grep="error")
            self.assertEqual(read_res.exit_code, 0)
            self.assertIn("2:ERROR critical", read_res.stdout)

            facts, err = probe_host_facts("localstub", cfg=cfg)
            self.assertIsNone(err)
            self.assertIsNotNone(facts)
            self.assertIn("uname", facts)


class MCPEndToEndTests(unittest.TestCase):
    def test_mcp_handler_and_stdio_process(self) -> None:
        # Unit check on handler spillover flow
        handler = TurboMCPHandler(cfg=TurboConfig(readonly_hosts=["prod-*"]))
        oid = handler.store.save("prod-1", "cat app.log", "info a\nERROR db down\ninfo b")
        resp_out = handler.call_tool("ssh_output", {"output_id": oid, "grep": "ERROR"})
        self.assertFalse(resp_out["isError"])
        self.assertIn("2: ERROR db down", resp_out["content"][0]["text"])

        blocked = handler.call_tool("ssh_exec", {"host": "prod-1", "command": "rm -rf /var/log"})
        self.assertTrue(blocked["isError"])
        self.assertIn("read-only", blocked["content"][0]["text"])

        # Subprocess stdio JSON-RPC 2.0 E2E check
        requests = [
            {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05"}},
            {"jsonrpc": "2.0", "method": "notifications/initialized"},
            {"jsonrpc": "2.0", "id": 2, "method": "ping"},
            {"jsonrpc": "2.0", "id": 3, "method": "tools/list"},
            {"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {"name": "ssh_hosts", "arguments": {}}},
        ]
        stdin_payload = "\n".join(json.dumps(r) for r in requests) + "\n"
        proc = subprocess.run(
            [sys.executable, str(REPO_ROOT / "ssh-turbo")],
            input=stdin_payload,
            text=True,
            capture_output=True,
            timeout=10,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, msg=proc.stderr)
        lines = [json.loads(line) for line in proc.stdout.strip().splitlines() if line.strip()]
        # 4 responses (notifications/initialized has no id -> no response)
        self.assertEqual([r["id"] for r in lines], [1, 2, 3, 4])
        self.assertEqual(lines[0]["result"]["serverInfo"]["name"], "ssh-turbo")
        tool_names = [t["name"] for t in lines[2]["result"]["tools"]]
        self.assertEqual(
            tool_names,
            ["ssh_hosts", "ssh_host_info", "ssh_exec", "ssh_batch", "ssh_read", "ssh_output"],
        )
        self.assertIn("content", lines[3]["result"])

    def test_symlink_invocation_and_install_syntax(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            link = Path(tmp) / "ssh-turbo"
            link.symlink_to(REPO_ROOT / "ssh-turbo")
            proc = subprocess.run(
                [sys.executable, str(link), "--version"],
                cwd=tmp,
                text=True,
                capture_output=True,
                timeout=10,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertIn("ssh-turbo", proc.stdout)

        syntax = subprocess.run(
            ["bash", "-n", str(REPO_ROOT / "install.sh")],
            text=True,
            capture_output=True,
            check=False,
        )
        self.assertEqual(syntax.returncode, 0, msg=syntax.stderr)

    def test_batch_keeps_medium_output_intact_and_truncates_huge(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            stub_ssh = Path(tmp) / "ssh"
            stub_ssh.write_text(
                "#!/usr/bin/env python3\n"
                "import sys, subprocess\n"
                "args = sys.argv[1:]\n"
                "if '-O' in args or '-M' in args:\n"
                "    sys.exit(1)\n"
                "if '--' in args:\n"
                "    idx = args.index('--')\n"
                "    cmd = ' '.join(args[idx+1:])\n"
                "    if cmd.strip() == 'sh -s':\n"
                "        p = subprocess.run(['sh', '-s'], input=sys.stdin.read(), text=True)\n"
                "        sys.exit(p.returncode)\n"
                "sys.exit(0)\n",
                encoding="utf-8",
            )
            stub_ssh.chmod(stub_ssh.stat().st_mode | stat.S_IEXEC)

            handler = TurboMCPHandler(cfg=TurboConfig(ssh_binary=str(stub_ssh), control_persist=0))
            med_cmd = "i=1; while [ $i -le 30 ]; do printf 'svc-%02d active running unit description\\n' $i; i=$((i+1)); done"
            huge_cmd = "i=1; while [ $i -le 200 ]; do printf 'proc-%03d python worker\\n' $i; i=$((i+1)); done"
            resp = handler.call_tool(
                "ssh_batch",
                {
                    "host": "localstub",
                    "commands": [
                        {"name": "c1", "cmd": "echo one"},
                        {"name": "c2", "cmd": "echo two"},
                        {"name": "c3", "cmd": "echo three"},
                        {"name": "medium", "cmd": med_cmd},
                        {"name": "huge", "cmd": huge_cmd},
                    ],
                },
            )
            self.assertFalse(resp["isError"])
            text = resp["content"][0]["text"]
            med_section = text.split("## medium (exit=0)\n", 1)[1].split("\n\n## huge", 1)[0]
            huge_section = text.split("## huge (exit=0)\n", 1)[1]
            self.assertIn("svc-01", med_section)
            self.assertIn("svc-30", med_section)
            self.assertNotIn("truncated", med_section)
            self.assertIn("id=o5", huge_section)
            self.assertIn("truncated", huge_section)

    def test_benchmark_script_json_output(self) -> None:
        proc = subprocess.run(
            [
                sys.executable,
                str(REPO_ROOT / "benchmarks" / "benchmark.py"),
                "--micro-runs",
                "5",
                "--format",
                "json",
            ],
            text=True,
            capture_output=True,
            timeout=20,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, msg=proc.stderr)
        payload = json.loads(proc.stdout)
        self.assertTrue(payload.get("token_benchmarks"))
        self.assertTrue(payload.get("overhead_benchmarks"))
        for row in payload["token_benchmarks"]:
            self.assertGreater(row["saved_pct"], 0.0)


if __name__ == "__main__":
    unittest.main()
