"""The Discord client: what it does with each message."""

from __future__ import annotations

import asyncio
import contextlib
import io
import logging
import math
import random
import re
import time
from collections.abc import Coroutine
from typing import TYPE_CHECKING, Any

import discord
from discord import app_commands
from discord.http import handle_message_parameters

from .announce import ANNOUNCED_FILE, BUILD_INFO, announcement, read_announced, read_build_info, write_announced
from .assessor import Assessor
from .commands import register_commands, register_import_commands
from .config import Config
from .deploy import ANNOUNCED_FILE as DEPLOY_ANNOUNCED_FILE
from .deploy import (
    HEARTBEAT_INTERVAL,
    Updater,
    beat,
    deploy_commands,
    mentions_release,
    owner_check,
    rollback_announcement,
    rollback_to_announce,
)
from .deploy import read_announced as read_deploy_announced
from .dossiers import Activity, closest, interests
from .embeds import Upload, find_fixes, fix_text, has_tracking
from .media import ENCODE_BUDGET, OFF, Fetcher, MediaError, Reencode, Video, find_tools
from .media_sites import covers
from .reactions import drawn
from .redaction import redact
from .replay import ReplyTo, replay_text
from .store import CachedWebhook, GuildSettings, Store
from .sync import FILENAME as SYNC_FILENAME
from .sync import MAX_SIZE as SYNC_MAX_SIZE
from .sync import REMEMBER_S, Sync, acting_bot, first_id_at
from .sync_roles import run_roles
from .tallies import counted, is_spelled, parse_reaction
from .topics import Topics
from .topics import load as load_topics

if TYPE_CHECKING:
    from discord.abc import MessageableChannel

logger = logging.getLogger(__name__)


WEBHOOK_NAME = "CIABot"
# How often to repeat a warning about a missing permission in the same channel.
WARNING_INTERVAL = 3600
# How often days past the dossier window are deleted, in seconds.
PRUNE_INTERVAL = 3600
# How often changes go out to the other bots (spec 13.3 allows up to 10 seconds).
SYNC_INTERVAL = 5
# Discord error code: the bot has no access to that server (not in it, or no applications.commands scope).
MISSING_ACCESS = 50001
# Bounds the new-build announcement's post.
ANNOUNCE_TIMEOUT = 30


def reaction_emoji(reaction: str) -> list[str | discord.PartialEmoji]:
    """A tally's reaction as the emoji to add, in order (spec 5.5)."""
    return [discord.PartialEmoji.from_str(e) if e.startswith("<") else e for e in parse_reaction(reaction)]


def channel_ids(channel: MessageableChannel) -> set[int]:
    """The channel's ID, plus its parent's for a thread, so a channel's settings also cover its threads."""
    ids = {channel.id}
    parent_id = getattr(channel, "parent_id", None)
    if parent_id:
        ids.add(parent_id)
    return ids


_WEBHOOK_REFUSED = re.compile(r"discord|clyde", re.IGNORECASE)


def webhook_username(name: str) -> str:
    """The name a replay goes out under (spec 4.5). Discord refuses webhook names containing
    "discord" or "clyde", and longer than 80 characters. Removing one can join the letters around
    it into another ("disdiscordcord"), so they're removed until none is left."""
    cleaned = name
    while (shorter := _WEBHOOK_REFUSED.sub("", cleaned)) != cleaned:
        cleaned = shorter
    return (cleaned.strip() or "Citizen")[:80]


# A text-only bot: don't warn that voice libraries are missing.
discord.VoiceClient.warn_nacl = False
discord.VoiceClient.warn_dave = False


def not_looked_at(message: discord.Message) -> str | None:
    """Why the bot ignores the message altogether (spec 4.1 items 1, 2 and 8), or None. Tallies and
    embed fixes skip these too."""
    if message.author.bot or message.webhook_id:
        return "from a bot or webhook"
    if message.guild is None:
        return "not in a server"
    if message.type not in (discord.MessageType.default, discord.MessageType.reply):
        return "system message"
    reference = message.reference
    if message.message_snapshots or (reference and reference.type == discord.MessageReferenceType.forward):
        return "forwarded message"
    return None


def author_roles(message: discord.Message) -> list[int]:
    """The IDs of the author's roles. Discord sends them with every server message."""
    return [role.id for role in getattr(message.author, "roles", ())]


def skip_reason(message: discord.Message) -> str | None:
    """Why the message must never be redacted (spec 4.1), or None. Settings are checked elsewhere."""
    if reason := not_looked_at(message):
        return reason
    # Deleting would lose the attachment, sticker or poll.
    if message.attachments or message.stickers or message.poll:
        return "has attachments, stickers or a poll"
    channel = message.channel
    # A forum or media post's opening message has the thread's ID.
    in_post = isinstance(channel, discord.Thread) and isinstance(channel.parent, discord.ForumChannel)
    if in_post and message.id == channel.id:
        return "opens a forum or media post"
    return None


def message_guild(message: discord.Message) -> discord.Guild:
    # on_message filters out direct messages before dispatching guild-only features.
    assert message.guild is not None
    return message.guild


def message_permissions(message: discord.Message) -> discord.Permissions:
    channel = message.channel
    assert not isinstance(channel, discord.GroupChannel)
    return channel.permissions_for(message_guild(message).me)


# Bounds fetching one video.
FETCH_TIMEOUT = 60.0
# Bounds all of a message's video replies, waiting for the upload slot included. A re-encode isn't
# held to it: it gets media.ENCODE_BUDGET, and its video POST_TIMEOUT.
UPLOAD_TIMEOUT = 90.0
# Bounds posting a re-encoded video: the message's UPLOAD_TIMEOUT is mostly gone by then. In a
# minute, 20 MiB need about 2.8 Mbit/s and 50 MiB about 7.
POST_TIMEOUT = 60.0
# How often the typing indicator is sent again while videos are fetched; Discord shows it for
# about 10 seconds.
TYPING_EVERY = 8.0
# Discord's upload limit below Boost Level 2 (spec 8.8, step 3).
DEFAULT_UPLOAD_LIMIT = 20 << 20


def upload_limit(premium_tier: int) -> int:
    """A server's upload limit by its boost tier (spec 8.8, step 3)."""
    return {2: 50 << 20, 3: 100 << 20}.get(premium_tier, DEFAULT_UPLOAD_LIMIT)


def video_fetcher(ytdlp: str) -> Fetcher | None:
    """The fetcher for video uploads, or None to switch them off: CIABOT_YTDLP=off, or no yt-dlp
    found. Links are fixed either way."""
    if ytdlp.lower() == OFF:
        logger.info("Video uploads off (CIABOT_YTDLP=off)")
        return None
    try:
        tools = find_tools(ytdlp or None)
    except MediaError as e:
        logger.warning("Video uploads off, embed fixes post links only: %s", e)
        return None
    smaller = (
        "on: a smaller rendition when there is one, else a re-encode to fit"
        if tools.ffmpeg
        else "off (no ffmpeg/ffprobe): a video whose file is too big or isn't H.264 gets the link"
    )
    logger.info("Video uploads on with %s; smaller versions %s", tools.ytdlp, smaller)
    return Fetcher(tools)


def reply_to(message: discord.Message) -> ReplyTo | None:
    """The message this one replied to, for the replay's quote line."""
    ref = message.reference
    if message.type != discord.MessageType.reply or ref is None or ref.message_id is None:
        return None
    replied = ref.resolved
    author_id = None
    if isinstance(replied, discord.Message) and not replied.webhook_id:
        author_id = replied.author.id
    return ReplyTo(ref.guild_id or message_guild(message).id, ref.channel_id, ref.message_id, author_id)


class CiaBot(discord.Client):
    def __init__(
        self,
        config: Config,
        store: Store,
        rng: random.Random | None = None,
        videos: Fetcher | None = None,
        assessor: Assessor | None = None,
    ):
        intents = discord.Intents.default()
        intents.message_content = True
        # With sync, the bots take turns acting on messages, and only the online ones take a turn: a
        # bot that never acts shows Idle so the others skip it (spec 13.6).
        intents.presences = config.sync_channel_id is not None
        status = discord.Status.idle if config.sync_channel_id and not config.sync_act else None
        super().__init__(intents=intents, status=status, allowed_mentions=discord.AllowedMentions.none())
        self.config = config
        self.store = store
        self.rng = rng or random.Random()
        # Fake tracking tokens (spec 8.7) come from the OS, apart from the redaction draws.
        self.fake_rng: random.Random = random.SystemRandom()
        self.tree = app_commands.CommandTree(self)
        self._warned: dict[tuple[int, str], float] = {}
        self._commands_checked: set[int] = set()
        self._background: set[asyncio.Task] = set()
        # When each (server, person) last got the tracking sticker (spec 8.6), by message time.
        # Memory only, as the spec allows: a restart forgets it.
        self._last_sticker: dict[tuple[int, int], float] = {}
        # The topic model (spec 11.1): None until it's loaded, and for good when it's off or failed.
        self.topics: Topics | None = None
        self.topics_state = "loading" if config.topic_model else "off"
        # Fetches videos to upload (spec 8.8); None switches uploads off.
        self.videos = videos if videos is not None else video_fetcher(config.ytdlp)
        # One video at a time is fetched and posted, so at most one is in memory.
        self._upload_slot = asyncio.Semaphore(1)
        # Writes dossier assessments with the model mods pick (assessor.py, #160); None without a key.
        if assessor is None and config.openrouter_key:
            assessor = Assessor(config.openrouter_key, config.openrouter_models)
        self.assessor = assessor
        # Sync with other bots in a shared server (spec 13): None until the sync channel checks out.
        self.sync: Sync | None = None
        self._sync_started = False
        register_commands(
            self.tree, store, config, lambda: (self.topics, self.topics_state), assessor, lambda: self.sync
        )
        register_import_commands(self.tree, config)
        # The new-build announcement (announce.py): when this process started, and whether it has
        # tried yet. Ready comes again after a reconnect that can't resume; it announces once.
        self.started = time.time()
        self.build_info_path = BUILD_INFO
        self._announce_tried = False
        # The server's updater (deploy.py), and the server /<name>-deploy is registered in, if any.
        self.updater = Updater()
        self.deploy_guild_id: int | None = None

    async def connect(self, *, reconnect: bool = True) -> None:
        """Connects, and goes on without the Presence Intent if Discord refuses it (spec 13.6). A
        refusal without it is about the Message Content Intent, which the bot can't do without."""
        try:
            await super().connect(reconnect=reconnect)
        except discord.PrivilegedIntentsRequired:
            if not self.intents.presences:
                raise
            logger.error(
                "Discord refused the Presence Intent. Turn it on for the bot in the Discord Developer Portal: "
                "until then this bot can't see which other bots are online, and acts on every message "
                "in the synced server%s.",
                "" if self.config.sync_act else " (none, with CIABOT_SYNC_ACT=false)",
            )
            # discord.py reads the intents from here on every connect.
            self._connection._intents.presences = False
            await super().connect(reconnect=reconnect)

    async def setup_hook(self) -> None:
        if self.config.topic_model:
            self.in_background(self.load_topics())
        self.in_background(self.prune_dossiers_hourly())
        if self.videos:
            self.in_background(self.check_ytdlp())
        self.in_background(self.heartbeat())
        await self.add_deploy_commands()
        await self.sync_commands()

    async def heartbeat(self) -> None:
        """Touches the health check's file while connected to Discord (deploy.py)."""
        while True:
            if self.is_ready() and not self.is_closed() and math.isfinite(self.latency):
                beat()
            await asyncio.sleep(HEARTBEAT_INTERVAL)

    async def add_deploy_commands(self) -> None:
        """/<name>-deploy, in the release feed's server, when the server's updater is there (deploy.py)."""
        if not self.config.deploy_feed_id:
            return
        if not self.updater.available:
            logger.warning(
                "CIABOT_DEPLOY_FEED is set, but the updater's folder isn't mounted at %s: run "
                "deploy/setup-server.sh again. Releases in the feed won't be installed until the hourly check.",
                self.updater.dir,
            )
            return
        try:
            channel = await self.fetch_channel(self.config.deploy_feed_id)
            is_owner = await owner_check(self)
        except discord.HTTPException as e:
            logger.error("Can't see the release feed channel %s: %s", self.config.deploy_feed_id, e)
            return
        guild = getattr(channel, "guild", None)
        if guild is None:
            logger.error("The release feed channel %s isn't in a server", self.config.deploy_feed_id)
            return
        self.deploy_guild_id = guild.id
        self.tree.add_command(
            deploy_commands(self.config.command_name, self.updater, is_owner), guild=discord.Object(id=guild.id)
        )

    def in_background(self, work: Coroutine[Any, Any, None]) -> None:
        task = asyncio.create_task(work)
        self._background.add(task)
        task.add_done_callback(self._background.discard)

    async def check_ytdlp(self) -> None:
        """A yt-dlp that doesn't run shows up in the log at startup, not at the first link."""
        assert self.videos
        try:
            async with asyncio.timeout(30):
                logger.info("yt-dlp %s", await self.videos.version())
        except (MediaError, OSError, TimeoutError) as e:
            logger.warning("yt-dlp doesn't run, so uploads will fall back to links: %s", e)

    async def prune_dossiers_hourly(self) -> None:
        """Deletes dossier days past the window in every server, even ones with dossiers off: at
        startup, then every hour."""
        while True:
            self.prune_dossiers()
            await asyncio.sleep(PRUNE_INTERVAL)

    def prune_dossiers(self, now: float | None = None) -> None:
        now = time.time() if now is None else now
        try:
            self.store.forget_seen(first_id_at(now - REMEMBER_S - 86400))
        except Exception:
            logger.exception("Could not forget old synced messages")
        try:
            deleted = self.store.prune_dossiers(int(now) // 86400)
        except Exception:
            logger.exception("Could not delete old dossier days")
            return
        if deleted:
            logger.info("Deleted %d dossier days past the window", deleted)

    async def load_topics(self) -> None:
        """Loads the topic model off the event loop, so the bot starts working right away. Until it's
        ready, keyword redaction acts like random words and topic tallies count only their words."""
        if self.config.topic_model is None:
            return
        self.topics = await asyncio.to_thread(load_topics, self.config.topic_model, self.config.model_dir)
        self.topics_state = "ready" if self.topics else "failed"

    async def sync_commands(self) -> None:
        """Registers the slash commands. A failure is logged and the bot keeps running: redaction and
        tallies don't need them, and crashing would only restart into the same error."""
        guild = discord.Object(id=self.config.guild_id) if self.config.guild_id else None
        try:
            if guild:
                # Commands synced to one server show up at once; global ones can take up to an hour.
                self.tree.copy_global_to(guild=guild)
                synced = await self.tree.sync(guild=guild)
            else:
                synced = await self.tree.sync()
        except discord.HTTPException as e:
            if guild and e.code == MISSING_ACCESS:
                logger.error(
                    "Can't register slash commands in server %s (CIABOT_GUILD_ID): the bot isn't in it, or was "
                    "invited without the applications.commands scope. Invite it again, or leave CIABOT_GUILD_ID "
                    "empty to register them everywhere. Running without slash commands.",
                    guild.id,
                )
            else:
                logger.error("Couldn't register slash commands; running without them: %s", e)
            return
        where = f"in server {guild.id}" if guild else "globally"
        logger.info("Synced %d slash commands %s", len(synced), where)
        if self.deploy_guild_id and self.deploy_guild_id != self.config.guild_id:
            try:
                await self.tree.sync(guild=discord.Object(id=self.deploy_guild_id))
            except discord.HTTPException as e:
                logger.error("Couldn't register /%s-deploy: %s", self.config.command_name, e)

    def clear_stale_commands(self, guild: discord.abc.Snowflake) -> None:
        """In global mode, removes server-only commands left over from running with CIABOT_GUILD_ID, so
        no command shows twice (spec 2.1). Once per server per run, in the background."""
        if self.config.guild_id or guild.id in self._commands_checked:
            return
        self._commands_checked.add(guild.id)
        self.in_background(self._clear_stale_commands(guild))

    async def _clear_stale_commands(self, guild: discord.abc.Snowflake) -> None:
        try:
            async with asyncio.timeout(30):
                registered = await self.tree.fetch_commands(guild=guild)
                # Global mode adds no server-only commands but /<name>-deploy (deploy.py).
                stale = [c for c in registered if self.tree.get_command(c.name, guild=guild) is None]
                if not stale:
                    return
                await self.tree.sync(guild=guild)
        except (discord.HTTPException, TimeoutError) as e:
            self._commands_checked.discard(guild.id)  # try again on the next on_ready
            logger.error("Couldn't remove old slash commands from server %s: %s", guild.id, e)
            return
        logger.info("Removed %d old server-only slash commands from server %s", len(stale), guild.id)

    async def on_ready(self) -> None:
        for guild in self.guilds:
            self.store.ensure_guild(guild.id)
            self.clear_stale_commands(guild)
        logger.info("Logged in as %s (ID: %s) in %d servers", self.user, self.user and self.user.id, len(self.guilds))
        if self.config.sync_channel_id and not self._sync_started:
            self._sync_started = True
            self.in_background(self.start_sync(self.config.sync_channel_id))
        elif self.sync is not None:
            # After a reconnect that couldn't resume, look the peers up again.
            self.in_background(self.find_peers(self.sync.guild_id))
        beat()
        if self.config.announce_channel_id and not self._announce_tried:
            self._announce_tried = True
            self.in_background(self.announce(self.config.announce_channel_id))

    async def announce(self, channel_id: int) -> None:
        await self.announce_build(channel_id)
        await self.announce_rollback(channel_id)

    async def announce_rollback(self, channel_id: int) -> None:
        """Says so when the updater rolled back to this bot (deploy.py), once per rollback."""
        file = self.config.db_path.parent / DEPLOY_ANNOUNCED_FILE
        event = rollback_to_announce(self.updater.state(), read_deploy_announced(file))
        if event is None:
            return
        try:
            async with asyncio.timeout(ANNOUNCE_TIMEOUT):
                channel = self.get_partial_messageable(channel_id)
                await channel.send(rollback_announcement(event), allowed_mentions=discord.AllowedMentions.none())
            write_announced(file, str(event["id"]))
        except (discord.HTTPException, TimeoutError, OSError) as e:
            logger.warning("Couldn't announce the rollback in channel %s: %s", channel_id, e)

    async def announce_build(self, channel_id: int) -> None:
        """Posts the new-build announcement unless this build was announced already. The build is
        recorded only once the post is up, so a failed post is tried again on the next start.
        Failures are logged; they never stop the bot."""
        build = read_build_info(self.build_info_path)
        if build is None:
            logger.warning(
                "CIABOT_ANNOUNCE_CHANNEL_ID is set, but there's no build info (%s), so no announcement: "
                "deploy/build-info.sh writes it before the image is built",
                self.build_info_path,
            )
            return
        file = self.config.db_path.parent / ANNOUNCED_FILE
        previous = read_announced(file)
        if previous == build.version:
            logger.info("Build %s already announced", build.version[:7])
            return
        text = announcement(build, previous, self.started)
        try:
            async with asyncio.timeout(ANNOUNCE_TIMEOUT):
                channel = self.get_partial_messageable(channel_id)
                await channel.send(text, allowed_mentions=discord.AllowedMentions.none())
        except (discord.HTTPException, TimeoutError) as e:
            hint = " The bot needs View Channel and Send Messages there." if isinstance(e, discord.Forbidden) else ""
            logger.warning("Couldn't announce the new build in channel %s: %s.%s", channel_id, e, hint)
            return
        try:
            write_announced(file, build.version)
        except OSError as e:
            logger.error(
                "Announced the new build but couldn't record it in %s; it will be announced again: %s",
                file,
                e,
            )
            return
        shown = previous[:7] or "-"
        logger.info("Announced build %s (previous: %s) in channel %s", build.version[:7], shown, channel_id)

    async def on_guild_join(self, guild: discord.Guild) -> None:
        self.store.ensure_guild(guild.id)
        self.clear_stale_commands(guild)
        logger.info("Joined server %s (%s)", guild.name, guild.id)

    def warn_once(self, channel_id: int, problem: str) -> None:
        key = (channel_id, problem)
        now = time.monotonic()
        if now - self._warned.get(key, -WARNING_INTERVAL) >= WARNING_INTERVAL:
            self._warned[key] = now
            logger.warning("Channel %s: %s", channel_id, problem)

    def in_instance_scope(self, channel: MessageableChannel) -> bool:
        """A test instance (IS_PRODUCTION=false) acts only in its debug channel, and a production
        instance with DEBUG_CHANNEL_ID set leaves that channel to the test instance."""
        in_debug = self.config.debug_channel_id in channel_ids(channel)
        return not in_debug if self.config.is_production else in_debug

    def redacts_in(self, channel: MessageableChannel, settings: GuildSettings) -> bool:
        """enabled, the pause and the channel list stop redaction. Tallies, embed fixes and reactions have
        their own switches, and follow the channel list only when it covers everything."""
        if not settings.enabled or settings.is_paused():
            return False
        return settings.redacts_in(channel_ids(channel))

    def sync_problem(self, channel_id: int) -> tuple[discord.TextChannel | None, str | None]:
        """The sync channel, or why it can't be used (spec 13.1)."""
        channel = self.get_channel(channel_id)
        if not isinstance(channel, discord.TextChannel):
            return None, "it isn't a text channel this bot can see"
        if channel.permissions_for(channel.guild.default_role).view_channel:
            return None, "@everyone can see it, and sync messages carry dossiers and RAADS-R scores"
        mine = channel.permissions_for(channel.guild.me)
        needed = ("view_channel", "send_messages", "attach_files", "read_message_history")
        missing = [name.replace("_", " ") for name in needed if not getattr(mine, name)]
        if missing:
            return None, f"this bot is missing {', '.join(missing)} there"
        return channel, None

    async def start_sync(self, channel_id: int) -> None:
        """Checks the sync channel, applies what was sent while this bot was away, then sends this
        bot's changes every few seconds (spec 13)."""
        channel, problem = self.sync_problem(channel_id)
        if channel is None or self.user is None:
            logger.error("Not syncing: the sync channel %s can't be used: %s", channel_id, problem)
            return

        async def send(text: str, body: bytes) -> int:
            file = discord.File(io.BytesIO(body), filename=SYNC_FILENAME)
            sent = await channel.send(text, file=file, allowed_mentions=discord.AllowedMentions.none())
            return sent.id

        guild_id = channel.guild.id
        self.store.ensure_guild(guild_id)
        sync = Sync(self.store, guild_id, self.user.id, self.config.sync_peers, send)
        self.sync = sync
        if self.config.sync_role_guild_id is not None and self.config.sync_roles is not None:
            self.in_background(
                run_roles(
                    channel,
                    self.config.sync_role_guild_id,
                    self.user.id,
                    self.config.sync_role_peers or self.config.sync_peers,
                    self.config.sync_roles,
                )
            )
        await self.find_peers(guild_id)
        try:
            cursor = self.store.sync_cursor(guild_id)
            if cursor is None:
                # The first time: nothing sent before now applies (spec 13.4).
                latest = [m async for m in channel.history(limit=1)]
                cursor = latest[0].id if latest else 0
                self.store.set_sync_cursor(guild_id, cursor)
            async for message in channel.history(limit=None, after=discord.Object(id=cursor), oldest_first=True):
                await self.read_sync(message)
        except discord.HTTPException:
            logger.exception("Could not read the sync channel's history; going on with new messages")
        logger.info("Syncing server %s with %d other bots", guild_id, len(self.config.sync_peers))
        while True:
            await asyncio.sleep(SYNC_INTERVAL)
            if sync.pending:
                await sync.flush(time.time())

    def read_feed(self, message: discord.Message) -> None:
        """A release posted in the repository's feed has the updater check now (deploy.py)."""
        if message.author.id != self.config.deploy_feed_author or not mentions_release(message):
            return
        if not self.updater.available:
            return
        try:
            self.updater.ask("check")
        except OSError as e:
            logger.warning("Couldn't ask the updater to check for the new release: %s", e)
            return
        logger.info("A release was posted in the feed; asked the updater to check")

    async def find_peers(self, guild_id: int) -> None:
        """Caches the peers in the synced server with their status, which presence updates then keep
        current. Without the members intent, discord.py caches no other members on its own."""
        guild = self.get_guild(guild_id)
        if guild is None or not self.intents.presences:
            return
        peers = list(self.config.sync_peers)
        try:
            found = await guild.query_members(user_ids=peers, limit=len(peers), presences=True, cache=True)
        except (TimeoutError, discord.ClientException) as e:
            logger.error("Could not look up the other bots in the synced server: %s", e)
            return
        missing = set(peers) - {member.id for member in found}
        if missing:
            listed = ", ".join(str(peer) for peer in sorted(missing))
            logger.warning("These bots in CIABOT_SYNC_PEERS aren't in the synced server: %s", listed)

    def candidates(self, guild: discord.Guild) -> list[int]:
        """The bots that may act on a message in the synced server (spec 13.6): this one unless
        CIABOT_SYNC_ACT is false, and each peer that shows online there."""
        found = [self.user.id] if self.user and self.config.sync_act else []
        if self.intents.presences:
            for peer in self.config.sync_peers:
                member = guild.get_member(peer)
                if member is not None and member.status is discord.Status.online:
                    found.append(peer)
        return found

    def acts_on(self, message: discord.Message) -> bool:
        """Whether this bot is the one to act on a message (spec 13.6): always, outside the synced
        server and while sync isn't running."""
        sync = self.sync
        guild = message.guild
        if sync is None or guild is None or guild.id != sync.guild_id or self.user is None:
            return True
        return acting_bot(message.id, self.candidates(guild)) == self.user.id

    async def read_sync(self, message: discord.Message) -> None:
        """Applies a message in the sync channel, if it's a sync message from this bot or a peer."""
        sync = self.sync
        if sync is None or not sync.accepts(message.author.id):
            return
        attachment = next((a for a in message.attachments if a.filename == SYNC_FILENAME), None)
        if attachment is None:
            return
        if attachment.size > SYNC_MAX_SIZE:
            logger.warning("Ignored sync message %s: its sync.json is too big", message.id)
            return
        try:
            data = await attachment.read()
        except discord.HTTPException:
            logger.exception("Could not read sync message %s", message.id)
            return
        payload = sync.read(data)
        if payload is None:
            logger.warning("Ignored sync message %s: its sync.json isn't one for this server", message.id)
            return
        try:
            sync.apply(message.id, payload, time.time())
        except Exception:
            logger.exception("Could not apply sync message %s", message.id)

    async def on_message(self, message: discord.Message) -> None:
        if message.channel.id == self.config.deploy_feed_id:
            self.read_feed(message)
            return
        if message.channel.id == self.config.sync_channel_id:
            await self.read_sync(message)
            return
        if not_looked_at(message) or isinstance(message.channel, discord.GroupChannel):
            return
        if not self.in_instance_scope(message.channel):
            return
        # In the synced server, one bot acts on each message and the others get its counts and
        # records through sync (spec 13.6).
        if not self.acts_on(message):
            return
        settings = self.store.ensure_guild(message_guild(message).id)
        if not settings.works_in(channel_ids(message.channel)):
            return
        # The bypass prefix makes the bot leave a message alone entirely: no redaction, tallies,
        # embed fixes or reactions (spec 4.1, item 3).
        if settings.bypassed(message.content):
            return
        # Users and roles a mod left out of some features.
        out = settings.excluded_from(message.author.id, author_roles(message))

        # Tallies: independent of redaction (enabled and the pause). Counted
        # once per message, at the message's own time (spec 5.3).
        reactions: list[list[str | discord.PartialEmoji]] = []
        tally_reactions: list[str] = []
        if settings.tallies_enabled and "tallies" not in out:
            sent_at = message.created_at.timestamp()
            for tally in await self.counted_tallies(message):
                self.store.count(tally, message.author.id, now=sent_at, message_id=message.id)
                try:
                    reactions.append(reaction_emoji(tally.reaction))
                    tally_reactions.append(tally.reaction)
                except ValueError as e:
                    logger.error("Tally %s in server %s has a bad reaction: %s", tally.name, tally.guild_id, e)
        # Reactions to people (spec 9): after the tallies' reactions, with their own draws, and
        # never a second spelled word.
        given = list(tally_reactions)
        if settings.reactions_enabled and "reactions" not in out:
            for reaction in drawn(settings.reactions, message.author.id, self.rng.randrange, tally_reactions):
                given.append(reaction)
                try:
                    reactions.append(reaction_emoji(reaction))
                except ValueError as e:
                    logger.error("A reaction in server %s is unreadable: %s", settings.guild_id, e)

        # The cover-up (spec 4) and, in replace mode, embed fixes (spec 8.5) share one replay.
        censored = None if "redaction" in out else self.censor(message, settings)
        embeds = settings.embeds_enabled and "embeds" not in out
        fixed = None
        if embeds and settings.embeds_mode == "replace":
            fixed = fix_text(censored or message.content, settings.embed_fixes, self.fake_rng)
        replay = None
        if fixed is not None:
            replay = await self.replace(message, fixed, as_bot=censored is not None)
        if replay is None and censored is not None:
            fixed = None  # the fixed text couldn't go out: fall back to replying
            replay = await self.replace(message, censored, as_bot=True)
        # If the message was replaced, the reactions go on the replacement.
        target = message.channel.get_partial_message(replay.id) if replay else message
        await self.react(target, reactions)
        if settings.dossiers_enabled and "dossiers" not in out:
            interest = await self.record_dossier(
                message, settings, redacted=censored is not None and replay is not None
            )
            await self.react_to_interest(target, settings, interest, given)
        if not embeds:
            return
        if replay and fixed is not None:
            fixed_to = target  # the replay carries the fixed links
        else:
            fixed_to = target if await self.fix_embeds(message, target, settings) else None
        tracked = settings.tracking_sticker and has_tracking(message.content, settings.embed_fixes)
        if fixed_to and tracked and self.sticker_due(message, settings):
            await self.send_tracking_sticker(message, fixed_to, settings.tracking_sticker)

    def sticker_due(self, message: discord.Message, settings: GuildSettings) -> bool:
        """The tracking sticker's cooldown, then its chance (spec 8.6, steps 1 and 2). In the
        cooldown, nothing is drawn."""
        last = self._last_sticker.get((settings.guild_id, message.author.id))
        cooldown = settings.tracking_sticker_cooldown
        if cooldown and last is not None and message.created_at.timestamp() - last < cooldown:
            return False
        return self.rng.randrange(100) < settings.tracking_sticker_chance

    async def fix_embeds(self, message: discord.Message, target, settings: GuildSettings) -> bool:
        """Replies to target (the message, or its replay) with fixed links, and hides its previews
        when every link that could show one was fixed (spec 8). In reply mode, links whose rule
        uploads get their video posted first, each as its own reply, instead of the link (spec
        8.8). Returns whether a reply went out."""
        fixes = find_fixes(message.content, settings.embed_fixes, self.fake_rng)
        if not fixes.links:
            return False
        channel = message.channel
        perms = message_permissions(message)
        can_send = perms.send_messages_in_threads if isinstance(channel, discord.Thread) else perms.send_messages
        if not (can_send and perms.embed_links):
            self.warn_once(channel.id, "missing the Send Messages or Embed Links permission for embed fixes")
            return False
        uploaded: set[int] = set()
        # A link that can't have a video to upload doesn't wait for the slot to find that out.
        uploads = [u for u in fixes.uploads if covers(u.source)]
        if uploads and self.videos and settings.embeds_mode == "reply":
            if perms.attach_files:
                uploaded = await self.upload_videos(message, target, uploads)
            else:
                self.warn_once(channel.id, "missing the Attach Files permission to upload videos, posting links")
        links = [link for i, link in enumerate(fixes.links) if i not in uploaded]
        if links:
            try:
                await channel.send(
                    "\n".join(links),
                    reference=self.reference_to(message, target),
                    allowed_mentions=discord.AllowedMentions.none(),
                )
            except discord.HTTPException:
                logger.exception("Could not post embed fixes for message %s", target.id)
                return bool(uploaded)
        if not fixes.hide_previews:
            return True
        if not perms.manage_messages:
            self.warn_once(channel.id, "missing the Manage Messages permission to hide link previews")
            return True
        try:
            await self.suppress_embeds(channel.id, target.id)
        except discord.HTTPException:
            logger.exception("Could not hide the previews of message %s", target.id)
        return True

    async def upload_videos(self, message: discord.Message, target, uploads: list[Upload]) -> set[int]:
        """Posts the video of each of uploads, each as its own reply, in order (spec 8.8), and
        returns the indexes in the fixes' links of those that went out. A link whose video can't be
        fetched, doesn't fit or fails to post is left for the link reply."""
        assert self.videos
        limit = upload_limit(message_guild(message).premium_tier)
        deadline = asyncio.get_running_loop().time() + UPLOAD_TIMEOUT
        uploaded: set[int] = set()
        # Typing lasts until the videos are out: a re-encode outlives the deadline.
        typing = asyncio.create_task(self.keep_typing(message.channel))
        try:
            for upload in uploads:
                if await self.upload_one(message, target, upload.source, limit, deadline):
                    uploaded.add(upload.index)
        finally:
            typing.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await typing
        return uploaded

    async def upload_one(self, message: discord.Message, target, source: str, limit: int, deadline: float) -> bool:
        """Fetches and posts one video while holding the upload slot, by deadline (the event loop's
        time). Returns whether it went out. When the fetch offers to re-encode the video, that runs
        past deadline, on ENCODE_BUDGET of its own; the slot is held throughout, so one video at a
        time is fetched, encoded and in memory."""
        assert self.videos
        loop = asyncio.get_running_loop()
        try:
            async with asyncio.timeout_at(deadline):
                await self._upload_slot.acquire()
        except TimeoutError:
            # An earlier link's video took what time the message had.
            logger.info("No time left for the video from %s, posting the link", source)
            return False
        try:
            start = time.monotonic()
            offer: Reencode | None = None
            try:
                async with asyncio.timeout_at(min(deadline, loop.time() + FETCH_TIMEOUT)):
                    video: Video = await self.videos.fetch(source, limit)
            except Reencode as e:
                offer = e
            except (MediaError, TimeoutError) as e:
                logger.info("No video to upload from %s, posting the link: %s", source, str(e) or "timed out")
                return False
            except Exception:
                logger.exception("Could not fetch the video at %s, posting the link", source)
                return False
            fetched = time.monotonic() - start
            post_by = deadline
            encoded = ""
            if offer is not None:
                logger.info("Re-encoding the video from %s to fit: %s", source, offer.cause)
                began = time.monotonic()
                try:
                    async with asyncio.timeout(ENCODE_BUDGET):
                        video = await offer.run()
                except (MediaError, TimeoutError) as e:
                    logger.warning(
                        "Re-encoding the video from %s failed, posting the link: %s", source, str(e) or "timed out"
                    )
                    return False
                except Exception:
                    logger.exception("Could not re-encode the video from %s, posting the link", source)
                    return False
                encoded = f", {offer.secs:.0f} s of video re-encoded in {time.monotonic() - began:.1f} s"
                post_by = loop.time() + POST_TIMEOUT
            if loop.time() >= post_by:
                logger.info("No time left to post the video from %s, posting the link", source)
                return False
            try:
                async with asyncio.timeout_at(post_by):
                    await message.channel.send(
                        file=discord.File(io.BytesIO(video.data), filename=video.name),
                        reference=self.reference_to(message, target),
                        allowed_mentions=discord.AllowedMentions.none(),
                    )
            except TimeoutError:
                logger.info("No time left to post the video from %s, posting the link", source)
                return False
            except discord.HTTPException:
                size = len(video.data)
                logger.exception("Could not post the video from %s (%d bytes), posting the link", source, size)
                return False
            logger.info(
                "Uploaded the video from %s: %d bytes, %s, format %s, fetched in %.1f s%s, posted in %.1f s total",
                source,
                len(video.data),
                video.how,
                video.format or "?",
                fetched,
                encoded,
                time.monotonic() - start,
            )
            return True
        finally:
            self._upload_slot.release()

    @staticmethod
    async def keep_typing(channel) -> None:
        """Shows the typing indicator until cancelled. Best effort: failures are ignored."""
        while True:
            with contextlib.suppress(discord.HTTPException):
                await channel.typing()
            await asyncio.sleep(TYPING_EVERY)

    @staticmethod
    def reference_to(message: discord.Message, target) -> discord.MessageReference:
        return discord.MessageReference(
            message_id=target.id, channel_id=message.channel.id, guild_id=message_guild(message).id
        )

    async def send_tracking_sticker(self, message: discord.Message, target, sticker_id: int) -> None:
        """Replies to target with the server's tracking sticker (spec 8.6), and starts the author's
        cooldown when it went out. Failures are only logged."""
        try:
            # discord.py serializes stickers by ID, including stickers outside the local cache.
            await message.channel.send(  # ty: ignore[no-matching-overload]
                stickers=[discord.Object(id=sticker_id)],
                reference=self.reference_to(message, target),
                allowed_mentions=discord.AllowedMentions.none(),
            )
        except discord.HTTPException:
            logger.exception("Could not send the tracking sticker %s for message %s", sticker_id, target.id)
            return
        self._last_sticker[(message_guild(message).id, message.author.id)] = message.created_at.timestamp()

    async def suppress_embeds(self, channel_id: int, message_id: int) -> None:
        # Message.edit can't do this for a webhook's message (a replay); this endpoint can, with
        # Manage Messages.
        flags = discord.MessageFlags(suppress_embeds=True)
        with handle_message_parameters(flags=flags) as params:
            await self.http.edit_message(channel_id, message_id, params=params)

    async def react(self, message: discord.Message | discord.PartialMessage, reactions: list[list]) -> None:
        """Adds each reaction's emoji in order. If one letter of a spelled word fails, the rest of that
        word is skipped, so it never reads as a different word (spec 5.3)."""
        seen = set()
        for emoji in reactions:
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
                    break

    async def record_dossier(self, message: discord.Message, settings: GuildSettings, *, redacted: bool) -> str | None:
        """Adds the message to its author's dossier, if they enlisted and it's in a channel dossiers
        record in: only totals, never its text. Returns the interest it counted toward, if any."""
        guild_id = message_guild(message).id
        if self.store.enlisted_at(guild_id, message.author.id) is None:
            return None
        if settings.dossier_channels and not channel_ids(message.channel) & settings.dossier_channels:
            return None
        sent = message.created_at
        scored, interest = False, None
        if self.topics is not None:
            found = interests(settings.dossier_interests, settings.dossier_examples)
            scores = await asyncio.to_thread(self.topics.scores, message.content, list(found.values()))
            if scores is not None:
                scored, interest = True, closest(list(found), scores)
        replied = reply_to(message)
        replied_to = replied.author_id if replied and replied.author_id != message.author.id else None
        # A thread counts toward its channel.
        channel_id = getattr(message.channel, "parent_id", None) or message.channel.id
        activity = Activity(sent.hour, channel_id, scored, interest, replied_to, redacted)
        self.store.record(guild_id, message.author.id, int(sent.timestamp() // 86400), activity, message.id)
        return interest

    async def react_to_interest(
        self,
        target: discord.Message | discord.PartialMessage,
        settings: GuildSettings,
        interest: str | None,
        given: list[str],
    ) -> None:
        """The interest's reaction (spec 10.5), after the message's other reactions. A spelled word
        is left out when the message already got one."""
        reaction = settings.dossier_reactions.get(interest) if interest else None
        if reaction is None or (is_spelled(reaction) and any(is_spelled(r) for r in given)):
            return
        try:
            await self.react(target, [reaction_emoji(reaction)])
        except ValueError as e:
            logger.error(
                "The reaction for the interest %s in server %s is unreadable: %s", interest, settings.guild_id, e
            )

    async def counted_tallies(self, message: discord.Message) -> list:
        """The tallies a message counts for (spec 5.3): by their words, and, with the topic model,
        by their topics (spec 11). Topic scoring runs off the event loop."""
        tallies = self.store.tallies(message_guild(message).id)
        if self.topics is None or not any(t.topic for t in tallies):
            return counted(message.content, tallies)
        return await asyncio.to_thread(counted, message.content, tallies, self.topics.scores)

    def censor(self, message: discord.Message, settings: GuildSettings) -> str | None:
        """The censored text, if the cover-up picks the message (spec 4); None otherwise."""
        if not self.redacts_in(message.channel, settings):
            return None
        if skip_reason(message):
            return None
        # on_message has already left bypassed messages alone.
        content = message.content
        if not content:
            return None
        keywords = self.topics.keywords if self.topics and settings.random_mode == "keywords" else None
        return redact(content, settings.triggers, settings.chances, settings.styles, self.rng, keywords)

    async def replace(self, message: discord.Message, text: str, *, as_bot: bool) -> discord.Message | None:
        """Replays text in place of the message, then deletes the original (spec 4.5). Returns the
        replay, or None when the message was left alone. as_bot lets the bot post the copy itself
        when there's no webhook, which only the cover-up does."""
        if skip_reason(message):
            return None
        if not message_permissions(message).manage_messages:
            # Without it the original can't be deleted, so leave the message alone.
            self.warn_once(message.channel.id, "missing the Manage Messages permission; not replacing messages here")
            return None

        logger.info("Replacing message %s from %s in %s", message.id, message.author.id, message_guild(message).id)
        # Post the replacement first, and delete the original only once that worked,
        # so a failed post never loses the message.
        try:
            first = await self.replay(message, text, as_bot=as_bot)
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

    async def replay(self, message: discord.Message, censored: str, *, as_bot: bool) -> discord.Message | None:
        """Posts the text under the author's name and avatar through a channel webhook. Without
        one, posts a normal message naming the author if as_bot, else nothing. Returns None,
        posting nothing, when the replay would be too long for one message."""
        channel = message.channel
        thread = channel if isinstance(channel, discord.Thread) else None
        # Webhooks belong to channels; a thread's messages go through its parent's webhook.
        parent = thread.parent if thread else channel

        webhook = await self.webhook_for(parent) if parent is not None else None
        if webhook is None:
            return await self.send_as_bot(message, censored) if as_bot else None

        text = replay_text(censored, reply_to(message))
        if text is None:
            logger.info("The replacement for message %s would be too long; leaving it alone", message.id)
            return None
        author = message.author

        async def send(hook: discord.Webhook):
            return await hook.send(
                text,
                username=webhook_username(author.display_name),
                avatar_url=author.display_avatar.url,
                allowed_mentions=discord.AllowedMentions.none(),
                wait=True,
                thread=thread or discord.utils.MISSING,
            )

        try:
            return await send(webhook)
        except discord.NotFound:
            # The webhook was deleted: make a new one and try once more.
            assert parent is not None  # webhook_for was called with this channel.
            self.store.forget_webhook(parent.id)
            webhook = await self.webhook_for(parent)
            if webhook is None:
                return await self.send_as_bot(message, censored) if as_bot else None
            return await send(webhook)

    async def webhook_for(self, channel) -> discord.Webhook | None:
        cached = self.store.webhook(channel.id)
        if cached:
            return discord.Webhook.partial(cached.id, cached.token, client=self)
        if not hasattr(channel, "create_webhook"):
            return None
        if not channel.permissions_for(channel.guild.me).manage_webhooks:
            self.warn_once(channel.id, "missing the Manage Webhooks permission to post replacements")
            return None
        try:
            # Reuse a webhook this bot made earlier, so they don't pile up if the database is reset.
            existing = [
                w for w in await channel.webhooks() if w.user and self.user and w.user.id == self.user.id and w.token
            ]
            webhook = existing[0] if existing else await channel.create_webhook(name=WEBHOOK_NAME)
        except discord.HTTPException:
            logger.exception("Could not set up a webhook in channel %s", channel.id)
            return None
        self.store.save_webhook(channel.id, CachedWebhook(webhook.id, webhook.token))
        return webhook

    async def send_as_bot(self, message: discord.Message, censored: str) -> discord.Message | None:
        """Not in the spec: without a webhook, the bot posts the copy itself, naming the author and
        replying where the original replied."""
        text = replay_text(f"{message.author.mention}:\n{censored}")
        if text is None:
            logger.info("The replacement for message %s would be too long; leaving it alone", message.id)
            return None
        mentions = discord.AllowedMentions.none()
        if message.type == discord.MessageType.reply and message.reference and message.reference.message_id is not None:
            reference = discord.MessageReference(
                message_id=message.reference.message_id,
                channel_id=message.reference.channel_id,
                fail_if_not_exists=False,
            )
            return await message.channel.send(text, allowed_mentions=mentions, reference=reference)
        return await message.channel.send(text, allowed_mentions=mentions)
