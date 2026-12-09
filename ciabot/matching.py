"""Finds trigger and tally words in message text. Pure functions: no Discord types.

Matching is case-insensitive and never looks inside code, links, mentions, timestamps or
custom emoji. Each term has a mode:

- "word" (default): whole words only. A word boundary is required only on an edge that is a
  letter, digit or underscore, so "bomb!" matches "bomb", "bombastic" doesn't, and ".net"
  matches inside "asp.net". Phrases ("dirty bomb") match across any run of whitespace.
- "substring": matches anywhere, even inside other words.
"""

from __future__ import annotations

import functools
import re
from dataclasses import dataclass
from typing import Literal

Mode = Literal["word", "substring"]
MODES: tuple[Mode, ...] = ("word", "substring")

# Text the bot never matches or redacts inside.
PROTECTED = re.compile(
    r"```.*?```"  # fenced code blocks
    r"|`[^`\n]+`"  # inline code
    r"|<?https?://[^\s<>]+>?"  # links
    r"|<(?:@[!&]?|#)\d+>"  # user, role and channel mentions
    r"|</[\w -]+:\d+>"  # slash-command mentions
    r"|<t:-?\d+(?::[tTdDfFsSR])?>"  # timestamps
    r"|<a?:\w+:\d+>"  # custom emoji
    r"|@(?:everyone|here)\b",
    re.DOTALL,
)
LINK = re.compile(r"https?://\S+", re.IGNORECASE)


@dataclass(frozen=True)
class Term:
    text: str
    mode: Mode = "word"

    @classmethod
    def parse(cls, text: str, mode: str = "word") -> Term | None:
        """Normalizes user input: lowercase, single spaces, no backticks. None when nothing is left."""
        if mode not in MODES:
            raise ValueError(f"match mode must be one of {', '.join(MODES)}")
        cleaned = " ".join(text.replace("`", "").split()).lower()
        return cls(cleaned, mode) if cleaned else None  # type: ignore[arg-type]

    def to_json(self) -> dict[str, str]:
        return {"text": self.text, "mode": self.mode}

    @classmethod
    def from_json(cls, raw: dict | str) -> Term:
        if isinstance(raw, str):
            raw = {"text": raw}
        term = cls.parse(str(raw["text"]), str(raw.get("mode", "word")))
        if term is None:
            raise ValueError("empty term")
        return term

    def __str__(self) -> str:
        return self.text if self.mode == "word" else f"{self.text} (substring)"


@functools.lru_cache(maxsize=4096)
def _pattern(term: Term) -> re.Pattern[str]:
    body = r"\s+".join(re.escape(part) for part in term.text.split(" "))
    if term.mode == "word":
        if re.match(r"\w", term.text):
            body = r"(?<!\w)" + body
        if re.search(r"\w$", term.text):
            body += r"(?!\w)"
    return re.compile(body, re.IGNORECASE)


def open_segments(text: str) -> list[tuple[int, int]]:
    """The (start, end) ranges of text outside code, links, mentions and the like."""
    segments, pos = [], 0
    for m in PROTECTED.finditer(text):
        if m.start() > pos:
            segments.append((pos, m.start()))
        pos = m.end()
    if pos < len(text):
        segments.append((pos, len(text)))
    return segments


def find(text: str, terms: list[Term]) -> list[tuple[int, int, Term]]:
    """Non-overlapping matches in order. Where two terms match at the same spot, the longest wins."""
    found = []
    for start, end in open_segments(text):
        segment = text[start:end]
        for term in terms:
            for m in _pattern(term).finditer(segment):
                if m.end() > m.start():
                    found.append((start + m.start(), start + m.end(), term))
    found.sort(key=lambda f: (f[0], -(f[1] - f[0])))
    result, last_end = [], -1
    for match in found:
        if match[0] >= last_end:
            result.append(match)
            last_end = match[1]
    return result


def matches_any(text: str, terms: list[Term]) -> bool:
    return bool(terms) and any(
        _pattern(term).search(text[start:end]) for start, end in open_segments(text) for term in terms
    )


def word_spans(text: str) -> list[tuple[int, int]]:
    """Every run of non-space characters outside protected text."""
    return [
        (start + m.start(), start + m.end())
        for start, end in open_segments(text)
        for m in re.finditer(r"\S+", text[start:end])
    ]


def has_link(text: str) -> bool:
    return bool(LINK.search(text))
