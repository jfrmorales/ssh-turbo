"""In-memory spillover output buffer, session stats, and persistent host facts cache."""

from __future__ import annotations

from collections import OrderedDict
from dataclasses import dataclass
import json
from pathlib import Path
import re
import time
from typing import Any

from .config import cache_dir


@dataclass
class StoredOutput:
    output_id: str
    host: str
    command: str
    lines: list[str]
    created_at: float


class OutputStore:
    """Bounded LRU store for full SSH outputs so agents can grep/paginate without re-running."""

    def __init__(self, max_entries: int = 50) -> None:
        self.max_entries = max(1, max_entries)
        self._entries: OrderedDict[str, StoredOutput] = OrderedDict()
        self._seq = 0
        self.calls = 0
        self.batch_commands = 0
        self.raw_tokens = 0
        self.sent_tokens = 0

    def record_usage(self, raw_tokens: int, sent_tokens: int, batch_cmds: int = 0) -> None:
        self.calls += 1
        self.batch_commands += batch_cmds
        self.raw_tokens += max(0, raw_tokens)
        self.sent_tokens += max(0, sent_tokens)

    def stats(self) -> dict[str, Any]:
        saved = max(0, self.raw_tokens - self.sent_tokens)
        pct = round((saved / self.raw_tokens) * 100.0, 1) if self.raw_tokens > 0 else 0.0
        return {
            "calls": self.calls,
            "batch_commands": self.batch_commands,
            "raw_tokens": self.raw_tokens,
            "sent_tokens": self.sent_tokens,
            "saved_tokens": saved,
            "saved_pct": pct,
            "stored_outputs": len(self._entries),
        }

    def save(self, host: str, command: str, cleaned_output: str) -> str:
        self._seq += 1
        output_id = f"o{self._seq}"
        lines = cleaned_output.splitlines() if cleaned_output else []
        self._entries[output_id] = StoredOutput(
            output_id=output_id,
            host=host,
            command=command,
            lines=lines,
            created_at=time.time(),
        )
        while len(self._entries) > self.max_entries:
            self._entries.popitem(last=False)
        return output_id

    def get(self, output_id: str) -> StoredOutput | None:
        item = self._entries.get(output_id)
        if item is not None:
            self._entries.move_to_end(output_id)
        return item

    def query(
        self,
        output_id: str,
        grep: str | None = None,
        start_line: int = 1,
        lines: int = 80,
        ignore_case: bool = True,
    ) -> tuple[str, bool]:
        """Inspect a saved output by regex grep or line range. Returns (text, is_error)."""
        entry = self.get(output_id)
        if entry is None:
            available = ", ".join(self._entries.keys()) or "none"
            return (
                f"Error: output_id '{output_id}' not found (available: {available}).",
                True,
            )

        total = len(entry.lines)
        start = max(1, int(start_line))
        limit = max(1, min(400, int(lines)))

        if grep:
            flags = re.IGNORECASE if ignore_case else 0
            try:
                pattern = re.compile(grep, flags)
            except re.error:
                pattern = re.compile(re.escape(grep), flags)

            matches = [
                f"{idx}: {line}"
                for idx, line in enumerate(entry.lines, start=1)
                if pattern.search(line)
            ]
            total_matches = len(matches)
            slice_matches = matches[start - 1 : start - 1 + limit]
            header = (
                f"[{output_id} | host={entry.host} | total={total}L | "
                f"grep={grep!r} matched {total_matches} lines | showing {len(slice_matches)}]"
            )
            if not slice_matches:
                return f"{header}\n(no matches)", False
            return f"{header}\n" + "\n".join(slice_matches), False

        end = min(total, start + limit - 1)
        if start > total and total > 0:
            return (
                f"[{output_id} | host={entry.host} | total={total}L | start_line={start} is past EOF]",
                False,
            )
        chunk = [
            f"{idx}: {line}"
            for idx, line in enumerate(entry.lines[start - 1 : end], start=start)
        ]
        header = (
            f"[{output_id} | host={entry.host} | lines {start}-{end} of {total}]"
            if total > 0
            else f"[{output_id} | host={entry.host} | empty output]"
        )
        return (f"{header}\n" + "\n".join(chunk)) if chunk else header, False


class FactsCache:
    """Disk-backed TTL cache of static/semi-static host system facts."""

    def __init__(self, path: Path | None = None, ttl_seconds: int = 86400) -> None:
        self.path = path or (cache_dir() / "facts.json")
        self.ttl_seconds = max(0, ttl_seconds)

    def _load_all(self) -> dict[str, Any]:
        if not self.path.is_file():
            return {}
        try:
            data = json.loads(self.path.read_text(encoding="utf-8"))
            return data if isinstance(data, dict) else {}
        except (OSError, ValueError):
            return {}

    def _save_all(self, data: dict[str, Any]) -> None:
        self.path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        tmp = self.path.with_suffix(".tmp")
        tmp.write_text(json.dumps(data, indent=2, sort_keys=True), encoding="utf-8")
        tmp.replace(self.path)

    def get(self, host: str) -> dict[str, Any] | None:
        data = self._load_all()
        record = data.get(host)
        if not isinstance(record, dict):
            return None
        ts = record.get("cached_at", 0)
        if not isinstance(ts, (int, float)):
            return None
        if self.ttl_seconds > 0 and (time.time() - ts) > self.ttl_seconds:
            return None
        facts = record.get("facts")
        return facts if isinstance(facts, dict) else None

    def set(self, host: str, facts: dict[str, Any]) -> dict[str, Any]:
        data = self._load_all()
        now = time.time()
        payload = {**facts, "cached_at": int(now)}
        data[host] = {"cached_at": now, "facts": payload}
        try:
            self._save_all(data)
        except OSError:
            pass
        return payload
