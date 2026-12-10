"""Output cleaning, repetition collapsing, and token-aware truncation."""

from __future__ import annotations

from dataclasses import dataclass
import re

# CSI sequences, OSC sequences, and single-char ESC codes.
_ANSI_CSI_RE = re.compile(r"\x1b\[[0-?]*[ -/]*[@-~]")
_ANSI_OSC_RE = re.compile(r"\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)")
_ANSI_ESC_RE = re.compile(r"\x1b[@-Z\\-_]")


@dataclass
class CompressionResult:
    """Result of compressing a raw command output."""

    text: str
    cleaned_text: str
    raw_chars: int
    out_chars: int
    raw_lines: int
    out_lines: int
    raw_tokens: int
    out_tokens: int
    truncated: bool

    @property
    def saved_tokens(self) -> int:
        return max(0, self.raw_tokens - self.out_tokens)

    @property
    def saved_pct(self) -> float:
        if self.raw_tokens <= 0:
            return 0.0
        return round((self.saved_tokens / self.raw_tokens) * 100.0, 1)


def estimate_tokens(text: str) -> int:
    """Fast token heuristic (~4 chars/token)."""
    if not text:
        return 0
    return (len(text) + 3) // 4


def strip_ansi(text: str) -> str:
    """Remove ANSI escape sequences and collapse carriage-return progress overwrites."""
    if not text:
        return ""
    cleaned = _ANSI_OSC_RE.sub("", text)
    cleaned = _ANSI_CSI_RE.sub("", cleaned)
    cleaned = _ANSI_ESC_RE.sub("", cleaned)
    # Normalize CRLF first, then handle standalone \r progress-bar overwrites.
    cleaned = cleaned.replace("\r\n", "\n")
    if "\r" in cleaned:
        lines = [part.rsplit("\r", 1)[-1] for part in cleaned.split("\n")]
        cleaned = "\n".join(lines)
    return cleaned


def collapse_repeated_lines(lines: list[str]) -> list[str]:
    """Collapse 3+ consecutive identical lines and runs of >1 blank lines."""
    if not lines:
        return []

    out: list[str] = []
    i = 0
    n = len(lines)
    while i < n:
        line = lines[i]
        j = i + 1
        while j < n and lines[j] == line:
            j += 1
        count = j - i
        if line == "":
            # Keep at most one blank line for consecutive blank lines.
            out.append("")
        elif count >= 3:
            out.append(line)
            out.append(f"[... repeated {count - 1} more times]")
        else:
            out.extend([line] * count)
        i = j
    return out


def _trim_chars_head_tail(text: str, max_chars: int) -> tuple[str, bool]:
    if max_chars <= 0 or len(text) <= max_chars:
        return text, False
    marker = "\n[... middle truncated to fit char budget ...]\n"
    if max_chars <= len(marker) + 40:
        return text[:max_chars], True
    budget = max_chars - len(marker)
    head_budget = int(budget * 0.65)
    tail_budget = budget - head_budget

    head = text[:head_budget]
    tail = text[-tail_budget:] if tail_budget > 0 else ""

    # Prefer snapping to line boundaries when it keeps most of the budget.
    nl_head = head.rfind("\n")
    if nl_head >= int(head_budget * 0.6):
        head = head[:nl_head]
    nl_tail = tail.find("\n")
    if nl_tail != -1 and (len(tail) - nl_tail) >= int(tail_budget * 0.6):
        tail = tail[nl_tail + 1 :]

    return f"{head}{marker}{tail}", True


def compress_output(
    raw_text: str,
    max_lines: int = 60,
    max_chars: int = 4000,
    output_id: str | None = None,
) -> CompressionResult:
    """Clean, deduplicate, and truncate command output while preserving head & tail."""
    raw_chars = len(raw_text)
    raw_lines_list = raw_text.splitlines() if raw_text else []
    raw_lines = len(raw_lines_list)
    raw_tokens = estimate_tokens(raw_text)

    cleaned = strip_ansi(raw_text)
    cleaned_lines = collapse_repeated_lines(cleaned.splitlines()) if cleaned else []
    cleaned_joined = "\n".join(cleaned_lines)

    truncated = len(cleaned_lines) != raw_lines or cleaned_joined != raw_text
    selected_lines = cleaned_lines
    line_truncated = False

    if max_lines > 0 and len(cleaned_lines) > max_lines:
        line_truncated = True
        if max_lines <= 3:
            selected_lines = cleaned_lines[:max_lines]
        else:
            head_n = max(1, int((max_lines - 1) * 0.65))
            tail_n = max(1, (max_lines - 1) - head_n)
            omitted = len(cleaned_lines) - head_n - tail_n
            selected_lines = [
                *cleaned_lines[:head_n],
                f"[... omitted {omitted} lines ...]",
                *cleaned_lines[-tail_n:],
            ]

    body = "\n".join(selected_lines)
    body, char_truncated = _trim_chars_head_tail(body, max_chars)
    was_cut = line_truncated or char_truncated

    out_lines_count = len(body.splitlines()) if body else 0
    out_tokens_est = estimate_tokens(body)

    if was_cut and output_id:
        pct = 0.0
        if raw_tokens > 0:
            pct = round((max(0, raw_tokens - out_tokens_est) / raw_tokens) * 100.0, 1)
        hint = (
            f"\n[truncated: raw={raw_lines}L (~{raw_tokens} tok) -> "
            f"{out_lines_count}L (~{out_tokens_est} tok, {pct}% saved) | "
            f'id={output_id} | use ssh_output(output_id="{output_id}", grep=..., start_line=...) to inspect]'
        )
        body = f"{body}{hint}" if body else hint.lstrip("\n")

    final_tokens = estimate_tokens(body)
    final_lines = len(body.splitlines()) if body else 0

    return CompressionResult(
        text=body,
        cleaned_text=cleaned,
        raw_chars=raw_chars,
        out_chars=len(body),
        raw_lines=raw_lines,
        out_lines=final_lines,
        raw_tokens=raw_tokens,
        out_tokens=final_tokens,
        truncated=was_cut or truncated,
    )
