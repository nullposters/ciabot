"""The text of a replay (spec/SPEC.md section 4.5). Pure: no Discord calls here.

spec/cases/replay.json holds the shared cases.
"""

from __future__ import annotations

from dataclasses import dataclass

# Discord rejects messages longer than this many characters (code points).
MAX_MESSAGE_LENGTH = 2000


@dataclass(frozen=True)
class ReplyTo:
    """The message the original replied to."""

    guild_id: int
    channel_id: int
    message_id: int
    # None when the author is unknown or the message came from a webhook (not a user).
    author_id: int | None = None

    @property
    def link(self) -> str:
        return f"https://discord.com/channels/{self.guild_id}/{self.channel_id}/{self.message_id}"


def replay_text(censored: str, reply: ReplyTo | None = None) -> str | None:
    """The replay's text: a quote line linking the replied-to message, if any, then the censored
    text. None when it would be too long for one message, in which case the message is left alone.
    """
    text = censored
    if reply is not None:
        who = f"<@{reply.author_id}>: " if reply.author_id is not None else ""
        text = f"> ↪ Replying to {who}{reply.link}\n{censored}"
    return text if len(text) <= MAX_MESSAGE_LENGTH else None
