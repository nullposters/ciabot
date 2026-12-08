"""Slash commands. Everything that changes settings is limited to moderators and the bot's owner."""

from __future__ import annotations

import copy
import json
import logging
import re
import time
from collections.abc import Callable

import discord
from discord import app_commands

from .config import Config
from .settings import Settings, SettingsStore, normalize_word

logger = logging.getLogger(__name__)

MOD_ROLE = re.compile(r"\bmod(erator)?s?\b", re.IGNORECASE)
CHANNEL_ID = re.compile(r"\d{15,21}")


def is_admin(user: discord.abc.User, admin_id: int | None) -> bool:
    """The bot's owner, anyone who can manage messages or administer the server, or anyone with a mod role."""
    if admin_id is not None and user.id == admin_id:
        return True
    if not isinstance(user, discord.Member):
        return False
    perms = user.guild_permissions
    if perms.administrator or perms.manage_messages:
        return True
    return any(MOD_ROLE.search(role.name) for role in user.roles)


def parse_channel_ids(text: str) -> set[int]:
    """Reads channel IDs or #channel mentions, separated by spaces or commas."""
    return {int(m) for m in CHANNEL_ID.findall(text)}


def parse_words(text: str) -> set[str]:
    return {w for w in (normalize_word(p) for p in re.split(r"[\s,]+", text)) if w}


async def reply(interaction: discord.Interaction, text: str) -> None:
    await interaction.response.send_message(text, ephemeral=True)


def register_commands(tree: app_commands.CommandTree, store: SettingsStore, config: Config) -> None:
    async def update(interaction: discord.Interaction, change: Callable[[Settings], str]) -> None:
        """Checks permissions, applies a change and saves it. If saving fails, the change is undone."""
        if not is_admin(interaction.user, config.admin_id):
            logger.info("Refused a settings change from %s (ID: %s)", interaction.user, interaction.user.id)
            await reply(interaction, "You don't have permission to do that.")
            return
        before = copy.deepcopy(store.settings)
        try:
            message = change(store.settings)
            store.save()
        except Exception:
            store.settings = before
            logger.exception("Settings change from %s failed", interaction.user.id)
            await reply(interaction, "Something went wrong; nothing was changed.")
            return
        logger.info("%s (ID: %s): %s", interaction.user, interaction.user.id, message)
        await reply(interaction, message)

    def command(name: str, description: str):
        return tree.command(name=name, description=description)

    @command("bot-timeout", "Stops the bot from acting for a while, between 5 minutes and 6 hours")
    @app_commands.describe(duration="Minutes, from 5 to 360")
    @app_commands.guild_only()
    async def bot_timeout(interaction: discord.Interaction, duration: app_commands.Range[int, 5, 360]):
        if store.settings.is_timed_out():
            await reply(interaction, "The bot is already in timeout. Use /end-timeout to end it.")
            return

        def change(s: Settings) -> str:
            s.timeout_expiration = time.time() + duration * 60
            return f"The bot is in timeout for {duration} minutes."

        await update(interaction, change)

    @command("end-timeout", "Ends the bot's timeout")
    @app_commands.guild_only()
    async def end_timeout(interaction: discord.Interaction):
        def change(s: Settings) -> str:
            s.timeout_expiration = 0
            return "The timeout is over."

        await update(interaction, change)

    @command("show-values", "Shows the current settings")
    @app_commands.guild_only()
    async def show_values(interaction: discord.Interaction):
        await reply(interaction, f"```json\n{json.dumps(store.settings.to_json(), indent=2)}\n```")

    @command("read-json", "Reloads the settings from the settings file")
    @app_commands.guild_only()
    async def read_json(interaction: discord.Interaction):
        if not is_admin(interaction.user, config.admin_id):
            await reply(interaction, "You don't have permission to do that.")
            return
        try:
            store.load()
        except Exception:
            await reply(interaction, "Could not read the settings file; the current settings are unchanged.")
            return
        await reply(interaction, "Settings reloaded.")

    @command("change-bypass-prefix", "Changes the prefix that lets a message skip the bot")
    @app_commands.describe(new_prefix="The new prefix")
    @app_commands.guild_only()
    async def change_bypass_prefix(interaction: discord.Interaction, new_prefix: app_commands.Range[str, 1, 10]):
        def change(s: Settings) -> str:
            s.bypass_prefix = new_prefix
            return f"The bypass prefix is now `{new_prefix}`."

        await update(interaction, change)

    def chance_command(name: str, key: str, description: str, label: str):
        @command(name, description)
        @app_commands.describe(new_chance="A percentage, from 0 to 100")
        @app_commands.guild_only()
        async def change_chance(interaction: discord.Interaction, new_chance: app_commands.Range[float, 0.0, 100.0]):
            def change(s: Settings) -> str:
                setattr(s, key, new_chance / 100)
                return f"The {label} is now {new_chance:g}%."

            await update(interaction, change)

        return change_chance

    chance_command(
        "change-selected-chance",
        "selection_chance",
        "Changes the chance that any message is picked for redaction",
        "selection chance",
    )
    chance_command(
        "change-redacted-chance",
        "redaction_chance",
        "Changes the chance that each word of a picked message is redacted",
        "redaction chance",
    )
    chance_command(
        "change-trigger-word-chance",
        "trigger_word_chance",
        "Changes the chance that each trigger word is redacted",
        "trigger word chance",
    )

    def channel_list_commands(key: str, list_name: str):
        @command(f"add-channels-to-{list_name}", f"Adds channels to the {list_name}")
        @app_commands.describe(channels="Channel IDs or #channel mentions, separated by spaces or commas")
        @app_commands.guild_only()
        async def add_channels(interaction: discord.Interaction, channels: str):
            ids = parse_channel_ids(channels)
            if not ids:
                await reply(interaction, "I couldn't find any channel IDs in that.")
                return

            def change(s: Settings) -> str:
                getattr(s, key).update(ids)
                return f"Added {', '.join(f'<#{i}>' for i in sorted(ids))} to the {list_name}."

            await update(interaction, change)

        @command(f"remove-channels-from-{list_name}", f"Removes channels from the {list_name}")
        @app_commands.describe(channels="Channel IDs or #channel mentions, separated by spaces or commas")
        @app_commands.guild_only()
        async def remove_channels(interaction: discord.Interaction, channels: str):
            ids = parse_channel_ids(channels)
            if not ids:
                await reply(interaction, "I couldn't find any channel IDs in that.")
                return

            def change(s: Settings) -> str:
                getattr(s, key).difference_update(ids)
                return f"Removed {', '.join(f'<#{i}>' for i in sorted(ids))} from the {list_name}."

            await update(interaction, change)

    channel_list_commands("channel_blacklist", "blacklist")
    channel_list_commands("channel_whitelist", "whitelist")

    @command("add-trigger-words", "Adds words that always get redacted")
    @app_commands.describe(words="Words separated by spaces or commas")
    @app_commands.guild_only()
    async def add_trigger_words(interaction: discord.Interaction, words: str):
        new = parse_words(words)
        if not new:
            await reply(interaction, "I couldn't find any words in that.")
            return

        def change(s: Settings) -> str:
            s.trigger_words.update(new)
            return f"Added trigger words: {', '.join(sorted(new))}."

        await update(interaction, change)

    @command("remove-trigger-words", "Removes trigger words")
    @app_commands.describe(words="Words separated by spaces or commas")
    @app_commands.guild_only()
    async def remove_trigger_words(interaction: discord.Interaction, words: str):
        old = parse_words(words)
        if not old:
            await reply(interaction, "I couldn't find any words in that.")
            return

        def change(s: Settings) -> str:
            s.trigger_words.difference_update(old)
            return f"Removed trigger words: {', '.join(sorted(old))}."

        await update(interaction, change)

    @command("change-debug-channel-id", "Changes the only channel a non-production bot acts in")
    @app_commands.describe(channel="A channel ID or #channel mention")
    @app_commands.guild_only()
    async def change_debug_channel_id(interaction: discord.Interaction, channel: str):
        ids = parse_channel_ids(channel)
        if len(ids) != 1:
            await reply(interaction, "Give exactly one channel ID or #channel mention.")
            return
        (channel_id,) = ids

        def change(s: Settings) -> str:
            s.debug_channel_id = channel_id
            return f"The debug channel is now <#{channel_id}>."

        await update(interaction, change)

    @command("help", "Shows how to use the bot")
    async def help_command(interaction: discord.Interaction):
        prefix = store.settings.bypass_prefix
        lines = [
            f"Start a message with `{prefix}` and the bot leaves it alone.",
            f"Example: `{prefix}help I'm being chased by a paramilitary group`",
            "",
            "Commands (all but /help and /show-values are for moderators):",
        ]
        lines += [f"`/{c.name}`: {c.description}" for c in sorted(tree.get_commands(), key=lambda c: c.name)]
        await reply(interaction, "\n".join(lines))
