"""Startup role announcements in the private sync channel (spec 13.7)."""

from __future__ import annotations

import asyncio
import io
import json
import logging
import math
import time
from collections.abc import Sequence
from dataclasses import dataclass, field

import discord

from .sync import first_id_at, message_time

FILENAME = "roles.json"
MAX_SIZE = 1024
LEASE = 600
REFRESH = 300
POLL = 30
KNOWN = frozenset({"dossiers", "video"})

logger = logging.getLogger(__name__)


def _valid(roles: Sequence[object]) -> bool:
    return all(isinstance(role, str) and role in KNOWN for role in roles) and len(set(roles)) == len(roles)


def parse_roles(value: str) -> tuple[str, ...] | None:
    value = value.strip()
    if not value:
        return None
    if value == "none":
        return ()
    roles = [role.strip() for role in value.split(",")]
    if not _valid(roles):
        raise ValueError("use a comma-separated list of dossiers and video, or none")
    return tuple(sorted(roles))


def encode(guild: int, channel: int, roles: tuple[str, ...]) -> bytes:
    return json.dumps({"ciabot_roles": 1, "server": str(guild), "channel": str(channel), "roles": roles}).encode()


def decode(body: bytes, guild: int, channel: int) -> tuple[str, ...] | None:
    if len(body) > MAX_SIZE:
        return None
    try:
        value = json.loads(body.decode())
    except (ValueError, RecursionError):
        return None
    if not isinstance(value, dict):
        return None
    version, roles = value.get("ciabot_roles"), value.get("roles")
    if (
        type(version) is not int
        or version != 1
        or value.get("server") != str(guild)
        or value.get("channel") != str(channel)
        or not isinstance(roles, list)
        or not _valid(roles)
    ):
        return None
    return tuple(roles)


@dataclass
class Registry:
    claims: dict[int, tuple[int, tuple[str, ...]]] = field(default_factory=dict)

    def observe(self, author: int, message: int, roles: tuple[str, ...]) -> None:
        previous = self.claims.get(author)
        if previous is None or message > previous[0]:
            self.claims[author] = message, roles

    def owners(self, now: float) -> dict[str, int]:
        owners: dict[str, int] = {}
        for author, (message, roles) in sorted(self.claims.items()):
            if message_time(message) > now - LEASE:
                for role in roles:
                    owners.setdefault(role, author)
        return owners


async def _read_role(
    message: discord.Message, guild: int, channel: int, trusted: frozenset[int], registry: Registry
) -> None:
    if (
        message.channel.id != channel
        or not message.author.bot
        or message.webhook_id is not None
        or message.author.id not in trusted
        or len(message.attachments) != 1
    ):
        return
    attachment = message.attachments[0]
    if attachment.filename != FILENAME or attachment.size > MAX_SIZE:
        return
    roles = decode(await attachment.read(), guild, channel)
    if roles is not None:
        registry.observe(message.author.id, message.id, roles)


async def run_roles(
    channel: discord.TextChannel,
    expected_guild: int,
    self_id: int,
    peers: tuple[int, ...],
    roles: tuple[str, ...],
) -> None:
    guild = channel.guild.id
    if guild != expected_guild:
        logger.error("Sync roles: channel belongs to server %s, expected %s", guild, expected_guild)
        return
    body = encode(guild, channel.id, roles)
    trusted = frozenset((*peers, self_id))
    registry = Registry()
    # The time-based floor is already greater than either 0 or 1 since Discord's first lease.
    cursor = 0  # pragma: no mutate
    sent = -math.inf
    # The alternate initial string is equally unequal to every owner dictionary.
    previous = None  # pragma: no mutate
    while True:
        now = time.time()
        if now - sent >= REFRESH:
            try:
                async with asyncio.timeout(POLL):
                    message = await channel.send(
                        "CIABot role announcement",
                        file=discord.File(io.BytesIO(body), filename=FILENAME),
                        allowed_mentions=discord.AllowedMentions.none(),
                    )
            except (discord.HTTPException, TimeoutError):
                logger.warning("Sync roles: could not announce")
            else:
                registry.observe(self_id, message.id, roles)
                sent = now
                logger.info("Sync roles: announced %s", roles)
        floor = max(cursor, first_id_at(now - LEASE))
        newest = cursor
        try:
            async with asyncio.timeout(POLL):
                async for message in channel.history(limit=None, after=discord.Object(id=floor), oldest_first=True):
                    await _read_role(message, guild, channel.id, trusted, registry)
                    newest = max(newest, message.id)
        except (discord.HTTPException, TimeoutError):
            logger.warning("Sync roles: could not read announcements")
        else:
            cursor = newest
        owners = registry.owners(time.time())
        if owners != previous:
            logger.info(
                "Sync roles: resolved video=%s dossiers=%s",
                owners.get("video", "unclaimed"),
                owners.get("dossiers", "unclaimed"),
            )
            previous = owners
        await asyncio.sleep(POLL)
