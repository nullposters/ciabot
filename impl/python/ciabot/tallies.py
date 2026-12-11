"""Which tallies a message counts for (spec 5.3) and how a tally's reaction is read (spec 5.5).

Pure functions, so the shared cases in spec/cases/tally.json can run against them directly.
"""

from __future__ import annotations

import re
import string
from collections.abc import Callable, Iterable, Sequence
from typing import Protocol, TypeVar

from .matching import Term, has_link, matches_any

MAX_REACTION_LENGTH = 100
MAX_LETTERS = 10
REGIONAL_INDICATOR_A = 0x1F1E6
REGIONAL_INDICATOR_Z = 0x1F1FF
CUSTOM_EMOJI = re.compile(r"<a?:[A-Za-z0-9_]{2,32}:[0-9]{1,20}>")
# ASCII punctuation that can't be part of an emoji. # and * can: they start keycaps (#️⃣, *️⃣).
NOT_EMOJI = set(string.ascii_letters) | (set(string.punctuation) - {"#", "*"})


class Countable(Protocol):
    terms: list[Term]
    skip_links: bool
    topic: list[str]
    topic_threshold: int


# Scores a message against topics (topics.Topics.scores): None when it's too short to score.
Scores = Callable[[str, Sequence[Sequence[str]]], "list[float] | None"]


T = TypeVar("T", bound=Countable)


def counted(text: str, tallies: Iterable[T], scores: Scores | None = None) -> list[T]:
    """The tallies a message counts for, in order: those whose words match it and, given scores
    (the topic model), those whose topic scores at least their threshold, minus the ones that skip
    URLs when it has one. Each at most once, however often its words appear (spec 5.3). Topics
    are scored only for tallies their words didn't already count, all at once."""
    link = has_link(text)
    candidates = [t for t in tallies if not (t.skip_links and link)]
    by_words = [t for t in candidates if matches_any(text, t.terms)]
    topical = [t for t in candidates if t.topic and t not in by_words]
    found = scores(text, [t.topic for t in topical]) if topical and scores else None
    if found is None:
        return by_words
    close = [t for t, score in zip(topical, found, strict=True) if score * 100 >= t.topic_threshold]
    return [t for t in candidates if t in by_words or t in close]


def is_letter(c: str) -> bool:
    return REGIONAL_INDICATOR_A <= ord(c) <= REGIONAL_INDICATOR_Z


def is_spelled(reaction: str) -> bool:
    """Whether a reaction is a spelled word (spec 5.5): regional-indicator letters only."""
    value = reaction.strip()
    return bool(value) and all(is_letter(c) for c in value)


def spell(word: str) -> str:
    """An ASCII word as regional-indicator letters: "bad" -> "🇧🇦🇩"."""
    return "".join(chr(REGIONAL_INDICATOR_A + ord(c) - ord("a")) for c in word.lower())


def show_reaction(value: str) -> str:
    """A reaction as text in a reply. Two letters in a row read as a flag (🇱🇮 is Liechtenstein),
    so a spelled word's letters are kept apart by spaces: 🇱 🇮 🇧. (Discord still pairs them across
    a zero-width space.) Reactions themselves are added one letter at a time, so they never pair up."""
    return " ".join(value) if value and all(is_letter(c) for c in value) else value


def parse_reaction(value: str) -> list[str]:
    """The emoji to react with, in order, for a reaction value (spec 5.5): one custom emoji
    (<:name:id>), up to 10 distinct regional-indicator letters (one reaction each), or one unicode
    emoji. Raises ValueError with a reason for anything else."""
    value = value.strip()
    if not value:
        raise ValueError("the reaction can't be empty")
    if len(value) > MAX_REACTION_LENGTH:
        raise ValueError(f"the reaction can be at most {MAX_REACTION_LENGTH} characters")
    if CUSTOM_EMOJI.fullmatch(value):
        return [value]
    if all(is_letter(c) for c in value):
        if len(value) > MAX_LETTERS:
            raise ValueError(f"a spelled-out reaction can be at most {MAX_LETTERS} letters")
        if len(set(value)) != len(value):
            raise ValueError("a spelled-out reaction can't use a letter twice")
        return list(value)
    if all(c.isascii() for c in value) or any(c.isspace() or c in NOT_EMOJI for c in value):
        raise ValueError("the reaction must be one emoji, one custom emoji, or a word in letter emoji like 🇧🇦🇩")
    return [value]
