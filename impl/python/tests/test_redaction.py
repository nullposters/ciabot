"""Python-specific redaction tests. The shared behavior (chances, draw order, replacement rules)
is covered by spec/cases/redact.json, run in test_spec_cases.py."""

import random
from collections import Counter

from ciabot.matching import Term
from ciabot.redaction import MAX_MESSAGE_LENGTH, Chances, redact, split_message

STYLES = ["[X]"]
NO_RANDOM = Chances(random=0)


class Script(random.Random):
    """randrange() and random() return the given values in order, each from its own list."""

    def __init__(self, ints=(), floats=()):
        super().__init__(0)
        self.ints, self.floats = list(ints), list(floats)

    def randrange(self, stop):
        value = self.ints.pop(0)
        assert 0 <= value < stop
        return value

    def random(self):
        return self.floats.pop(0)


def test_triggers_found_but_none_redacted_leaves_the_message():
    assert redact("bomb", [Term("bomb")], NO_RANDOM, STYLES, Script(ints=[99])) is None


def test_trigger_messages_never_get_the_random_pick():
    # random=1 would pick every message without trigger words; this one has one, which misses.
    assert redact("bomb", [Term("bomb")], Chances(random=1), STYLES, Script(ints=[99])) is None


def test_escalation_frequencies():
    rng = random.Random(1)
    hits = Counter()
    for _ in range(20000):
        out = redact("bomb bomb bomb", [Term("bomb")], NO_RANDOM, ["X"], rng) or "bomb bomb bomb"
        for i, word in enumerate(out.split(" ")):
            hits[i] += word != "bomb"
    for i, expected in enumerate([0.20, 0.35, 0.50]):
        assert abs(hits[i] / 20000 - expected) < 0.02


def test_random_pick_without_triggers():
    # Picked (0.5 < 1), no word wins its 0% roll, so one word is chosen: index 0, style 0.
    rng = Script(ints=[0, 0], floats=[0.5, 0.9, 0.9, 0.9, 0.9])
    out = redact("just a normal message", [], Chances(random=1, random_word=0), STYLES, rng)
    assert out == "`[X]` a normal message"


def test_not_picked():
    # 0.05 is above the 0.5% default random chance.
    assert redact("just a normal message", [], Chances(), STYLES, Script(floats=[0.05])) is None


def test_random_pick_is_off_at_zero_and_draws_nothing():
    assert redact("just a normal message", [], NO_RANDOM, STYLES, Script()) is None


def test_random_never_touches_protected_text():
    rng = Script(floats=[0])
    assert redact("<@123456789012345678> https://x.example", [], Chances(random=1, random_word=1), STYLES, rng) is None


def test_whitespace_and_newlines_preserved():
    out = redact("line one\nthe secret\n\nend", [Term("secret")], NO_RANDOM, STYLES, Script(ints=[0, 0]))
    assert out == "line one\nthe `[X]`\n\nend"


def test_split_message_respects_limit_and_prefers_newlines():
    chunks = split_message(("a" * 1500 + "\n") * 3)
    assert all(len(c) <= MAX_MESSAGE_LENGTH for c in chunks)
    assert chunks[0] == "a" * 1500


def test_split_message_without_breaks():
    assert [len(c) for c in split_message("x" * 4500)] == [2000, 2000, 500]
