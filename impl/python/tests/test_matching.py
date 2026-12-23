import pytest

from ciabot.matching import Term, code_spans, find, has_link, lower, matches_any, word_spans


def texts(text, terms):
    return [text[s:e] for s, e, _ in find(text, terms)]


@pytest.mark.parametrize(
    ("text", "term", "expected"),
    [
        ("BOMB!", Term("bomb"), ["BOMB"]),
        ("bombastic", Term("bomb"), []),
        ("abomb", Term("bomb"), []),
        ("I love .NET", Term(".net"), [".NET"]),
        ("asp.net core", Term(".net"), [".net"]),
        ("a dirty   bomb here", Term("dirty bomb"), ["dirty   bomb"]),
        ("nodejs and .jsx", Term("js", "substring"), ["js", "js"]),
        ("nodejs", Term("js"), []),
    ],
)
def test_modes(text, term, expected):
    assert texts(text, [term]) == expected


def test_longest_match_wins():
    assert texts("a dirty bomb", [Term("dirty"), Term("dirty bomb")]) == ["dirty bomb"]
    assert texts("a dirty bomb", [Term("dirty bomb"), Term("dirty")]) == ["dirty bomb"]


def test_first_listed_term_wins_a_tie():
    word, substring = Term("bomb"), Term("bomb", "substring")
    assert find("bomb", [word, substring]) == [(0, 4, word)]
    assert find("bomb", [substring, word]) == [(0, 4, substring)]


def test_every_phrase_occurrence_is_found():
    assert texts("dirty bomb, dirty\tbomb", [Term("dirty bomb")]) == ["dirty bomb", "dirty\tbomb"]


@pytest.mark.parametrize(
    ("text", "spans"),
    [
        ("`a` b `c`", [(0, 3), (6, 9)]),
        ("``a`b`` c", [(0, 7)]),  # a double-backtick span can hold a single backtick
        ("````\nx\n``` y", [(0, 10)]),  # a fence of four or more is closed by three
        ("a ` b", []),  # unclosed
        ("a ``", []),  # unclosed, at the very end
        ("`", []),
    ],
)
def test_code_spans(text, spans):
    assert code_spans(text) == spans


@pytest.mark.parametrize(
    "text",
    [
        "`bomb`",
        "```\nbomb\n```",
        "https://bomb.example/bomb",
        "<https://example.com/bomb>",
        "<@123456789012345678> <#123456789012345678> <@&123456789012345678>",
        "<:bomb:123456789012345678>",
        "</bomb:123456789012345678>",
        "<t:1700000000:R>",
    ],
)
def test_protected_text_is_never_matched(text):
    assert find(text, [Term("bomb", "substring"), Term("123456789012345678", "substring")]) == []


def test_phrase_does_not_match_across_protected_text():
    assert texts("dirty `x` bomb", [Term("dirty bomb")]) == []


def test_everyone_is_protected():
    assert word_spans("hi @everyone") == [(0, 2)]


def test_matches_any_and_links():
    assert matches_any("I like JS", [Term("js")])
    assert not matches_any("I like JS", [])
    assert has_link("see https://x.example/app.js")


def test_parse_normalizes():
    # Trimmed and whitespace collapsed; case and backticks are kept (spec 2.2), and duplicates are
    # found through the key.
    assert Term.parse("  Dirty \t  `Bomb` ") == Term("Dirty `Bomb`")
    assert Term.parse("  Dirty   Bomb ").key == "dirty bomb"
    assert Term.parse("   ") is None
    assert Term.parse("Xray \x1c") == Term("Xray \x1c")  # only the spec's whitespace is trimmed
    assert Term.parse("\x1cBomb").key == "\x1cbomb"
    assert Term("Xray X").key == "xray x"
    assert Term.parse("x", "  ") == Term("x", "word")
    with pytest.raises(ValueError, match="^match mode must be one of word, substring$"):
        Term.parse("x", "regex")


def test_terms_from_json():
    assert Term.from_json("bomb") == Term("bomb")
    assert Term.from_json({"text": "js", "mode": "substring"}) == Term("js", "substring")
    with pytest.raises(ValueError, match="^empty term$"):
        Term.from_json({"text": "  "})


# Whitespace is Unicode whitespace (spec 3.1): a link ends at any of it (3.5), not only at ASCII.
@pytest.mark.parametrize("space", ["\u3000", "\u00a0", "\u2003", "\u2028", "\u0085", "\v", "\u1680", "\u202f"])
def test_a_link_ends_at_any_whitespace(space):
    text = f"https://x.test/a{space}bomb"
    assert [text[s:e] for s, e, _ in find(text, [Term("bomb")])] == ["bomb"]
    assert has_link(text)


def test_a_zero_width_space_doesnt_end_a_link():
    assert find("https://x.test/a\u200bbomb", [Term("bomb")]) == []


@pytest.mark.parametrize(("after", "masked"), [("é", False), ("_", False), ("\u0301", False), ("!", True), ("", True)])
def test_a_mass_mention_needs_a_non_word_character_after_it(after, masked):
    # é is a letter and U+0301 a nonspacing mark: both word characters (spec 3.2), however ASCII sees them.
    text = f"@everyone{after} bomb"
    found = find(text, [Term("very", "substring")])
    assert [text[s:e] for s, e, _ in found] == ([] if masked else ["very"])


# Simple lowercase mapping (spec 3.3): İ (U+0130) is i, so Turkish in capitals matches.
@pytest.mark.parametrize(("text", "term"), [("İSTANBUL", "istanbul"), ("DİKKAT", "dikkat"), ("istanbul", "İSTANBUL")])
def test_dotted_capital_i_lowercases_to_i(text, term):
    assert [text[s:e] for s, e, _ in find(text, [Term(term)])] == [text]


def test_lowercasing_keeps_every_offset():
    assert lower("İSTANBUL ß Ü") == "istanbul ß ü"


def test_dotted_capital_i_and_i_are_the_same_word_twice():
    assert Term("İstanbul").key == Term("istanbul").key
