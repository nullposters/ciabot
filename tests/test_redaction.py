import random
from collections import Counter

from ciabot.matching import Term
from ciabot.redaction import MAX_MESSAGE_LENGTH, ZERO_WIDTH_SPACE, Chances, redact, split_message

STYLES = ["[X]"]
NO_RANDOM = Chances(random=0)


class Rolls(random.Random):
    """random() returns the given rolls in order; choice() picks the first item."""

    def __init__(self, *rolls):
        super().__init__(0)
        self.rolls = list(rolls)

    def random(self):
        return self.rolls.pop(0)

    def choice(self, seq):
        return seq[0]


def test_escalating_chances():
    c = Chances()
    assert [round(c.for_trigger(n), 2) for n in range(6)] == [0.2, 0.35, 0.5, 0.65, 0.8, 0.9]


def test_each_trigger_rolled_in_order():
    # 0.25 misses the first (20%) and hits the second (35%); 0.5 misses the third (50% exactly).
    out = redact("bomb bomb bomb", [Term("bomb")], NO_RANDOM, STYLES, Rolls(0.25, 0.25, 0.5))
    assert out == "bomb `[X]` bomb"


def test_zero_redactions_is_normal():
    assert redact("bomb", [Term("bomb")], NO_RANDOM, STYLES, Rolls(0.99)) is None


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
    out = redact("just a normal message", [], Chances(random=1, random_word=0), STYLES, Rolls(0.5, 0.9, 0.9, 0.9, 0.9))
    assert out == "`[X]` a normal message"


def test_not_picked():
    # 0.05 is above the 0.5% default random chance.
    assert redact("just a normal message", [], Chances(), STYLES, Rolls(0.05)) is None


def test_random_never_touches_protected_text():
    out = redact(
        "<@123456789012345678> https://x.example", [], Chances(random=1, random_word=1), STYLES, Rolls(*[0] * 5)
    )
    assert out is None


def test_whitespace_and_newlines_preserved():
    out = redact("line one\nthe secret\n\nend", [Term("secret")], NO_RANDOM, STYLES, Rolls(0))
    assert out == "line one\nthe `[X]`\n\nend"


def test_backticks_in_styles_are_stripped_and_kept_apart():
    out = redact("`code`bomb", [Term("bomb", "substring")], NO_RANDOM, ["`[X]`"], Rolls(0))
    assert out == f"`code`{ZERO_WIDTH_SPACE}`[X]`"


def test_empty_styles_fall_back_to_defaults():
    out = redact("bomb", [Term("bomb")], NO_RANDOM, [], Rolls(0))
    assert out == "`[REDACTED]`"


def test_split_message_respects_limit_and_prefers_newlines():
    chunks = split_message(("a" * 1500 + "\n") * 3)
    assert all(len(c) <= MAX_MESSAGE_LENGTH for c in chunks)
    assert chunks[0] == "a" * 1500


def test_split_message_without_breaks():
    assert [len(c) for c in split_message("x" * 4500)] == [2000, 2000, 500]
