import pytest

from ciabot.matching import Term, find, has_link, matches_any, word_spans


def texts(text, terms):
    return [text[s:e] for s, e, _ in find(text, terms)]


@pytest.mark.parametrize(
    ("text", "term", "expected"),
    [
        ("BOMB!", Term("bomb"), ["BOMB"]),
        ("bombastic", Term("bomb"), []),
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
    with pytest.raises(ValueError):
        Term.parse("x", "regex")
