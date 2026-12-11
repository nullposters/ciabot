"""Python-specific redaction tests. The shared behavior (chances, draw order, replacement rules)
is covered by spec/cases/redact.json, run in test_spec_cases.py."""

import random
from collections import Counter

from ciabot.matching import Term
from ciabot.redaction import Chances, redact

STYLES = ["[X]"]
NO_RANDOM = Chances(random=0)


ALWAYS = 10000  # 100%, in the hundredths of a percent random chances use


class Script(random.Random):
    """randrange() returns the given values in order, checking each is in range."""

    def __init__(self, ints=()):
        super().__init__(0)
        self.ints = list(ints)

    def randrange(self, stop):
        value = self.ints.pop(0)
        assert 0 <= value < stop
        return value

    def random(self):
        raise AssertionError("redaction draws integers only (spec 4.3 and 4.6)")


def test_triggers_found_but_none_redacted_leaves_the_message():
    assert redact("bomb", [Term("bomb")], NO_RANDOM, STYLES, Script(ints=[99])) is None


def test_trigger_messages_never_get_the_random_pick():
    # ALWAYS would pick every message without trigger words; this one has one, which misses.
    assert redact("bomb", [Term("bomb")], Chances(random=ALWAYS), STYLES, Script(ints=[99])) is None


def test_escalation_frequencies():
    rng = random.Random(1)
    hits = Counter()
    for _ in range(20000):
        out = redact("bomb bomb bomb", [Term("bomb")], NO_RANDOM, ["X"], rng) or "bomb bomb bomb"
        for i, word in enumerate(out.split(" ")):
            hits[i] += word != "bomb"
    for i, expected in enumerate([0.20, 0.35, 0.50]):
        assert abs(hits[i] / 20000 - expected) < 0.02


def test_random_frequencies():
    rng = random.Random(1)
    picked = words = 0
    for _ in range(200000):
        out = redact("a b c d e f g h i j k l", [], Chances(), ["X"], rng)
        if out:
            picked += 1
            words += out.count("`X`")
    assert 0.004 < picked / 200000 < 0.006  # 0.5%
    assert 1.1 < words / picked < 1.4  # 8% of 12 words, and at least one: about 1.3


def test_random_pick_without_triggers():
    # Picked (0 < 50), no word wins its roll (each 9999 >= 800), so one is chosen: index 0, style 0.
    rng = Script(ints=[0, 9999, 9999, 9999, 9999, 0, 0])
    assert redact("just a normal message", [], Chances(), STYLES, rng) == "`[X]` a normal message"


def test_random_pick_redacts_the_words_that_win():
    rng = Script(ints=[49, 799, 800, 0, 9999, 0, 0])  # words 0 and 2 win; then their styles
    assert redact("just a normal message", [], Chances(), ["[X]", "[Y]"], rng) == "`[X]` a `[X]` message"


def test_not_picked():
    # 50 is not below the 0.5% default random chance (50 hundredths of a percent).
    assert redact("just a normal message", [], Chances(), STYLES, Script(ints=[50])) is None


def test_random_pick_is_off_at_zero_and_draws_nothing():
    assert redact("just a normal message", [], NO_RANDOM, STYLES, Script()) is None


def test_random_never_touches_protected_text():
    rng = Script(ints=[0])  # picked, but there are no words to redact
    chances = Chances(random=ALWAYS, random_word=ALWAYS)
    assert redact("<@123456789012345678> https://x.example", [], chances, STYLES, rng) is None


def test_whitespace_and_newlines_preserved():
    out = redact("line one\nthe secret\n\nend", [Term("secret")], NO_RANDOM, STYLES, Script(ints=[0, 0]))
    assert out == "line one\nthe `[X]`\n\nend"


# Keyword redaction (experimental): the ranking comes from the topic model; here it's given.
def ranked(*groups):
    return lambda text: [list(g) for g in groups]


def test_keywords_redact_the_top_word_everywhere():
    text = "pizza night, more pizza"  # pizza at 0-5 and 18-23; night at 6-11
    rng = Script(ints=[0, 9999, 0, 0])  # picked; night loses its roll; a style for each pizza
    keywords = ranked([(0, 5), (18, 23)], [(6, 11)])
    assert redact(text, [], Chances(), STYLES, rng, keywords) == "`[X]` night, more `[X]`"


def test_keywords_after_the_top_one_take_the_word_chance():
    text = "pizza night, more pizza"
    rng = Script(ints=[0, 799, 1, 0, 0])  # night wins; styles in text order: pizza, night, pizza
    keywords = ranked([(0, 5), (18, 23)], [(6, 11)])
    assert redact(text, [], Chances(), ["[A]", "[B]"], rng, keywords) == "`[B]` `[A]`, more `[A]`"


def test_without_keywords_it_falls_back_to_random_words():
    rng = Script(ints=[0, 9999, 9999, 9999, 1, 0])  # no word wins its roll, so word 1 is drawn
    assert redact("lol ok same", [], Chances(), STYLES, rng, ranked()) == "lol `[X]` same"


def test_trigger_words_ignore_keywords():
    def keywords(text):
        raise AssertionError("trigger messages never need keywords")

    assert redact("bomb", [Term("bomb")], Chances(), STYLES, Script(ints=[0, 0]), keywords) == "`[X]`"


def test_unpicked_messages_never_rank_keywords():
    def keywords(text):
        raise AssertionError("only picked messages need keywords")

    assert redact("just a message", [], Chances(), STYLES, Script(ints=[50]), keywords) is None
