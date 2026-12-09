"""Slash commands: /cia (settings), /tally (reaction counters) and /leaderboard.

Changing anything needs the Manage Messages permission (or being CIABOT_ADMIN_ID).
Errors meant for the user are raised as UserError; anything else is logged, and the user
gets a short apology.
"""

from __future__ import annotations

import logging
import re
import time
from typing import Literal

import discord
from discord import app_commands

from .config import Config
from .matching import Term
from .redaction import DEFAULT_STYLES
from .replay import MAX_MESSAGE_LENGTH
from .store import (
    FOREVER,
    MAX_STYLE_LENGTH,
    MAX_TERM_LENGTH,
    TALLY_NAME_LENGTH,
    GuildSettings,
    Store,
    Tally,
    ValidationError,
)

logger = logging.getLogger(__name__)

CHANNEL_ID = re.compile(r"\d{15,21}")
CUSTOM_EMOJI = re.compile(r"<a?:\w+:\d+>")
TALLY_NAME = re.compile(rf"[a-z0-9_-]{{1,{TALLY_NAME_LENGTH}}}")
DURATION_PART = re.compile(r"(\d+)\s*(w|weeks?|d|days?|h|hrs?|hours?|m|mins?|minutes?)?", re.IGNORECASE)
UNIT_SECONDS = {"w": 604800, "d": 86400, "h": 3600, "m": 60}
MAX_PAUSE = 10 * 365 * 86400

Percent = app_commands.Range[float, 0.0, 100.0]
WholePercent = app_commands.Range[int, 0, 100]
MatchMode = Literal["word", "substring"]


class UserError(Exception):
    """A problem with what the user asked for. Its message is shown to them as is."""


# Parsing helpers


def parse_channel_ids(text: str) -> set[int]:
    """Reads channel IDs or #channel mentions, separated by anything."""
    return {int(m) for m in CHANNEL_ID.findall(text)}


def parse_terms(text: str, mode: str = "word") -> list[Term]:
    """Comma-separated words or phrases: "glow, dirty bomb"."""
    terms = [t for t in (Term.parse(part, mode) for part in re.split(r"[,\n]", text)) if t]
    if not terms:
        raise UserError("I couldn't find any words in that. Separate words or phrases with commas.")
    if any(len(t.text) > MAX_TERM_LENGTH for t in terms):
        raise UserError(f"Words can be at most {MAX_TERM_LENGTH} characters.")
    return list(dict.fromkeys(terms))


def parse_duration(text: str) -> float | None:
    """Seconds from text like "2h", "90m", "1d 12h" or "30" (minutes). None means forever."""
    text = text.strip().lower()
    if text in {"forever", "indefinitely", "until resumed", "∞"}:
        return None
    if not text or not re.fullmatch(rf"(?:\s*{DURATION_PART.pattern}\s*,?)+", text, re.IGNORECASE):
        raise UserError('I didn\'t understand that duration. Try "30m", "2h", "1d 12h" or "forever".')
    seconds = sum(int(n) * UNIT_SECONDS[(unit or "m")[0]] for n, unit in DURATION_PART.findall(text))
    if seconds <= 0:
        raise UserError("The duration must be longer than zero.")
    return float(min(seconds, MAX_PAUSE))


def check_reaction(reaction: str) -> str:
    reaction = reaction.strip()
    if CUSTOM_EMOJI.fullmatch(reaction):
        return reaction
    if reaction.isascii() and reaction.isalpha():
        word = reaction.lower()
        if len(word) > 20 or len(set(word)) != len(word):
            raise UserError("A spelled-out reaction can be at most 20 letters, with no letter used twice.")
        return word
    if not reaction or len(reaction) > 32 or any(c.isascii() and (c.isalnum() or c.isspace()) for c in reaction):
        raise UserError("The reaction must be one emoji, a custom emoji, or a short word like `bad`.")
    return reaction


def tally_name(name: str) -> str:
    name = name.strip().lower()
    if not TALLY_NAME.fullmatch(name):
        raise UserError(f"Tally names are 1 to {TALLY_NAME_LENGTH} letters, digits, - or _.")
    return name


def pct(fraction: float) -> str:
    return f"{fraction * 100:g}%"


def describe_channels(s: GuildSettings) -> str:
    listed = ", ".join(f"<#{c}>" for c in sorted(s.channels))
    if s.channel_mode == "allow":
        return f"only in {listed}"
    if s.channel_mode == "deny":
        return f"everywhere except {listed}"
    return "everywhere"


def clip(text: str) -> str:
    return text if len(text) <= MAX_MESSAGE_LENGTH else text[: MAX_MESSAGE_LENGTH - 1] + "…"


def is_mod(interaction: discord.Interaction, config: Config) -> bool:
    if config.admin_id is not None and interaction.user.id == config.admin_id:
        return True
    return interaction.permissions.manage_messages


async def reply(interaction: discord.Interaction, text: str, *, public: bool = False) -> None:
    await interaction.response.send_message(
        clip(text), ephemeral=not public, allowed_mentions=discord.AllowedMentions.none()
    )


def register_commands(tree: app_commands.CommandTree, store: Store, config: Config) -> None:
    def require_mod(interaction: discord.Interaction) -> None:
        if not is_mod(interaction, config):
            raise UserError("You need the Manage Messages permission to do that.")

    def update(interaction: discord.Interaction, change) -> None:
        require_mod(interaction)
        try:
            store.update_guild(interaction.guild_id, change)
        except ValidationError as e:
            raise UserError(f"Nothing was changed: {e}.") from e
        logger.info(
            "%s (%s) changed the settings of server %s", interaction.user, interaction.user.id, interaction.guild_id
        )

    def get_tally(interaction: discord.Interaction, name: str) -> Tally:
        tally = store.tally(interaction.guild_id, tally_name(name))
        if tally is None:
            raise UserError(f"There's no tally called `{name}`. `/tally list` shows them all.")
        return tally

    def save_tally(interaction: discord.Interaction, tally: Tally, *, new: bool = False) -> None:
        try:
            store.save_tally(tally, new=new)
        except ValidationError as e:
            raise UserError(f"Nothing was changed: {e}.") from e

    async def tally_names(interaction: discord.Interaction, current: str) -> list[app_commands.Choice[str]]:
        names = [t.name for t in store.tallies(interaction.guild_id) if current.lower() in t.name]
        return [app_commands.Choice(name=n, value=n) for n in names[:25]]

    async def style_names(interaction: discord.Interaction, current: str) -> list[app_commands.Choice[str]]:
        styles = [s for s in store.guild(interaction.guild_id).styles if current.lower() in s.lower()]
        return [app_commands.Choice(name=s[:100], value=s[:100]) for s in styles[:25]]

    @tree.error
    async def on_error(interaction: discord.Interaction, error: app_commands.AppCommandError) -> None:
        original = getattr(error, "original", error)
        if isinstance(original, UserError):
            text = str(original)
        else:
            logger.error(
                "Command %s failed", interaction.command and interaction.command.qualified_name, exc_info=original
            )
            text = "Something went wrong; nothing was changed. The details are in the bot's logs."
        if interaction.response.is_done():
            await interaction.followup.send(text, ephemeral=True)
        else:
            await interaction.response.send_message(text, ephemeral=True)

    # /cia

    cia = app_commands.Group(name="cia", description="Agency business", guild_only=True)
    words = app_commands.Group(name="words", description="Trigger words: the bot redacts these", parent=cia)
    styles = app_commands.Group(name="styles", description="What redacted words are replaced with", parent=cia)
    channels = app_commands.Group(name="channels", description="Where the bot acts", parent=cia)

    @cia.command(name="status", description="Shows what the agency is up to in this server")
    async def status(interaction: discord.Interaction):
        s = store.guild(interaction.guild_id)
        if not s.enabled:
            state = "**off** (`/cia set enabled:True` turns it back on)"
        elif s.paused_until >= FOREVER:
            state = "**paused** until `/cia resume`"
        elif s.is_paused():
            state = f"**paused** until <t:{int(s.paused_until)}:f>"
        else:
            state = "**on**"
        where = describe_channels(s)
        lines = [
            f"The agency is {state}.",
            f"Trigger words: {len(s.triggers)} · Styles: {len(s.styles)} · Tallies: {len(store.tallies(s.guild_id))}",
            f"Trigger words are redacted with {pct(s.base_chance)} for the first, "
            f"+{pct(s.escalation)} for each next one, up to {pct(s.max_chance)}.",
            f"Other messages are picked {pct(s.random_chance)} of the time; "
            f"then each word with {pct(s.random_word_chance)}.",
            f"Bypass prefix: `{s.bypass_prefix}` · Redacting {where}",
        ]
        if not config.is_production:
            lines.append(f"Test instance: only acting in <#{config.debug_channel_id}>.")
        await reply(interaction, "\n".join(lines))

    @cia.command(name="help", description="Shows how to use the bot")
    async def help_command(interaction: discord.Interaction):
        prefix = store.guild(interaction.guild_id).bypass_prefix
        lines = [
            f"Start a message with `{prefix}` and the bot won't redact it.",
            f"Example: `{prefix}help I'm being chased by a paramilitary group`",
            "",
            "Everyone can use `/cia status`, `/cia help` and `/leaderboard`. "
            "Everything else needs the Manage Messages permission.",
        ]
        for command in sorted(tree.walk_commands(), key=lambda c: c.qualified_name):
            if isinstance(command, app_commands.Command):
                lines.append(f"`/{command.qualified_name}`: {command.description}")
        await reply(interaction, "\n".join(lines))

    @cia.command(name="pause", description="Pauses redaction in this server (tallies keep counting)")
    @app_commands.describe(duration='For example "30m", "2h", "1d" or "forever"')
    async def pause(interaction: discord.Interaction, duration: str):
        seconds = parse_duration(duration)
        until = FOREVER if seconds is None else time.time() + seconds

        def change(s):
            s.paused_until = until

        update(interaction, change)
        when = "until `/cia resume`" if seconds is None else f"until <t:{int(until)}:f>"
        await reply(interaction, f"The agency is paused {when}.")

    @cia.command(name="resume", description="Ends a pause")
    async def resume(interaction: discord.Interaction):
        def change(s):
            s.paused_until = 0

        update(interaction, change)
        await reply(interaction, "The agency is back at work.")

    @cia.command(name="set", description="Changes the bot's settings in this server")
    @app_commands.describe(
        enabled="Turn the bot on or off in this server",
        bypass_prefix="Messages starting with this aren't redacted",
        base_chance="% chance the first trigger word in a message is redacted",
        escalation="% added for each further trigger word in the same message",
        max_chance="The most any trigger word's chance can reach, in %",
        random_chance="% chance a message without trigger words is picked (0 turns this off)",
        random_word_chance="% chance each word of a picked message is redacted",
    )
    async def set_command(
        interaction: discord.Interaction,
        enabled: bool | None = None,
        bypass_prefix: app_commands.Range[str, 1, 10] | None = None,
        base_chance: WholePercent | None = None,
        escalation: WholePercent | None = None,
        max_chance: WholePercent | None = None,
        random_chance: Percent | None = None,
        random_word_chance: Percent | None = None,
    ):
        changes = {
            "enabled": enabled,
            "bypass_prefix": bypass_prefix,
            "base_chance": base_chance,
            "escalation": escalation,
            "max_chance": max_chance,
            "random_chance": random_chance,
            "random_word_chance": random_word_chance,
        }
        changes = {k: v for k, v in changes.items() if v is not None}
        if not changes:
            raise UserError("Pick at least one setting to change.")

        def change(s):
            for key, value in changes.items():
                setattr(s, key, value / 100 if key.endswith("chance") or key == "escalation" else value)

        update(interaction, change)
        await reply(interaction, "Updated: " + ", ".join(f"{k.replace('_', ' ')} → {v}" for k, v in changes.items()))

    @words.command(name="add", description="Adds trigger words or phrases")
    @app_commands.describe(words="Separated by commas, e.g. glow, dirty bomb", match="word (default) or substring")
    async def words_add(interaction: discord.Interaction, words: str, match: MatchMode = "word"):
        new = parse_terms(words, match)

        def change(s):
            s.triggers += [t for t in new if t not in s.triggers]

        update(interaction, change)
        await reply(interaction, "Added: " + ", ".join(map(str, new)))

    @words.command(name="remove", description="Removes trigger words")
    @app_commands.describe(words="Separated by commas")
    async def words_remove(interaction: discord.Interaction, words: str):
        gone = {t.text for t in parse_terms(words)}

        def change(s):
            s.triggers = [t for t in s.triggers if t.text not in gone]

        update(interaction, change)
        await reply(interaction, "Removed: " + ", ".join(sorted(gone)))

    @words.command(name="list", description="Lists the trigger words")
    async def words_list(interaction: discord.Interaction):
        require_mod(interaction)
        terms = store.guild(interaction.guild_id).triggers
        await reply(interaction, ", ".join(map(str, terms)) if terms else "No trigger words yet: `/cia words add`.")

    @styles.command(name="add", description="Adds a replacement style, e.g. [REDACTED BY THE ILLUMINATI]")
    async def styles_add(interaction: discord.Interaction, style: app_commands.Range[str, 1, MAX_STYLE_LENGTH]):
        style = style.replace("`", "").strip()
        if not style:
            raise UserError("The style can't be empty.")

        def change(s):
            if style not in s.styles:
                s.styles.append(style)

        update(interaction, change)
        await reply(interaction, f"Added `{style}`.")

    @styles.command(name="remove", description="Removes a replacement style")
    @app_commands.autocomplete(style=style_names)
    async def styles_remove(interaction: discord.Interaction, style: str):
        def change(s):
            if style not in s.styles:
                raise UserError(f"There's no style `{style}`.")
            s.styles.remove(style)

        update(interaction, change)
        await reply(interaction, f"Removed `{style}`.")

    @styles.command(name="list", description="Lists the replacement styles")
    async def styles_list(interaction: discord.Interaction):
        await reply(interaction, "\n".join(f"`{s}`" for s in store.guild(interaction.guild_id).styles))

    @styles.command(name="reset", description="Goes back to the default styles")
    async def styles_reset(interaction: discord.Interaction):
        def change(s):
            s.styles = list(DEFAULT_STYLES)

        update(interaction, change)
        await reply(interaction, "Back to the default styles.")

    channels_help = "Channel IDs or #channel mentions; their threads are included"

    def set_list(interaction: discord.Interaction, mode: str, channels: str) -> str:
        ids = parse_channel_ids(channels) or {interaction.channel_id}

        def change(s):
            if s.channels and s.channel_mode != mode:
                other = "allowed" if s.channel_mode == "allow" else "denied"
                raise UserError(f"The list holds {other} channels. Clear it first with `/cia channels clear`.")
            listed = ids & s.channels
            if listed:
                raise UserError("Already listed: " + ", ".join(f"<#{i}>" for i in sorted(listed)))
            s.channel_mode = mode
            s.channels |= ids

        update(interaction, change)
        return f"Redacting {describe_channels(store.guild(interaction.guild_id))}. Tallies count everywhere."

    @channels.command(name="allow", description="Redact only in the listed channels")
    @app_commands.describe(channels=channels_help)
    async def channels_allow(interaction: discord.Interaction, channels: str):
        await reply(interaction, set_list(interaction, "allow", channels))

    @channels.command(name="deny", description="Redact everywhere except the listed channels")
    @app_commands.describe(channels=channels_help)
    async def channels_deny(interaction: discord.Interaction, channels: str):
        await reply(interaction, set_list(interaction, "deny", channels))

    @channels.command(name="clear", description="Takes channels off the list, or clears it")
    @app_commands.describe(channels="Leave empty to clear the list and redact everywhere")
    async def channels_clear(interaction: discord.Interaction, channels: str | None = None):
        ids = parse_channel_ids(channels or "")

        def change(s):
            s.channels = s.channels - ids if ids else set()
            if not s.channels:
                s.channel_mode = "all"

        update(interaction, change)
        await reply(interaction, f"Redacting {describe_channels(store.guild(interaction.guild_id))}.")

    @channels.command(name="list", description="Shows where the bot redacts")
    async def channels_list(interaction: discord.Interaction):
        await reply(interaction, f"Redacting {describe_channels(store.guild(interaction.guild_id))}.")

    tree.add_command(cia)

    # /tally

    tally = app_commands.Group(name="tally", description="Counters that react to words and keep score", guild_only=True)

    @tally.command(name="create", description="Creates a tally")
    @app_commands.describe(
        name="Short name, e.g. dotnet",
        words="Separated by commas, e.g. .net, dotnet",
        reaction="An emoji, a custom emoji, or a short word spelled in letters (bad)",
        match="word (default) or substring",
        header="Shown above the leaderboard",
    )
    async def tally_create(
        interaction: discord.Interaction,
        name: str,
        words: str,
        reaction: str,
        match: MatchMode = "word",
        header: app_commands.Range[str, 1, 200] | None = None,
    ):
        require_mod(interaction)
        new = Tally(interaction.guild_id, tally_name(name), parse_terms(words, match), check_reaction(reaction))
        new.header = header or ""
        save_tally(interaction, new, new=True)
        await reply(interaction, f"Created the `{new.name}` tally.")

    @tally.command(name="delete", description="Deletes a tally and its counts")
    @app_commands.autocomplete(name=tally_names)
    async def tally_delete(interaction: discord.Interaction, name: str):
        require_mod(interaction)
        t = get_tally(interaction, name)
        store.delete_tally(t.guild_id, t.name)
        await reply(interaction, f"Deleted the `{t.name}` tally.")

    @tally.command(name="reset", description="Clears a tally's counts and keeps its settings")
    @app_commands.autocomplete(name=tally_names)
    async def tally_reset(interaction: discord.Interaction, name: str):
        require_mod(interaction)
        t = get_tally(interaction, name)
        store.reset_tally(t.guild_id, t.name)
        await reply(interaction, f"The `{t.name}` counts are back to zero.")

    @tally.command(name="list", description="Lists the tallies")
    async def tally_list(interaction: discord.Interaction):
        tallies = store.tallies(interaction.guild_id)
        if not tallies:
            await reply(interaction, "No tallies yet: `/tally create`.")
            return
        lines = []
        for t in tallies:
            extras = []
            if t.cooldown_s:
                extras.append(f"cooldown {t.cooldown_s}s")
            if t.skip_links:
                extras.append("ignores messages with links")
            suffix = f" ({', '.join(extras)})" if extras else ""
            lines.append(f"**{t.name}** {t.reaction}: {', '.join(map(str, t.terms))}{suffix}")
        await reply(interaction, "\n".join(lines))

    @tally.command(name="words-add", description="Adds words to a tally")
    @app_commands.autocomplete(name=tally_names)
    @app_commands.describe(words="Separated by commas", match="word (default) or substring")
    async def tally_words_add(interaction: discord.Interaction, name: str, words: str, match: MatchMode = "word"):
        require_mod(interaction)
        t = get_tally(interaction, name)
        t.terms = list(dict.fromkeys(t.terms + parse_terms(words, match)))
        save_tally(interaction, t)
        await reply(interaction, f"`{t.name}` words: {', '.join(map(str, t.terms))}")

    @tally.command(name="words-remove", description="Removes words from a tally")
    @app_commands.autocomplete(name=tally_names)
    async def tally_words_remove(interaction: discord.Interaction, name: str, words: str):
        require_mod(interaction)
        t = get_tally(interaction, name)
        gone = {term.text for term in parse_terms(words)}
        remaining = [term for term in t.terms if term.text not in gone]
        if not remaining:
            raise UserError("A tally needs at least one word. `/tally delete` removes the whole tally.")
        t.terms = remaining
        save_tally(interaction, t)
        await reply(interaction, f"`{t.name}` words: {', '.join(map(str, t.terms))}")

    @tally.command(name="reaction", description="Changes a tally's reaction")
    @app_commands.autocomplete(name=tally_names)
    async def tally_reaction(interaction: discord.Interaction, name: str, reaction: str):
        require_mod(interaction)
        t = get_tally(interaction, name)
        t.reaction = check_reaction(reaction)
        save_tally(interaction, t)
        await reply(interaction, f"`{t.name}` now reacts with {t.reaction}.")

    @tally.command(name="header", description="Changes the text above a tally's leaderboard")
    @app_commands.autocomplete(name=tally_names)
    async def tally_header(interaction: discord.Interaction, name: str, text: app_commands.Range[str, 1, 200]):
        require_mod(interaction)
        t = get_tally(interaction, name)
        t.header = text
        save_tally(interaction, t)
        await reply(interaction, f"`{t.name}` header: {text}")

    @tally.command(name="cooldown", description="Counts each person at most once per this many seconds (0: off)")
    @app_commands.autocomplete(name=tally_names)
    async def tally_cooldown(interaction: discord.Interaction, name: str, seconds: app_commands.Range[int, 0, 604800]):
        require_mod(interaction)
        t = get_tally(interaction, name)
        t.cooldown_s = seconds
        save_tally(interaction, t)
        await reply(interaction, f"`{t.name}` cooldown: {seconds} seconds.")

    tree.add_command(tally)

    @tree.command(name="leaderboard", description="Shows the top 10 for a tally")
    @app_commands.guild_only()
    @app_commands.autocomplete(tally=tally_names)
    async def leaderboard(interaction: discord.Interaction, tally: str):
        t = get_tally(interaction, tally)
        rows = store.leaderboard(t.guild_id, t.name)
        lines = [t.header or f"**{t.name}** leaderboard"]
        lines += [f"{i}. <@{user_id}>: {count}" for i, (user_id, count) in enumerate(rows, start=1)]
        if not rows:
            lines.append("Nobody yet.")
        await reply(interaction, "\n".join(lines), public=True)
