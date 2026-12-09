"""The Discord client: what it does with each message."""

from __future__ import annotations

import logging
import random
import re
import time

import discord
from discord import app_commands

from .commands import register_commands
from .config import Config
from .matching import has_link, matches_any
from .redaction import redact
from .replay import ReplyTo, replay_text
from .store import CachedWebhook, GuildSettings, Store

logger = logging.getLogger(__name__)

# One member of the server gets a "LIB" reaction now and then. Long-standing server joke.
LIB_REACTION_USER_ID = 284876500480557056
LIB_REACTION_CHANCE = 0.2

WEBHOOK_NAME = "CIABot"
CUSTOM_EMOJI = re.compile(r"<a?:\w+:\d+>")
REGIONAL_INDICATOR_A = 0x1F1E6
# How often to repeat a warning about a missing permission in the same channel.
WARNING_INTERVAL = 3600


def letter_emoji(word: str) -> list[str]:
    return [chr(REGIONAL_INDICATOR_A + ord(c) - ord("a")) for c in word.lower()]


def reaction_emoji(reaction: str) -> list[str | discord.PartialEmoji]:
    """A tally's reaction as the emoji to add: a custom emoji, a word spelled in letters, or one emoji."""
    if CUSTOM_EMOJI.fullmatch(reaction):
        return [discord.PartialEmoji.from_str(reaction)]
    if reaction.isascii() and reaction.isalpha():
        return list(letter_emoji(reaction))
    return [reaction]


def channel_ids(channel: discord.abc.Messageable) -> set[int]:
    """The channel's ID, plus its parent's for a thread, so a channel's settings also cover its threads."""
    ids = {channel.id}
    parent_id = getattr(channel, "parent_id", None)
    if parent_id:
        ids.add(parent_id)
    return ids


def webhook_username(name: str) -> str:
    # Discord refuses webhook names containing "discord" or "clyde", and longer than 80 characters.
    cleaned = re.sub(r"discord|clyde", "", name, flags=re.IGNORECASE).strip()
    return (cleaned or "Citizen")[:80]


# A text-only bot: don't warn that voice libraries are missing.
discord.VoiceClient.warn_nacl = False
discord.VoiceClient.warn_dave = False


def skip_reason(message: discord.Message) -> str | None:
    """Why the message must never be redacted (spec 4.1), or None. Settings are checked elsewhere."""
    if message.type not in (discord.MessageType.default, discord.MessageType.reply):
        return "system message"
    reference = message.reference
    if message.message_snapshots or (reference and reference.type == discord.MessageReferenceType.forward):
        return "forwarded message"
    # Deleting would lose the attachment, sticker or poll.
    if message.attachments or message.stickers or getattr(message, "poll", None):
        return "has attachments, stickers or a poll"
    channel = message.channel
    # A forum or media post's opening message has the thread's ID.
    in_post = isinstance(channel, discord.Thread) and isinstance(channel.parent, discord.ForumChannel)
    if in_post and message.id == channel.id:
        return "opens a forum or media post"
    return None


def reply_to(message: discord.Message) -> ReplyTo | None:
    """The message this one replied to, for the replay's quote line."""
    ref = message.reference
    if message.type != discord.MessageType.reply or ref is None or ref.message_id is None:
        return None
    replied = ref.resolved
    author_id = None
    if isinstance(replied, discord.Message) and not replied.webhook_id:
        author_id = replied.author.id
    return ReplyTo(ref.guild_id or message.guild.id, ref.channel_id, ref.message_id, author_id)


class CiaBot(discord.Client):
    def __init__(self, config: Config, store: Store, rng: random.Random | None = None):
        intents = discord.Intents.default()
        intents.message_content = True
        super().__init__(intents=intents, allowed_mentions=discord.AllowedMentions.none())
        self.config = config
        self.store = store
        self.rng = rng or random.Random()
        self.tree = app_commands.CommandTree(self)
        self._warned: dict[tuple[int, str], float] = {}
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
        for guild in self.guilds:
            self.store.ensure_guild(guild.id)
        logger.info("Logged in as %s (ID: %s) in %d servers", self.user, self.user and self.user.id, len(self.guilds))

    async def on_guild_join(self, guild: discord.Guild) -> None:
        self.store.ensure_guild(guild.id)
        logger.info("Joined server %s (%s)", guild.name, guild.id)

    def warn_once(self, channel_id: int, problem: str) -> None:
        key = (channel_id, problem)
        now = time.monotonic()
        if now - self._warned.get(key, -WARNING_INTERVAL) >= WARNING_INTERVAL:
            self._warned[key] = now
            logger.warning("Channel %s: %s", channel_id, problem)

    def in_test_scope(self, channel: discord.abc.Messageable) -> bool:
        """A test instance (IS_PRODUCTION=false) acts only in its debug channel."""
        return self.config.is_production or self.config.debug_channel_id in channel_ids(channel)

    def redacts_in(self, channel: discord.abc.Messageable, settings: GuildSettings) -> bool:
        """enabled, the pause and the channel list stop redaction. Tallies ignore them."""
        if not settings.enabled or settings.is_paused():
            return False
        return settings.redacts_in(channel_ids(channel))

    async def on_message(self, message: discord.Message) -> None:
        if message.author.bot or message.webhook_id or message.guild is None:
            return
        if not self.in_test_scope(message.channel):
            return
        settings = self.store.ensure_guild(message.guild.id)

        # Tallies: independent of redaction (the bypass prefix, enabled, the pause and the channel
        # list). Counted once per message.
        reactions: list[str | discord.PartialEmoji] = []
        for tally in self.store.tallies(message.guild.id):
            if tally.skip_links and has_link(message.content):
                continue
            if matches_any(message.content, tally.terms):
                self.store.count(tally, message.author.id)
                reactions += reaction_emoji(tally.reaction)
        if message.author.id == LIB_REACTION_USER_ID and self.rng.random() < LIB_REACTION_CHANCE:
            reactions += letter_emoji("lib")

        replay = await self.run_redaction(message, settings)
        # If the message was replaced, the reactions go on the replacement.
        target = message.channel.get_partial_message(replay.id) if replay else message
        await self.react(target, reactions)

    async def react(self, message: discord.Message | discord.PartialMessage, emoji: list) -> None:
        seen = set()
        for e in emoji:
            if str(e) in seen:
                continue
            seen.add(str(e))
            try:
                await message.add_reaction(e)
            except discord.Forbidden:
                self.warn_once(message.channel.id, "missing the Add Reactions or Use External Emojis permission")
                return
            except discord.HTTPException:
                logger.exception("Could not react with %s to message %s", e, message.id)

    async def run_redaction(self, message: discord.Message, settings: GuildSettings) -> discord.Message | None:
        """Redacts the message if it's picked. Returns the first message of the replacement, if any."""
        if not self.redacts_in(message.channel, settings):
            return None
        if skip_reason(message):
            return None
        content = message.content
        if not content or (settings.bypass_prefix and content.startswith(settings.bypass_prefix)):
            return None

        redacted = redact(content, settings.triggers, settings.chances, settings.styles, self.rng)
        if redacted is None:
            return None

        me = message.guild.me
        if not message.channel.permissions_for(me).manage_messages:
            # Without it the original can't be deleted, so leave the message alone.
            self.warn_once(message.channel.id, "missing the Manage Messages permission; not redacting here")
            return None

        logger.info("Redacting message %s from %s in %s", message.id, message.author.id, message.guild.id)
        # Post the replacement first, and delete the original only once that worked,
        # so a failed post never loses the message.
        try:
            first = await self.replay(message, redacted)
        except discord.HTTPException:
            logger.exception("Could not post the replacement for message %s; leaving it alone", message.id)
            return None

        if first is None:
            return None
        try:
            await message.delete()
        except discord.NotFound:
            pass  # someone else deleted it already
        except discord.HTTPException:
            # Leave the channel as it was: take the replacement down again.
            logger.exception("Could not delete message %s; removing its replacement", message.id)
            try:
                await first.delete()
            except discord.HTTPException:
                logger.exception("Could not remove the replacement %s either", first.id)
            return None
        return first

    async def replay(self, message: discord.Message, censored: str) -> discord.Message | None:
        """Posts the censored text under the author's name and avatar through a channel webhook.
        Falls back to a normal message naming the author when webhooks aren't available.
        Returns None, posting nothing, when the replay would be too long for one message."""
        channel = message.channel
        thread = channel if isinstance(channel, discord.Thread) else None
        # Webhooks belong to channels; a thread's messages go through its parent's webhook.
        parent = thread.parent if thread else channel

        webhook = await self.webhook_for(parent) if parent is not None else None
        if webhook is None:
            return await self.send_as_bot(message, censored)

        text = replay_text(censored, reply_to(message))
        if text is None:
            logger.info("The replacement for message %s would be too long; leaving it alone", message.id)
            return None
        author = message.author
        kwargs = dict(
            username=webhook_username(author.display_name),
            avatar_url=author.display_avatar.url,
            allowed_mentions=discord.AllowedMentions.none(),
            wait=True,
        )
        if thread:
            kwargs["thread"] = thread
        try:
            return await webhook.send(text, **kwargs)
        except discord.NotFound:
            # The webhook was deleted: make a new one and try once more.
            self.store.forget_webhook(parent.id)
            webhook = await self.webhook_for(parent)
            if webhook is None:
                return await self.send_as_bot(message, censored)
            return await webhook.send(text, **kwargs)

    async def webhook_for(self, channel) -> discord.Webhook | None:
        cached = self.store.webhook(channel.id)
        if cached:
            return discord.Webhook.partial(cached.id, cached.token, client=self)
        if not hasattr(channel, "create_webhook"):
            return None
        if not channel.permissions_for(channel.guild.me).manage_webhooks:
            self.warn_once(channel.id, "missing the Manage Webhooks permission; posting replacements as the bot")
            return None
        try:
            # Reuse a webhook this bot made earlier, so they don't pile up if the database is reset.
            existing = [w for w in await channel.webhooks() if w.user and w.user.id == self.user.id and w.token]
            webhook = existing[0] if existing else await channel.create_webhook(name=WEBHOOK_NAME)
        except discord.HTTPException:
            logger.exception("Could not set up a webhook in channel %s", channel.id)
            return None
        self.store.save_webhook(channel.id, CachedWebhook(webhook.id, webhook.token))
        return webhook

    async def send_as_bot(self, message: discord.Message, censored: str) -> discord.Message | None:
        """Not in the spec: without a webhook, the bot posts the copy itself, naming the author and
        replying where the original replied."""
        reference = None
        if message.type == discord.MessageType.reply and message.reference:
            reference = discord.MessageReference(
                message_id=message.reference.message_id,
                channel_id=message.reference.channel_id,
                fail_if_not_exists=False,
            )
        text = replay_text(f"{message.author.mention}:\n{censored}")
        if text is None:
            logger.info("The replacement for message %s would be too long; leaving it alone", message.id)
            return None
        return await message.channel.send(text, allowed_mentions=discord.AllowedMentions.none(), reference=reference)
