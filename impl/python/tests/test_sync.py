"""Sync with other bots in a shared server (spec 13): what a bot sends, and the bot's side of it.
spec/cases/sync.json covers applying sync messages (test_spec_cases.py)."""

import json
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import discord
import pytest

from ciabot import data_file, sync
from ciabot.bot import CiaBot
from ciabot.commands import UserError
from ciabot.config import Config, ConfigError
from ciabot.dossiers import Activity
from ciabot.store import FOREVER, Store
from ciabot.sync import Sync, SyncError, first_id_at, message_time

from .conftest import GUILD_ID, make_config, make_interaction, make_message, run
from .test_commands import command

NOW = 1765000000.0
TODAY = int(NOW // 86400)
SELF, PEER, STRANGER = 900, 901, 909
A, B = 123456789012345678, 223456789012345678


def message_id(t, n=0):
    return first_id_at(t) + n


class Wire:
    """Stands in for the sync channel: what each bot sends, in order, with Discord-like IDs."""

    def __init__(self):
        self.sent: list[tuple[int, int, str, bytes]] = []
        self.fail = 0
        self.author = SELF

    def sender(self, author):
        async def send(text, body):
            if self.fail:
                self.fail -= 1
                raise OSError("Discord is down")
            self.sent.append((message_id(NOW, len(self.sent)), author, text, body))

        return send

    def events(self, i=-1):
        return json.loads(self.sent[i][3])["events"]


@pytest.fixture
def wire():
    return Wire()


@pytest.fixture
def synced(store, wire):
    store.ensure_guild(GUILD_ID)
    return Sync(store, GUILD_ID, SELF, (PEER,), wire.sender(SELF))


def flush(s):
    return run(s.flush(NOW))


def test_message_ids_and_times():
    assert message_time(message_id(NOW)) == NOW
    assert message_time(message_id(NOW, 5)) == NOW
    assert first_id_at(0) == 0


def test_counted_and_recorded_messages_go_out_first(store, synced, wire):
    store.update_guild(GUILD_ID, lambda s: setattr(s, "bypass_prefix", "!!"))
    store.count(store.tally(GUILD_ID, "js"), A, now=NOW - 5, message_id=555)
    store.enlist(GUILD_ID, A, now=NOW - 60)
    store.record(GUILD_ID, A, TODAY, Activity(5, 500), message_id=556)
    store.count(store.tally(GUILD_ID, "js"), A, now=NOW - 5)  # no ID: not from a message
    assert flush(synced)
    assert len(wire.sent) == 1
    text = wire.sent[0][2]
    assert text == "CIABot sync: 4 changes"
    events = wire.events()
    assert [e["type"] for e in events] == ["count", "record", "settings", "dossier"]
    assert events[0] == {"type": "count", "tally": "js", "user": str(A), "message": "555", "at": NOW - 5}
    assert events[1]["user"] == str(A) and events[1]["message"] == "556" and events[1]["day"] == TODAY
    assert events[1]["totals"]["messages"] == 1 and events[1]["totals"]["channels"] == {"500": 1}
    assert 'bypass_prefix = "!!"' in events[2]["file"]
    assert events[3] == {"type": "dossier", "user": str(A), "enlisted": NOW - 60}
    assert json.loads(wire.sent[0][3])["server"] == str(GUILD_ID)
    assert not synced.pending


def test_each_thing_goes_out_once_with_its_latest_value(store, synced, wire):
    store.set_raads(GUILD_ID, A, 10)
    store.set_raads(GUILD_ID, A, 20)
    store.set_raads(GUILD_ID, B, 5)
    store.forget_raads(GUILD_ID, B)
    store.update_guild(GUILD_ID, lambda s: setattr(s, "paused_until", FOREVER))
    store.reset_tally(GUILD_ID, "js")
    store.enlist(GUILD_ID, B, now=NOW)
    store.forget(GUILD_ID, B)
    flush(synced)
    assert wire.events() == [
        {"type": "raads", "user": str(A), "score": 20},
        {"type": "raads", "user": str(B), "score": None},
        {"type": "pause", "pause": "forever"},
        {"type": "counts", "tally": "js", "counts": []},
        {"type": "dossier", "user": str(B), "enlisted": None},
    ]


def test_a_pause_change_alone_sends_no_settings(store, synced, wire):
    store.update_guild(GUILD_ID, lambda s: setattr(s, "paused_until", NOW + 3600))
    flush(synced)
    assert wire.events() == [{"type": "pause", "pause": NOW + 3600}]


def test_tally_changes_send_the_settings(store, synced, wire):
    tally = store.tally(GUILD_ID, "js")
    tally.header = "Biggest fans"
    store.save_tally(tally)
    flush(synced)
    assert [e["type"] for e in wire.events()] == ["settings"]
    assert 'header = "Biggest fans"' in wire.events()[0]["file"]
    store.delete_tally(GUILD_ID, "js")
    flush(synced)
    assert "js" not in wire.events()[0]["file"]


def test_data_imports_send_everything_they_change(store, synced, wire):
    raw = {
        "ciabot_data": 1,
        "pause": "forever",
        "tallies": [
            {"name": "js", "counts": [{"user": str(A), "count": 2, "last": NOW - 9}]},
            {"name": "x", "counts": []},
        ],
        "dossiers": [{"user": str(B), "enlisted": NOW - 86400, "days": [{"day": TODAY, "totals": {"messages": 3}}]}],
        "raads": [{"user": str(A), "score": 99}],
    }
    data_file.apply(store, GUILD_ID, data_file.load(json.dumps(raw).encode(), today=TODAY))
    flush(synced)
    events = wire.events()
    assert [e["type"] for e in events] == ["pause", "counts", "dossier", "raads"]
    assert events[1]["counts"] == [{"user": str(A), "count": 2, "last": NOW - 9}]
    assert events[2]["days"][0]["day"] == TODAY and events[2]["days"][0]["totals"]["messages"] == 3


def test_other_servers_and_applied_changes_send_nothing(store, synced, wire):
    store.set_raads(GUILD_ID + 1, A, 5)
    with store.quietly():
        store.set_raads(GUILD_ID, A, 5)
    assert not synced.pending
    assert flush(synced) and wire.sent == []


def test_a_failed_send_is_tried_again_in_order(store, synced, wire):
    store.set_raads(GUILD_ID, A, 1)
    wire.fail = 1
    assert not flush(synced)
    assert synced.pending and wire.sent == []
    store.set_raads(GUILD_ID, A, 2)
    assert flush(synced)
    assert [e["score"] for i in range(2) for e in wire.events(i)] == [1, 2]


def test_long_batches_are_split(store, synced, wire):
    for i in range(sync.MAX_EVENTS + 1):
        store.count(store.tally(GUILD_ID, "js"), A, now=NOW, message_id=1000 + i)
    flush(synced)
    assert [len(wire.events(i)) for i in range(2)] == [sync.MAX_EVENTS, 1]


def test_two_bots_end_up_alike(tmp_path, wire):
    """Each bot applies every sync message, its own included, in the order Discord has them."""
    stores = [Store(tmp_path / f"{n}.db") for n in ("mine", "theirs")]
    bots = []
    for me, other, s in ((SELF, PEER, stores[0]), (PEER, SELF, stores[1])):
        s.ensure_guild(GUILD_ID)
        bots.append(Sync(s, GUILD_ID, me, (other,), wire.sender(me)))
    mine, theirs = stores
    mine.set_raads(GUILD_ID, A, 10)
    theirs.set_raads(GUILD_ID, A, 20)  # at the same time: whichever goes out last wins everywhere
    mine.count(mine.tally(GUILD_ID, "js"), B, now=NOW - 3, message_id=message_id(NOW - 3))
    theirs.count(theirs.tally(GUILD_ID, "js"), B, now=NOW - 3, message_id=message_id(NOW - 3))  # the same message
    theirs.update_guild(GUILD_ID, lambda s: setattr(s, "bypass_prefix", "##"))
    for bot in bots:
        flush(bot)
    for bot in bots:
        for sent_id, author, _, body in wire.sent:
            if bot.accepts(author):
                bot.apply(sent_id, bot.read(body), NOW)
    for s in stores:
        assert s.raads(GUILD_ID, A) == 20
        assert s.leaderboard(GUILD_ID, "js") == [(B, 1)]
        assert s.guild(GUILD_ID).bypass_prefix == "##"
    assert not any(bot.pending for bot in bots)
    for s in stores:
        s.close()


def test_a_message_is_applied_once(store, synced):
    payload = {"ciabot_sync": 1, "server": str(GUILD_ID), "events": [{"type": "raads", "user": str(A), "score": 5}]}
    synced.apply(message_id(NOW), payload, NOW)
    store.set_raads(GUILD_ID, A, 7)
    synced.apply(message_id(NOW), payload, NOW)
    assert store.raads(GUILD_ID, A) == 7
    assert store.sync_cursor(GUILD_ID) == message_id(NOW)


def test_push_sends_waiting_changes_then_the_state(store, synced, wire):
    store.set_raads(GUILD_ID, A, 30)
    store.enlist(GUILD_ID, B, now=NOW)
    run(synced.push(NOW))
    assert [len(wire.events(i)) for i in range(2)] == [2, 1]
    state = wire.events(-1)[0]
    assert state["type"] == "state" and wire.sent[-1][2] == "CIABot sync: everything"
    assert "[[tallies]]" in state["settings"]
    assert state["data"]["raads"] == [{"user": str(A), "score": 30}]
    assert [d["user"] for d in state["data"]["dossiers"]] == [str(B)]


def test_push_refuses_what_it_cannot_send(store, synced, wire, monkeypatch):
    wire.fail = 5
    with pytest.raises(SyncError, match="can't be written"):
        run(synced.push(NOW))
    monkeypatch.setattr(data_file, "MAX_DATA_SIZE", 10)
    with pytest.raises(SyncError, match="over"):
        synced.push_payload(NOW)


def test_old_remembered_messages_are_forgotten(store):
    store.remember(GUILD_ID, "count", "js", message_id(NOW - 20 * 86400))
    store.remember(GUILD_ID, "count", "js", message_id(NOW))
    assert store.forget_seen(first_id_at(NOW - 15 * 86400)) == 1
    assert store.seen(GUILD_ID, "count", "js", message_id(NOW))


# Configuration (spec 2.1)


@pytest.fixture
def env(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "token")
    for name in ("CIABOT_SYNC_CHANNEL", "CIABOT_SYNC_PEERS", "CIABOT_SYNC_ACT", "CIABOT_DB"):
        monkeypatch.delenv(name, raising=False)
    return monkeypatch


def test_sync_is_off_without_both(env):
    config = Config.from_env()
    assert (config.sync_channel_id, config.sync_peers) == (None, ())


def test_sync_config(env):
    env.setenv("CIABOT_SYNC_CHANNEL", " 42 ")
    env.setenv("CIABOT_SYNC_PEERS", "901, 902 ,903")
    config = Config.from_env()
    assert (config.sync_channel_id, config.sync_peers) == (42, (901, 902, 903))


@pytest.mark.parametrize(
    ("raw", "act"), [(None, True), ("", True), (" TRUE ", True), ("false", False), ("False", False)]
)
def test_sync_act(env, raw, act):
    if raw is not None:
        env.setenv("CIABOT_SYNC_ACT", raw)
    assert Config.from_env().sync_act is act


@pytest.mark.parametrize("raw", ["no", "0", "off", "yes"])
def test_bad_sync_act_refuses_to_start(env, raw):
    env.setenv("CIABOT_SYNC_ACT", raw)
    with pytest.raises(ConfigError, match="CIABOT_SYNC_ACT must be true or false"):
        Config.from_env()


@pytest.mark.parametrize(
    ("channel", "peers", "error"),
    [
        ("42", "", "CIABOT_SYNC_PEERS must be too"),
        ("", "901", "CIABOT_SYNC_CHANNEL must be too"),
        ("0", "901", "must be a channel ID"),
        ("x", "901", "must be a number"),
        ("42", "901,,902", "isn't a user ID"),
        ("42", "901,abc", "isn't a user ID"),
        ("42", "0", "isn't a user ID"),
        ("42", ",".join(str(900 + i) for i in range(26)), "at most 25"),
    ],
)
def test_bad_sync_config_refuses_to_start(env, channel, peers, error):
    env.setenv("CIABOT_SYNC_CHANNEL", channel)
    env.setenv("CIABOT_SYNC_PEERS", peers)
    with pytest.raises(ConfigError, match=error):
        Config.from_env()


# The bot


SYNC_CHANNEL = 4242


def sync_channel(everyone=False, mine=None):
    guild = SimpleNamespace(id=GUILD_ID, default_role="everyone", me="me")
    channel = MagicMock(spec=discord.TextChannel)
    perms = {
        "everyone": discord.Permissions(view_channel=everyone),
        "me": mine
        or discord.Permissions(view_channel=True, send_messages=True, attach_files=True, read_message_history=True),
    }
    channel.id, channel.guild = SYNC_CHANNEL, guild
    channel.permissions_for = lambda who: perms[who]
    return channel


@pytest.fixture
def bot(tmp_path, store):
    b = CiaBot(make_config(tmp_path, sync_channel_id=SYNC_CHANNEL, sync_peers=(PEER,)), store)
    b._connection.user = discord.Object(id=SELF)
    return b


@pytest.mark.parametrize(
    ("channel", "problem"),
    [
        (None, "isn't a text channel"),
        (sync_channel(everyone=True), "@everyone can see it"),
        (sync_channel(mine=discord.Permissions(view_channel=True)), "missing send messages, attach files"),
    ],
)
def test_unusable_sync_channels(bot, monkeypatch, channel, problem):
    monkeypatch.setattr(bot, "get_channel", lambda channel_id: channel)
    found, why = bot.sync_problem(SYNC_CHANNEL)
    assert found is None and problem in why


def test_private_sync_channel(bot, monkeypatch):
    channel = sync_channel()
    monkeypatch.setattr(bot, "get_channel", lambda channel_id: channel)
    assert bot.sync_problem(SYNC_CHANNEL) == (channel, None)


def sync_message(author, events, *, server=GUILD_ID, filename="sync.json", t=NOW):
    body = json.dumps({"ciabot_sync": 1, "server": str(server), "events": events}).encode()
    attachment = SimpleNamespace(filename=filename, size=len(body), read=AsyncMock(return_value=body))
    return SimpleNamespace(
        id=message_id(t),
        author=SimpleNamespace(id=author, bot=True),
        channel=SimpleNamespace(id=SYNC_CHANNEL),
        attachments=[attachment],
    )


def test_sync_messages_are_applied_and_never_redacted(bot, store, wire):
    store.ensure_guild(GUILD_ID)
    bot.sync = Sync(store, GUILD_ID, SELF, (PEER,), wire.sender(SELF))
    raads = [{"type": "raads", "user": str(A), "score": 42}]
    run(bot.on_message(sync_message(STRANGER, raads)))
    run(bot.on_message(sync_message(PEER, raads, filename="other.json")))
    run(bot.on_message(sync_message(PEER, raads, server=GUILD_ID + 1)))
    assert store.raads(GUILD_ID, A) is None
    run(bot.on_message(sync_message(PEER, raads)))
    assert store.raads(GUILD_ID, A) == 42
    assert not bot.sync.pending


def test_start_sync_catches_up_then_sends(bot, store, wire, monkeypatch):
    channel = sync_channel()
    older = sync_message(PEER, [{"type": "raads", "user": str(A), "score": 1}], t=NOW - 60)
    newer = sync_message(PEER, [{"type": "raads", "user": str(B), "score": 2}], t=NOW - 30)
    asked = []

    async def history(limit=None, after=None, oldest_first=False):
        asked.append((limit, after and after.id))
        for m in [older, newer] if limit is None else [newer]:
            if after is None or m.id > after.id:
                yield m

    channel.history = history
    channel.send = AsyncMock()
    monkeypatch.setattr(bot, "get_channel", lambda channel_id: channel)
    store.ensure_guild(GUILD_ID)

    async def stop(seconds):
        raise RuntimeError("stop")

    monkeypatch.setattr("ciabot.bot.asyncio.sleep", stop)
    # The first time, nothing sent before is applied.
    with pytest.raises(RuntimeError, match="stop"):
        run(bot.start_sync(SYNC_CHANNEL))
    assert asked == [(1, None), (None, newer.id)]
    assert store.raads(GUILD_ID, B) is None and store.sync_cursor(GUILD_ID) == newer.id
    # Later, what came after the newest applied message is.
    store.db.execute("DELETE FROM sync_cursor")
    store.set_sync_cursor(GUILD_ID, older.id - 1)
    asked.clear()
    with pytest.raises(RuntimeError, match="stop"):
        run(bot.start_sync(SYNC_CHANNEL))
    assert (store.raads(GUILD_ID, A), store.raads(GUILD_ID, B)) == (1, 2)
    assert bot.sync is not None and bot.sync.guild_id == GUILD_ID


def test_start_sync_gives_up_on_a_bad_channel(bot, monkeypatch, caplog):
    monkeypatch.setattr(bot, "get_channel", lambda channel_id: sync_channel(everyone=True))
    run(bot.start_sync(SYNC_CHANNEL))
    assert bot.sync is None
    assert "@everyone can see it" in caplog.text


def push_interaction(guild_id=GUILD_ID):
    interaction = make_interaction(manage_messages=True, guild_id=guild_id)
    interaction.response.defer = AsyncMock()
    return interaction


def test_push_command(bot, store, wire):
    push = command(bot.tree, "cia-admin sync push")
    assert push.parameters == []
    interaction = push_interaction()
    with pytest.raises(UserError, match="Sync isn't set up for this server."):
        run(push.callback(interaction))
    store.ensure_guild(GUILD_ID)
    bot.sync = Sync(store, GUILD_ID, SELF, (PEER,), wire.sender(SELF))
    with pytest.raises(UserError, match="Sync isn't set up for this server."):
        run(push.callback(push_interaction(GUILD_ID + 1)))
    run(push.callback(interaction))
    text = interaction.response.send_message.call_args.args[0]
    assert text.startswith("Sent this bot's settings and data to the other bots.")
    assert wire.events()[0]["type"] == "state"
    wire.fail = 5
    with pytest.raises(UserError, match="Not sent: the sync channel can't be written to right now."):
        run(push.callback(push_interaction()))


def test_a_message_another_bot_counted_first_is_not_counted_again(store, synced):
    m = message_id(NOW - 2)
    payload = {
        "ciabot_sync": 1,
        "server": str(GUILD_ID),
        "events": [
            {"type": "count", "tally": "js", "user": str(A), "message": str(m), "at": NOW - 2},
            {"type": "record", "user": str(A), "message": str(m), "day": TODAY, "totals": {"messages": 1}},
        ],
    }
    store.enlist(GUILD_ID, A, now=NOW - 60)
    synced.apply(message_id(NOW), payload, NOW)
    assert not store.count(store.tally(GUILD_ID, "js"), A, now=NOW - 2, message_id=m)
    store.record(GUILD_ID, A, TODAY, Activity(5, 500), message_id=m)
    assert store.leaderboard(GUILD_ID, "js") == [(A, 1)]
    assert store.dossier(GUILD_ID, A, TODAY).messages == 1


# Acting (spec 13.6)


def acting_message(guild, n=0, **extra):
    """A chat message in the synced server, picked by the hash for whoever wins at index n."""
    return make_message("js", id=message_id(NOW, n), guild=guild, **extra)


def synced_guild(statuses):
    members = {user: SimpleNamespace(status=status) for user, status in statuses.items()}
    return SimpleNamespace(id=GUILD_ID, me=object(), premium_tier=0, get_member=members.get)


def test_sync_asks_for_presences_and_never_acting_shows_idle(tmp_path, store):
    plain = CiaBot(make_config(tmp_path), store)
    assert not plain.intents.presences and plain._connection._status is None
    synced = CiaBot(make_config(tmp_path, sync_channel_id=SYNC_CHANNEL, sync_peers=(PEER,)), store)
    assert synced.intents.presences and synced.intents.message_content
    assert synced._connection._status is None
    idle = CiaBot(make_config(tmp_path, sync_channel_id=SYNC_CHANNEL, sync_peers=(PEER,), sync_act=False), store)
    assert idle._connection._status == "idle"


def test_candidates(bot):
    guild = synced_guild({PEER: discord.Status.online})
    assert bot.candidates(guild) == [SELF, PEER]
    guild = synced_guild({PEER: discord.Status.idle})
    assert bot.candidates(guild) == [SELF]
    # Without the Presence Intent, every peer counts as offline.
    bot._connection._intents.presences = False
    assert bot.candidates(synced_guild({PEER: discord.Status.online})) == [SELF]


def test_only_the_picked_bot_acts_in_the_synced_server(bot, store, wire):
    store.ensure_guild(GUILD_ID)
    guild = synced_guild({PEER: discord.Status.online})
    mine = next(n for n in range(100) if sync.acting_bot(message_id(NOW, n), [SELF, PEER]) == SELF)
    theirs = next(n for n in range(100) if sync.acting_bot(message_id(NOW, n), [SELF, PEER]) == PEER)
    # Before sync runs, and in other servers, the bot acts on everything.
    assert bot.acts_on(acting_message(guild, theirs))
    bot.sync = Sync(store, GUILD_ID, SELF, (PEER,), wire.sender(SELF))
    assert bot.acts_on(acting_message(guild, mine))
    assert not bot.acts_on(acting_message(guild, theirs))
    assert bot.acts_on(acting_message(SimpleNamespace(id=GUILD_ID + 1), theirs))
    # The other bot's message is left alone: not counted, not reacted to.
    skipped = acting_message(guild, theirs)
    run(bot.on_message(skipped))
    skipped.add_reaction.assert_not_awaited()
    assert store.leaderboard(GUILD_ID, "js") == []
    taken = acting_message(guild, mine)
    run(bot.on_message(taken))
    assert store.leaderboard(GUILD_ID, "js") == [(100, 1)]
    flush(bot.sync)
    assert [e["type"] for e in wire.events()] == ["count"]


def test_a_never_acting_bot_acts_on_nothing(tmp_path, store, wire):
    config = make_config(tmp_path, sync_channel_id=SYNC_CHANNEL, sync_peers=(PEER,), sync_act=False)
    b = CiaBot(config, store)
    b._connection.user = discord.Object(id=SELF)
    store.ensure_guild(GUILD_ID)
    b.sync = Sync(store, GUILD_ID, SELF, (PEER,), wire.sender(SELF))
    for guild in (synced_guild({PEER: discord.Status.online}), synced_guild({})):
        assert not any(b.acts_on(acting_message(guild, n)) for n in range(20))


def test_find_peers_caches_them_with_their_status(bot, monkeypatch, caplog):
    guild = SimpleNamespace(id=GUILD_ID, query_members=AsyncMock(return_value=[]))
    monkeypatch.setattr(bot, "get_guild", lambda guild_id: guild)
    run(bot.find_peers(GUILD_ID))
    guild.query_members.assert_awaited_once_with(user_ids=[PEER], limit=1, presences=True, cache=True)
    assert "aren't in the synced server: 901" in caplog.text
    guild.query_members = AsyncMock(side_effect=TimeoutError())
    run(bot.find_peers(GUILD_ID))
    assert "Could not look up the other bots" in caplog.text
    # Without the Presence Intent there is nothing to look up.
    bot._connection._intents.presences = False
    guild.query_members = AsyncMock()
    run(bot.find_peers(GUILD_ID))
    guild.query_members.assert_not_awaited()


def test_a_refused_presence_intent_connects_without_it(bot, monkeypatch, caplog):
    tries = []

    async def connect(self, *, reconnect=True):
        tries.append(self.intents.presences)
        if len(tries) == 1:
            raise discord.PrivilegedIntentsRequired(None)

    monkeypatch.setattr(discord.Client, "connect", connect)
    run(bot.connect())
    assert tries == [True, False]
    assert "Discord refused the Presence Intent" in caplog.text
    # Refused again, it's the Message Content Intent: that stops the bot.
    tries.clear()
    with pytest.raises(discord.PrivilegedIntentsRequired):
        run(bot.connect())
    assert tries == [False]
