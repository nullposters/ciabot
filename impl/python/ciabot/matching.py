"""Finds trigger and tally words in message text. Pure functions: no Discord types.

Follows spec/SPEC.md ("Matching"); spec/cases/match.json holds the cases every
implementation must pass. Matching is case-insensitive and never looks inside code, links,
mentions, timestamps or custom emoji. Each term has a mode:

- "word" (default): whole words only. A word boundary is required only on an edge that is a
  letter, digit or underscore, so "bomb!" matches "bomb", "bombastic" doesn't, and ".net"
  matches inside "asp.net". Phrases ("dirty bomb") match across any run of whitespace.
- "substring": matches anywhere, even inside other words.
"""

from __future__ import annotations

import functools
import re
import unicodedata
from collections.abc import Iterable
from dataclasses import dataclass
from typing import Literal

Mode = Literal["word", "substring"]
MODES: tuple[Mode, ...] = ("word", "substring")

# Whitespace, as the spec defines it: ASCII whitespace plus U+0085 and the Unicode space
# separators. (Python's own \s also counts U+001C to U+001F.)
SPACE = "\t\n\v\f\r \x85\xa0  -     　"
_SPACE_RUN = re.compile(f"[{SPACE}]+")


@functools.lru_cache(maxsize=4096)
def is_word_char(ch: str) -> bool:
    """Underscore, letters (L*), decimal digits (Nd) and nonspacing marks (Mn)."""
    category = unicodedata.category(ch)
    return ch == "_" or category[0] == "L" or category in ("Nd", "Mn")


@functools.lru_cache(maxsize=4096)
def _lower_char(ch: str) -> str:
    # Unicode's simple lowercase mapping (spec 3.3): one character to one, so offsets stay valid.
    # Python's lower() is the full mapping, which differs only for U+0130 (İ): "i" and a combining
    # dot, where the simple mapping gives "i".
    lowered = ch.lower()
    return lowered if len(lowered) == 1 else lowered[0]


def lower(text: str) -> str:
    return "".join(map(_lower_char, text))


# Masked text is replaced by NUL, which is neither a word character nor whitespace: a masked
# span ends a word, and a phrase never matches across it.
MASK = "\0"
# URLs run to the next whitespace (SPACE). Not preceded by an ASCII letter, digit or underscore,
# so \b is ASCII-only here, as are \d and \w below.
URL = re.compile(rf"\bhttps?://[^{SPACE}]+", re.IGNORECASE | re.ASCII)
TOKENS = re.compile(
    r"<@[!&]?\d+>"  # user and role mentions
    r"|<#\d+>"  # channel mentions
    r"|</[^<>\n]+:\d+>"  # slash-command mentions
    r"|<t:-?\d+(?::[A-Za-z])?>"  # timestamps
    r"|<a?:\w+:\d+>",  # custom emoji
    re.ASCII,
)
# Followed by a non-word character (is_word_char) or the end: checked in mask.
MASS_MENTION = re.compile(r"@(?:everyone|here)")


@dataclass(frozen=True)
class Term:
    text: str
    mode: Mode = "word"

    @classmethod
    def parse(cls, text: str, mode: str = "") -> Term | None:
        """Trims user input and collapses its whitespace, keeping its case. None when nothing is left.
        The mode is read case-insensitively, and an empty one means word."""
        mode = mode.strip().lower() or "word"
        if mode not in MODES:
            raise ValueError(f"match mode must be one of {', '.join(MODES)}")
        cleaned = _SPACE_RUN.sub(" ", text).strip(" ")
        return cls(cleaned, mode) if cleaned else None  # type: ignore[arg-type]

    @property
    def key(self) -> str:
        """What duplicates are compared by: the text, case-insensitively."""
        return normalize(self.text)

    def to_json(self) -> dict[str, str]:
        return {"text": self.text, "mode": self.mode}

    @classmethod
    def from_json(cls, raw: dict | str) -> Term:
        if isinstance(raw, str):
            raw = {"text": raw}
        term = cls.parse(str(raw["text"]), str(raw.get("mode", "")))
        if term is None:
            raise ValueError("empty term")
        return term

    def __str__(self) -> str:
        return self.text if self.mode == "word" else f"{self.text} (substring)"


def normalize(text: str) -> str:
    """Lowercased, trimmed, each whitespace run collapsed to one space."""
    return lower(_SPACE_RUN.sub(" ", text).strip(" "))


def code_spans(text: str) -> list[tuple[int, int]]:
    """Fenced code blocks (3+ backticks, closed by ```) and inline code (1 or 2 backticks).

    An unclosed run of backticks is left alone, as Discord shows it literally.
    """
    spans, i = [], 0
    while i < len(text):
        if text[i] != "`":
            i += 1
            continue
        run = 1
        while i + run < len(text) and text[i + run] == "`":
            run += 1
        delim = "`" * min(run, 3)
        close = text.find(delim, i + run)
        if close != -1:
            spans.append((i, close + len(delim)))
            i = close + len(delim)
        else:
            i += run
    return spans


def mask(text: str) -> str:
    """text with everything that must never be matched replaced by NUL, at the same offsets."""
    spans = code_spans(text)
    spans += [m.span() for m in URL.finditer(text)]
    spans += [m.span() for m in TOKENS.finditer(text)]
    spans += [m.span() for m in MASS_MENTION.finditer(text) if not is_word_char(text[m.end() : m.end() + 1] or " ")]
    if not spans:
        return text
    chars = list(text)
    for start, end in spans:
        chars[start:end] = MASK * (end - start)
    return "".join(chars)


@dataclass(frozen=True)
class _Compiled:
    index: int
    length: int
    pattern: re.Pattern[str] | None  # None: a plain string search for text
    text: str
    word_start: bool  # word mode, and the first character is a word character
    word_end: bool

    def starts(self, hay: str):
        """(start, end) of every occurrence in hay, overlapping ones included."""
        if self.pattern is None:
            i = hay.find(self.text)
            while i >= 0:
                yield i, i + len(self.text)
                i = hay.find(self.text, i + 1)
        else:
            for m in self.pattern.finditer(hay):
                yield m.span(1)


@functools.lru_cache(maxsize=512)
def _compile(terms: tuple[Term, ...]) -> tuple[_Compiled, ...]:
    compiled = []
    for index, term in enumerate(terms):
        text = normalize(term.text)
        if not text:
            continue
        pattern = None
        if " " in text:
            # Each space matches a whole run of whitespace. The run is always consumed in full,
            # as the next character of the term isn't whitespace.
            # In a lookahead, so finditer finds every start, overlapping ones included.
            spaced = f"[{SPACE}]+".join(re.escape(part) for part in text.split(" "))
            pattern = re.compile(f"(?=({spaced}))")
        word = term.mode == "word"
        compiled.append(
            _Compiled(index, len(text), pattern, text, word and is_word_char(text[0]), word and is_word_char(text[-1]))
        )
    return tuple(compiled)


def find(text: str, terms: Iterable[Term]) -> list[tuple[int, int, Term]]:
    """(start, end, term) for every match, in order and without overlaps.

    Scanning left to right, the longest term matching at a position wins (the first listed on a
    tie), and the scan resumes after it.
    """
    terms = tuple(terms)
    compiled = _compile(terms)
    if not compiled:
        return []
    hay = lower(mask(text))
    best: dict[int, tuple[int, int]] = {}  # start -> (end, term index)
    for c in compiled:
        for start, end in c.starts(hay):
            if c.word_start and start > 0 and is_word_char(hay[start - 1]):
                continue
            if c.word_end and end < len(hay) and is_word_char(hay[end]):
                continue
            # Terms come in list order, so on a tie the first listed is already here.
            current = best.get(start)
            if current is None or end > current[0]:
                best[start] = (end, c.index)
    found, pos = [], 0
    for start in sorted(best):
        if start >= pos:
            end, index = best[start]
            found.append((start, end, terms[index]))
            pos = end
    return found


def matches_any(text: str, terms: Iterable[Term]) -> bool:
    return bool(find(text, terms))


def word_spans(text: str) -> list[tuple[int, int]]:
    """Every run of characters outside protected text that isn't whitespace."""
    return [m.span() for m in re.finditer(f"[^{SPACE}{MASK}]+", mask(text))]


def has_link(text: str) -> bool:
    """Whether text has an http(s) URL anywhere, code included."""
    return bool(URL.search(text))
