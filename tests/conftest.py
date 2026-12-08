from __future__ import annotations

import asyncio
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import discord
import pytest

from ciabot.config import Config
from ciabot.settings import SettingsStore


def run(coro):
    return asyncio.run(coro)


def make_config(tmp_path: Path, **overrides) -> Config:
    values = dict(
        token="token",
        admin_id=1,
        guild_id=None,
        is_production=True,
        debug_channel_id=None,
        settings_path=tmp_path / "settings.json",
        log_destination=None,
        log_port=514,
    )
    values.update(overrides)
    return Config(**values)


def make_message(content="hello world", *, author_id=100, channel_id=500, parent_id=None, **extra):
    channel = SimpleNamespace(id=channel_id, parent_id=parent_id, send=AsyncMock())
    author = SimpleNamespace(id=author_id, bot=False, mention=f"<@{author_id}>")
    values = dict(
        id=999,
        content=content,
        author=author,
        channel=channel,
        guild=SimpleNamespace(id=1),
        attachments=[],
        stickers=[],
        type=discord.MessageType.default,
        reference=None,
        delete=AsyncMock(),
        add_reaction=AsyncMock(),
    )
    values.update(extra)
    return SimpleNamespace(**values)


def make_member(user_id=200, *, administrator=False, manage_messages=False, roles=()):
    member = MagicMock(spec=discord.Member)
    member.id = user_id
    member.guild_permissions = discord.Permissions(administrator=administrator, manage_messages=manage_messages)
    member.roles = [SimpleNamespace(name=r) for r in roles]
    return member


def make_interaction(user):
    return SimpleNamespace(user=user, response=SimpleNamespace(send_message=AsyncMock()))


@pytest.fixture
def store(tmp_path):
    s = SettingsStore(tmp_path / "settings.json")
    s.load()
    return s
