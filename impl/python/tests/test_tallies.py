"""Which tallies a message counts for, and how reactions are read (spec 5.3 and 5.5). The shared cases
in spec/cases/tally.json run in test_spec_cases."""

import pytest

from ciabot.matching import Term
from ciabot.store import Tally
from ciabot.tallies import counted, is_spelled, parse_reaction, spell


def pets(threshold=50):
    return Tally(1, "pets", [], "🐾", topic=["cats"], topic_threshold=threshold)


@pytest.mark.parametrize(("score", "counts"), [(0.5, True), (0.499, False), (1.0, True), (-1.0, False)])
def test_a_topic_counts_from_its_threshold(score, counts):
    tally = pets(50)
    assert counted("my cat sat on the keyboard again", [tally], lambda text, topics: [score]) == (
        [tally] if counts else []
    )


def test_topic_scores_must_cover_every_topic():
    # One score per topic: a scorer that returns fewer is an error, not tallies quietly not counted.
    tallies = [pets(), Tally(1, "dogs", [], "🐶", topic=["dogs"])]
    with pytest.raises(ValueError):
        counted("my cat sat on the keyboard again", tallies, lambda text, topics: [1.0])


def test_words_count_without_scoring():
    words = Tally(1, "js", [Term("js")], "🇧🇦🇩", topic=["javascript"])
    assert counted("js is fine", [words], lambda text, topics: pytest.fail("scored")) == [words]


def test_every_letter_spells():
    assert is_spelled(spell("az"))
    assert parse_reaction(spell("zap")) == ["🇿", "🇦", "🇵"]


def test_the_longest_reaction():
    longest = "😀" * 100
    assert parse_reaction(longest) == [longest]


@pytest.mark.parametrize(
    ("value", "problem"),
    [
        ("  ", "the reaction can't be empty"),
        ("😀" * 101, "the reaction can be at most 100 characters"),
        (spell("abcdefghijk"), "a spelled-out reaction can be at most 10 letters"),
        (spell("boo"), "a spelled-out reaction can't use a letter twice"),
        ("hi there", "the reaction must be one emoji, one custom emoji, or a word in letter emoji like 🇧🇦🇩"),
    ],
)
def test_reaction_problems(value, problem):
    with pytest.raises(ValueError) as e:
        parse_reaction(value)
    assert str(e.value) == problem
