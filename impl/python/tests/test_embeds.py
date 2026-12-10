"""Fake tracking tokens (spec 8.7): what the shared cases in spec/cases/fake_query.json can't pin
down, since the fakes are random."""

import random
from collections import Counter

from ciabot.embeds import DEFAULT_RULES, Rule, fake_query, find_fixes, fix_text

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
