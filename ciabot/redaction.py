"""Decides what gets redacted in a message, and how. Pure functions: no Discord calls here."""

from __future__ import annotations

import random
from dataclasses import dataclass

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


@dataclass(frozen=True)
class Chances:
    """All chances are fractions from 0 to 1."""

    # Trigger word n (0-based) in a message is redacted with min(base + n * escalation, max).
    base: float = 0.20
    escalation: float = 0.15
    max: float = 0.90
    # A message without trigger words is picked with `random`; each of its words is then
    # redacted with `random_word`, and at least one always is. 0 turns this off.
    random: float = 0.005
    random_word: float = 0.08

    def for_trigger(self, n: int) -> float:
        return max(0.0, min(self.base + n * self.escalation, self.max, 1.0))


def redact(
    text: str,
    triggers: list[Term],
    chances: Chances,
    styles: list[str] | tuple[str, ...],
    rng: random.Random | None = None,
) -> str | None:
    """Returns the censored text, or None when the message is left alone.

    With trigger words, each one is rolled for in order, with rising chances, and zero
    redactions is a normal outcome. Without, the message may be picked at random.
    Code, links, mentions, timestamps and custom emoji are never redacted.
    """
    rng = rng or random.Random()
    styles = [s for s in styles if s.strip()] or list(DEFAULT_STYLES)

    matches = find(text, triggers)
    if matches:
        spans = [(s, e) for n, (s, e, _) in enumerate(matches) if rng.random() < chances.for_trigger(n)]
    elif chances.random > 0 and rng.random() < chances.random:
        words = word_spans(text)
        if not words:
            return None
        spans = [w for w in words if rng.random() < chances.random_word] or [rng.choice(words)]
    else:
        return None
    if not spans:
        return None

    out = text
    for start, end in reversed(spans):
        replacement = f"`{rng.choice(styles).replace('`', '')}`"
        # Keep the replacement from merging with a backtick right next to it.
        if start > 0 and out[start - 1] == "`":
            replacement = ZERO_WIDTH_SPACE + replacement
        if end < len(out) and out[end] == "`":
            replacement += ZERO_WIDTH_SPACE
        out = out[:start] + replacement + out[end:]
    return out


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
