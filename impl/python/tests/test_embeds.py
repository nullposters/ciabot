"""Embed fixes (spec 8): what the shared cases in spec/cases/embed.json and fake_query.json don't
pin down, like the fake tracking tokens (spec 8.7), which are random."""

import random
from collections import Counter

import pytest

from ciabot.embeds import (
    DEFAULT_RULES,
    MAX_RULES,
    Rule,
    fake_query,
    find_fixes,
    fix_text,
    has_tracking,
    parse_host,
    parse_site,
    rule_problems,
)

TOKEN = "?igsh=MzRlODBiNWFlZA=="
REEL = "https://www.instagram.com/reel/A1/" + TOKEN
FIXED = "https://kkinstagram.com/reel/A1/"


def test_fakes_differ_from_the_token_and_each_other():
    rng = random.Random(7)
    fakes = {fake_query(TOKEN, rng) for _ in range(50)}
    assert TOKEN not in fakes and len(fakes) == 50


def test_fake_characters_are_spread_over_their_kind():
    rng = random.Random(7)
    seen = Counter(fake_query("?t=" + "a" * 2600, rng)[3:])
    assert set(seen) == set("abcdefghijklmnopqrstuvwxyz")
    assert all(50 < n < 150 for n in seen.values())  # about 100 each


def test_without_a_random_source_the_query_is_dropped():
    assert find_fixes(REEL, DEFAULT_RULES).links == [FIXED]
    assert fix_text(f"look {REEL}", DEFAULT_RULES) == f"look {FIXED}"


def test_reply_links_get_fakes_after_repeats_are_dropped():
    rng = random.Random(7)
    other = REEL.replace(TOKEN, "?igsh=c29tZXRoaW5n")  # the same reel, shared by someone else
    (link,) = find_fixes(f"{REEL} {other}", DEFAULT_RULES, rng).links
    assert link.startswith(FIXED + "?igsh=") and len(link) == len(FIXED + TOKEN)
    assert link != FIXED + TOKEN


def test_each_link_in_a_replay_gets_its_own_fake():
    text = fix_text(f"{REEL} and again {REEL}", DEFAULT_RULES, random.Random(7))
    first, second = text.split(" and again ")
    assert first.startswith(FIXED + "?igsh=") and second.startswith(FIXED + "?igsh=")
    assert first != second


def test_kept_queries_and_clean_links_are_not_faked():
    rules = [Rule("example.com", "fixed.example", keep_query=True)]
    text = "https://example.com/p?id=42 https://www.instagram.com/reel/A1/"
    assert fix_text(text, [*rules, *DEFAULT_RULES], random.Random(7)) == (
        "https://fixed.example/p?id=42 https://kkinstagram.com/reel/A1/"
    )


# Which links are fixed (spec 8.2)

TWEET = "https://x.com/a/status/1"
FIXED_TWEET = "https://fxtwitter.com/a/status/1"
WIKI = [Rule("example.com", "fixed.example")]


@pytest.mark.parametrize(
    ("text", "fixed"),
    [
        (f"||a||{TWEET}", f"||a||{FIXED_TWEET}"),  # right after a spoiler
        (f"`a`{TWEET}", f"`a`{FIXED_TWEET}"),  # right after code
        (f"||a|| {TWEET} ||b||", f"||a|| {FIXED_TWEET} ||b||"),  # between two spoilers
        (f"||{TWEET}", f"||{FIXED_TWEET}"),  # an unclosed || is plain text
        (f"{TWEET} <", f"{FIXED_TWEET} <"),
        (f"||a|| ||{TWEET}||", None),  # in the second spoiler
        (f"||a||||{TWEET}||", None),
        (f"`||` ||{TWEET}||", None),  # || in code opens nothing
        (f"`{TWEET}`", None),
        (f"<{TWEET}>", None),
        (f"see <{TWEET}>", None),
    ],
)
def test_skipped_links(text, fixed):
    assert fix_text(text, DEFAULT_RULES) == fixed


def test_links_without_previews_dont_stop_previews_being_hidden():
    for skipped in (f"`{TWEET}`", f"<{TWEET}>"):
        fixes = find_fixes(f"{skipped} https://www.instagram.com/reel/A1/", DEFAULT_RULES)
        assert fixes.links == ["https://kkinstagram.com/reel/A1/"] and fixes.hide_previews
    fixes = find_fixes(f"||{TWEET}|| https://www.instagram.com/reel/A1/", DEFAULT_RULES)
    assert fixes.links == ["https://kkinstagram.com/reel/A1/"] and not fixes.hide_previews


@pytest.mark.parametrize(
    ("text", "fixed"),
    [
        ("https://example.com/wiki/A_(b)", "https://fixed.example/wiki/A_(b)"),  # balanced brackets stay
        ("(see https://example.com/wiki/A_(b)).", "https://fixed.example/wiki/A_(b)"),
        ("[https://example.com/a]", "https://fixed.example/a"),
    ],
)
def test_trailing_brackets(text, fixed):
    assert find_fixes(text, WIKI).links == [fixed]
    assert fix_text(text, WIKI) == text.replace("https://example.com", "https://fixed.example")


@pytest.mark.parametrize(
    "link",
    [
        "https://me@www.x.com/a/status/1",  # user info
        "https://www.x.com:443/a/status/1",  # a port
        "https://www:443.x.com/a/status/1",  # a colon, even where the host still ends with the site
    ],
)
def test_authorities_with_user_info_or_a_port_match_no_rule(link):
    assert fix_text(link, DEFAULT_RULES) is None


def test_links_to_an_address_match_no_rule():
    # Even a rule stored before sites had to be domains.
    rules = [Rule("8.8.8.8", "fixed.example"), Rule("8.8", "fixed.example"), Rule("1", "fixed.example")]
    for link in ("https://8.8.8.8/a", "https://1.1/a", "https://[::1]/a"):
        assert fix_text(link, rules) is None
    assert fix_text("https://a.b1c/x", [Rule("b1c", "fixed.example")]) == "https://fixed.example/x"


def test_kept_queries():
    rules = [Rule("example.com", "fixed.example", keep_query=True)]
    assert fix_text("https://example.com/p", rules) == "https://fixed.example/p"
    assert fix_text("https://example.com/p?", rules) == "https://fixed.example/p?"


@pytest.mark.parametrize(("query", "tracking"), [("", False), ("?#top", False), ("?a", True), ("?igsh=x", True)])
def test_tracking_needs_something_after_the_question_mark(query, tracking):
    assert has_tracking("https://www.instagram.com/reel/A1/" + query, DEFAULT_RULES) is tracking


# Rules (spec 8.1 and 8.4)


def test_stored_rules_fake_the_query_unless_they_say():
    assert not Rule.from_json({"site": "example.com", "host": "fixed.example"}).keep_query
    assert Rule.from_json({"site": "example.com", "host": "fixed.example", "keep_query": True}).keep_query


def test_sites_and_hosts():
    assert parse_site(" https://www.Instagram.com/reel/A1/ ") == "instagram.com"
    longest = ".".join(["a" * 63] * 3 + ["a" * 61])
    assert len(longest) == 253 and parse_host(longest, "instagram.com") == longest
    with pytest.raises(ValueError) as e:
        parse_host(longest + "a", "instagram.com")
    assert str(e.value) == f"'{longest}a' isn't a domain like instagram.com"


@pytest.mark.parametrize(
    ("value", "problem"),
    [
        ("", "the site or host can't be empty"),
        ("https://", "the site or host can't be empty"),
        ("www.com", "'www.com' isn't a domain like instagram.com"),  # nothing left without the www
        ("8.8.8.8", "'8.8.8.8' isn't a domain like instagram.com"),  # an address isn't a site
        ("https://8.8.8.8/x", "'https://8.8.8.8/x' isn't a domain like instagram.com"),
        ("a.1", "'a.1' isn't a domain like instagram.com"),  # no top-level domain starts with a digit
    ],
)
def test_bad_sites(value, problem):
    with pytest.raises(ValueError) as e:
        parse_site(value)
    assert str(e.value) == problem


def test_rule_problems():
    rules = [Rule(f"site{i}.com", "fixer.app") for i in range(MAX_RULES)]
    assert rule_problems(rules) == []
    assert rule_problems([*rules, Rule("more.com", "fixer.app")]) == [
        f"there can be at most {MAX_RULES} embed-fix sites"
    ]
    assert rule_problems([Rule("a.com", "fixer.app"), Rule("a.com", "other.app")]) == [
        "an embed-fix site is listed twice"
    ]
    assert rule_problems([Rule("", "fixer.app")]) == ["the site or host can't be empty"]
    assert rule_problems([Rule("www.a.com", "fixer.app")]) == [
        "the embed fix for www.a.com must be written like instagram.com → kkinstagram.com"
    ]


# A link ends at any whitespace (spec 3.1, 3.5), so the text after it is kept as the user wrote it.
@pytest.mark.parametrize("space", ["\u3000", "\u00a0", "\u2028"])
def test_text_after_a_link_and_unicode_whitespace_is_kept(space):
    assert fix_text(f"https://x.com/a/status/1#f{space}secret words", DEFAULT_RULES) == (
        f"https://fxtwitter.com/a/status/1{space}secret words"
    )
    fixed = fix_text(f"https://x.com/a/status/1?s=20{space}hello=world bye", DEFAULT_RULES, random.Random(1))
    assert fixed is not None and fixed.endswith(f"{space}hello=world bye")
    assert find_fixes(f"https://x.com/a/status/1{space}https://x.com/b/status/2", DEFAULT_RULES).links == [
        "https://fxtwitter.com/a/status/1",
        "https://fxtwitter.com/b/status/2",
    ]
