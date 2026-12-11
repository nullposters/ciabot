"""Dossiers (spec section 10): an opt-in file on each person who enlists, built only from totals.

A server switches dossiers on; then each person decides for themselves with /cia dossier enlist,
and /cia dossier forget deletes their file. The bot never keeps message text: each message only
adds to that day's totals (how many, at what hour, in which channel, who it replied to, whether it
was redacted, and its closest interest from the topic model). Days older than WINDOW_DAYS are
deleted. A file is rendered from the totals with a template. Only its assessment can come from a
language model instead (assessor.py, Python only), which then gets only facts(file).
"""

from __future__ import annotations

import json
from collections import Counter
from collections.abc import Sequence
from dataclasses import dataclass, field
from typing import Any

WINDOW_DAYS = 90
# A message counts toward its closest interest when the topic model scores it at least this close (%).
INTEREST_THRESHOLD = 35
MAX_EXTRA_INTERESTS = 20
MAX_INTEREST_LENGTH = 40
# How many interests, channels and associates a file shows.
SHOWN = 4
# Below this many messages, a file doesn't claim an activity pattern.
MIN_PATTERN_MESSAGES = 20
# The width of the most and least active windows, in hours.
WINDOW_HOURS = 4

# Each interest with example phrases the topic model compares messages against.
INTERESTS: dict[str, tuple[str, ...]] = {
    "gaming": ("video games", "playing games", "gaming", "boss fight"),
    "music": ("music", "songs and albums", "concerts"),
    "movies and TV": ("movies", "tv shows", "watching a series"),
    "anime": ("anime", "manga"),
    "books": ("books", "reading a novel"),
    "food": ("food", "eating", "restaurants", "pasta and pizza"),
    "cooking": ("cooking", "recipes", "baking", "made dinner from scratch"),
    "sports": ("sports", "football match", "basketball game"),
    "fitness": ("working out", "gym", "running"),
    "programming": ("programming", "code", "software bugs"),
    "tech": ("computers", "phones and gadgets", "technology", "internet and vpn"),
    "AI": ("artificial intelligence", "chatbots", "machine learning"),
    "crypto": ("crypto", "bitcoin", "blockchain"),
    "money": ("money", "stocks and investing", "prices"),
    "work": ("work", "my job", "boss and coworkers"),
    "school": ("school", "homework", "exams"),
    "politics": ("politics", "elections", "government", "senate passed a bill"),
    "news": ("news", "current events"),
    "science": ("science", "physics", "biology"),
    "space": ("space", "rockets", "planets"),
    "conspiracy theories": ("conspiracy theories", "cover-up", "aliens"),
    "weather": ("weather", "rain", "forecast"),
    "travel": ("travel", "vacation", "flights"),
    "cars": ("cars", "driving"),
    "pets": ("pets", "cats", "dogs"),
    "memes": ("memes", "jokes"),
    "art": ("art", "drawing", "design"),
    "health": ("health", "doctor", "sleep", "feeling tired or sick"),
    "dating": ("dating", "relationships"),
    "languages": ("languages", "grammar", "translation"),
    "history": ("history", "ancient times", "wars"),
}


def interests(extra: Sequence[str] = ()) -> dict[str, tuple[str, ...]]:
    """The built-in interests and a server's own, each of which is its own example."""
    found = dict(INTERESTS)
    for label in extra:
        found.setdefault(label, (label,))
    return found


def closest(labels: Sequence[str], scores: Sequence[float]) -> str | None:
    """The interest a message counts toward: the best score, if it's close enough. Ties go to the
    interest listed first."""
    best = max(range(len(labels)), key=lambda i: scores[i], default=None)
    if best is None or scores[best] < INTEREST_THRESHOLD / 100:
        return None
    return labels[best]


@dataclass(frozen=True)
class Activity:
    """What one message adds to its author's file."""

    hour: int
    channel_id: int
    # Whether the topic model scored the message, and the interest it counted toward, if any.
    scored: bool = False
    interest: str | None = None
    replied_to: int | None = None
    redacted: bool = False


@dataclass
class Totals:
    messages: int = 0
    scored: int = 0
    redactions: int = 0
    hours: list[int] = field(default_factory=lambda: [0] * 24)
    interests: Counter[str] = field(default_factory=Counter)
    channels: Counter[int] = field(default_factory=Counter)
    replies: Counter[int] = field(default_factory=Counter)

    def add(self, a: Activity) -> None:
        self.messages += 1
        self.hours[a.hour % 24] += 1
        self.channels[a.channel_id] += 1
        self.scored += a.scored
        self.redactions += a.redacted
        if a.interest:
            self.interests[a.interest] += 1
        if a.replied_to:
            self.replies[a.replied_to] += 1

    def merge(self, other: Totals) -> None:
        self.messages += other.messages
        self.scored += other.scored
        self.redactions += other.redactions
        self.hours = [a + b for a, b in zip(self.hours, other.hours, strict=True)]
        self.interests.update(other.interests)
        self.channels.update(other.channels)
        self.replies.update(other.replies)

    def as_dict(self) -> dict[str, Any]:
        return {
            "messages": self.messages,
            "scored": self.scored,
            "redactions": self.redactions,
            "hours": list(self.hours),
            "interests": dict(sorted(self.interests.items())),
            # JSON keys are strings; IDs go back to ints in from_dict.
            "channels": {str(k): v for k, v in sorted(self.channels.items())},
            "replies": {str(k): v for k, v in sorted(self.replies.items())},
        }

    def to_json(self) -> str:
        return json.dumps(self.as_dict())

    @classmethod
    def from_json(cls, text: str) -> Totals:
        return cls.from_dict(json.loads(text))

    @classmethod
    def from_dict(cls, raw: dict[str, Any]) -> Totals:
        hours = [int(h) for h in raw.get("hours", [])][:24]
        return cls(
            messages=int(raw.get("messages", 0)),
            scored=int(raw.get("scored", 0)),
            redactions=int(raw.get("redactions", 0)),
            hours=hours + [0] * (24 - len(hours)),
            interests=Counter({str(k): int(v) for k, v in raw.get("interests", {}).items()}),
            channels=Counter({int(k): int(v) for k, v in raw.get("channels", {}).items()}),
            replies=Counter({int(k): int(v) for k, v in raw.get("replies", {}).items()}),
        )


# Rendering


def file_number(user_id: int) -> str:
    return f"{user_id % 10000:04d}"


def upper(name: str) -> str:
    """Upper case letter by letter: a letter whose capital is longer (ß) stays, as in Go and Swift."""
    return "".join(c.upper() if len(c.upper()) == 1 else c for c in name)


def clearance(days_enlisted: int) -> str:
    if days_enlisted < 14:
        return "PROVISIONAL"
    if days_enlisted < 60:
        return "RESTRICTED"
    return "COMPARTMENTED"


def threat_level(t: Totals) -> str:
    """From how many of the person's messages got redacted: none, under 5%, under 15%, or more."""
    if not t.redactions:
        return "GREEN"
    if 100 * t.redactions < 5 * t.messages:
        return "YELLOW"
    if 100 * t.redactions < 15 * t.messages:
        return "ORANGE"
    return "RED"


def window_sums(hours: Sequence[int], width: int = WINDOW_HOURS) -> list[int]:
    """The messages in each width-hour window, by its starting hour, wrapping past midnight."""
    return [sum(hours[(start + i) % 24] for i in range(width)) for start in range(24)]


def show_window(start: int, width: int = WINDOW_HOURS) -> str:
    return f"{start:02d}:00–{(start + width) % 24:02d}:00 UTC"


def pattern(t: Totals) -> tuple[str, str] | None:
    """The activity line's pattern, and the assessment's phrase for it. None with too few messages."""
    if t.messages < MIN_PATTERN_MESSAGES:
        return None
    sums = window_sums(t.hours)
    # The first window with the most (or fewest) messages, so the result is stable.
    peak = max(range(24), key=lambda s: sums[s])
    quiet = min(range(24), key=lambda s: sums[s])
    if 2 * sums[peak] <= 3 * sums[quiet]:  # the peak is at most 1.5 times the quiet
        return "spread across the day, no quiet period", "no observable rest period"
    line = f"most active {show_window(peak)} · quietest {show_window(quiet)}"
    middle = (peak + WINDOW_HOURS // 2) % 24
    if middle >= 22 or middle < 4:
        return line, "nocturnal activity"
    if 4 <= middle < 9:
        return line, "early-morning activity"
    return line, "regular daytime activity"


def share(count: int, total: int) -> str:
    # Whole percent, halves rounded up, in whole numbers so every implementation agrees.
    return f"{(200 * count + total) // (2 * total)}%"


def top(counter: Counter, n: int = SHOWN) -> list[tuple[Any, int]]:
    # Ties: the smaller key first, so files read the same every time.
    return sorted(counter.items(), key=lambda kv: (-kv[1], str(kv[0])))[:n]


@dataclass
class File:
    """Everything a rendered file shows."""

    name: str
    user_id: int
    # Whole days since enlisting.
    days_enlisted: int
    totals: Totals
    # The interests the server has now; counts for interests it dropped aren't shown.
    known_interests: Sequence[str] = ()
    # Why interests can't be shown, when the topic model isn't running (for example "off").
    topics_missing: str | None = None
    top_tally: tuple[str, int] | None = None


def render(f: File, written: str | None = None) -> str:
    """The file as a message. written replaces the template's assessment (see assessor.py)."""
    t = f.totals
    level = threat_level(t)
    lines = [f"**FILE #{file_number(f.user_id)} — {upper(f.name)}** · Clearance: {clearance(f.days_enlisted)}"]
    if not t.messages:
        lines.append("No activity on file yet. The agency is patient.")
        lines.append(f"Threat level: **{level}**")
        return "\n".join(lines)

    known = set(f.known_interests)
    shown = Counter({k: v for k, v in t.interests.items() if k in known})
    if f.topics_missing and not t.scored:
        lines.append(f"• Interests: not assessed (the topic model is {f.topics_missing})")
    elif not shown:
        lines.append("• Interests: none established yet")
    else:
        lines.append("• Interests: " + " · ".join(f"{k} {share(v, t.scored)}" for k, v in top(shown)))

    found = pattern(t)
    activity = f"{t.messages:,} message{'' if t.messages == 1 else 's'} in {WINDOW_DAYS} days"
    lines.append(f"• Activity: {activity} · {found[0]}" if found else f"• Activity: {activity}")
    lines.append("• Channels: " + " · ".join(f"<#{c}> {share(n, t.messages)}" for c, n in top(t.channels)))
    if t.replies:
        lines.append("• Known associates: " + " · ".join(f"<@{u}> ({n})" for u, n in top(t.replies)))
    redactions = f"• Redactions: {t.redactions:,}"
    if f.top_tally:
        redactions += f" · top tally: {f.top_tally[0]} ({f.top_tally[1]:,})"
    lines.append(redactions)
    lines.append(f"Assessment: {assessment(f, shown, found, written)} Threat level: **{level}**")
    return "\n".join(lines)


def assessment(f: File, shown: Counter[str], found: tuple[str, str] | None, written: str | None = None) -> str:
    """One or two sentences from stock phrases keyed to the numbers, or the written ones."""
    t = f.totals
    if written:
        text = written if written[-1] in ".!?…" else written + "."
        if t.replies:
            # The model never sees IDs, so the bot names the associate itself.
            associate, _ = top(t.replies, 1)[0]
            text += f" Frequent contact with <@{associate}> noted."
        return text
    traits = []
    # Messages a day, over the days enlisted in the window (at least one).
    days = max(1, min(WINDOW_DAYS, f.days_enlisted))
    if t.messages >= 25 * days:
        traits.append("high-volume output")
    elif t.messages < 2 * days:
        traits.append("low-volume output")
    if found:
        traits.append(found[1])
    if shown:
        label, count = top(shown, 1)[0]
        if 10 * count >= 3 * t.scored:
            traits.append(f"a persistent interest in {label}")
        else:
            traits.append("broad interests")
    if traits:
        listed = traits[0] if len(traits) == 1 else f"{', '.join(traits[:-1])} and {traits[-1]}"
        text = f"Subject exhibits {listed}."
    else:
        text = "Subject's profile is unremarkable, which is itself remarkable."
    if t.replies:
        associate, _ = top(t.replies, 1)[0]
        text += f" Frequent contact with <@{associate}> noted."
    return text


def facts(f: File) -> dict[str, Any]:
    """What a language model gets to write a file's assessment from: the file's totals, without the
    person's name or any user or channel ID."""
    t = f.totals
    known = set(f.known_interests)
    shown = Counter({k: v for k, v in t.interests.items() if k in known})
    found = pattern(t)
    days = max(1, min(WINDOW_DAYS, f.days_enlisted))
    return {
        "days_enlisted": f.days_enlisted,
        "window_days": WINDOW_DAYS,
        "messages": t.messages,
        "messages_per_day": round(t.messages / days, 1),
        "interests": {k: share(v, t.scored) for k, v in top(shown)} if t.scored else None,
        "activity": None if found is None else {"pattern": found[1], "when": found[0]},
        "channels": len(t.channels),
        "known_associates": len(t.replies),
        "redacted_messages": t.redactions,
        "top_tally": None if f.top_tally is None else {"name": f.top_tally[0], "count": f.top_tally[1]},
    }


def describe_interests(extra: Sequence[str]) -> str:
    built_in = ", ".join(INTERESTS)
    own = ", ".join(extra) if extra else "none"
    return f"Built in: {built_in}.\nThis server's own: {own}."


def interest_problems(extra: Sequence[str]) -> list[str]:
    problems = []
    if len(extra) > MAX_EXTRA_INTERESTS:
        problems.append(f"a server can add at most {MAX_EXTRA_INTERESTS} interests")
    if any(not e.strip() or e != e.strip() or len(e) > MAX_INTEREST_LENGTH for e in extra):
        problems.append(f"interests must be 1 to {MAX_INTEREST_LENGTH} characters, without spaces around them")
    lowered = [e.lower() for e in extra]
    built_in = {k.lower() for k in INTERESTS}
    if len(set(lowered)) != len(lowered) or any(e in built_in for e in lowered):
        problems.append("an interest can't be listed twice (ignoring case), or repeat a built-in one")
    return problems
