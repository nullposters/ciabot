"""The role announcement wire, trust rules and startup behavior."""

import asyncio
import json
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import pytest

from ciabot import sync_roles
from ciabot.config import Config, ConfigError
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
    registry.observe(10, older, ("video", "dossiers"))
    assert registry.owners(NOW) == {"video": 99}
    assert registry.owners(NOW + 480) == {}


@pytest.mark.parametrize("roles, expected", [("", None), ("none", ()), ("video, dossiers", ("dossiers", "video"))])
def test_parse_roles(roles, expected):
    assert sync_roles.parse_roles(roles) == expected


@pytest.mark.parametrize("roles", ["dossiers,dossiers", "unknown", "none,video", ","])
def test_invalid_roles(roles):
    with pytest.raises(ValueError):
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
    with pytest.raises(ConfigError, match="CIABOT_SYNC_ROLE_GUILD"):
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
            size=100,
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

        async def send(_text, *, file, allowed_mentions):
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
            assert "video=99 dossiers=10" in caplog.text
        finally:
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task

    with caplog.at_level("INFO"):
        asyncio.run(check())
