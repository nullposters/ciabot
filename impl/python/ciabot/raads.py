"""The RAADS-R tracker (spec 12): each person can save one self-reported total per server.

The bot asks no questions about it and says nothing about what a score means; `take` links to a
page elsewhere (CIABOT_RAADS_URL) where people take the questionnaire. Saved scores aren't private:
everyone in the server sees them on the RAADS-R leaderboard (spec 12.1), and data files carry them
(spec 2.5). They stay out of logs, dossiers and tally leaderboards.
"""

from typing import Any

from .store import Store

MIN_SCORE = 0
MAX_SCORE = 240

INVALID = f"Enter a whole number from {MIN_SCORE} to {MAX_SCORE}."
NONE_SAVED = "No RAADS-R score saved in this server."
NO_LINK = "This bot has no RAADS-R link set up."
NOBODY = "Nobody has saved a RAADS-R score in this server yet."
BOARD_SIZE = 10
MAX_LINK_LENGTH = 500


def read_link(raw: str) -> str:
    """CIABOT_RAADS_URL (spec 2.1): "" for none, or an https link to show in angle brackets."""
    link = raw.strip()
    if not link:
        return ""
    if not link.lower().startswith("https://") or len(link) == len("https://"):
        raise ValueError("must start with https://")
    if any(c.isspace() or c in "<>" for c in link):
        raise ValueError("can't hold whitespace, < or >")
    if len(link) > MAX_LINK_LENGTH:
        raise ValueError(f"can be at most {MAX_LINK_LENGTH} characters")
    return link


def valid(score: Any) -> bool:
    # bool is an int in Python, but True isn't a score.
    return type(score) is int and MIN_SCORE <= score <= MAX_SCORE


def run(
    store: Store,
    guild_id: int,
    user_id: int,
    command: str,
    score: Any = None,
    *,
    link: str = "",
    command_name: str = "cia",
) -> str:
    """Runs `/cia raads <command>` for the caller and returns the reply, which is always ephemeral.
    Discord already refuses scores that aren't whole numbers from 0 to 240; this checks again.
    link is CIABOT_RAADS_URL, and command_name the name of /cia (CIABOT_COMMAND_NAME)."""
    if command == "take":
        if not link:
            return NO_LINK
        return f"Take the RAADS-R at <{link}>, then save your total with `/{command_name} raads set`."
    if command == "set":
        if not valid(score):
            return INVALID
        store.set_raads(guild_id, user_id, score)
        return (
            f"Saved your RAADS-R score: {score}. "
            f"Anyone in this server can see it with `/{command_name} raads leaderboard`."
        )
    if command == "leaderboard":
        rows = store.raads_board(guild_id, BOARD_SIZE)
        if not rows:
            return NOBODY
        return "\n".join(["RAADS-R leaderboard", *(f"{i}. <@{user}> — {n}" for i, (user, n) in enumerate(rows, 1))])
    if command == "view":
        saved = store.raads(guild_id, user_id)
        return NONE_SAVED if saved is None else f"Your RAADS-R score: {saved}."
    if command == "forget":
        return "Deleted your RAADS-R score." if store.forget_raads(guild_id, user_id) else NONE_SAVED
    raise ValueError(f"unknown RAADS-R command {command!r}")
