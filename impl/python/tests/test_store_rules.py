"""The rules settings and tallies must keep, with the exact problems moderators are shown."""

import pytest

from ciabot.matching import Term
from ciabot.store import Exclusion, GuildSettings, Store, Tally, ValidationError

WEEK = 7 * 86400


def problems(thing) -> str:
    with pytest.raises(ValidationError) as e:
        thing.validate()
    return str(e.value)


@pytest.mark.parametrize(
    ("changes", "problem"),
    [
        ({"random_word_chance": 1.5}, "random word chance must be between 0% and 100%"),
        ({"random_chance": -0.1}, "random chance must be between 0% and 100%"),
        ({"max_chance": 0.1}, "the max chance can't be lower than the base chance"),
        ({"bypass_prefix": "x" * 11}, "the bypass prefix can be at most 10 characters"),
        ({"bypass_prefix": "x "}, "the bypass prefix can't start or end with a space"),
        ({"styles": []}, "there must be at least one style"),
        ({"styles": [f"s{i}" for i in range(51)]}, "there can be at most 50 styles"),
        ({"styles": ["x" * 101]}, "styles can be at most 100 characters"),
        ({"styles": ["x", " "]}, "a style can't be blank"),
        ({"styles": ["`x`"]}, "styles can't contain backticks"),
        ({"styles": ["x", "x"]}, "a style is listed twice"),
        ({"triggers": [Term(f"w{i}") for i in range(1001)]}, "there can be at most 1000 trigger words"),
        ({"triggers": [Term("x" * 101)]}, "trigger words can be at most 100 characters"),
        ({"triggers": [Term(" x")]}, "trigger words can't be blank or start or end with a space"),
        ({"triggers": [Term("x ")]}, "trigger words can't be blank or start or end with a space"),
        ({"triggers": [Term("Glow"), Term("glow")]}, "trigger words can't be listed twice (ignoring case)"),
        ({"channel_mode": "sometimes"}, "the channel mode must be one of all, allow, deny"),
        ({"channels_cover": "nowhere"}, "the channel list must cover one of redaction, everything"),
        ({"tracking_sticker": 0}, "0 isn't a sticker ID"),
        ({"tracking_sticker_chance": 0}, "the sticker chance must be between 1% and 100%"),
        ({"tracking_sticker_chance": 101}, "the sticker chance must be between 1% and 100%"),
        ({"tracking_sticker_cooldown": WEEK + 1}, "the sticker cooldown must be between 0 seconds and 7 days"),
        ({"random_mode": "vibes"}, "the random mode must be one of words, keywords"),
        ({"embeds_mode": "shout"}, "the embeds mode must be one of reply, replace"),
        ({"channels": set(range(1, 502))}, "there can be at most 500 channels in the list"),
        ({"channels": {0}}, "0 isn't a channel ID"),
        ({"exclusions": [Exclusion("user", 0, frozenset({"tallies"}))]}, "0 isn't a user or role ID"),
        ({"exclusions": [Exclusion("group", 7, frozenset({"tallies"}))]}, "an exclusion must be for a user or a role"),
        (
            {"exclusions": [Exclusion("role", 7, frozenset({"dancing"}))]},
            "an exclusion's features must be some of redaction, tallies, embeds, reactions, dossiers",
        ),
        ({"exclusions": [Exclusion("user", 7, frozenset({"tallies"}))] * 2}, "a user or role is excluded twice"),
        (
            {"exclusions": [Exclusion("user", i, frozenset({"tallies"})) for i in range(1, 502)]},
            "there can be at most 500 excluded users and roles",
        ),
    ],
)
def test_settings_problems(changes, problem):
    assert problems(GuildSettings(1, **changes)) == problem


def test_settings_problems_are_all_listed():
    s = GuildSettings(1, max_chance=0.1, styles=[])
    assert problems(s) == "the max chance can't be lower than the base chance; there must be at least one style"


def test_settings_at_their_limits_are_fine():
    GuildSettings(
        1,
        base_chance=0,
        max_chance=1,
        random_chance=1,
        bypass_prefix="x" * 10,
        styles=["x" * 100] + [f"s{i}" for i in range(49)],
        triggers=[Term("x" * 100)] + [Term(f"w{i}") for i in range(999)],
        channels=set(range(1, 501)),
        tracking_sticker=1,
        tracking_sticker_chance=1,
        tracking_sticker_cooldown=WEEK,
        exclusions=[Exclusion("user", i, frozenset({"tallies"})) for i in range(1, 501)],
    ).validate()


def tally(**changes) -> Tally:
    return Tally(1, "t", **{"terms": [Term("x")], "reaction": "👀", **changes})


@pytest.mark.parametrize(
    ("changes", "problem"),
    [
        ({"terms": [Term(f"w{i}") for i in range(51)]}, "a tally can have at most 50 words"),
        ({"terms": []}, "a tally needs words or a topic"),
        ({"topic": [f"e{i}" for i in range(21)]}, "a topic can have at most 20 examples"),
        ({"topic": ["x" * 101]}, "topic examples must be 1 to 100 characters"),
        ({"topic": [" "]}, "topic examples must be 1 to 100 characters"),
        ({"topic_threshold": 0}, "the topic threshold must be between 1% and 100%"),
        ({"topic_threshold": 101}, "the topic threshold must be between 1% and 100%"),
        ({"terms": [Term("x" * 101)]}, "tally words can be at most 100 characters"),
        ({"terms": [Term(" x")]}, "tally words can't be blank or start or end with a space"),
        ({"terms": [Term("JS"), Term("js")]}, "tally words can't be listed twice (ignoring case)"),
        ({"reaction": ""}, "the reaction can't be empty"),
        ({"header": "x" * 201}, "the header can be at most 200 characters"),
        ({"cooldown_s": -1}, "the cooldown must be between 0 seconds and 7 days"),
        ({"cooldown_s": WEEK + 1}, "the cooldown must be between 0 seconds and 7 days"),
    ],
)
def test_tally_problems(changes, problem):
    assert problems(tally(**changes)) == problem


def test_tally_problems_are_all_listed():
    assert problems(tally(header="x" * 201, cooldown_s=-1)) == (
        "the header can be at most 200 characters; the cooldown must be between 0 seconds and 7 days"
    )


def test_tallies_at_their_limits_are_fine():
    tally(
        terms=[Term("x" * 100)] + [Term(f"w{i}") for i in range(49)],
        topic=["x" * 100] + [f"e{i}" for i in range(19)],
        topic_threshold=100,
        header="x" * 200,
        cooldown_s=WEEK,
    ).validate()
    tally(topic_threshold=1, cooldown_s=0).validate()


def test_saving_a_new_tally_refuses_a_taken_name_and_a_26th(store):
    store.ensure_guild(1)
    with pytest.raises(ValidationError, match="^there is already a tally called js$"):
        store.save_tally(Tally(1, "js", [Term("x")], "😀"), new=True)
    for i in range(24):
        store.save_tally(Tally(1, f"t{i}", [Term("x")], "😀"), new=True)
    with pytest.raises(ValidationError, match="^a server can have at most 25 tallies$"):
        store.save_tally(Tally(1, "one-too-many", [Term("x")], "😀"), new=True)


def test_importing_checks_the_tallies_all_together(tmp_path):
    store = Store(tmp_path / "db.sqlite")
    settings = GuildSettings(1)
    full = [Tally(1, f"t{i}", [Term("x")], "😀") for i in range(25)]
    store.import_settings(settings, full)
    assert len(store.tallies(1)) == 25
    bad = [*full, Tally(1, "t0", [Term("x")], ""), Tally(1, "t25", [], "😀")]
    with pytest.raises(ValidationError) as e:
        store.import_settings(settings, bad)
    assert str(e.value) == (
        "tally t0: the reaction can't be empty; tally t25: a tally needs words or a topic; "
        "two tallies have the same name; a server can have at most 25 tallies"
    )
    assert len(store.tallies(1)) == 25
    store.close()
