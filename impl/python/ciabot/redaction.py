"""Decides what gets redacted in a message, and how. Pure functions: no Discord calls here."""

from __future__ import annotations

import random
from collections.abc import Sequence
from dataclasses import dataclass
from typing import Protocol

from .matching import Term, find, word_spans

DEFAULT_STYLES = (
    "[REDACTED]",
    "[REDACTED BY CIA]",
    "[REDACTED BY FBI]",
    "[REDACTED BY NSA]",
    "[REDACTED BY MI6]",
    "[REDACTED BY KGB]",
    "[EXPUNGED]",
    "[CLASSIFIED]",
    "[DATA EXPUNGED]",
    "[MESSAGE SCRUBBED BY THE CCP]",
    "[BLOCKED BY CIA]",
    "[REMOVED FOR NATIONAL SECURITY]",
    "[THIS WORD DOES NOT EXIST]",
    "████████",
    "********",
)

# Discord rejects messages longer than this.
MAX_MESSAGE_LENGTH = 2000
ZERO_WIDTH_SPACE = "​"


FALLBACK_STYLE = "[REDACTED]"


class Rng(Protocol):
    def randrange(self, stop: int, /) -> int: ...  # uniform in [0, stop)

    def random(self) -> float: ...  # uniform in [0, 1); only the random pick uses it


@dataclass(frozen=True)
class Chances:
    # Trigger word n (0-based) in a message is redacted with min(base + n * escalation, max)
    # percent, clamped to 0-100. Whole percentages, as in spec/SPEC.md.
    base: int = 20
    escalation: int = 15
    max: int = 90
    # Not in the spec (Python only), as fractions from 0 to 1: a message without trigger words
    # is picked with `random`; each of its words is then redacted with `random_word`, and at
    # least one always is. 0 turns this off.
    random: float = 0.005
    random_word: float = 0.08

    def for_trigger(self, n: int) -> int:
        """The chance, in percent, that trigger word n (0-based) is redacted."""
        return max(0, min(self.base + n * self.escalation, self.max, 100))


@dataclass(frozen=True)
class Result:
    text: str  # the censored text, or the input unchanged when nothing was redacted
    found: int  # trigger word occurrences in the text
    redacted: int  # how many of them were redacted

    @property
    def changed(self) -> bool:
        return self.redacted > 0


def clean_style(style: str) -> str:
    """A style without backticks, so the wrapping ones hold; empty ones become [REDACTED]."""
    return style.replace("`", "").strip() or FALLBACK_STYLE


class _Builder:
    """Puts replacements into text, keeping each apart from any backtick touching it."""

    def __init__(self, text: str) -> None:
        self.text, self.parts, self.last = text, [], 0

    def replace(self, start: int, end: int, style: str) -> None:
        before = self.text[self.last : start]
        if (before or (self.parts and self.parts[-1]))[-1:] == "`":
            before += ZERO_WIDTH_SPACE
        after = ZERO_WIDTH_SPACE if self.text[end : end + 1] == "`" else ""
        self.parts += [before, f"`{clean_style(style)}`{after}"]
        self.last = end

    def result(self) -> str:
        return "".join(self.parts) + self.text[self.last :]


def redact_triggers(text: str, triggers: list[Term], chances: Chances, styles: Sequence[str], rng: Rng) -> Result:
    """Rolls for each trigger occurrence in text order: occurrence n is redacted when
    rng.randrange(100) < chances.for_trigger(n), and then gets the style
    styles[rng.randrange(len(styles))] straight away. With no trigger, rng is not used.
    Empty styles means DEFAULT_STYLES.
    """
    matches = find(text, triggers)
    styles = list(styles) or list(DEFAULT_STYLES)
    out, redacted = _Builder(text), 0
    for n, (start, end, _) in enumerate(matches):
        if rng.randrange(100) >= chances.for_trigger(n):
            continue
        out.replace(start, end, styles[rng.randrange(len(styles))])
        redacted += 1
    return Result(out.result() if redacted else text, len(matches), redacted)


def redact(
    text: str,
    triggers: list[Term],
    chances: Chances,
    styles: Sequence[str],
    rng: Rng | None = None,
) -> str | None:
    """Returns the censored text, or None when the message is left alone.

    Messages with trigger words follow redact_triggers, and zero redactions is a normal
    outcome. A message without any may be picked at random instead.
    Code, links, mentions, timestamps and custom emoji are never redacted.
    """
    rng = rng or random.Random()
    result = redact_triggers(text, triggers, chances, styles, rng)
    if result.found:
        return result.text if result.changed else None
    if not (chances.random > 0 and rng.random() < chances.random):
        return None
    words = word_spans(text)
    if not words:
        return None
    spans = [w for w in words if rng.random() < chances.random_word] or [words[rng.randrange(len(words))]]
    styles = list(styles) or list(DEFAULT_STYLES)
    out = _Builder(text)
    for start, end in spans:
        out.replace(start, end, styles[rng.randrange(len(styles))])
    return out.result()


def split_message(text: str, limit: int = MAX_MESSAGE_LENGTH) -> list[str]:
    """Splits text into pieces Discord accepts, breaking at a newline or a space where possible."""
    chunks = []
    while len(text) > limit:
        cut = text.rfind("\n", 0, limit + 1)
        if cut <= 0:
            cut = text.rfind(" ", 0, limit + 1)
        if cut > 0:
            # Drop the newline or space we broke at.
            chunks.append(text[:cut])
            text = text[cut + 1 :]
        else:
            chunks.append(text[:limit])
            text = text[limit:]
    if text:
        chunks.append(text)
    return chunks
