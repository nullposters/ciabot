"""Checking a server's reactions to people (spec 9). Drawing them is covered by
spec/cases/reactions.json, run in test_spec_cases.py."""

import pytest

from ciabot.reactions import MAX_RULES, ReactionRule, rule_problems


def rules(n, **changes):
    """n valid rules for different people, with changes to the last one."""
    found = [ReactionRule(100 + i, "👍", 50) for i in range(n)]
    last = found.pop()
    fields = {"user_id": last.user_id, "reaction": last.reaction, "chance": last.chance, **changes}
    return [*found, ReactionRule(**fields)]


@pytest.mark.parametrize(
    "rule",
    [
        ReactionRule(1, "👍", 50),  # the lowest user ID
        ReactionRule(5, "👍", 1),
        ReactionRule(5, "👍", 100),
        ReactionRule(5, "🇧🇦🇩", 50),
        ReactionRule(5, "<:cia:123>", 50),
    ],
)
def test_valid_rules(rule):
    assert rule_problems([rule]) == []


def test_up_to_the_limit_of_rules():
    assert rule_problems(rules(MAX_RULES)) == []
    assert rule_problems(rules(MAX_RULES + 1)) == [f"there can be at most {MAX_RULES} reactions"]


@pytest.mark.parametrize(
    ("changes", "problem"),
    [
        ({"user_id": 0}, "0 isn't a user ID"),
        ({"chance": 0}, "a reaction's chance must be between 1% and 100%"),
        ({"chance": 101}, "a reaction's chance must be between 1% and 100%"),
        ({"reaction": "abc"}, "the reaction must be one emoji, one custom emoji, or a word in letter emoji like 🇧🇦🇩"),
        ({"reaction": " "}, "the reaction can't be empty"),
        ({"user_id": 100}, "someone has the same reaction twice"),
    ],
)
def test_rule_problems(changes, problem):
    assert rule_problems(rules(2, **changes)) == [problem]


def test_a_bad_reaction_is_reported_once():
    assert rule_problems([ReactionRule(1, "x", 50), ReactionRule(2, "y", 50)]) == [
        "the reaction must be one emoji, one custom emoji, or a word in letter emoji like 🇧🇦🇩"
    ]
