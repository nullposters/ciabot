"""Reactions to people (spec/SPEC.md section 9): react to one person's messages, some of the time.

Pure functions, so the shared cases in spec/cases/reactions.json can run against them directly.
"""

from __future__ import annotations

from collections.abc import Callable, Iterable
from dataclasses import dataclass
from typing import Any

from .tallies import is_spelled, parse_reaction

MAX_RULES = 25


@dataclass(frozen=True)
class ReactionRule:
    user_id: int
    reaction: str
    # Whole percent, 1 to 100.
    chance: int

    def to_json(self) -> dict[str, Any]:
        return {"user": str(self.user_id), "reaction": self.reaction, "chance": self.chance}

    @classmethod
    def from_json(cls, raw: dict[str, Any]) -> ReactionRule:
        return cls(int(raw["user"]), str(raw["reaction"]), int(raw["chance"]))


def drawn(
    rules: Iterable[ReactionRule], author_id: int, draw: Callable[[int], int], tallies: Iterable[str] = ()
) -> list[str]:
    """The reactions a message by author_id gets, in order. draw(100) is IntN(100): one draw per
    rule for the author, in rule order (spec 9.2). tallies are the message's tally reactions: a
    spelled word is left out when the message already gets one, so the two never read as one word."""
    spelled = any(is_spelled(t) for t in tallies)
    found = []
    for r in rules:
        if r.user_id != author_id or draw(100) >= r.chance:
            continue
        if is_spelled(r.reaction):
            if spelled:
                continue
            spelled = True
        found.append(r.reaction)
    return found


def rule_problems(rules: list[ReactionRule]) -> list[str]:
    problems = []
    if len(rules) > MAX_RULES:
        problems.append(f"there can be at most {MAX_RULES} reactions")
    if any(r.user_id <= 0 for r in rules):
        problems.append("0 isn't a user ID")
    if any(not 1 <= r.chance <= 100 for r in rules):
        problems.append("a reaction's chance must be between 1% and 100%")
    for r in rules:
        try:
            parse_reaction(r.reaction)
        except ValueError as e:
            problems.append(str(e))
            break
    if len({(r.user_id, r.reaction) for r in rules}) != len(rules):
        problems.append("someone has the same reaction twice")
    return problems
