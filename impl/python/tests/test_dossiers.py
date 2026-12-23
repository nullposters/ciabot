"""Dossiers (spec section 10): the totals, the template, the store, the bot and the commands."""

import asyncio
import sqlite3
import time
from collections import Counter
from datetime import UTC, datetime, timedelta
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import discord
import pytest

from ciabot.bot import CiaBot
from ciabot.dossiers import (
    INTERESTS,
    MIN_PATTERN_MESSAGES,
    WINDOW_DAYS,
    Activity,
    File,
    Totals,
    clearance,
    closest,
    describe_interests,
    dossier_setting_problems,
    example_problems,
    facts,
    file_number,
    interest_order,
    interest_problems,
    interests,
    pattern,
    render,
    share,
    threat_level,
    upper,
    window_sums,
)
from ciabot.settings_file import as_data, load, read
from ciabot.store import FEATURES, MIGRATIONS, Exclusion, GuildSettings, Store
from ciabot.topics import Topics

from .conftest import GUILD_ID, fake_embed, make_channel, make_config, make_message, make_thread, run
from .test_commands import UserError, command

AGENT = 123456789012345678
FRIEND = 223456789012345678
DAY = 20_000  # days since the Unix epoch


def totals(**hours: int) -> Totals:
    """Totals with messages at the given hours, like h3=10."""
    t = Totals()
    for name, n in hours.items():
        for _ in range(n):
            t.add(Activity(int(name[1:]), 500))
    return t


# Totals


def test_totals_add_and_round_trip():
    t = Totals()
    t.add(Activity(3, 500, scored=True, interest="pets", replied_to=FRIEND, redacted=True))
    t.add(Activity(27, 501, scored=True))
    t.add(Activity(4, 500))
    assert (t.messages, t.scored, t.redactions) == (3, 2, 1)
    assert t.hours[3] == 2 and t.hours[4] == 1
    assert t.interests == Counter(pets=1)
    assert t.channels == Counter({500: 2, 501: 1})
    assert t.replies == Counter({FRIEND: 1})
    again = Totals.from_json(t.to_json())
    assert again == t
    assert isinstance(next(iter(again.replies)), int)


def test_totals_merge_and_bad_json():
    a, b = totals(h1=2), totals(h1=1, h5=1)
    a.merge(b)
    assert (a.messages, a.hours[1], a.hours[5], a.channels[500]) == (4, 3, 1, 4)
    # Missing keys start at zero; a short hours list is padded.
    t = Totals.from_json('{"messages": 2, "hours": [1, 1]}')
    assert (t.messages, len(t.hours), t.interests) == (2, 24, Counter())
    assert Totals.from_json("{}") == Totals()
    assert Totals.from_json(f'{{"hours": {list(range(30))}}}').hours == list(range(24))


def test_merge_adds_everything():
    a = Totals(messages=2, scored=1, redactions=1, hours=[1] * 24)
    a.merge(Totals(messages=3, scored=2, redactions=2, hours=list(range(24))))
    assert (a.messages, a.scored, a.redactions, a.hours) == (5, 3, 3, [h + 1 for h in range(24)])


def test_closest_interest():
    labels = ["pets", "food"]
    assert closest(labels, [0.5, 0.2]) == "pets"
    assert closest(labels, [0.2, 0.34]) is None  # under 35%
    assert closest(labels, [0.4, 0.4]) == "pets"  # ties go to the first
    assert closest([], []) is None
    assert closest(labels, [0.35, 0]) == "pets" and closest(labels, [0.347, 0]) is None


def test_interest_order():
    # Built in first, then the server's own as it lists them; anything else last.
    assert interest_order(["zelda", "rust"], ["gone", "rust", "zelda", "pets"]) == ["pets", "zelda", "rust", "gone"]


def test_interests_and_problems():
    assert interests(["zelda"])["zelda"] == ("zelda",)
    assert interests(["pets"])["pets"] == INTERESTS["pets"]
    assert len(interests()) == len(INTERESTS) >= 30
    assert interest_problems(["zelda", "rust"]) == []
    assert interest_problems(["Pets"]) and interest_problems(["a", "A"])
    assert interest_problems([" a"]) and interest_problems([""]) and interest_problems(["x" * 41])
    assert interest_problems([f"i{n}" for n in range(21)])


def test_problem_messages():
    assert interest_problems([" a", "a", "A"]) == [
        "interests must be 1 to 40 characters, without spaces around them",
        "an interest can't be listed twice (ignoring case), or repeat a built-in one",
    ]
    assert example_problems([]) == ["an interest has 1 to 8 examples"]
    assert example_problems(["a", "a", " b"]) == [
        "examples must be 1 to 100 characters, without spaces around them",
        "an interest can't have the same example twice",
    ]
    assert dossier_setting_problems(["zelda"], {"pets": ["cats"], "zelda": []}, {"rust": "🦀"}, [0]) == [
        "only this server's own interests can have examples",
        "`zelda`: an interest has 1 to 8 examples",
        "a reaction must be for one of this server's interests",
        "0 isn't a channel ID",
    ]


def test_describe_interests():
    built_in, own = describe_interests(
        ["zelda", "rust"], {"zelda": ["hyrule", "link"]}, {"pets": "🐾", "zelda": "🗡️"}
    ).split("\n")
    assert built_in.startswith("Built in: gaming, music, movies and TV, anime,") and ", pets 🐾, " in built_in
    assert own == "This server's own: zelda 🗡️ (examples: hyrule, link); rust."


# Rendering


def test_file_number_clearance_and_threat():
    assert file_number(AGENT) == "5678"
    assert file_number(7) == "0007"
    assert [clearance(d) for d in (0, 13, 14, 59, 60)] == [
        "PROVISIONAL",
        "PROVISIONAL",
        "RESTRICTED",
        "RESTRICTED",
        "COMPARTMENTED",
    ]
    t = totals(h1=100)
    assert threat_level(t) == "GREEN"
    for redactions, level in ((1, "YELLOW"), (5, "ORANGE"), (15, "RED")):
        t.redactions = redactions
        assert threat_level(t) == level
    assert threat_level(Totals()) == "GREEN"
    assert threat_level(Totals(messages=101, redactions=15)) == "ORANGE"  # under 15%


def test_pattern():
    assert pattern(totals(h1=MIN_PATTERN_MESSAGES - 1)) is None
    line, phrase = pattern(totals(h23=20, h0=20, h12=1))
    assert line == "most active 21:00–01:00 UTC · quietest 01:00–05:00 UTC"
    assert phrase == "nocturnal activity"
    assert pattern(totals(h6=30))[1] == "early-morning activity"
    assert pattern(totals(h14=30))[1] == "regular daytime activity"
    even = totals(**{f"h{h}": 2 for h in range(24)})
    assert pattern(even) == ("spread across the day, no quiet period", "no observable rest period")


def test_window_sums_wrap_past_midnight():
    assert window_sums([1] + [0] * 22 + [2]) == [1] + [0] * 19 + [2, 3, 3, 3]


def test_a_spread_pattern_has_a_peak_at_most_one_and_a_half_times_the_quiet():
    def one_an_hour_and(at_noon):
        return totals(**{f"h{h}": 1 for h in range(24)} | {"h12": at_noon})

    # Every window has 4 messages, but the ones with 12:00 have 3 + those at noon.
    spread = ("spread across the day, no quiet period", "no observable rest period")
    assert pattern(one_an_hour_and(3)) == spread  # 6 to 4
    line, _ = pattern(one_an_hour_and(4))  # 7 to 4
    assert line == "most active 09:00–13:00 UTC · quietest 00:00–04:00 UTC"


@pytest.mark.parametrize(
    "peak, phrase",
    [
        (1, "nocturnal activity"),
        (2, "early-morning activity"),
        (6, "early-morning activity"),
        (7, "regular daytime activity"),
        (19, "regular daytime activity"),
        (20, "nocturnal activity"),
        (23, "nocturnal activity"),
    ],
)
def test_pattern_phrase_goes_by_the_middle_of_the_busiest_window(peak, phrase):
    line, said = pattern(totals(**{f"h{(peak + i) % 24}": 10 for i in range(4)}))
    assert line.startswith(f"most active {peak:02d}:00–") and said == phrase


def test_render_empty_file():
    text = render(File("Agent Smith", AGENT, 3, Totals()))
    assert text == (
        "**FILE #5678 — AGENT SMITH** · Clearance: PROVISIONAL\n"
        "No activity on file yet. The agency is patient.\n"
        "Threat level: **GREEN**"
    )


def test_render_full_file():
    t = Totals()
    for i in range(40):
        t.add(
            Activity(
                hour=23 if i < 30 else 12,
                channel_id=500 if i < 30 else 501,
                scored=True,
                interest="pets" if i < 20 else ("food" if i < 25 else None),
                replied_to=FRIEND if i < 3 else None,
                redacted=i < 2,
            )
        )
    f = File("Agent Smith", AGENT, 30, t, known_interests=list(INTERESTS), top_tally=("js", 12))
    assert render(f) == (
        "**FILE #5678 — AGENT SMITH** · Clearance: RESTRICTED\n"
        "• Interests: pets 50% · food 13%\n"
        "• Activity: 40 messages in 90 days · most active 20:00–00:00 UTC · quietest 00:00–04:00 UTC\n"
        "• Channels: <#500> 75% · <#501> 25%\n"
        f"• Known associates: <@{FRIEND}> (3)\n"
        "• Redactions: 2 · top tally: js (12)\n"
        "Assessment: Subject exhibits low-volume output, nocturnal activity and a persistent interest in pets. "
        f"Frequent contact with <@{FRIEND}> noted. Threat level: **ORANGE**"
    )


def test_upper_and_shares():
    assert upper("straße agent") == "STRAßE AGENT"
    assert [share(1, 8), share(3, 8), share(1, 3), share(2, 3)] == ["13%", "38%", "33%", "67%"]


def test_render_interest_cases():
    t = totals(h1=3)
    assert "• Interests: not assessed (the topic model is off)" in render(File("A", 1, 1, t, topics_missing="off"))
    assert "• Interests: none established yet" in render(File("A", 1, 1, t))
    # An interest the server dropped isn't shown.
    t.scored, t.interests = 3, Counter(zelda=3)
    assert "none established yet" in render(File("A", 1, 1, t, known_interests=["pets"]))
    # Once scored, the counts show even if the model is off now.
    t = totals(h1=4)
    t.scored, t.interests = 4, Counter(pets=1, food=1, cats=1, dogs=1)
    text = render(File("A", 1, 1, t, known_interests=["pets", "food", "cats", "dogs"], topics_missing="off"))
    assert "• Interests: cats 25% · dogs 25% · food 25% · pets 25%" in text
    assert "broad interests" in text


def test_written_assessments_end_a_sentence_and_name_the_top_associate():
    t = totals(h1=3)
    t.add(Activity(1, 500, replied_to=FRIEND))
    t.add(Activity(1, 500, replied_to=FRIEND))
    t.add(Activity(1, 500, replied_to=AGENT))
    f = File("A", 1, 1, t)
    assert f"Assessment: Subject is agent X. Frequent contact with <@{FRIEND}> noted. Threat" in render(
        f, "Subject is agent X"
    )
    assert "Assessment: Watched! Frequent" in render(f, "Watched!")
    template = "Subject's profile is unremarkable, which is itself remarkable."
    assert f"Assessment: {template} Frequent contact with <@{FRIEND}> noted." in render(f)


def test_facts_count_messages_a_day_and_say_when():
    sent = facts(File("A", 1, 3, totals(h23=20)))
    assert sent["messages_per_day"] == 6.7
    assert sent["activity"] == {
        "pattern": "nocturnal activity",
        "when": "most active 20:00–00:00 UTC · quietest 00:00–04:00 UTC",
    }
    # A day at least, even on the day of enlisting.
    assert facts(File("A", 1, 0, totals(h1=3)))["messages_per_day"] == 3.0
    assert facts(File("A", 1, 1, totals(h1=3)))["messages_per_day"] == 3.0


def test_assessment_volume_and_fallback():
    busy = totals(h14=30)
    assert "high-volume output" in render(File("A", 1, 1, busy))
    assert "Subject exhibits high-volume output and" in render(File("A", 1, 1, totals(h14=25)))  # 25 a day
    quiet = totals(h14=1)
    assert "Subject exhibits low-volume output." in render(File("A", 1, 30, quiet))
    plain = totals(h14=5)
    assert "unremarkable, which is itself remarkable." in render(File("A", 1, 1, plain))


# Store


def test_enlist_record_and_forget(store):
    store.record(GUILD_ID, AGENT, DAY, Activity(1, 500))  # not enlisted: nothing kept
    assert store.dossier(GUILD_ID, AGENT, DAY).messages == 0
    assert store.enlist(GUILD_ID, AGENT, now=1000.0)
    assert not store.enlist(GUILD_ID, AGENT)
    assert store.enlisted_at(GUILD_ID, AGENT) == 1000.0
    assert store.agents(GUILD_ID) == {AGENT: 1000.0}
    store.record(GUILD_ID, AGENT, DAY, Activity(1, 500, scored=True, interest="pets"))
    store.record(GUILD_ID, AGENT, DAY, Activity(2, 501))
    store.record(GUILD_ID, AGENT, DAY + 1, Activity(2, 501, redacted=True))
    t = store.dossier(GUILD_ID, AGENT, DAY + 1)
    assert (t.messages, t.redactions, t.interests, t.channels[501]) == (3, 1, Counter(pets=1), 2)
    assert store.forget(GUILD_ID, AGENT)
    assert not store.forget(GUILD_ID, AGENT)
    assert store.enlisted_at(GUILD_ID, AGENT) is None
    # The days went with the file.
    assert store.db.execute("SELECT COUNT(*) FROM dossier_days").fetchone()[0] == 0


def test_window_and_pruning(store):
    store.enlist(GUILD_ID, AGENT)
    store.enlist(GUILD_ID, FRIEND)
    store.record(GUILD_ID, FRIEND, DAY, Activity(1, 500))
    store.record(GUILD_ID, AGENT, DAY, Activity(1, 500))
    store.record(GUILD_ID, AGENT, DAY + WINDOW_DAYS - 1, Activity(1, 500))
    # Only the last WINDOW_DAYS days count.
    assert store.dossier(GUILD_ID, AGENT, DAY + WINDOW_DAYS - 1).messages == 2
    assert store.dossier(GUILD_ID, AGENT, DAY + WINDOW_DAYS).messages == 1
    # Recording drops the author's own old days.
    store.record(GUILD_ID, AGENT, DAY + WINDOW_DAYS, Activity(1, 500))
    days = store.db.execute("SELECT user_id, day FROM dossier_days ORDER BY user_id, day").fetchall()
    assert [tuple(d) for d in days] == [(AGENT, DAY + WINDOW_DAYS - 1), (AGENT, DAY + WINDOW_DAYS), (FRIEND, DAY)]
    assert store.prune_dossiers(DAY + WINDOW_DAYS) == 1
    assert store.dossier(GUILD_ID, FRIEND, DAY).messages == 0


def test_top_tally(store):
    store.ensure_guild(GUILD_ID)
    assert store.top_tally(GUILD_ID, AGENT) is None
    js = store.tally(GUILD_ID, "js")
    store.count(js, AGENT)
    store.count(js, AGENT)
    assert store.top_tally(GUILD_ID, AGENT) == ("js", 2)


def test_dossier_tables_survive_reopening(tmp_path):
    path = tmp_path / "ciabot.db"
    s = Store(path)
    s.enlist(GUILD_ID, AGENT, now=5.0)
    s.record(GUILD_ID, AGENT, DAY, Activity(1, 500))
    s.close()
    s = Store(path)
    assert s.enlisted_at(GUILD_ID, AGENT) == 5.0
    assert s.dossier(GUILD_ID, AGENT, DAY).messages == 1
    s.close()


def test_settings_defaults_and_validation(store):
    s = store.guild(GUILD_ID)
    assert (s.dossiers_enabled, s.dossier_interests) == (False, [])
    store.update_guild(GUILD_ID, lambda s: s.dossier_interests.append("zelda"))
    with pytest.raises(ValueError, match="listed twice"):
        store.update_guild(GUILD_ID, lambda s: s.dossier_interests.append("Pets"))
    raw = store.guild(GUILD_ID).to_json()
    assert raw["dossier_interests"] == ["zelda"] and raw["dossiers_enabled"] is False
    assert GuildSettings.from_json(GUILD_ID, {**raw, "dossier_interests": "zelda"}).dossier_interests == []


def test_old_everything_exclusions_cover_dossiers():
    old = {"user": "5", "features": ["redaction", "tallies", "embeds", "reactions"]}
    some = {"role": "6", "features": ["tallies"]}
    s = GuildSettings.from_json(GUILD_ID, {"exclusions": [old, some]})
    assert [e.features for e in s.exclusions] == [frozenset(FEATURES), frozenset({"tallies"})]
    # Stored after dossiers existed: as stored.
    s = GuildSettings.from_json(GUILD_ID, {"exclusions": [old], "dossiers_enabled": False})
    assert "dossiers" not in s.exclusions[0].features


def test_settings_file_round_trip():
    s = GuildSettings(GUILD_ID, dossiers_enabled=True, dossier_interests=["zelda", "rust"])
    data = as_data(s, [])
    assert (data["dossiers_enabled"], data["dossier_interests"]) == (True, ["zelda", "rust"])
    loaded = load(read(b'format = 1\ndossiers_enabled = true\ndossier_interests = [" zelda "]\n'), GuildSettings(1))
    assert (loaded.settings.dossiers_enabled, loaded.settings.dossier_interests) == (True, ["zelda"])


def test_migration_from_schema_2(tmp_path):
    path = tmp_path / "old.db"
    s = Store(path)
    s.close()
    db = sqlite3.connect(path)
    db.executescript(
        "DROP TABLE sync_seen; DROP TABLE sync_versions; DROP TABLE sync_cursor; DROP TABLE raads_scores; "
        "DROP TABLE dossier_days; DROP TABLE dossier_agents; PRAGMA user_version = 2;"
    )
    db.close()
    s = Store(path)
    assert s.db.execute("PRAGMA user_version").fetchone()[0] == len(MIGRATIONS)
    assert s.enlist(GUILD_ID, AGENT)
    s.close()


# The bot


@pytest.fixture
def bot(tmp_path, store):
    b = CiaBot(make_config(tmp_path), store)
    b._connection.user = discord.Object(id=999)

    def change(s):
        s.dossiers_enabled = True
        s.random_chance = 0

    store.update_guild(GUILD_ID, change)
    return b


SENT = datetime(2026, 12, 11, 3, 15, tzinfo=UTC)
SENT_DAY = int(SENT.timestamp() // 86400)


def message(content="hello there", **extra):
    return make_message(content, author_id=AGENT, created_at=SENT, **extra)


def test_records_only_enlisted_people(bot, store):
    run(bot.on_message(message()))
    assert store.dossier(GUILD_ID, AGENT, SENT_DAY).messages == 0
    store.enlist(GUILD_ID, AGENT)
    run(bot.on_message(message()))
    t = store.dossier(GUILD_ID, AGENT, SENT_DAY)
    assert (t.messages, t.hours[3], t.channels[500], t.scored) == (1, 1, 1, 0)


def test_not_recorded_when_off_excluded_or_bypassed(bot, store):
    store.enlist(GUILD_ID, AGENT)
    run(bot.on_message(message(">>secret plans")))
    store.update_guild(GUILD_ID, lambda s: s.exclusions.append(Exclusion("user", AGENT, frozenset({"dossiers"}))))
    run(bot.on_message(message()))
    store.update_guild(GUILD_ID, lambda s: (s.exclusions.clear(), setattr(s, "dossiers_enabled", False)))
    run(bot.on_message(message()))
    assert store.dossier(GUILD_ID, AGENT, SENT_DAY).messages == 0


def test_records_interest_reply_thread_and_redaction(bot, store):
    from ciabot.matching import Term

    bot.topics, bot.topics_state = Topics(fake_embed), "ready"
    store.enlist(GUILD_ID, AGENT)

    def change(s):
        s.triggers = [Term("secret")]
        s.base_chance = s.max_chance = 1.0

    store.update_guild(GUILD_ID, change)
    replied = MagicMock(spec=discord.Message)
    replied.author.id, replied.webhook_id = FRIEND, None
    reference = discord.MessageReference(message_id=42, channel_id=500, guild_id=GUILD_ID)
    reference.resolved = replied
    thread = make_thread(make_channel(500), thread_id=600)
    run(bot.on_message(message("my cats and dogs", type=discord.MessageType.reply, reference=reference)))
    run(bot.on_message(message("the secret pizza dinner", channel=thread)))
    t = store.dossier(GUILD_ID, AGENT, SENT_DAY)
    assert (t.messages, t.scored, t.redactions) == (2, 2, 1)
    assert t.interests["pets"] == 1 and sum(t.interests.values()) == 2
    assert t.replies == Counter({FRIEND: 1})
    assert t.channels == Counter({500: 2})  # the thread counts toward its channel


def test_replying_to_yourself_is_not_an_associate(bot, store):
    store.enlist(GUILD_ID, AGENT)
    replied = MagicMock(spec=discord.Message)
    replied.author.id, replied.webhook_id = AGENT, None
    reference = discord.MessageReference(message_id=42, channel_id=500, guild_id=GUILD_ID)
    reference.resolved = replied
    run(bot.on_message(message(type=discord.MessageType.reply, reference=reference)))
    assert store.dossier(GUILD_ID, AGENT, SENT_DAY).replies == Counter()


def test_old_days_pruned_hourly_in_every_server(bot, store, monkeypatch):
    store.enlist(GUILD_ID, FRIEND)
    store.enlist(GUILD_ID + 1, FRIEND)
    store.record(GUILD_ID, FRIEND, SENT_DAY - WINDOW_DAYS, Activity(1, 500))
    store.record(GUILD_ID + 1, FRIEND, SENT_DAY - WINDOW_DAYS, Activity(1, 500))
    store.record(GUILD_ID, FRIEND, SENT_DAY, Activity(1, 500))
    store.update_guild(GUILD_ID, lambda s: setattr(s, "dossiers_enabled", False))
    monkeypatch.setattr("ciabot.bot.time.time", lambda: SENT.timestamp())
    sleeps = []

    async def sleep(seconds):
        sleeps.append(seconds)
        raise asyncio.CancelledError

    monkeypatch.setattr("ciabot.bot.asyncio.sleep", sleep)
    with pytest.raises(asyncio.CancelledError):
        run(bot.prune_dossiers_hourly())
    assert sleeps == [3600]
    days = store.db.execute("SELECT guild_id, day FROM dossier_days").fetchall()
    assert [tuple(d) for d in days] == [(GUILD_ID, SENT_DAY)]


def test_prune_failure_is_logged(bot, store, monkeypatch, caplog):
    def broken(day):
        raise sqlite3.OperationalError("disk I/O error")

    monkeypatch.setattr(store, "prune_dossiers", broken)
    bot.prune_dossiers()
    assert "Could not delete old dossier days" in caplog.text


# Commands


def person(user_id, name="Agent Smith", roles=()):
    return SimpleNamespace(
        id=user_id, display_name=name, mention=f"<@{user_id}>", roles=[SimpleNamespace(id=r) for r in roles]
    )


def ask(tree, path, *args, user=AGENT, roles=(), **kwargs):
    interaction = SimpleNamespace(
        user=person(user, roles=roles),
        guild_id=GUILD_ID,
        channel_id=500,
        permissions=discord.Permissions(),
        response=SimpleNamespace(send_message=AsyncMock(), is_done=lambda: False),
        command=None,
    )
    try:
        run(command(tree, path).callback(interaction, *args, **kwargs))
    except UserError as e:
        return f"ERROR: {e}", {}
    sent = interaction.response.send_message.call_args
    return sent.args[0], sent.kwargs


def test_enlist_view_and_forget(bot, store):
    tree = bot.tree
    store.update_guild(GUILD_ID, lambda s: setattr(s, "dossiers_enabled", False))
    assert "Dossiers are off" in ask(tree, "cia dossier enlist")[0]
    assert "Dossiers: off, 0 enlisted" in ask(tree, "cia status")[0]
    store.update_guild(GUILD_ID, lambda s: setattr(s, "dossiers_enabled", True))
    text, kwargs = ask(tree, "cia dossier enlist")
    assert text.startswith("You're enlisted.") and "No message text is kept" in text
    assert kwargs["ephemeral"] is True
    assert "already enlisted" in ask(tree, "cia dossier enlist")[0]
    assert "Dossiers: on, 1 enlisted" in ask(tree, "cia status")[0]

    text, kwargs = ask(tree, "cia dossier view")
    assert text.startswith("**FILE #5678 — AGENT SMITH** · Clearance: PROVISIONAL")
    assert kwargs["ephemeral"] is True
    run(bot.on_message(make_message("hi all", author_id=AGENT)))
    text, kwargs = ask(tree, "cia dossier view", person(AGENT), share=True, user=FRIEND)
    assert "• Activity: 1 message in 90 days" in text
    assert "• Interests: not assessed (the topic model is off)" in text
    assert kwargs["ephemeral"] is False
    assert kwargs["allowed_mentions"].users is False

    assert ask(tree, "cia dossier view", user=FRIEND)[0].startswith("ERROR: You don't have a file.")
    assert "has no file" in ask(tree, "cia dossier view", person(FRIEND), user=AGENT)[0]
    assert ask(tree, "cia dossier forget")[0].startswith("Your file is deleted")
    assert "Nothing to delete" in ask(tree, "cia dossier forget")[0]
    assert store.enlisted_at(GUILD_ID, AGENT) is None


def test_forget_works_with_dossiers_off(bot, store):
    store.enlist(GUILD_ID, AGENT)
    store.update_guild(GUILD_ID, lambda s: setattr(s, "dossiers_enabled", False))
    assert "Dossiers are off" in ask(bot.tree, "cia dossier view")[0]
    assert ask(bot.tree, "cia dossier forget")[0].startswith("Your file is deleted")


def test_excluded_people_cannot_enlist_or_be_viewed(bot, store):
    store.update_guild(GUILD_ID, lambda s: s.exclusions.append(Exclusion("role", 55, frozenset({"dossiers"}))))
    assert "left you out of dossiers" in ask(bot.tree, "cia dossier enlist", roles=[55])[0]
    store.enlist(GUILD_ID, FRIEND)
    assert "has no file" in ask(bot.tree, "cia dossier view", person(FRIEND, roles=[55]))[0]
    assert ask(bot.tree, "cia dossier view", person(FRIEND))[0].startswith("**FILE #5678")


def test_view_leaves_out_tallies_when_excluded(bot, store):
    store.enlist(GUILD_ID, AGENT)
    js = store.tally(GUILD_ID, "js")
    store.count(js, AGENT, now=time.time())
    run(bot.on_message(make_message("hi all", author_id=AGENT)))
    assert "top tally: js (1)" in ask(bot.tree, "cia dossier view")[0]
    store.update_guild(GUILD_ID, lambda s: s.exclusions.append(Exclusion("user", AGENT, frozenset({"tallies"}))))
    assert "top tally" not in ask(bot.tree, "cia dossier view")[0]


def test_view_counts_only_the_window(bot, store):
    store.enlist(GUILD_ID, AGENT, now=time.time() - 100 * 86400)
    today = int(time.time() // 86400)
    store.record(GUILD_ID, AGENT, today - WINDOW_DAYS, Activity(1, 500))
    store.record(GUILD_ID, AGENT, today, Activity(1, 500))
    text = ask(bot.tree, "cia dossier view")[0]
    assert "Clearance: COMPARTMENTED" in text and "• Activity: 1 message in" in text


def test_set_and_interest_commands(bot, store):
    tree = bot.tree
    assert ask(tree, "cia-admin set", dossiers=False)[0] == "Dossiers: on → off"
    assert ask(tree, "cia-admin dossiers add-interest", "Zelda ")[0].startswith("Added the interest `Zelda`.")
    assert "already an interest" in ask(tree, "cia-admin dossiers add-interest", "zelda")[0]
    assert "already an interest" in ask(tree, "cia-admin dossiers add-interest", "Pets")[0]
    assert store.guild(GUILD_ID).dossier_interests == ["Zelda"]
    assert "This server's own: Zelda." in ask(tree, "cia-admin dossiers interests")[0]
    assert "is built in" in ask(tree, "cia-admin dossiers remove-interest", "pets")[0]
    assert "isn't one of this server's" in ask(tree, "cia-admin dossiers remove-interest", "rust")[0]
    removed = ask(tree, "cia-admin dossiers remove-interest", "zelda")[0]
    assert removed == "Removed the interest `Zelda`. Files stop showing it."
    assert "This server's own: none." in ask(tree, "cia-admin dossiers interests")[0]
    for n in range(20):
        ask(tree, "cia-admin dossiers add-interest", f"i{n}")
    assert "at most 20 interests" in ask(tree, "cia-admin dossiers add-interest", "one more")[0]


def test_exclude_dossiers_feature(bot, store):
    text = ask(bot.tree, "cia-admin exclude add", SimpleNamespace(id=FRIEND), "dossiers")[0]
    assert text == f"<@{FRIEND}> is now left out of dossiers."
    assert ask(bot.tree, "cia-admin exclude add", SimpleNamespace(id=AGENT))[0].endswith("left out of everything.")
    assert store.guild(GUILD_ID).exclusions[1].features == frozenset(FEATURES)


def test_interest_scores_skip_short_messages(bot, store):
    bot.topics = Topics(fake_embed)
    store.enlist(GUILD_ID, AGENT)
    run(bot.on_message(message("cats")))
    t = store.dossier(GUILD_ID, AGENT, SENT_DAY)
    assert (t.messages, t.scored) == (1, 0)


def test_message_time_decides_the_day(bot, store):
    store.enlist(GUILD_ID, AGENT)
    run(bot.on_message(make_message("hi all", author_id=AGENT, created_at=SENT - timedelta(days=1))))
    assert store.dossier(GUILD_ID, AGENT, SENT_DAY - 1).messages == 1
    assert store.db.execute("SELECT day FROM dossier_days").fetchone()[0] == SENT_DAY - 1


def test_export_stays_portable():
    from ciabot.settings_file import dump

    plain = dump(GuildSettings(GUILD_ID, exclusions=[Exclusion("user", 5, frozenset(FEATURES))]), [])
    # Every dossier key, off and empty too (spec 2.3): left out, an import would keep the other bot's.
    for line in (
        "dossiers_enabled = false",
        "dossier_interests = []",
        "dossier_examples = []",
        "dossier_reactions = []",
        "dossier_channels = []",
    ):
        assert line in plain
    off = load(read(plain.encode()), GuildSettings(1, dossiers_enabled=True, dossier_interests=["zelda"]))
    assert not off.settings.dossiers_enabled and off.settings.dossier_interests == []
    assert "exclusions = [\n    { user = 5 },\n]" in plain or "exclusions = [{ user = 5 }]" in plain
    some = Exclusion("role", 6, frozenset({"tallies", "dossiers"}))
    s = GuildSettings(GUILD_ID, dossiers_enabled=True, dossier_interests=["zelda"], exclusions=[some])
    text = dump(s, [])
    assert "dossiers_enabled = true" in text and 'dossier_interests = [\n    "zelda",\n]' in text
    loaded = load(read(text.encode()), GuildSettings(1))
    assert loaded.settings.exclusions == [some] and loaded.settings.dossier_interests == ["zelda"]
    # Read back, an exclusion without features covers everything.
    again = load(read(plain.encode()), GuildSettings(1))
    assert again.settings.exclusions[0].features == frozenset(FEATURES)


# Interest examples, reactions and the channels dossiers record in (spec 2.2, 10.2, 10.3, 10.5)


def channel_option(channel_id):
    return SimpleNamespace(id=channel_id, mention=f"<#{channel_id}>")


def test_examples_reaction_and_channel_commands(bot, store):
    tree = bot.tree
    added = ask(tree, "cia-admin dossiers add-interest", "Zelda", examples="hyrule,  link and ganon , hyrule,")[0]
    assert added.endswith("compared with its examples: hyrule, link and ganon.")
    assert store.guild(GUILD_ID).dossier_examples == {"Zelda": ["hyrule", "link and ganon"]}
    assert "at most 8 examples" in ask(tree, "cia-admin dossiers examples", "zelda", ",".join("abcdefghi"))[0]
    assert "couldn't find any examples" in ask(tree, "cia-admin dossiers examples", "zelda", " , ")[0]
    assert "is built in" in ask(tree, "cia-admin dossiers examples", "pets", "cats")[0]
    assert "isn't one of this server's" in ask(tree, "cia-admin dossiers examples", "rust", "crabs")[0]
    assert ask(tree, "cia-admin dossiers examples", "zelda", "triforce")[0].endswith("for `Zelda`: triforce.")
    assert ask(tree, "cia-admin dossiers examples", "ZELDA")[0] == "Messages are now compared with `Zelda`'s name."
    assert store.guild(GUILD_ID).dossier_examples == {}

    assert "now get 🐾" in ask(tree, "cia-admin dossiers reaction", "Pets", "🐾")[0]
    assert "now get 🇿" in ask(tree, "cia-admin dossiers reaction", "zelda", "zel")[0]
    assert "isn't one of this server's" in ask(tree, "cia-admin dossiers reaction", "rust", "🦀")[0]
    assert "must be one emoji" in ask(tree, "cia-admin dossiers reaction", "pets", "two words")[0]
    assert store.guild(GUILD_ID).dossier_reactions == {"pets": "🐾", "Zelda": "🇿🇪🇱"}
    listed = ask(tree, "cia-admin dossiers interests")[0]
    assert "pets 🐾" in listed and "This server's own: Zelda 🇿🇪🇱." in listed
    assert "no longer get a reaction" in ask(tree, "cia-admin dossiers reaction", "pets")[0]
    assert "has no reaction" in ask(tree, "cia-admin dossiers reaction", "pets")[0]
    ask(tree, "cia-admin dossiers examples", "zelda", "triforce")
    ask(tree, "cia-admin dossiers remove-interest", "zelda")
    s = store.guild(GUILD_ID)
    assert (s.dossier_examples, s.dossier_reactions) == ({}, {})

    assert ask(tree, "cia-admin dossiers channels")[0] == "Dossiers record in every channel."
    assert ask(tree, "cia-admin dossiers add-channel", channel_option(700))[0] == "Dossiers record only in <#700>."
    assert (
        ask(tree, "cia-admin dossiers add-channel", channel_option(500))[0] == "Dossiers record only in <#500>, <#700>."
    )
    assert "already record in <#500>" in ask(tree, "cia-admin dossiers add-channel", channel_option(500))[0]
    assert "isn't listed" in ask(tree, "cia-admin dossiers remove-channel", channel_option(900))[0]
    ask(tree, "cia-admin dossiers remove-channel", channel_option(700))
    assert ask(tree, "cia-admin dossiers remove-channel", channel_option(500))[0] == "Dossiers record in every channel."


def test_records_only_in_the_dossier_channels(bot, store):
    store.enlist(GUILD_ID, AGENT)
    store.update_guild(GUILD_ID, lambda s: s.dossier_channels.add(700))
    run(bot.on_message(message()))
    assert store.dossier(GUILD_ID, AGENT, SENT_DAY).messages == 0
    listed = make_channel(700)
    run(bot.on_message(message(channel=listed)))
    run(bot.on_message(message(channel=make_thread(listed, thread_id=701))))
    t = store.dossier(GUILD_ID, AGENT, SENT_DAY)
    assert t.messages == 2 and t.channels == Counter({700: 2})


class ExampleTopics:
    """Scores 1 for the topics that have one of the message's words as an example, else 0."""

    def __init__(self):
        self.asked = []

    def scores(self, text, topics):
        self.asked.append(topics)
        words = set(text.split())
        return [1.0 if words & set(examples) else 0.0 for examples in topics]


def test_own_examples_are_scored_and_the_interest_reacts(bot, store):
    bot.topics = ExampleTopics()
    store.enlist(GUILD_ID, AGENT)

    def change(s):
        s.dossier_interests = ["Zelda", "Rust"]
        s.dossier_examples = {"Zelda": ["hyrule", "ganon"]}
        s.dossier_reactions = {"Zelda": "🗡️", "pets": "🇵🇪🇹"}

    store.update_guild(GUILD_ID, change)
    m = message("to hyrule again")
    run(bot.on_message(m))
    assert bot.topics.asked[-1][-2:] == [("hyrule", "ganon"), ("Rust",)]
    assert store.dossier(GUILD_ID, AGENT, SENT_DAY).interests == Counter({"Zelda": 1})
    m.add_reaction.assert_awaited_once_with("🗡️")
    # An interest without a reaction, and someone who didn't enlist, get none.
    m = message("some Rust today")
    run(bot.on_message(m))
    m.add_reaction.assert_not_awaited()
    m = make_message("to hyrule", author_id=FRIEND, created_at=SENT)
    run(bot.on_message(m))
    m.add_reaction.assert_not_awaited()


def test_a_spelled_interest_reaction_gives_way_to_another_spelled_word(bot, store):
    bot.topics = ExampleTopics()
    store.enlist(GUILD_ID, AGENT)
    store.update_guild(GUILD_ID, lambda s: s.dossier_reactions.update({"pets": "🇵🇪🇹"}))
    m = message("cats and dogs")
    run(bot.on_message(m))
    assert [c.args[0] for c in m.add_reaction.await_args_list] == ["🇵", "🇪", "🇹"]
    # The js tally reacts with a spelled word too: then the interest's is left out.
    m = message("cats and dogs love js")
    run(bot.on_message(m))
    assert "🇵" not in [c.args[0] for c in m.add_reaction.await_args_list]
