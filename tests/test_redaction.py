import random

from ciabot.redaction import MAX_MESSAGE_LENGTH, REDACTIONS, redact, split_message, tokenize
from ciabot.settings import Settings


class FixedRandom(random.Random):
    """random() always returns the same value; choice() picks the first item."""

    def __init__(self, value):
        super().__init__(0)
        self.value = value

    def random(self):
        return self.value

    def choice(self, seq):
        return seq[0]


def test_tokenize_keeps_exact_whitespace():
    text = "line one\n\nline  two "
    assert "".join(tokenize(text)) == text


def test_message_not_selected_is_left_alone():
    # 0.05 is above the 0.5% selection chance but below the 8% redaction chance:
    # the old code used the redaction chance to pick messages, so it would have redacted this.
    assert redact("just a normal message", Settings(), FixedRandom(0.05)) is None


def test_selected_message_is_redacted():
    out = redact("just a normal message", Settings(selection_chance=1.0), FixedRandom(0.5))
    assert out is not None
    assert out.startswith(REDACTIONS[0])


def test_trigger_word_always_redacted_even_with_punctuation_and_case():
    settings = Settings(trigger_words={"glow"}, selection_chance=0)
    out = redact("I Glow, therefore I am", settings, FixedRandom(0.99))
    assert out == f"I {REDACTIONS[0]} therefore I am"


def test_whitespace_and_newlines_preserved():
    settings = Settings(trigger_words={"secret"})
    out = redact("line one\nthe secret\n\nend", settings, FixedRandom(0.99))
    assert out == f"line one\nthe {REDACTIONS[0]}\n\nend"


def test_blank_message_is_left_alone():
    assert redact("   \n ", Settings(selection_chance=1.0)) is None


def test_split_message_respects_limit_and_prefers_newlines():
    text = ("a" * 1500 + "\n") * 3
    chunks = split_message(text)
    assert all(len(c) <= MAX_MESSAGE_LENGTH for c in chunks)
    assert chunks[0] == "a" * 1500
    assert "".join(chunks).strip() == "a" * 4500


def test_split_message_without_breaks():
    chunks = split_message("x" * 4500)
    assert [len(c) for c in chunks] == [2000, 2000, 500]


def test_short_message_is_one_chunk():
    assert split_message("hi") == ["hi"]
