from __future__ import annotations

import asyncio
import itertools
import os
import re
from datetime import UTC, datetime
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import discord
import pytest

from ciabot.config import Config
from ciabot.store import Store

GUILD_ID = 1000
_ids = itertools.count(10_000)


def run(coro):
    return asyncio.run(coro)


@pytest.fixture(autouse=True, scope="session")
def _mutant_memory_cap():
    """Under mutmut (tools/mutation.py), a mutant that loops while allocating fails its tests with
    MemoryError instead of taking the machine's memory: 2 GiB above what the worker starts with."""
    status = Path("/proc/self/status")
    if "__mutmut_" in os.environ.get("MUTANT_UNDER_TEST", "") and status.exists():
        import resource

        size = int(re.search(r"VmSize:\s+(\d+) kB", status.read_text())[1]) * 1024
        cap = size + (2 << 30)
        resource.setrlimit(resource.RLIMIT_AS, (cap, cap))
    yield


def make_config(tmp_path: Path, **overrides) -> Config:
    values = dict(
        token="token",
        guild_id=None,
        is_production=True,
        debug_channel_id=None,
        db_path=tmp_path / "ciabot.db",
        log_destination=None,
        log_port=514,
    )
    values.update(overrides)
    return Config(**values)


def sent_message(content):
    return SimpleNamespace(id=next(_ids), content=content, delete=AsyncMock())


class FakeWebhook:
    def __init__(self, webhook_id=77, token="secret"):
        self.id, self.token = webhook_id, token
        self.user = SimpleNamespace(id=999)
        self.sent = []

    async def send(self, content, **kwargs):
        self.sent.append((content, kwargs))
        return sent_message(content)


def make_channel(channel_id=500, *, perms=None, webhook=None):
    channel = SimpleNamespace(id=channel_id, parent_id=None, guild=SimpleNamespace(me=object()))
    perms = perms or discord.Permissions(manage_messages=True, manage_webhooks=True)
    channel.permissions_for = lambda member: perms
    channel.webhook = webhook or FakeWebhook()
    channel.create_webhook = AsyncMock(return_value=channel.webhook)
    channel.webhooks = AsyncMock(return_value=[])
    channel.send = AsyncMock(side_effect=lambda content=None, **kw: sent_message(content))
    channel.typing = AsyncMock()
    channel.partials = {}

    def get_partial_message(message_id):
        return channel.partials.setdefault(
            message_id, SimpleNamespace(id=message_id, channel=channel, add_reaction=AsyncMock())
        )

    channel.get_partial_message = get_partial_message
    return channel


def make_thread(parent, thread_id=600):
    thread = MagicMock(spec=discord.Thread)
    thread.id, thread.parent_id, thread.parent = thread_id, parent.id, parent
    thread.guild = parent.guild
    thread.permissions_for = parent.permissions_for
    thread.send = AsyncMock(side_effect=lambda content=None, **kw: sent_message(content))
    thread.get_partial_message = parent.get_partial_message
    return thread


def make_message(content="hello world", *, author_id=100, channel=None, **extra):
    channel = channel or make_channel()
    author = SimpleNamespace(
        id=author_id,
        bot=False,
        mention=f"<@{author_id}>",
        display_name="Agent Smith",
        display_avatar=SimpleNamespace(url="https://cdn.example/avatar.png"),
    )
    values = dict(
        id=next(_ids),
        content=content,
        author=author,
        channel=channel,
        guild=SimpleNamespace(id=GUILD_ID, me=channel.guild.me, premium_tier=0),
        webhook_id=None,
        attachments=[],
        stickers=[],
        poll=None,
        type=discord.MessageType.default,
        created_at=datetime.now(UTC),
        reference=None,
        message_snapshots=[],
        delete=AsyncMock(),
        add_reaction=AsyncMock(),
    )
    values.update(extra)
    return SimpleNamespace(**values)


def make_interaction(user_id=200, *, manage_messages=False, guild_id=GUILD_ID, channel_id=500):
    return SimpleNamespace(
        user=SimpleNamespace(id=user_id),
        guild_id=guild_id,
        channel_id=channel_id,
        permissions=discord.Permissions(manage_messages=manage_messages),
        response=SimpleNamespace(send_message=AsyncMock(), is_done=lambda: False),
        command=None,
    )


@pytest.fixture
def store(tmp_path):
    s = Store(tmp_path / "ciabot.db")
    yield s
    s.close()


# A stand-in for the topic model: words in a group point along that group's axis, and every other
# word adds a little along a shared "other" axis. Close enough to how embeddings behave for tests.
TOPIC_GROUPS = {
    "pets": {"pets", "cat", "cats", "dog", "dogs", "vet", "hamster", "parrot"},
    "food": {"food", "pizza", "ramen", "dinner", "cooking"},
    "games": {"games", "gaming", "zelda", "boss"},
}


def fake_embed(texts):
    vectors = []
    for text in texts:
        words = re.findall(r"[a-z]+", text.lower())
        vector = [sum(w in group for w in words) for group in TOPIC_GROUPS.values()]
        vector.append(0.05 * sum(not any(w in g for g in TOPIC_GROUPS.values()) for w in words) + 0.01)
        vectors.append(vector)
    return vectors
