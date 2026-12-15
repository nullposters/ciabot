import json
import logging
import re
import sqlite3
from dataclasses import fields

import pytest

from ciabot.dossiers import WINDOW_DAYS, Activity, Totals
from ciabot.embeds import DEFAULT_RULES, Rule
from ciabot.matching import Term
from ciabot.reactions import ReactionRule
from ciabot.store import FEATURES, MIGRATIONS, Exclusion, GuildSettings, Store, Tally, ValidationError


def test_new_server_gets_defaults_and_js_tally(store):
    s = store.ensure_guild(1)
    assert (s.base_chance, s.escalation, s.max_chance) == (0.2, 0.15, 0.9)
    assert len(s.styles) == 15
    js = store.tally(1, "js")
    assert js.terms == [Term("js", "substring")] and js.reaction == "🇧🇦🇩" and js.skip_links


def test_old_spelled_reactions_are_read_as_letters(store):
    # Earlier versions stored "bad" for 🇧🇦🇩.
    store.ensure_guild(1)
    with store.db:
        store.db.execute("UPDATE tallies SET reaction = 'bad' WHERE name = 'js'")
    assert store.tally(1, "js").reaction == "🇧🇦🇩"


def test_deleted_js_tally_does_not_come_back(tmp_path):
    path = tmp_path / "db.sqlite"
    store = Store(path)
    store.ensure_guild(1)
    store.delete_tally(1, "js")
    store.close()
    store = Store(path)
    store.ensure_guild(1)
    assert store.tally(1, "js") is None


def test_settings_round_trip(tmp_path):
    path = tmp_path / "db.sqlite"
    store = Store(path)

    def change(s):
        s.triggers.append(Term("glow"))
        s.channel_mode = "deny"
        s.channels.add(123456789012345678)
        s.base_chance = 0.5

    store.update_guild(1, change)
    store.close()
    store = Store(path)
    s = store.ensure_guild(1)
    assert s.triggers == [Term("glow")]
    assert (s.channel_mode, s.channels) == ("deny", {123456789012345678})
    assert s.base_chance == 0.5


def test_invalid_update_changes_nothing(store):
    def change(s):
        s.base_chance = 0.95  # above the 90% max
        s.bypass_prefix = " x"

    with pytest.raises(ValidationError) as e:
        store.update_guild(1, change)
    assert "max chance" in str(e.value) and "bypass prefix" in str(e.value)
    assert store.ensure_guild(1).base_chance == 0.2


def test_unknown_and_bad_stored_values_fall_back_to_defaults():
    s = GuildSettings.from_json(1, {"base_chance": "lots", "future_field": 1, "bypass_prefix": "!!"})
    assert s.base_chance == 0.2 and s.bypass_prefix == "!!"


def test_channel_rules():
    s = GuildSettings(1)
    assert s.redacts_in({5})
    s.channel_mode, s.channels = "allow", {5}
    assert s.redacts_in({5, 9}) and not s.redacts_in({9})
    s.channel_mode = "deny"
    assert not s.redacts_in({5, 9}) and s.redacts_in({9})
    s.channels = {0} | set(range(1, 501))
    s.channel_mode = "sometimes"
    with pytest.raises(ValidationError) as e:
        s.validate()
    assert "channel mode" in str(e.value) and "at most 500" in str(e.value) and "isn't a channel ID" in str(e.value)


@pytest.mark.parametrize(
    ("old", "mode", "channels"),
    [
        ({"allowed_channels": [1, 2], "denied_channels": [2, 3]}, "allow", {1}),
        ({"allowed_channels": [], "denied_channels": [3]}, "deny", {3}),
        ({"allowed_channels": [], "denied_channels": []}, "all", set()),
    ],
)
def test_old_channel_lists_are_upgraded(old, mode, channels):
    s = GuildSettings.from_json(1, old)
    assert (s.channel_mode, s.channels) == (mode, channels)


def test_counts_and_leaderboard(store):
    store.ensure_guild(1)
    js = store.tally(1, "js")
    for user, times in [(5, 3), (6, 1), (7, 3)]:
        for _ in range(times):
            store.count(js, user, now=user)
    # 5 and 7 tie; 5 got there first.
    assert store.leaderboard(1, "js") == [(5, 3), (7, 3), (6, 1)]
    store.reset_tally(1, "js")
    assert store.leaderboard(1, "js") == []
    assert store.tally(1, "js") is not None


def test_cooldown(store):
    t = Tally(1, "dotnet", [Term(".net")], "🟣", cooldown_s=60)
    store.save_tally(t, new=True)
    assert store.count(t, 5, now=1000)
    assert not store.count(t, 5, now=1030)
    assert store.count(t, 5, now=1061)
    assert store.leaderboard(1, "dotnet") == [(5, 2)]


def test_deleting_a_tally_deletes_its_counts(store):
    store.ensure_guild(1)
    store.count(store.tally(1, "js"), 5)
    store.delete_tally(1, "js")
    assert store.db.execute("SELECT COUNT(*) FROM tally_counts").fetchone()[0] == 0


def test_webhook_cache_hides_token(store):
    from ciabot.store import CachedWebhook

    store.save_webhook(10, CachedWebhook(1, "secret-token"))
    cached = store.webhook(10)
    assert cached.token == "secret-token" and "secret-token" not in repr(cached)
    store.forget_webhook(10)
    assert store.webhook(10) is None


def test_refuses_database_from_newer_version(tmp_path):
    path = tmp_path / "db.sqlite"
    db = sqlite3.connect(path)
    db.execute("PRAGMA user_version = 99")
    db.close()
    with pytest.raises(RuntimeError, match="newer version"):
        Store(path)


def test_embed_fixes_setting(store):
    # Settings stored before embed fixes existed start with the defaults.
    assert GuildSettings.from_json(1, {"bypass_prefix": "!!"}).embed_fixes == list(DEFAULT_RULES)
    assert GuildSettings.from_json(1, {"embed_fixes": []}).embed_fixes == []
    # The first version stored {"instagram": host}; a missing key meant off.
    old = GuildSettings.from_json(1, {"embed_fixes": {"instagram": "instagramfix.com"}}).embed_fixes
    assert old[0] == Rule("instagram.com", "instagramfix.com", upload=True) and old[1:] == list(DEFAULT_RULES[1:])
    assert GuildSettings.from_json(1, {"embed_fixes": {}}).embed_fixes == list(DEFAULT_RULES[1:])
    # Settings round-trip, and bad stored rules are dropped.
    s = GuildSettings(1)
    assert GuildSettings.from_json(1, s.to_json()).embed_fixes == s.embed_fixes
    raw = [{"site": "x.com", "host": "x.com"}, {"site": "bsky.app", "host": "bskx.app", "keep_query": True}]
    assert GuildSettings.from_json(1, {"embed_fixes": raw}).embed_fixes == [Rule("bsky.app", "bskx.app", True)]
    # Rules stored before upload existed get their site's default (spec 8.1); a stored value wins.
    raw = [{"site": "instagram.com", "host": "kk.com"}, {"site": "x.com", "host": "fx.com"}]
    assert [r.upload for r in GuildSettings.from_json(1, {"embed_fixes": raw}).embed_fixes] == [True, False]
    raw = [
        {"site": "instagram.com", "host": "kk.com", "upload": False},
        {"site": "x.com", "host": "fx.com", "upload": True},
    ]
    assert [r.upload for r in GuildSettings.from_json(1, {"embed_fixes": raw}).embed_fixes] == [False, True]
    bad_lists = (
        [Rule("instagram.com", "instagram.com")],
        [Rule("instagram.com", "KK.com")],
        [Rule("a.com", "b.com")] * 2,
        [Rule(f"s{i}.com", "f.com") for i in range(21)],
    )
    for bad in bad_lists:

        def change(s, bad=bad):
            s.embed_fixes = list(bad)

        with pytest.raises(ValidationError):
            store.update_guild(1, change)
    assert store.guild(1).embed_fixes == list(DEFAULT_RULES)


def test_switches_and_channel_scope_round_trip():
    s = GuildSettings(1, tallies_enabled=False, embeds_enabled=False, channels_cover="everything")
    back = GuildSettings.from_json(1, s.to_json())
    assert (back.tallies_enabled, back.embeds_enabled, back.channels_cover) == (False, False, "everything")
    # Servers saved before these settings existed keep working as before.
    old = GuildSettings.from_json(1, {"bypass_prefix": "!!"})
    assert (old.tallies_enabled, old.embeds_enabled, old.channels_cover) == (True, True, "redaction")
    assert GuildSettings.from_json(1, {"channels_cover": "nowhere"}).channels_cover == "redaction"


def test_servers_stored_before_reactions_keep_the_old_joke(store):
    old = GuildSettings.from_json(1, {"bypass_prefix": "!!"})
    assert old.reactions == [ReactionRule(284876500480557056, "🇱🇮🇧", 20)]
    # Once stored, an emptied list stays empty, and a new server starts with none.
    assert GuildSettings.from_json(1, {"reactions": []}).reactions == []
    assert store.ensure_guild(123).reactions == []
    rules = [ReactionRule(7, "👀", 50)]
    s = GuildSettings(1, reactions=rules, reactions_enabled=False)
    back = GuildSettings.from_json(1, s.to_json())
    assert (back.reactions, back.reactions_enabled) == (rules, False)


def test_servers_stored_before_embeds_mode_keep_replying(store):
    assert GuildSettings.from_json(1, {"bypass_prefix": "!!"}).embeds_mode == "reply"
    assert GuildSettings.from_json(1, {"embeds_mode": "replace"}).embeds_mode == "replace"
    assert GuildSettings.from_json(1, {"embeds_mode": "shout"}).embeds_mode == "replace"  # invalid: default
    assert store.ensure_guild(123).embeds_mode == "replace"


def test_tracking_sticker_setting(store):
    assert store.ensure_guild(1).tracking_sticker is None
    store.update_guild(1, lambda s: setattr(s, "tracking_sticker", 987654321098765432))
    assert store.guild(1).tracking_sticker == 987654321098765432
    assert GuildSettings.from_json(1, {"tracking_sticker": "5"}).tracking_sticker == 5
    with pytest.raises(ValueError):
        store.update_guild(1, lambda s: setattr(s, "tracking_sticker", 0))
    assert store.guild(1).tracking_sticker == 987654321098765432


def test_tracking_sticker_chance_and_cooldown(store):
    s = store.ensure_guild(1)
    assert (s.tracking_sticker_chance, s.tracking_sticker_cooldown) == (100, 0)

    def change(s):
        s.tracking_sticker_chance, s.tracking_sticker_cooldown = 25, 60

    store.update_guild(1, change)
    assert (store.guild(1).tracking_sticker_chance, store.guild(1).tracking_sticker_cooldown) == (25, 60)
    bad = [("tracking_sticker_chance", 0), ("tracking_sticker_chance", 101), ("tracking_sticker_cooldown", 8 * 86400)]
    for name, value in bad:
        with pytest.raises(ValidationError):
            store.update_guild(1, lambda s, name=name, value=value: setattr(s, name, value))
    assert store.guild(1).tracking_sticker_chance == 25


def test_topic_tallies(store):
    store.ensure_guild(1)
    t = Tally(1, "pets", [], "🐾", topic=["cat", "dog"], topic_threshold=40)
    store.save_tally(t, new=True)
    assert store.tally(1, "pets").topic == ["cat", "dog"]
    assert store.tally(1, "pets").topic_threshold == 40
    for bad in (
        Tally(1, "empty", [], "🐾"),
        Tally(1, "big", [], "🐾", topic=["x"] * 21),
        Tally(1, "blank", [], "🐾", topic=[" "]),
        Tally(1, "zero", [], "🐾", topic=["cat"], topic_threshold=0),
    ):
        with pytest.raises(ValidationError):
            store.save_tally(bad, new=True)


def test_databases_from_before_topics_are_upgraded(tmp_path):
    from ciabot.store import MIGRATIONS

    path = tmp_path / "db.sqlite"
    db = sqlite3.connect(path)
    db.executescript(MIGRATIONS[0])
    db.execute("INSERT INTO tallies (guild_id, name, words, reaction) VALUES (1, 'old', '[{\"text\": \"x\"}]', '👍')")
    db.execute("PRAGMA user_version = 1")
    db.commit()
    db.close()
    store = Store(path)
    old = store.tally(1, "old")
    assert (old.topic, old.topic_threshold) == ([], 35)
    store.close()


def test_random_mode_setting(store):
    assert store.ensure_guild(1).random_mode == "words"
    store.update_guild(1, lambda s: setattr(s, "random_mode", "keywords"))
    assert store.guild(1).random_mode == "keywords"
    with pytest.raises(ValidationError):
        store.update_guild(1, lambda s: setattr(s, "random_mode", "vibes"))
    assert GuildSettings.from_json(1, {"random_mode": "vibes"}).random_mode == "words"


def test_exclusions_round_trip_and_rules(tmp_path):
    path = tmp_path / "db.sqlite"
    store = Store(path)
    both = Exclusion("user", 7, frozenset({"tallies", "redaction"}))
    store.update_guild(1, lambda s: s.exclusions.extend([both, Exclusion("role", 8, frozenset(FEATURES))]))
    store.close()
    s = Store(path).guild(1)
    assert s.exclusions == [both, Exclusion("role", 8, frozenset(FEATURES))]
    assert s.to_json()["exclusions"][0] == {"user": "7", "features": ["redaction", "tallies"]}
    assert s.excluded_from(7) == {"redaction", "tallies"}
    assert s.excluded_from(9, [8]) == set(FEATURES)
    assert s.excluded_from(9, [1]) == set()


@pytest.mark.parametrize(
    "exclusions, problem",
    [
        ([Exclusion("user", 0, frozenset({"tallies"}))], "0 isn't a user or role ID"),
        ([Exclusion("user", 7, frozenset())], "features must be some of"),
        ([Exclusion("role", 7, frozenset({"tallies", "dancing"}))], "features must be some of"),
        ([Exclusion("user", 7, frozenset({"tallies"}))] * 2, "excluded twice"),
        ([Exclusion("user", i, frozenset({"tallies"})) for i in range(1, 502)], "at most 500"),
    ],
)
def test_exclusion_rules(store, exclusions, problem):
    with pytest.raises(ValidationError, match=problem):
        store.update_guild(1, lambda s: setattr(s, "exclusions", exclusions))


def test_unreadable_stored_exclusions_are_skipped():
    stored = [{"user": "7", "features": ["nope"]}, {"role": "8", "features": ["embeds"]}]
    s = GuildSettings.from_json(1, {"exclusions": stored})
    assert s.exclusions == [Exclusion("role", 8, frozenset({"embeds"}))]


def test_a_tally_is_a_copy_until_saved(tmp_path):
    # A change that's refused must not reach the tallies that count messages.
    store = Store(tmp_path / "ciabot.db")
    store.ensure_guild(1)
    t = store.tally(1, "js")
    t.terms.append(Term("node"))
    t.reaction = "🐍"
    assert store.tally(1, "js").terms == [Term("js", "substring")]
    assert store.tallies(1)[0].reaction == "🇧🇦🇩"
    store.save_tally(t)
    assert store.tally(1, "js").reaction == "🐍"
    store.close()


def every_setting_changed(guild_id: int = 7) -> GuildSettings:
    return GuildSettings(
        guild_id,
        enabled=False,
        base_chance=0.3,
        escalation=0.05,
        max_chance=0.5,
        random_chance=0.0012,
        random_word_chance=0.25,
        random_mode="keywords",
        triggers=[Term("glow", "substring")],
        styles=["█", "[REDACTED]"],
        bypass_prefix="!!",
        channel_mode="allow",
        channels={5, 6},
        channels_cover="everything",
        tallies_enabled=False,
        embeds_enabled=False,
        paused_until=1234.5,
        embeds_mode="reply",
        tracking_sticker=987654321098765432,
        tracking_sticker_chance=25,
        tracking_sticker_cooldown=60,
        embed_fixes=[Rule("bsky.app", "bskx.app", True)],
        reactions=[ReactionRule(7, "👀", 50)],
        reactions_enabled=False,
        exclusions=[Exclusion("role", 8, frozenset({"embeds"}))],
        dossiers_enabled=True,
        dossier_interests=["chess"],
        dossier_examples={"chess": ["checkmate"]},
        dossier_reactions={"chess": "👀"},
        dossier_channels={9},
        dossier_model="openai/gpt-4o-mini",
    )


def test_every_setting_survives_being_stored(tmp_path):
    s = every_setting_changed()
    defaults = GuildSettings(7)
    assert all(getattr(s, f.name) != getattr(defaults, f.name) for f in fields(s) if f.name != "guild_id")
    stored = s.to_json()
    # One key per setting; the server ID is the row's, not the JSON's.
    assert set(stored) == {f.name for f in fields(s)} - {"guild_id"}
    back = GuildSettings.from_json(7, json.loads(json.dumps(stored)))
    assert back == s
    # Whole numbers stay whole numbers.
    assert json.dumps(back.to_json()) == json.dumps(stored)
    # And through the database.
    path = tmp_path / "db.sqlite"
    Store(path).import_settings(every_setting_changed(), None)
    assert Store(path).guild(7) == s


def test_stored_values_that_are_not_settings_are_ignored():
    assert GuildSettings.from_json(1, {"guild_id": 2}).guild_id == 1
    # A server stored with reactions, even unreadable ones, doesn't get the old joke back.
    assert GuildSettings.from_json(1, {"reactions": None}).reactions == []
    assert GuildSettings.from_json(1, {"dossier_interests": "chess"}).dossier_interests == []


def test_exclusions_stored_before_dossiers_that_covered_everything_still_do():
    old = [
        {"user": "7", "features": ["redaction", "tallies", "embeds", "reactions"]},
        {"role": "8", "features": ["tallies"]},
    ]
    assert GuildSettings.from_json(1, {"exclusions": old}).exclusions == [
        Exclusion("user", 7, frozenset(FEATURES)),
        Exclusion("role", 8, frozenset({"tallies"})),
    ]
    # Stored after dossiers existed, "everything but dossiers" means just that.
    now = GuildSettings.from_json(1, {"exclusions": old, "dossiers_enabled": True}).exclusions
    assert now[0] == Exclusion("user", 7, frozenset(FEATURES) - {"dossiers"})


def test_an_exclusion_with_bad_features_says_which():
    with pytest.raises(ValueError, match=re.escape("bad features: ['nope']")):
        Exclusion.from_json({"user": "7", "features": ["nope"]})


@pytest.mark.parametrize(
    ("old", "mode", "channels"),
    [
        ({"allowed_channels": [1, 2]}, "allow", {1, 2}),
        ({"denied_channels": [3]}, "deny", {3}),
        # Saved after channel_mode existed: the old lists, if somehow still there, don't count.
        ({"channel_mode": "deny", "channels": [5], "allowed_channels": [1]}, "deny", {5}),
    ],
)
def test_old_channel_lists_on_their_own_are_upgraded(old, mode, channels):
    s = GuildSettings.from_json(1, old)
    assert (s.channel_mode, s.channels) == (mode, channels)


def test_unreadable_stored_values_are_logged_with_their_server(caplog):
    caplog.set_level(logging.WARNING, logger="ciabot.store")
    bad_fix, bad_reaction, bad_exclusion = {"site": "x.com", "host": "x.com"}, {"x": 1}, {"user": "7", "features": []}
    raw = {"base_chance": "lots", "embed_fixes": [bad_fix], "reactions": [bad_reaction], "exclusions": [bad_exclusion]}
    GuildSettings.from_json(5, raw)
    assert caplog.messages == [
        "Ignoring invalid stored value for base_chance in server 5",
        f"Ignoring an invalid embed fix in server 5: {bad_fix!r}",
        f"Ignoring an invalid reaction in server 5: {bad_reaction!r}",
        f"Ignoring an invalid exclusion in server 5: {bad_exclusion!r}",
    ]


def test_reading_back_the_defaults_warns_about_nothing(caplog):
    caplog.set_level(logging.WARNING, logger="ciabot.store")
    assert GuildSettings.from_json(1, json.loads(json.dumps(GuildSettings(1).to_json()))) == GuildSettings(1)
    assert caplog.messages == []


def test_new_databases_and_servers_are_logged(tmp_path, caplog):
    caplog.set_level(logging.INFO, logger="ciabot.store")
    # The folder is made if it isn't there.
    store = Store(tmp_path / "a" / "b" / "db.sqlite")
    store.ensure_guild(3)
    store.ensure_guild(3)
    assert caplog.messages == [
        *(f"Database migrated to schema {n}" for n in range(1, len(MIGRATIONS) + 1)),
        "Set up server 3 with the default settings",
    ]
    store.close()


def test_a_stored_server_is_loaded_as_itself(tmp_path):
    path = tmp_path / "db.sqlite"
    Store(path).update_guild(4, lambda s: setattr(s, "bypass_prefix", "!!"))
    s = Store(path).guild(4)
    assert (s.guild_id, s.bypass_prefix) == (4, "!!")


def test_pausing_is_a_pause_change_only(store):
    events = []
    store.listener = lambda g, change: events.append((g, change))
    store.update_guild(1, lambda s: setattr(s, "paused_until", 100.0))
    store.update_guild(1, lambda s: setattr(s, "paused_until", 200.0))
    assert events == [(1, {"kind": "pause"})] * 2
    store.update_guild(1, lambda s: setattr(s, "bypass_prefix", "!!"))
    assert events[2:] == [(1, {"kind": "settings"})]


def test_paused_until_the_moment_itself():
    s = GuildSettings(1, paused_until=100.0)
    assert s.is_paused(now=99.9) and not s.is_paused(now=100.0)


def test_importing_settings_alone_keeps_the_tallies(store):
    events = []
    store.listener = lambda g, change: events.append((g, change))
    store.ensure_guild(1)
    fresh = Store(store.path)  # its tallies haven't been loaded
    fresh.import_settings(GuildSettings(1, bypass_prefix="!!"), None)
    assert [t.name for t in fresh.tallies(1)] == ["js"]
    fresh.listener = store.listener
    fresh.import_settings(GuildSettings(1), [])
    assert fresh.tallies(1) == []
    assert events == [(1, {"kind": "settings"})]
    fresh.close()


def test_deleting_a_tally_says_whether_there_was_one(store):
    store.ensure_guild(1)
    assert store.delete_tally(1, "js") is True
    assert store.delete_tally(1, "js") is False


def test_cooldown_ends_exactly_on_time(store):
    t = Tally(1, "dotnet", [Term(".net")], "🟣", cooldown_s=60)
    store.save_tally(t, new=True)
    assert store.count(t, 5, now=1000)
    assert not store.count(t, 5, now=1059.9)
    assert store.count(t, 5, now=1060)


def test_leaderboard_shows_ten_unless_asked(store):
    store.ensure_guild(1)
    js = store.tally(1, "js")
    for user in range(1, 13):
        store.count(js, user, now=user)
    assert [u for u, _ in store.leaderboard(1, "js")] == list(range(1, 11))
    assert len(store.leaderboard(1, "js", limit=12)) == 12


def test_custom_emoji_reactions_are_kept_as_they_are(store):
    store.save_tally(Tally(1, "blob", [Term("blob")], "<:blob:123456789012345678>"), new=True)
    assert store.tally(1, "blob").reaction == "<:blob:123456789012345678>"


def test_top_tally_and_tally_counts(store):
    store.ensure_guild(1)
    store.save_tally(Tally(1, "py", [Term("py")], "🐍"), new=True)
    for name, times in (("js", 1), ("py", 2)):
        for i in range(times):
            store.count(store.tally(1, name), 5, now=10.0 + i)
    assert store.top_tally(1, 5) == ("py", 2)
    assert store.top_tally(1, 6) is None
    assert store.tally_counts(1, "py") == [(5, 2, 11.0)]


def test_dossier_changes_are_passed_on(store):
    events = []
    store.listener = lambda g, change: events.append((g, change))
    assert store.enlist(1, 5, now=10.0)
    assert store.forget(1, 5) and not store.forget(1, 5)
    assert store.enlisted_at(1, 5) is None
    assert events == [
        (1, {"kind": "dossier", "user": 5, "days": False}),  # enlisted: no days to send
        (1, {"kind": "dossier", "user": 5, "days": True}),  # forgotten: the days went too
    ]


def test_a_recorded_message_is_remembered(store):
    store.enlist(1, 5, now=0.0)
    store.record(1, 5, 100, Activity(hour=3, channel_id=9), message_id=77)
    assert store.seen(1, "record", "", 77)
    store.record(1, 5, 100, Activity(hour=3, channel_id=9), message_id=77)
    assert store.dossier(1, 5, 100).messages == 1


def test_dossier_days_and_files(store):
    store.enlist(1, 5, now=1.0)
    store.enlist(1, 6, now=2.0)
    for day in (100, 101, 101):
        store.record(1, 5, day, Activity(hour=3, channel_id=9))
    days = store.dossier_days(1, 5)
    assert {day: t.messages for day, t in days.items()} == {100: 1, 101: 2}
    assert store.dossier_files(1) == [(5, 1.0, days), (6, 2.0, {})]
    assert store.dossier(1, 5, 100 + WINDOW_DAYS).messages == 2
    assert store.dossier(1, 5, 101 + WINDOW_DAYS).messages == 0


def test_raads_scores(store):
    events = []
    store.listener = lambda g, change: events.append((g, change))
    for user, score in ((5, 120), (6, 150), (7, 120)):
        store.set_raads(1, user, score)
    assert store.raads(1, 5) == 120 and store.raads(1, 8) is None
    assert store.raads_board(1) == [(6, 150), (5, 120), (7, 120)]
    assert store.raads_board(1, limit=2) == [(6, 150), (5, 120)]
    assert store.forget_raads(1, 5) and not store.forget_raads(1, 5)
    assert events == [(1, {"kind": "raads", "user": user}) for user in (5, 6, 7, 5)]


def test_importing_data(tmp_path):
    path = tmp_path / "db.sqlite"
    store = Store(path)
    store.ensure_guild(1)
    store.enlist(1, 6, now=1.0)
    events = []
    store.listener = lambda g, change: events.append((g, change))
    totals = Totals()
    totals.add(Activity(hour=3, channel_id=9))
    store.import_data(
        1,
        paused_until=500.0,
        counts={"gone": [(5, 9, 1.0)], "js": [(5, 3, 2.0)]},
        files=[(6, 4.0, {100: totals})],
        raads=[(7, 99)],
    )
    assert store.guild(1).paused_until == 500.0
    assert store.agents(1) == {6: 4.0}
    assert events == [
        (1, {"kind": "pause"}),
        (1, {"kind": "counts", "tally": "js"}),
        (1, {"kind": "dossier", "user": 6, "days": True}),
        (1, {"kind": "raads", "user": 7}),
    ]
    store.close()
    store = Store(path)
    assert store.guild(1).paused_until == 500.0
    assert store.tally_counts(1, "js") == [(5, 3, 2.0)]
    assert store.dossier_files(1) == [(6, 4.0, {100: totals})]
    assert store.raads(1, 7) == 99
    store.close()


def test_sync_records(store):
    store.set_enlisted(1, 5, 10.0)
    assert store.enlisted_at(1, 5) == 10.0
    store.set_enlisted(1, 5, 20.0)
    assert store.enlisted_at(1, 5) == 20.0
    store.set_raads(1, 5, 100)
    store.set_raads(1, 6, 100)
    store.ensure_guild(1)
    store.count(store.tally(1, "js"), 5)
    store.keep_only(1, tallies=set(), agents=set(), raads={6})
    assert store.agents(1) == {}
    assert store.raads_board(1) == [(6, 100)]
    assert store.tally_counts(1, "js") == []
    assert store.version(1, "settings") is None
    store.set_version(1, "settings", (30, 2))
    assert store.version(1, "settings") == (30, 2)
    assert store.sync_cursor(1) is None
    store.set_sync_cursor(1, 40)
    store.set_sync_cursor(1, 35)
    assert store.sync_cursor(1) == 40
