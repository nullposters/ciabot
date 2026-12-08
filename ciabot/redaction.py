"""Pure redaction logic: deciding whether a message is redacted, and how. No Discord calls here."""

from __future__ import annotations

import random
import re

from .settings import Settings, normalize_word

REDACTIONS = (
    "`[REDACTED]`",
    "`[EXPUNGED]`",
    "`[CLASSIFIED]`",
    "`[REDACTED BY CIA]`",
    "`[REDACTED BY FBI]`",
    "`[REDACTED BY NSA]`",
    "`[REDACTED BY DHS]`",
    "`[REDACTED BY MI6]`",
    "`[REDACTED BY KGB]`",
    "`********`",
    "`████████`",
)

# Discord rejects messages longer than this.
MAX_MESSAGE_LENGTH = 2000


def tokenize(content: str) -> list[str]:
    """Splits text into words and the whitespace between them, so joining the tokens gives back the exact text."""
    return [t for t in re.split(r"(\s+)", content) if t]


def word_indices(tokens: list[str]) -> list[int]:
    return [i for i, t in enumerate(tokens) if not t.isspace()]


def trigger_word_indices(tokens: list[str], trigger_words: set[str]) -> list[int]:
    if not trigger_words:
        return []
    return [i for i in word_indices(tokens) if normalize_word(tokens[i]) in trigger_words]


def redact(content: str, settings: Settings, rng: random.Random | None = None) -> str | None:
    """Returns the redacted text, or None when the message is left alone.

    A message with trigger words is always redacted: each trigger word is redacted with
    trigger_word_chance. Any other message is picked with selection_chance, and then each of
    its words is redacted with redaction_chance. At least one word is always redacted.
    """
    rng = rng or random.Random()
    tokens = tokenize(content)
    words = word_indices(tokens)
    if not words:
        return None

    triggers = trigger_word_indices(tokens, settings.trigger_words)
    if triggers:
        candidates, chance = triggers, settings.trigger_word_chance
    elif rng.random() < settings.selection_chance:
        candidates, chance = words, settings.redaction_chance
    else:
        return None

    chosen = [i for i in candidates if rng.random() < chance] or [rng.choice(candidates)]
    for i in chosen:
        tokens[i] = rng.choice(REDACTIONS)
    return "".join(tokens)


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
