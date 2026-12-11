"""Decides what gets redacted in a message, and how. Pure functions: no Discord calls here."""

from __future__ import annotations

import random
from collections.abc import Callable, Sequence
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

ZERO_WIDTH_SPACE = "​"


FALLBACK_STYLE = "[REDACTED]"


class Rng(Protocol):
    def randrange(self, stop: int, /) -> int: ...  # uniform in [0, stop)


@dataclass(frozen=True)
class Chances:
    # Trigger word n (0-based) in a message is redacted with min(base + n * escalation, max)
    # percent, clamped to 0-100. Whole percentages, as in spec/SPEC.md.
    base: int = 20
    escalation: int = 15
    max: int = 90
    # Random redaction (spec 4.6), in hundredths of a percent: a message without trigger words
    # is picked with `random`; each of its words is then redacted with `random_word`, and at
    # least one always is. 0 turns this off.
    random: int = 50
    random_word: int = 800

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


# Ranks a message's key words, most important first; each entry is every place one word appears
# (topics.Topics.keywords).
Keywords = Callable[[str], list[list[tuple[int, int]]]]


def redact(
    text: str,
    triggers: list[Term],
    chances: Chances,
    styles: Sequence[str],
    rng: Rng | None = None,
    keywords: Keywords | None = None,
) -> str | None:
    """Returns the censored text, or None when the message is left alone.

    Messages with trigger words follow redact_triggers, and zero redactions is a normal
    outcome. A message without any may be picked at random instead (spec 4.6), with the draws
    in the order the spec gives. Code, links, mentions, timestamps and custom emoji are never
    redacted.

    With keywords (experimental, not in the spec yet), a picked message loses its key word instead:
    every place the top-ranked word appears, then each next-ranked word with the random word chance,
    in rank order. A message without a candidate word falls back to the spec's random words.
    """
    rng = rng or random.Random()
    result = redact_triggers(text, triggers, chances, styles, rng)
    if result.found:
        return result.text if result.changed else None
    if chances.random <= 0 or rng.randrange(10000) >= chances.random:
        return None
    ranked = keywords(text) if keywords else []
    if ranked:
        picked = [ranked[0], *(word for word in ranked[1:] if rng.randrange(10000) < chances.random_word)]
        spans = sorted(span for word in picked for span in word)
    else:
        words = word_spans(text)
        if not words:
            return None
        spans = [w for w in words if rng.randrange(10000) < chances.random_word]
        spans = spans or [words[rng.randrange(len(words))]]
    styles = list(styles) or list(DEFAULT_STYLES)
    out = _Builder(text)
    for start, end in spans:
        out.replace(start, end, styles[rng.randrange(len(styles))])
    return out.result()
