"""The RAADS-R tracker (spec 12): each person can save one self-reported total per server.

The bot asks no questions about it and says nothing about what a score means. Scores stay out of
logs, dossiers, leaderboards, exports and imports; only the person who saved one can see it.
"""

from typing import Any

from .store import Store

MIN_SCORE = 0
MAX_SCORE = 240

INVALID = f"Enter a whole number from {MIN_SCORE} to {MAX_SCORE}."
NONE_SAVED = "No RAADS-R score saved in this server."


def valid(score: Any) -> bool:
    # bool is an int in Python, but True isn't a score.
    return type(score) is int and MIN_SCORE <= score <= MAX_SCORE


def run(store: Store, guild_id: int, user_id: int, command: str, score: Any = None) -> str:
    """Runs `/cia raads <command>` for the caller and returns the reply, which is always ephemeral.
    Discord already refuses scores that aren't whole numbers from 0 to 240; this checks again."""
    if command == "set":
        if not valid(score):
            return INVALID
        store.set_raads(guild_id, user_id, score)
        return f"Saved your RAADS-R score: {score}."
    if command == "view":
        saved = store.raads(guild_id, user_id)
        return NONE_SAVED if saved is None else f"Your RAADS-R score: {saved}."
    if command == "forget":
        return "Deleted your RAADS-R score." if store.forget_raads(guild_id, user_id) else NONE_SAVED
    raise ValueError(f"unknown RAADS-R command {command!r}")
