"""Working with the server's updater (deploy/updater.py; README: Updates). Not in the spec: how a bot
is deployed is up to whoever runs it.

- The heartbeat: while the bot is connected to Discord it touches /tmp/ciabot-alive, which the
  image's health check reads. The updater keeps a new install only once it's healthy.
- The release feed: with CIABOT_DEPLOY_FEED and CIABOT_DEPLOY_FEED_AUTHOR, a post there by that
  webhook or bot naming a py-r<N> release has the updater check at once, rather than within the hour.
- /<name>-deploy, in the feed's server only, for the bot's owner: what's installed, update now,
  hold and resume updates, and roll back.
- After a rollback, the bot that came back says so in CIABOT_ANNOUNCE_CHANNEL_ID.

The updater and the bot share the checkout's .deploy folder, mounted at /deploy: the bot leaves
requests in /deploy/requests (an empty file named after the action) and reads /deploy/state.json.
Without that folder (a bot not set up with deploy/setup-server.sh) none of this does anything but
the heartbeat."""

from __future__ import annotations

import contextlib
import json
import logging
import os
import re
from collections.abc import Awaitable, Callable
from pathlib import Path
from typing import Any

import discord
from discord import app_commands

logger = logging.getLogger("ciabot.deploy")

HEARTBEAT = Path("/tmp/ciabot-alive")
HEARTBEAT_INTERVAL = 20
DEPLOY_DIR = Path(os.environ.get("CIABOT_DEPLOY_DIR") or "/deploy")
# What the bot may ask of the updater (deploy/updater.py ACTIONS).
ACTIONS = ("check", "update", "hold", "resume", "rollback")
RELEASE = re.compile(r"\bpy-r[1-9][0-9]*\b")
# The last updater event announced. It sits next to the database, like the last build announced.
ANNOUNCED_FILE = "announced-deploy-event"
REPO_URL = "https://github.com/nullposters/ciabot"


def beat(path: Path = HEARTBEAT) -> None:
    """Tells the health check the bot is connected."""
    try:
        path.touch()
    except OSError as e:
        logger.warning("Can't write the heartbeat file %s, so the health check will fail: %s", path, e)


class Updater:
    """The updater, as the bot sees it through the shared folder."""

    def __init__(self, directory: Path = DEPLOY_DIR):
        self.dir = directory

    @property
    def available(self) -> bool:
        requests = self.dir / "requests"
        return requests.is_dir() and os.access(requests, os.W_OK)

    def ask(self, action: str) -> None:
        """Leaves a request; the updater acts on it within seconds. Raises OSError when it can't."""
        if action not in ACTIONS:
            raise ValueError(action)
        (self.dir / "requests" / action).touch()

    def state(self) -> dict[str, Any] | None:
        """The updater's state.json, or None when there's none or it can't be read."""
        try:
            data = json.loads((self.dir / "state.json").read_text(encoding="utf-8"))
        except FileNotFoundError:
            return None
        except (OSError, ValueError) as e:
            logger.warning("Can't read the updater's state: %s", e)
            return None
        return data if isinstance(data, dict) else None


def mentions_release(message: discord.Message) -> bool:
    """Whether a feed post names a Python release (py-r<N>), in its text or an embed."""
    texts: list[str | None] = [message.content]
    for embed in message.embeds:
        texts += [embed.title, embed.description, embed.url]
    return any(RELEASE.search(text or "") for text in texts)


def describe(entry: Any) -> str:
    if not isinstance(entry, dict):
        return "nothing"
    label = str(entry.get("label") or "?")
    if label == "before":
        return "the build from before release updates"
    commit = str(entry.get("commit") or "")
    if re.fullmatch(r"[0-9a-f]{40}", commit):
        return f"{label} ([`{commit[:7]}`](<{REPO_URL}/commit/{commit}>))"
    return label


def when(at: Any) -> str:
    return f"<t:{int(at)}:R>" if isinstance(at, (int, float)) else "never"


def status_text(state: dict[str, Any] | None) -> str:
    if state is None:
        return "The updater hasn't run yet (no `state.json`)."
    current = state.get("current")
    lines = [
        f"**Running:** {describe(current)}, installed {when((current or {}).get('installed_at'))}",
        f"**Previous:** {describe(state.get('previous'))}",
        f"**Updates:** {state.get('mode', '?')}{', **held**' if state.get('held') else ''}"
        f" · last check {when(state.get('checked_at'))}",
    ]
    last = state.get("last")
    if isinstance(last, dict) and last.get("message"):
        message = discord.utils.escape_markdown(str(last["message"]))[:500]
        lines.append(f"**Last:** {message} ({when(last.get('at'))})")
    skipped = state.get("skipped")
    if isinstance(skipped, list) and skipped:
        lines.append(f"**Skipped** (rolled back; `update` installs them anyway): {', '.join(map(str, skipped))}")
    return "\n".join(lines)


def rollback_to_announce(state: dict[str, Any] | None, announced: str) -> dict[str, Any] | None:
    """The updater's last event when it's a rollback not announced yet."""
    last = (state or {}).get("last")
    if not isinstance(last, dict) or last.get("kind") != "rolled_back":
        return None
    if not last.get("id") or last["id"] == announced:
        return None
    return last


def rollback_announcement(event: dict[str, Any]) -> str:
    message = discord.utils.escape_markdown(str(event.get("message") or "Rolled back"))[:1500]
    return f"**CIABot (Python) rolled back.** {message}"


Owner = Callable[[int], Awaitable[bool]]


def deploy_commands(name: str, updater: Updater, is_owner: Owner) -> app_commands.Group:
    """/<name>-deploy, for the bot's owner (or its team) in the feed's server."""
    group = app_commands.Group(
        name=f"{name}-deploy",
        description="This bot's updates (owner only)",
        guild_only=True,
        default_permissions=discord.Permissions(administrator=True),
    )

    async def allowed(interaction: discord.Interaction) -> bool:
        if await is_owner(interaction.user.id):
            return True
        await interaction.response.send_message("Only the bot's owner can do that.", ephemeral=True)
        return False

    async def ask(interaction: discord.Interaction, action: str, done: str) -> None:
        try:
            updater.ask(action)
        except OSError as e:
            await interaction.response.send_message(f"Couldn't ask the updater: {e}", ephemeral=True)
            return
        await interaction.response.send_message(done, ephemeral=True)

    @group.command(name="status", description="What's installed, and what the updater did last")
    async def status(interaction: discord.Interaction) -> None:
        if await allowed(interaction):
            await interaction.response.send_message(status_text(updater.state()), ephemeral=True)

    @group.command(name="update", description="Install the newest release now, even one rolled back before")
    async def update(interaction: discord.Interaction) -> None:
        if await allowed(interaction):
            await ask(
                interaction,
                "update",
                "Asked the updater to install the newest release. If there's one, the bot restarts on it in a"
                " minute or two; `status` shows how it went.",
            )

    @group.command(name="hold", description="Stop installing updates until resume")
    async def hold(interaction: discord.Interaction) -> None:
        if await allowed(interaction):
            await ask(interaction, "hold", "Updates are held: nothing gets installed until `resume`.")

    @group.command(name="resume", description="Install updates again")
    async def resume(interaction: discord.Interaction) -> None:
        if await allowed(interaction):
            await ask(interaction, "resume", "Updates resume: the next release gets installed.")

    @group.command(name="rollback", description="Go back to the previous install")
    async def rollback(interaction: discord.Interaction) -> None:
        if not await allowed(interaction):
            return
        previous = (updater.state() or {}).get("previous")
        if not previous:
            await interaction.response.send_message("There's no previous install to go back to.", ephemeral=True)
            return
        await ask(
            interaction,
            "rollback",
            f"Rolling back to {describe(previous)}: the bot restarts in a moment, and what it ran is skipped"
            " from then on.",
        )

    return group


async def owner_check(client: discord.Client) -> Owner:
    """Whether a user is the bot's owner, or on the team that owns it."""
    app = await client.application_info()
    owners = {member.id for member in app.team.members} if app.team else {app.owner.id}

    async def is_owner(user_id: int) -> bool:
        return user_id in owners

    return is_owner


def read_announced(path: Path) -> str:
    with contextlib.suppress(OSError, UnicodeDecodeError):
        return path.read_text(encoding="utf-8").strip()
    return ""
