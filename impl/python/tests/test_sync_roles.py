"""The role announcement wire, trust rules and startup behavior."""

import asyncio
import json
from contextlib import asynccontextmanager
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import discord
import pytest

from ciabot import sync_roles
from ciabot.config import Config, ConfigError, _sync_roles
from ciabot.sync import first_id_at

GUILD = 12345
CHANNEL = 67890
NOW = 1_800_000_000


def test_shared_wire():
    # mutmut runs this test from its own copy of the Python tree.
    spec = next(parent / "spec" for parent in Path(__file__).resolve().parents if (parent / "spec" / "cases").is_dir())
    path = spec / "roles-v1.json"
    body = path.read_bytes()
    expected = ("dossiers", "video")
    padded = body.ljust(sync_roles.MAX_SIZE, b" ")
    assert sync_roles.decode(padded, GUILD, CHANNEL) == expected
    assert sync_roles.decode(body, GUILD, CHANNEL) == expected
    assert json.loads(sync_roles.encode(GUILD, CHANNEL, expected)) == json.loads(body)
    for edit in (
        b"null",
        b"{",
        b"\xff",
        body.replace(b'"12345"', b'"12346"'),
        body.replace(b'"67890"', b'"67891"'),
        body.replace(b'"video"', b'"dossiers"'),
        body.replace(b'"video"', b'"future"'),
        body.replace(b"1,", b"true,"),
        body.replace(b"1,", b"2,"),
        b" " * sync_roles.MAX_SIZE + body,
    ):
        assert sync_roles.decode(edit, GUILD, CHANNEL) is None


def test_ownership_and_expiry():
    registry = sync_roles.Registry()
    older = first_id_at(NOW - 120)
    newer = first_id_at(NOW - 60)
    registry.observe(99, older, ("video",))
    registry.observe(10, older, ("video", "dossiers"))
    assert registry.owners(NOW) == {"video": 10, "dossiers": 10}
    registry.observe(10, newer, ())
    registry.observe(10, newer, ("dossiers",))  # A duplicate message cannot change its claim.
    registry.observe(10, older, ("video", "dossiers"))
    assert registry.owners(NOW) == {"video": 99}
    assert registry.owners(NOW + 480) == {}


@pytest.mark.parametrize("roles, expected", [("", None), ("none", ()), ("video, dossiers", ("dossiers", "video"))])
def test_parse_roles(roles, expected):
    assert sync_roles.parse_roles(roles) == expected


@pytest.mark.parametrize("roles", ["dossiers,dossiers", "unknown", "none,video", ","])
def test_invalid_roles(roles):
    with pytest.raises(ValueError, match=r"^use a comma-separated list of dossiers and video, or none$"):
        sync_roles.parse_roles(roles)


def test_config_requires_sync_scope(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "token")
    monkeypatch.setenv("IS_PRODUCTION", "true")
    monkeypatch.delenv("CIABOT_SYNC_CHANNEL", raising=False)
    monkeypatch.delenv("CIABOT_SYNC_PEERS", raising=False)
    monkeypatch.delenv("CIABOT_SYNC_ROLES", raising=False)
    monkeypatch.delenv("CIABOT_SYNC_ROLE_PEERS", raising=False)
    monkeypatch.delenv("CIABOT_SYNC_ROLE_GUILD", raising=False)
    assert Config.from_env().sync_roles is None
    monkeypatch.setenv("CIABOT_SYNC_ROLES", "dossiers")
    with pytest.raises(
        ConfigError,
        match=(
            "^CIABOT_SYNC_ROLE_GUILD and CIABOT_SYNC_ROLES must be set with CIABOT_SYNC_CHANNEL and CIABOT_SYNC_PEERS$"
        ),
    ):
        Config.from_env()
    monkeypatch.setenv("CIABOT_SYNC_CHANNEL", str(CHANNEL))
    monkeypatch.setenv("CIABOT_SYNC_PEERS", "99")
    monkeypatch.setenv("CIABOT_SYNC_ROLE_GUILD", str(GUILD))
    config = Config.from_env()
    assert config.sync_roles == ("dossiers",)
    assert config.sync_role_guild_id == GUILD
    assert config.sync_role_peers == (99,)
    monkeypatch.setenv("CIABOT_SYNC_ROLE_PEERS", "98,100")
    config = Config.from_env()
    assert config.sync_role_peers == (98, 100)
    assert config.sync_peers == (99,)
    monkeypatch.setenv("CIABOT_SYNC_ROLE_PEERS", "invalid")
    with pytest.raises(ConfigError, match="CIABOT_SYNC_ROLE_PEERS"):
        Config.from_env()


def test_does_not_read_untrusted_messages():
    async def check():
        file = SimpleNamespace(
            filename=sync_roles.FILENAME,
            size=sync_roles.MAX_SIZE,
            read=AsyncMock(return_value=sync_roles.encode(GUILD, CHANNEL, ("video",))),
        )
        message = dict(
            channel=SimpleNamespace(id=CHANNEL),
            id=first_id_at(NOW - 60),
            author=SimpleNamespace(id=99, bot=True),
            webhook_id=None,
            attachments=[file],
        )
        registry = sync_roles.Registry()
        for override in (
            {"channel": SimpleNamespace(id=CHANNEL + 1)},
            {"author": SimpleNamespace(id=99, bot=False)},
            {"author": SimpleNamespace(id=100, bot=True)},
            {"webhook_id": 11},
            {"attachments": []},
            {"attachments": [SimpleNamespace(filename=sync_roles.FILENAME, size=1025)]},
        ):
            await sync_roles._read_role(
                SimpleNamespace(**(message | override)), GUILD, CHANNEL, frozenset({99}), registry
            )
        file.read.assert_not_awaited()
        await sync_roles._read_role(SimpleNamespace(**message), GUILD, CHANNEL, frozenset({99}), registry)
        assert registry.owners(NOW) == {"video": 99}

    asyncio.run(check())


def test_startup_announces_only_in_expected_server(caplog):
    async def check():
        channel = SimpleNamespace(
            id=CHANNEL,
            guild=SimpleNamespace(id=GUILD),
            send=AsyncMock(),
            history=MagicMock(),
        )
        await sync_roles.run_roles(channel, GUILD + 1, 99, (10,), ("video",))
        channel.send.assert_not_awaited()
        channel.history.assert_not_called()
        assert caplog.messages == [f"Sync roles: channel belongs to server {GUILD}, expected {GUILD + 1}"]
        caplog.clear()

        async def send(text, *, file, allowed_mentions):
            assert text == "CIABot role announcement"
            assert file.filename == sync_roles.FILENAME
            assert sync_roles.decode(file.fp.read(), GUILD, CHANNEL) == ("video",)
            assert allowed_mentions.to_dict() == {"parse": []}
            return SimpleNamespace(id=first_id_at(sync_roles.time.time()))

        history_read = asyncio.Event()

        async def history(**_kwargs):
            now = sync_roles.time.time()
            peer = SimpleNamespace(
                id=first_id_at(now - 5),
                channel=channel,
                author=SimpleNamespace(id=10, bot=True),
                webhook_id=None,
                attachments=[
                    SimpleNamespace(
                        filename=sync_roles.FILENAME,
                        size=100,
                        read=AsyncMock(return_value=sync_roles.encode(GUILD, CHANNEL, ("dossiers",))),
                    )
                ],
            )
            yield peer
            history_read.set()

        channel.send.side_effect = send
        channel.history.side_effect = history
        task = asyncio.create_task(sync_roles.run_roles(channel, GUILD, 99, (10,), ("video",)))
        try:
            await asyncio.wait_for(history_read.wait(), timeout=1)
            channel.send.assert_awaited_once()
            assert caplog.messages == [
                "Sync roles: announced ('video',)",
                "Sync roles: resolved video=99 dossiers=10",
            ]
        finally:
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task

    with caplog.at_level("INFO"):
        asyncio.run(check())


@pytest.mark.parametrize(
    "guild, roles, channel, accepts",
    [
        ("1", "none", CHANNEL, True),
        (str(2**63 - 1), "video", CHANNEL, True),
        (str(2**63), "video", CHANNEL, False),
        ("0", "video", CHANNEL, False),
        ("1", "", CHANNEL, False),
        ("1", "video", None, False),
        ("", "video", CHANNEL, False),
    ],
)
def test_role_scope_boundaries(monkeypatch, guild, roles, channel, accepts):
    monkeypatch.setenv("CIABOT_SYNC_ROLE_GUILD", guild)
    monkeypatch.setenv("CIABOT_SYNC_ROLES", roles)
    monkeypatch.delenv("CIABOT_SYNC_ROLE_PEERS", raising=False)
    if accepts:
        assert _sync_roles(channel, (99,)) == (int(guild), () if roles == "none" else (roles,), (99,))
    else:
        with pytest.raises(ConfigError, match="CIABOT_SYNC_ROLE_GUILD"):
            _sync_roles(channel, (99,))


def test_invalid_role_names_have_a_config_diagnostic(monkeypatch):
    monkeypatch.setenv("CIABOT_SYNC_ROLES", "unknown")
    with pytest.raises(ConfigError, match="^CIABOT_SYNC_ROLES: use a comma-separated list"):
        _sync_roles(CHANNEL, (99,))


def test_startup_config_keeps_legacy_environment(monkeypatch, tmp_path):
    for name in ("CIABOT_TOKEN", "DISCORD_TOKEN", "CIABOT_SECRET", "LOG_PORT", "LOG_DESTINATION"):
        monkeypatch.delenv(name, raising=False)
    with pytest.raises(ConfigError, match="^CIABOT_TOKEN is not set$"):
        Config.from_env()
    monkeypatch.setenv("CIABOT_SECRET", "legacy-token")
    monkeypatch.setenv("IS_PRODUCTION", "false")
    monkeypatch.delenv("DEBUG_CHANNEL_ID", raising=False)
    with pytest.raises(
        ConfigError,
        match=(
            "^IS_PRODUCTION is false, so DEBUG_CHANNEL_ID must be set: a non-production bot only acts in that channel$"
        ),
    ):
        Config.from_env()
    monkeypatch.setenv("DEBUG_CHANNEL_ID", "555")
    monkeypatch.setenv("CIABOT_ANNOUNCE_CHANNEL_ID", "1")
    monkeypatch.setenv("CIABOT_DB", str(tmp_path / "state.db"))
    config = Config.from_env()
    assert config.token == "legacy-token"
    assert config.is_production is False
    assert config.debug_channel_id == 555
    assert config.announce_channel_id == 1
    assert config.db_path == tmp_path / "state.db"
    assert config.log_destination is None
    assert config.log_port == 514
    monkeypatch.setenv("LOG_DESTINATION", "logger.example")
    monkeypatch.setenv("LOG_PORT", "1514")
    config = Config.from_env()
    assert config.log_destination == "logger.example"
    assert config.log_port == 1514


def test_role_poll_retries_refreshes_and_preserves_the_history_cursor(monkeypatch, caplog):
    offsets = (0, 30, 60, 90, 330, 360, 1000)
    cycles = iter(offsets)
    now = NOW + next(cycles)
    polls = []
    sends = []
    timeouts = []

    class Finished(Exception):
        pass

    async def sleep(delay):
        nonlocal now
        assert delay == sync_roles.POLL
        offset = next(cycles, None)
        if offset is None:
            raise Finished
        now = NOW + offset

    @asynccontextmanager
    async def timeout(delay):
        assert delay == sync_roles.POLL
        timeouts.append(now - NOW)
        yield

    monkeypatch.setattr(sync_roles, "asyncio", SimpleNamespace(sleep=sleep, timeout=timeout))
    monkeypatch.setattr(sync_roles, "time", SimpleNamespace(time=lambda: now))
    channel = SimpleNamespace(id=CHANNEL, guild=SimpleNamespace(id=GUILD))

    async def send(text, *, file, allowed_mentions):
        assert text == "CIABot role announcement"
        assert file.filename == sync_roles.FILENAME
        assert sync_roles.decode(file.fp.read(), GUILD, CHANNEL) == ("video",)
        assert allowed_mentions.to_dict() == {"parse": []}
        offset = now - NOW
        sends.append(offset)
        if offset in (0, 1000):
            raise TimeoutError
        return SimpleNamespace(id=first_id_at(now))

    peer_file = SimpleNamespace(
        filename=sync_roles.FILENAME,
        size=100,
        read=AsyncMock(return_value=sync_roles.encode(GUILD, CHANNEL, ("dossiers",))),
    )
    peer_claim = first_id_at(NOW + 25)

    async def history(*, limit, after, oldest_first):
        assert limit is None
        assert oldest_first is True
        polls.append(after.id)
        if now == NOW + 30:
            yield SimpleNamespace(
                id=peer_claim,
                channel=channel,
                author=SimpleNamespace(id=10, bot=True),
                webhook_id=None,
                attachments=[peer_file],
            )
        elif now == NOW + 60:
            yield SimpleNamespace(
                id=first_id_at(NOW + 59),
                channel=channel,
                author=SimpleNamespace(id=12, bot=True),
                webhook_id=None,
                attachments=[],
            )
            raise TimeoutError

    channel.send = send
    channel.history = history
    with caplog.at_level("INFO"), pytest.raises(Finished):
        asyncio.run(sync_roles.run_roles(channel, GUILD, 99, (10,), ("video",)))
    assert sends == [0, 30, 330, 1000]
    assert timeouts == [0, 0, 30, 30, 60, 90, 330, 330, 360, 1000, 1000]
    assert polls == [
        first_id_at(NOW - 600),
        first_id_at(NOW - 570),
        peer_claim,
        peer_claim,
        peer_claim,
        peer_claim,
        first_id_at(NOW + 400),
    ]
    assert caplog.messages == [
        "Sync roles: could not announce",
        "Sync roles: resolved video=unclaimed dossiers=unclaimed",
        "Sync roles: announced ('video',)",
        "Sync roles: resolved video=99 dossiers=10",
        "Sync roles: could not read announcements",
        "Sync roles: announced ('video',)",
        "Sync roles: could not announce",
        "Sync roles: resolved video=unclaimed dossiers=unclaimed",
    ]


def test_state_sync_starts_observer_without_changing_data_peers(monkeypatch, caplog):
    from ciabot import bot

    class Finished(Exception):
        pass

    config = SimpleNamespace(
        sync_peers=(44,),
        sync_role_peers=(88,),
        sync_role_guild_id=GUILD,
        sync_roles=(),
    )
    send = AsyncMock()

    async def history(**kwargs):
        if kwargs == {"limit": 1}:
            yield SimpleNamespace(id=400)
        elif kwargs == {"limit": None, "after": discord.Object(id=400), "oldest_first": True}:
            yield SimpleNamespace(id=401)
        else:
            pytest.fail(f"unexpected history request: {kwargs}")

    channel = SimpleNamespace(id=CHANNEL, guild=SimpleNamespace(id=GUILD), history=history, send=send)
    store = MagicMock()
    store.sync_cursor.return_value = None
    bot_user = SimpleNamespace(id=99)
    module_sync = MagicMock()
    background = sentinel = object()
    run_roles = MagicMock(return_value=sentinel)
    bot_instance = SimpleNamespace(
        config=config,
        user=bot_user,
        store=store,
        sync_problem=MagicMock(return_value=(channel, None)),
        in_background=MagicMock(),
        find_peers=AsyncMock(),
        read_sync=AsyncMock(),
    )
    monkeypatch.setattr(bot, "run_roles", run_roles)
    monkeypatch.setattr(bot, "Sync", module_sync)
    module_sync.return_value.pending = True
    module_sync.return_value.flush = AsyncMock()

    ticks = iter((False, True))

    async def sleep(delay):
        assert delay == bot.SYNC_INTERVAL
        if next(ticks):
            raise Finished

    monkeypatch.setattr(bot, "asyncio", SimpleNamespace(sleep=sleep))
    monkeypatch.setattr(bot, "time", SimpleNamespace(time=lambda: NOW))

    async def check():
        with pytest.raises(Finished):
            await bot.CiaBot.start_sync(bot_instance, CHANNEL)
        assert bot_instance.sync is module_sync.return_value
        store.ensure_guild.assert_called_once_with(GUILD)
        store.sync_cursor.assert_called_once_with(GUILD)
        store.set_sync_cursor.assert_called_once_with(GUILD, 400)
        bot_instance.sync_problem.assert_called_once_with(CHANNEL)
        bot_instance.find_peers.assert_awaited_once_with(GUILD)
        bot_instance.read_sync.assert_awaited_once_with(SimpleNamespace(id=401))
        run_roles.assert_called_once_with(channel, GUILD, 99, (88,), ())
        bot_instance.in_background.assert_called_once_with(background)
        assert module_sync.call_args.args[:4] == (store, GUILD, 99, (44,))
        await module_sync.call_args.args[4]("sync event", b"data")
        assert send.await_args.args == ("sync event",)
        payload = send.await_args.kwargs
        assert payload["file"].filename == "sync.json"
        assert payload["file"].fp.read() == b"data"
        assert payload["allowed_mentions"].to_dict() == {"parse": []}
        module_sync.return_value.flush.assert_awaited_once_with(NOW)

    with caplog.at_level("INFO"):
        asyncio.run(check())
    assert caplog.messages == [f"Syncing server {GUILD} with 1 other bots"]


@pytest.mark.parametrize("scope", [(None, ()), (GUILD, None), (None, None)])
@pytest.mark.parametrize("history_fails", [False, True])
def test_state_sync_with_incomplete_role_scope_still_runs(monkeypatch, caplog, scope, history_fails):
    from ciabot import bot

    class Finished(Exception):
        pass

    async def history(**kwargs):
        if kwargs == {"limit": 1}:
            if history_fails:
                raise discord.HTTPException(SimpleNamespace(status=503, reason="Unavailable"), "retry later")
            return
        assert kwargs == {"limit": None, "after": discord.Object(id=0), "oldest_first": True}
        if False:
            yield

    async def sleep(delay):
        assert delay == bot.SYNC_INTERVAL
        raise Finished

    channel = SimpleNamespace(guild=SimpleNamespace(id=GUILD), history=history)
    store = MagicMock()
    store.sync_cursor.return_value = None
    run_roles = MagicMock()
    bot_instance = SimpleNamespace(
        config=SimpleNamespace(sync_peers=(44,), sync_role_guild_id=scope[0], sync_roles=scope[1]),
        user=SimpleNamespace(id=99),
        store=store,
        sync_problem=lambda channel_id: (channel, None),
        in_background=MagicMock(),
        find_peers=AsyncMock(),
    )
    monkeypatch.setattr(bot, "run_roles", run_roles)
    monkeypatch.setattr(bot, "asyncio", SimpleNamespace(sleep=sleep))
    with caplog.at_level("INFO"), pytest.raises(Finished):
        asyncio.run(bot.CiaBot.start_sync(bot_instance, CHANNEL))
    run_roles.assert_not_called()
    bot_instance.in_background.assert_not_called()
    if history_fails:
        assert caplog.messages[0] == "Could not read the sync channel's history; going on with new messages"
        store.set_sync_cursor.assert_not_called()
    else:
        store.set_sync_cursor.assert_called_once_with(GUILD, 0)
    assert caplog.messages[-1] == f"Syncing server {GUILD} with 1 other bots"


def test_unusable_state_sync_channel_has_diagnostic(caplog):
    from ciabot import bot

    bot_instance = SimpleNamespace(
        user=SimpleNamespace(id=99),
        sync_problem=lambda channel_id: (None, "no access"),
    )
    asyncio.run(bot.CiaBot.start_sync(bot_instance, CHANNEL))
    assert caplog.messages == [f"Not syncing: the sync channel {CHANNEL} can't be used: no access"]
