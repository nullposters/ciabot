"""Sync with other bots in a shared server (spec 13).

Each bot, run by its own operator, posts its changes to the shared server's records as `sync.json`
attachments in a private sync channel, and applies every sync message from itself and its peers.
A message's events either add up once per Discord message (`count`, `record`), or set one thing
(the settings, the pause, a tally's counts, a person's dossier or RAADS-R score), newest version
winning: an event's version is its sync message's ID, then its place in the message. `state`, sent
by `/cia-admin sync push`, makes every bot exactly like the sender.

The bots take turns acting on the server's messages: `acting_bot` picks one per message (spec 13.6).

This module knows nothing about Discord: bot.py reads and sends the messages.
"""

from __future__ import annotations

import hashlib
import json
import logging
from collections import deque
from collections.abc import Awaitable, Callable, Iterable
from typing import Any

from . import data_file, settings_file
from .dossiers import WINDOW_DAYS
from .raads import MAX_SCORE, MIN_SCORE
from .store import FOREVER, Change, Store

logger = logging.getLogger(__name__)

KIND = "ciabot_sync"
FORMAT = 1
FILENAME = "sync.json"
MAX_SIZE = data_file.MAX_DATA_SIZE
MAX_EVENTS = 1000
MAX_PEERS = 25
# Counted and recorded messages are remembered this long (spec 13.4), and older ones are ignored.
REMEMBER_S = 14 * 86400
DISCORD_EPOCH_MS = 1420070400000
# Everything older than a push (spec 13.5).
FLOOR = "*"


def score(message_id: int, user_id: int) -> int:
    """A candidate's score for a message (spec 13.6): the first 8 bytes of SHA-256 of
    "<message ID>:<user ID>", big-endian."""
    digest = hashlib.sha256(f"{message_id}:{user_id}".encode()).digest()
    return int.from_bytes(digest[:8], "big")  # pragma: no mutate (big is also the default)


def acting_bot(message_id: int, candidates: Iterable[int]) -> int | None:
    """The bot that acts on a message (spec 13.6): the highest score, the lower ID on a tie, and
    None with no candidates."""
    return max(sorted(set(candidates)), key=lambda user: score(message_id, user), default=None)


class SyncError(ValueError):
    pass


def message_time(message_id: int) -> float:
    """When a Discord message was sent, from its ID."""
    return ((message_id >> 22) + DISCORD_EPOCH_MS) / 1000


def _day(t: float) -> int:
    """The day of a time, in days since the Unix epoch (UTC)."""
    # / would give the same day but for a fraction of a microsecond before midnight.
    return int(t // 86400)  # pragma: no mutate


def first_id_at(t: float) -> int:
    """The lowest Discord ID for that time: every message sent from then on has an ID at least this."""
    return max(0, int(t * 1000) - DISCORD_EPOCH_MS) << 22


def read_peers(raw: str) -> tuple[int, ...]:
    """CIABOT_SYNC_PEERS (spec 2.1): comma-separated bot user IDs."""
    peers = []
    for part in raw.split(","):
        part = part.strip()
        if not (part.isascii() and part.isdigit()) or not 0 < int(part) < 2**63:
            raise ValueError(f"{part!r} isn't a user ID")
        peers.append(int(part))
    if len(peers) > MAX_PEERS:
        raise ValueError(f"can list at most {MAX_PEERS} bots")
    return tuple(peers)


def thing(change: Change) -> str:
    """What a change sets, as remembered with its version (spec 13.4)."""
    kind = change["kind"]
    if kind in ("settings", "pause"):
        return kind
    if kind == "counts":
        return f"counts:{change['tally']}"
    return f"{kind}:{change['user']}"


def _pause(paused_until: float, now: float) -> str | float | None:
    if paused_until >= FOREVER:
        return "forever"
    return paused_until if paused_until > now else None


class Sync:
    def __init__(
        self,
        store: Store,
        guild_id: int,
        self_id: int,
        peers: tuple[int, ...],
        send: Callable[[str, bytes], Awaitable[None]],
    ):
        self.store = store
        self.guild_id = guild_id
        self.self_id = self_id
        self.peers = frozenset(peers)
        self.send = send
        # Changes not sent yet: messages counted or recorded, in order, then the things set.
        self._adds: list[Change] = []
        self._sets: dict[str, Change] = {}
        # Earlier changes, each batch to go in its own messages before these (see changed).
        self._earlier: list[tuple[list[Change], dict[str, Change]]] = []
        # Messages built but not sent yet, oldest first: a failed send is tried again first.
        self._outbox: deque[tuple[str, bytes]] = deque()
        store.listener = self.changed

    # Sending (spec 13.3)

    def changed(self, guild_id: int, change: Change) -> None:
        if guild_id != self.guild_id:
            return
        if change["kind"] in ("count", "record"):
            if self._sets:
                # A message's counts and records go first (spec 13.3), so a tally or a file made
                # since the last message goes out in one before, or peers would skip this.
                self._earlier.append((self._adds, self._sets))
                self._adds, self._sets = [], {}
            self._adds.append(change)
            return
        key = thing(change)
        if change["kind"] == "dossier" and key in self._sets:
            change = {**change, "days": change["days"] or self._sets[key]["days"]}
        # Keeps the place it first changed in: settings that make a tally stay before its counts.
        self._sets[key] = change

    @property
    def pending(self) -> bool:
        return bool(self._earlier or self._adds or self._sets or self._outbox)

    def _event(self, change: Change, now: float) -> dict[str, Any] | None:
        """The event for a change, with the value it has now."""
        g, kind = self.guild_id, change["kind"]
        if kind == "count":
            return {
                "type": "count",
                "tally": change["tally"],
                "user": str(change["user"]),
                "message": str(change["message"]),
                "at": change["at"],
            }
        if kind == "record":
            return {
                "type": "record",
                "user": str(change["user"]),
                "message": str(change["message"]),
                "day": change["day"],
                "totals": change["totals"].as_dict(),
            }
        if kind == "settings":
            return {"type": "settings", "file": settings_file.dump(self.store.guild(g), self.store.tallies(g))}
        if kind == "pause":
            return {"type": "pause", "pause": _pause(self.store.guild(g).paused_until, now)}
        if kind == "counts":
            if self.store.tally(g, change["tally"]) is None:
                return None  # deleted: the settings say so
            counts = self.store.tally_counts(g, change["tally"])
            return {
                "type": "counts",
                "tally": change["tally"],
                "counts": [{"user": str(u), "count": c, "last": last} for u, c, last in counts],
            }
        user = change["user"]
        if kind == "raads":
            return {"type": "raads", "user": str(user), "score": self.store.raads(g, user)}
        enlisted = self.store.enlisted_at(g, user)
        event: dict[str, Any] = {"type": "dossier", "user": str(user), "enlisted": enlisted}
        if enlisted is not None and change["days"]:
            today = _day(now)
            days = self.store.dossier_days(g, user)
            event["days"] = [
                {"day": d, "totals": t.as_dict()} for d, t in sorted(days.items()) if d > today - WINDOW_DAYS
            ]
        return event

    def _payload(self, events: list[dict[str, Any]]) -> tuple[str, bytes]:
        n = len(events)
        text = f"CIABot sync: {n} change{'s' if n != 1 else ''}"
        body = {KIND: FORMAT, "server": str(self.guild_id), "events": events}
        return text, json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode()

    def build(self, now: float) -> None:
        """Turns the changes so far into messages to send: added-up events first (spec 13.3)."""
        batches = [*self._earlier, (self._adds, self._sets)]
        self._earlier, self._adds, self._sets = [], [], {}
        for adds, sets in batches:
            changes = [*adds, *sets.values()]
            events = [e for e in (self._event(c, now) for c in changes) if e is not None]
            for i in range(0, len(events), MAX_EVENTS):
                self._outbox.append(self._payload(events[i : i + MAX_EVENTS]))

    async def flush(self, now: float) -> bool:
        """Sends everything waiting, oldest first. False if a send failed: it's tried again next time."""
        self.build(now)
        while self._outbox:
            text, body = self._outbox[0]
            try:
                await self.send(text, body)
            except Exception:
                logger.exception("Could not send a sync message; trying again later")
                return False
            self._outbox.popleft()
        return True

    def push_payload(self, now: float) -> tuple[str, bytes]:
        """The `state` event of /cia-admin sync push (spec 13.5)."""
        g = self.guild_id
        data = data_file.dump(self.store, g, now=now)
        if len(data.encode()) > data_file.MAX_DATA_SIZE:
            raise SyncError(f"this server's data is over {data_file.MAX_DATA_SIZE // (1024 * 1024)} MB")
        settings = settings_file.dump(self.store.guild(g), self.store.tallies(g))
        text, body = self._payload([{"type": "state", "settings": settings, "data": json.loads(data)}])
        return "CIABot sync: everything", body

    async def push(self, now: float) -> None:
        """Sends what's waiting, then this bot's whole state. Raises SyncError if it can't go out."""
        payload = self.push_payload(now)
        if not await self.flush(now):
            raise SyncError("the sync channel can't be written to right now")
        try:
            await self.send(*payload)
        except Exception as e:
            logger.exception("Could not send a sync push")
            raise SyncError("the sync channel can't be written to right now") from e

    # Applying (spec 13.4)

    def accepts(self, author_id: int) -> bool:
        return author_id == self.self_id or author_id in self.peers

    def read(self, data: bytes) -> dict[str, Any] | None:
        """A sync message's events, or None if it isn't one for this server."""
        if len(data) > MAX_SIZE:
            return None
        try:
            raw = json.loads(data.decode("utf-8-sig"))  # pragma: no mutate (codec names ignore case)
        except (UnicodeDecodeError, json.JSONDecodeError):
            return None
        if not isinstance(raw, dict) or raw.get(KIND) != FORMAT or raw.get("server") != str(self.guild_id):
            return None
        if not isinstance(raw.get("events"), list):
            return None
        return raw

    def apply(self, message_id: int, payload: dict[str, Any], now: float) -> None:
        """Applies a sync message once: its events in order, skipping the ones that are wrong."""
        g = self.guild_id
        if self.store.seen(g, "sync", "", message_id):
            return
        with self.store.quietly():
            for position, event in enumerate(payload["events"]):
                try:
                    self._apply(event, (message_id, position), now)
                except (data_file.DataError, settings_file.FileError, SyncError, ValueError) as e:
                    logger.warning("Skipped sync event %d of message %d: %s", position, message_id, e)
        self.store.remember(g, "sync", "", message_id)
        self.store.set_sync_cursor(g, message_id)

    def _newer(self, version: tuple[int, int], *keys: str) -> bool:
        """Whether version is newer than the last push and the things named."""
        known = [self.store.version(self.guild_id, key) for key in (FLOOR, *keys)]
        return all(k is None or version > k for k in known)

    def _apply(self, event: Any, version: tuple[int, int], now: float) -> None:
        if not isinstance(event, dict):
            raise SyncError("an event must be an object")
        kind = event.get("type")
        g, today = self.guild_id, _day(now)
        if kind == "count":
            name = _text(event, "tally")
            user, message, at = _id(event, "user"), _id(event, "message"), _time(event, "at")
            if self.store.tally(g, name) is None:
                raise SyncError(f"this server has no tally {name}")
            if message_time(message) < now - REMEMBER_S or self.store.seen(g, "count", name, message):
                return
            self.store.add_count(g, name, user, at, message)
        elif kind == "record":
            user, message = _id(event, "user"), _id(event, "message")
            day = event.get("day")
            if type(day) is not int or day < 0:
                raise SyncError("`day` must be a whole number")
            # Read as a one-day file: when they enlisted doesn't matter, only the day comes back.
            days = [{"day": day, "totals": event.get("totals")}]
            file = {"user": str(user), "enlisted": 0, "days": days}  # pragma: no mutate
            files = data_file.from_object({"ciabot_data": 1, "dossiers": [file]}, today=today).files
            if message_time(message) < now - REMEMBER_S or self.store.seen(g, "record", "", message):
                return
            assert files  # the one file, or from_object raised
            totals = files[0][2].get(day)
            if totals is None or day > today or self.store.enlisted_at(g, user) is None:
                return
            self.store.add_day(g, user, day, totals, message)
        elif kind in ("settings", "pause", "counts", "dossier", "raads"):
            self._set(kind, event, version, today)
        elif kind == "state":
            self._state(event, version, today)
        # Anything else is from a newer version of the spec: skipped quietly.

    def _set(self, kind: str, event: dict[str, Any], version: tuple[int, int], today: int) -> None:
        g = self.guild_id
        key = kind
        if kind == "settings":
            loaded = self._settings(event.get("file"))
        elif kind == "pause":
            pause = {"ciabot_data": 1, "pause": event.get("pause")}
            paused = data_file.from_object(pause, today=today).paused_until  # pragma: no mutate (today is for days)
        elif kind == "counts":
            name = _text(event, "tally")
            tallies = {"ciabot_data": 1, "tallies": [{"name": name, "counts": event.get("counts")}]}
            counts = data_file.from_object(tallies, today=today).counts  # pragma: no mutate (today is for days)
            if self.store.tally(g, name) is None:
                raise SyncError(f"this server has no tally {name}")
            key = f"counts:{name}"
        else:
            user = _id(event, "user")
            key = f"{kind}:{user}"
            if kind == "raads":
                score = event.get("score", ...)
                if score is not None and (type(score) is not int or not MIN_SCORE <= score <= MAX_SCORE):
                    raise SyncError(f"`score` must be null or a whole number from {MIN_SCORE} to {MAX_SCORE}")
            else:
                enlisted = event.get("enlisted", ...)
                if enlisted is not None:
                    enlisted = _time(event, "enlisted")
                files = None
                if enlisted is not None and "days" in event:
                    file = {"user": str(user), "enlisted": enlisted, "days": event["days"]}
                    files = data_file.from_object({"ciabot_data": 1, "dossiers": [file]}, today=today).files
        if not self._newer(version, key):
            return
        if kind == "settings":
            self.store.import_settings(loaded.settings, loaded.tallies or [])
        elif kind == "pause":
            self.store.update_guild(g, lambda s: setattr(s, "paused_until", paused))
        elif kind == "counts":
            self.store.import_data(g, counts=counts)
        elif kind == "raads":
            if score is None:
                self.store.forget_raads(g, user)
            else:
                self.store.set_raads(g, user, score)
        elif enlisted is None:
            self.store.forget(g, user)
        elif files is not None:
            self.store.import_data(g, files=files)
        else:
            self.store.set_enlisted(g, user, enlisted)
        self.store.set_version(g, key, version)

    def _settings(self, text: Any) -> settings_file.Loaded:
        if not isinstance(text, str):
            raise SyncError("`file` must be a settings file, as text")
        return settings_file.load(settings_file.read(text.encode()), self.store.guild(self.guild_id))

    def _state(self, event: dict[str, Any], version: tuple[int, int], today: int) -> None:
        """Makes the server exactly like the sender (spec 13.5)."""
        g = self.guild_id
        if not self._newer(version):
            return
        loaded = self._settings(event.get("settings"))
        data = data_file.from_object(event.get("data"), today=today)
        self.store.import_settings(loaded.settings, loaded.tallies or [])
        data_file.apply(self.store, g, data)
        self.store.keep_only(
            g,
            tallies=set(data.counts or {}),
            agents={user for user, _, _ in data.files or []},
            raads={user for user, _ in data.raads or []},
        )
        self.store.set_version(g, FLOOR, version)


def _id(event: dict[str, Any], key: str) -> int:
    value = event.get(key)
    if isinstance(value, str) and value.isascii() and value.isdigit() and 0 < int(value) < 2**63:
        return int(value)
    raise SyncError(f"`{key}` must be an ID, as text")


def _text(event: dict[str, Any], key: str) -> str:
    value = event.get(key)
    if not isinstance(value, str):
        raise SyncError(f"`{key}` must be text")
    return value


def _time(event: dict[str, Any], key: str) -> float:
    value = event.get(key)
    if isinstance(value, (int, float)) and not isinstance(value, bool) and 0 <= value < FOREVER:
        return float(value)
    raise SyncError(f"`{key}` must be a time, in Unix seconds")
