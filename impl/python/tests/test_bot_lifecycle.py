"""The bot's side of starting up and staying up: background work, slash command registration, the
heartbeat, pruning, announcements and the sync channel's wiring."""

import asyncio
import dataclasses
import json
import math
import random
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock, call

import discord
import pytest
from discord import app_commands

from ciabot.bot import SYNC_INTERVAL, CiaBot
from ciabot.deploy import HEARTBEAT_INTERVAL
from ciabot.sync import MAX_SIZE, REMEMBER_S, Sync, first_id_at

from .conftest import GUILD_ID, make_config, run
from .test_sync import NOW, PEER, SELF, SYNC_CHANNEL, Wire, sync_channel, sync_message

# A pause that ends long after the test runs; a pause over at sending time goes out as none.
UNTIL = 2**33


class Stop(Exception):
    """Ends a loop that would otherwise run forever."""


def test_construction(tmp_path, store):
    videos = SimpleNamespace()
    config = dataclasses.replace(make_config(tmp_path), topic_model="some-model")
    bot = CiaBot(config, store, videos=videos)
    # Nothing the bot posts pings anyone unless a call says otherwise.
    assert bot.allowed_mentions.to_dict() == {"parse": []}
    # Fake tracking tokens aren't predictable from the redaction draws.
    assert isinstance(bot.fake_rng, random.SystemRandom)
    assert bot.videos is videos


def test_setup_starts_the_background_work_and_registers_commands(tmp_path, store):
    config = dataclasses.replace(make_config(tmp_path), topic_model="some-model")
    bot = CiaBot(config, store, videos=SimpleNamespace())
    started = []

    def in_background(work):
        started.append(work.__qualname__)
        work.close()

    bot.in_background = in_background
    bot.add_deploy_commands = AsyncMock()
    bot.sync_commands = AsyncMock()
    run(bot.setup_hook())
    assert started == ["CiaBot.load_topics", "CiaBot.prune_dossiers_hourly", "CiaBot.check_ytdlp", "CiaBot.heartbeat"]
    bot.add_deploy_commands.assert_awaited_once()
    bot.sync_commands.assert_awaited_once()


def test_background_work_is_kept_until_it_finishes(tmp_path, store):
    # The event loop holds tasks weakly: one nobody keeps can vanish mid-way.
    bot = CiaBot(make_config(tmp_path), store)

    async def go():
        done = asyncio.Event()
        bot.in_background(done.wait())
        (task,) = bot._background
        assert isinstance(task, asyncio.Task)
        done.set()
        await task
        await asyncio.sleep(0)

    run(go())
    assert bot._background == set()


@pytest.mark.parametrize(
    ("ready", "closed", "latency", "beats"),
    [(True, False, 0.1, 1), (False, False, 0.1, 0), (True, True, 0.1, 0), (True, False, math.nan, 0)],
    ids=["connected", "not ready", "closed", "no heartbeat from Discord yet"],
)
def test_heartbeat_only_while_connected(tmp_path, store, monkeypatch, ready, closed, latency, beats):
    bot = CiaBot(make_config(tmp_path), store)
    bot.is_ready = lambda: ready
    bot.is_closed = lambda: closed
    bot.ws = SimpleNamespace(latency=latency)
    beat, slept = [], []
    monkeypatch.setattr("ciabot.bot.beat", lambda: beat.append(1))

    async def sleep(seconds):
        slept.append(seconds)
        raise Stop

    monkeypatch.setattr("ciabot.bot.asyncio.sleep", sleep)
    with pytest.raises(Stop):
        run(bot.heartbeat())
    assert (len(beat), slept) == (beats, [HEARTBEAT_INTERVAL])


def test_prune_forgets_old_synced_messages_and_dossier_days(tmp_path, store, monkeypatch):
    bot = CiaBot(make_config(tmp_path), store)
    calls = []
    bot.store = SimpleNamespace(
        forget_seen=lambda before: calls.append(("seen", before)),
        prune_dossiers=lambda today: calls.append(("days", today)) or 0,
    )
    monkeypatch.setattr("ciabot.bot.time.time", lambda: NOW)
    bot.prune_dossiers()
    later = (NOW // 86400 + 1) * 86400  # a day's first second
    bot.prune_dossiers(now=later)
    assert calls == [
        ("seen", first_id_at(NOW - REMEMBER_S - 86400)),
        ("days", int(NOW // 86400)),
        ("seen", first_id_at(later - REMEMBER_S - 86400)),
        ("days", int(later // 86400)),
    ]


def test_prune_logs_what_it_deleted_and_what_failed(tmp_path, store, caplog):
    caplog.set_level("INFO")
    bot = CiaBot(make_config(tmp_path), store)
    caplog.clear()
    bot.store = SimpleNamespace(forget_seen=lambda before: None, prune_dossiers=lambda today: 3)
    bot.prune_dossiers(now=NOW)
    bot.store.prune_dossiers = lambda today: 0
    bot.prune_dossiers(now=NOW)
    assert caplog.messages == ["Deleted 3 dossier days past the window"]

    caplog.clear()

    def fail(_):
        raise RuntimeError("disk")

    bot.store = SimpleNamespace(forget_seen=fail, prune_dossiers=fail)
    bot.prune_dossiers(now=NOW)
    assert caplog.messages == ["Could not forget old synced messages", "Could not delete old dossier days"]
    assert all(r.levelname == "ERROR" and r.exc_info for r in caplog.records)


def test_ready_sets_up_each_server_and_starts_sync_and_the_announcement_once(tmp_path, store, monkeypatch):
    config = make_config(tmp_path, sync_channel_id=SYNC_CHANNEL, sync_peers=(PEER,), announce_channel_id=77)
    bot = CiaBot(config, store)
    bot.store = MagicMock(wraps=store)
    monkeypatch.setattr(CiaBot, "guilds", property(lambda self: [discord.Object(id=1), discord.Object(id=2)]))
    monkeypatch.setattr("ciabot.bot.beat", lambda: None)
    done = []

    def recorder(name):
        async def work(arg):
            done.append((name, arg))

        return work

    bot.clear_stale_commands = lambda guild: done.append(("commands", guild.id))
    bot.start_sync, bot.find_peers = recorder("sync"), recorder("peers")
    bot.announce_build, bot.announce_rollback = recorder("build"), recorder("rollback")

    async def go():
        await bot.on_ready()
        await asyncio.gather(*bot._background)
        bot.sync = SimpleNamespace(guild_id=GUILD_ID)  # the sync channel checked out
        await bot.on_ready()  # after a reconnect that couldn't resume
        await asyncio.gather(*bot._background)

    run(go())
    assert done == [
        ("commands", 1),
        ("commands", 2),
        ("sync", SYNC_CHANNEL),
        ("build", 77),
        ("rollback", 77),
        ("commands", 1),
        ("commands", 2),
        ("peers", GUILD_ID),
    ]
    assert bot.store.ensure_guild.call_args_list == [call(1), call(2)] * 2


def test_joining_a_server_sets_it_up(tmp_path, store):
    bot = CiaBot(make_config(tmp_path), store)
    bot.store = MagicMock(wraps=store)
    checked = []
    bot.clear_stale_commands = checked.append
    guild = SimpleNamespace(id=3, name="Agency")
    run(bot.on_guild_join(guild))
    bot.store.ensure_guild.assert_called_once_with(3)
    assert checked == [guild]


def test_commands_go_to_the_configured_server(tmp_path, store):
    bot = CiaBot(make_config(tmp_path, guild_id=1111), store)
    bot.tree.sync = AsyncMock(return_value=[])
    run(bot.sync_commands())
    assert [c.kwargs for c in bot.tree.sync.await_args_list] == [{"guild": discord.Object(id=1111)}]
    assert bot.tree.get_commands(guild=discord.Object(id=1111))
    # The deploy command's server, when it's that one, isn't synced twice.
    bot.deploy_guild_id = 1111
    bot.tree.sync.reset_mock()
    run(bot.sync_commands())
    assert bot.tree.sync.await_count == 1


def test_the_deploy_command_gets_the_updater_and_the_owner_check(tmp_path, store, monkeypatch, caplog):
    bot = CiaBot(make_config(tmp_path, deploy_feed_id=700, deploy_feed_author=800), store)
    bot.updater = SimpleNamespace(available=True)
    bot.fetch_channel = AsyncMock(return_value=SimpleNamespace(guild=SimpleNamespace(id=4242)))
    is_owner = AsyncMock()
    monkeypatch.setattr("ciabot.bot.owner_check", AsyncMock(return_value=is_owner))
    made = []

    def deploy_commands(name, updater, owner):
        made.append((name, updater, owner))
        return app_commands.Group(name=f"{name}-deploy", description="d")

    monkeypatch.setattr("ciabot.bot.deploy_commands", deploy_commands)
    run(bot.add_deploy_commands())
    bot.fetch_channel.assert_awaited_once_with(700)
    assert made == [("cia", bot.updater, is_owner)]
    assert bot.deploy_guild_id == 4242
    # A feed channel outside any server (a DM channel has no guild): no command.
    other = CiaBot(make_config(tmp_path, deploy_feed_id=700, deploy_feed_author=800), store)
    other.updater = bot.updater
    other.fetch_channel = AsyncMock(return_value=SimpleNamespace())
    run(other.add_deploy_commands())
    assert other.deploy_guild_id is None and "isn't in a server" in caplog.text


def test_a_rollback_is_announced_in_the_channel_without_pings(tmp_path, store):
    bot = CiaBot(make_config(tmp_path), store)
    bot.updater = SimpleNamespace(state=lambda: {"last": {"id": "e1", "kind": "rolled_back", "message": "@everyone"}})
    channel = SimpleNamespace(send=AsyncMock())
    bot.get_partial_messageable = MagicMock(return_value=channel)
    run(bot.announce_rollback(123))
    bot.get_partial_messageable.assert_called_once_with(123)
    assert channel.send.await_args.kwargs["allowed_mentions"].to_dict() == {"parse": []}


def test_a_refused_presence_intent_keeps_reconnecting(tmp_path, store, monkeypatch):
    bot = CiaBot(make_config(tmp_path, sync_channel_id=SYNC_CHANNEL, sync_peers=(PEER,)), store)
    asked = []

    async def connect(self, *, reconnect=True):
        asked.append(reconnect)
        if len(asked) == 1:
            raise discord.PrivilegedIntentsRequired(None)

    monkeypatch.setattr(discord.Client, "connect", connect)
    run(bot.connect())
    assert asked == [True, True]


# The sync channel (spec 13)


@pytest.fixture
def syncing(tmp_path, store):
    bot = CiaBot(make_config(tmp_path, sync_channel_id=SYNC_CHANNEL, sync_peers=(PEER,)), store)
    bot._connection.user = discord.Object(id=SELF)
    return bot


def test_start_sync_reads_the_whole_history_oldest_first_then_sends_changes(syncing, store, monkeypatch):
    channel = sync_channel()
    asked = []

    async def history(limit=100, after=None, oldest_first=None):  # discord.py's defaults
        asked.append((limit, after and after.id, after is not None if oldest_first is None else oldest_first))
        return
        yield

    channel.history = history
    channel.send = AsyncMock()
    monkeypatch.setattr(syncing, "get_channel", lambda channel_id: channel if channel_id == SYNC_CHANNEL else None)
    guild = SimpleNamespace(id=GUILD_ID, query_members=AsyncMock(return_value=[SimpleNamespace(id=PEER)]))
    monkeypatch.setattr(syncing, "get_guild", lambda guild_id: guild if guild_id == GUILD_ID else None)
    slept = []

    async def sleep(seconds):
        slept.append(seconds)
        if len(slept) == 1:
            store.update_guild(GUILD_ID, lambda s: setattr(s, "paused_until", UNTIL))
        else:
            raise Stop

    monkeypatch.setattr("ciabot.bot.asyncio.sleep", sleep)
    with pytest.raises(Stop):
        run(syncing.start_sync(SYNC_CHANNEL))
    # The first time, the channel's newest message marks where to start: none yet.
    assert asked == [(1, None, False), (None, 0, True)]
    assert store.sync_cursor(GUILD_ID) == 0
    assert syncing.sync.self_id == SELF
    guild.query_members.assert_awaited_once()
    assert slept == [SYNC_INTERVAL, SYNC_INTERVAL]
    # The change went out as a sync.json file, pinging no one.
    (sent,) = channel.send.await_args_list
    assert sent.args == ("CIABot sync: 1 change",)
    assert sent.kwargs["file"].filename == "sync.json"
    body = json.loads(sent.kwargs["file"].fp.read())
    assert body["events"] == [{"type": "pause", "pause": UNTIL}]
    assert sent.kwargs["allowed_mentions"].to_dict() == {"parse": []}


def test_a_sync_file_of_the_largest_size_is_applied(syncing, store):
    store.ensure_guild(GUILD_ID)
    syncing.sync = Sync(store, GUILD_ID, SELF, (PEER,), Wire().sender(SELF))
    message = sync_message(PEER, [{"type": "raads", "user": "123", "score": 42}], t=NOW)
    message.attachments[0].size = MAX_SIZE
    run(syncing.on_message(message))
    assert store.raads(GUILD_ID, 123) == 42
    assert store.sync_cursor(GUILD_ID) == message.id


def test_a_new_bot_starts_fresh(tmp_path, store, monkeypatch):
    import time

    from ciabot.announce import BUILD_INFO
    from ciabot.bot import Updater

    fetcher = object()
    monkeypatch.setattr("ciabot.bot.video_fetcher", lambda ytdlp: fetcher if ytdlp == "/bin/yt-dlp" else None)
    bot = CiaBot(make_config(tmp_path, openrouter_key="or-key", ytdlp="/bin/yt-dlp"), store)
    assert bot.videos is fetcher  # from CIABOT_YTDLP, unless one is given
    assert bot.assessor._key == "or-key"
    assert bot._sync_started is False and bot._announce_tried is False
    assert bot.started == pytest.approx(time.time(), abs=5)
    assert bot.build_info_path == BUILD_INFO
    assert isinstance(bot.updater, Updater)
