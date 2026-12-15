import pytest

from ciabot.matching import Term, code_spans, find, has_link, matches_any, word_spans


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
