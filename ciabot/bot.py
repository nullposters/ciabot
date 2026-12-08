"""The Discord client and what it does with each message."""

from __future__ import annotations

import logging
import random

import discord
from discord import app_commands

from .commands import register_commands
from .config import Config
from .redaction import redact, split_message
from .settings import SettingsStore

logger = logging.getLogger(__name__)

# One member of the server gets a "LIB" reaction now and then. Long-standing server joke.
LIB_REACTION_USER_ID = 284876500480557056
LIB_REACTION_CHANCE = 0.2

REGIONAL_INDICATOR_A = 0x1F1E6


def channel_ids(channel: discord.abc.Messageable) -> set[int]:
    """The channel's ID, plus its parent's for a thread, so listing a channel also covers its threads."""
    ids = {channel.id}
    parent_id = getattr(channel, "parent_id", None)
    if parent_id:
        ids.add(parent_id)
    return ids


class CiaBot(discord.Client):
    def __init__(self, config: Config, store: SettingsStore, rng: random.Random | None = None):
        intents = discord.Intents.default()
        intents.message_content = True
        super().__init__(intents=intents)
        self.config = config
        self.store = store
        self.rng = rng or random.Random()
        self.tree = app_commands.CommandTree(self)
        register_commands(self.tree, store, config)

    async def setup_hook(self) -> None:
        if self.config.guild_id:
            # Commands synced to one server show up at once; global ones can take up to an hour.
            guild = discord.Object(id=self.config.guild_id)
            self.tree.copy_global_to(guild=guild)
            synced = await self.tree.sync(guild=guild)
        else:
            synced = await self.tree.sync()
        logger.info("Synced %d slash commands", len(synced))

    async def on_ready(self) -> None:
        logger.info("Logged in as %s (ID: %s)", self.user, self.user and self.user.id)

    @property
    def debug_channel_id(self) -> int | None:
        return self.store.settings.debug_channel_id or self.config.debug_channel_id

    def is_allowed_in_channel(self, message: discord.Message) -> bool:
        settings = self.store.settings
        ids = channel_ids(message.channel)
        if not self.config.is_production and self.debug_channel_id not in ids:
            return False
        if ids & settings.channel_blacklist:
            return False
        return not settings.is_timed_out()

    async def on_message(self, message: discord.Message) -> None:
        if message.author.bot or message.guild is None:
            return
        if not self.is_allowed_in_channel(message):
            return
        await self.run_reactions(message)
        # Last, because it may delete the message.
        await self.run_redaction(message)

    async def run_reactions(self, message: discord.Message) -> None:
        content = message.content.lower()
        if "http" in content:
            return
        if "js" in content:
            await self.react_with_letters(message, "bad")
        if message.author.id == LIB_REACTION_USER_ID and self.rng.random() < LIB_REACTION_CHANCE:
            await self.react_with_letters(message, "lib")

    async def react_with_letters(self, message: discord.Message, text: str) -> None:
        try:
            for letter in text.upper():
                await message.add_reaction(chr(REGIONAL_INDICATOR_A + ord(letter) - ord("A")))
        except discord.HTTPException:
            logger.exception("Could not react to message %s", message.id)

    async def run_redaction(self, message: discord.Message) -> None:
        settings = self.store.settings
        if not message.content or message.content.startswith(settings.bypass_prefix):
            return
        # Deleting a message with attachments or stickers would lose them.
        if message.attachments or message.stickers:
            return
        if settings.channel_whitelist and not (channel_ids(message.channel) & settings.channel_whitelist):
            return

        redacted = redact(message.content, settings, self.rng)
        if redacted is None:
            return

        logger.info("Redacting message %s from %s", message.id, message.author.id)
        chunks = split_message(f"{message.author.mention}:\n{redacted}")
        reference = None
        if message.type == discord.MessageType.reply and message.reference:
            reference = discord.MessageReference(
                message_id=message.reference.message_id,
                channel_id=message.reference.channel_id,
                fail_if_not_exists=False,
            )

        # Post the redacted copy first, and delete the original only once that worked,
        # so a failed send never loses the message.
        try:
            for i, chunk in enumerate(chunks):
                await message.channel.send(
                    chunk,
                    # The copy must not ping anyone again, @everyone included.
                    allowed_mentions=discord.AllowedMentions.none(),
                    reference=reference if i == 0 else None,
                )
        except discord.HTTPException:
            logger.exception("Could not post the redacted copy of message %s; leaving it alone", message.id)
            return

        try:
            await message.delete()
        except discord.NotFound:
            pass
        except discord.HTTPException:
            logger.exception("Posted the redacted copy but could not delete message %s", message.id)
