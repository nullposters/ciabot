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
from dataclasses import dataclass, field
from typing import Any

from . import data_file, settings_file
from .dossiers import WINDOW_DAYS
from .raads import MAX_SCORE, MIN_SCORE
from .store import FOREVER, Change, Store, Tally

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
# A sent message of this bot's that hasn't come back through the channel after this long stops
# holding back other bots' changes to what it carried.
UNREAD_S = 30 * 60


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


def _add_key(change: Change) -> tuple[str, str, int]:
    """A counted or recorded message, as remembered: its kind, its tally ("" for a record), its ID."""
    return change["kind"], change.get("tally", ""), change["message"]


def _holder(change: Change) -> str:
    """The thing whose value includes a counted or recorded message (spec 13.4)."""
    if change["kind"] == "count":
        return f"counts:{change['tally']}"
    return f"dossier:{change['user']}"


@dataclass
class _Unread:
    """A message this bot counted or recorded, until it comes back through the channel."""

    number: int  # of the change
    change: Change
    # Not in this bot's records now: its tally or file went, and it's added again when that's back,
    # as the other bots will add it then.
    out: bool = False


@dataclass
class _Carried:
    """What one of this bot's sync messages carries of its own changes: each thing set, with the
    number of the change it has the value of, and each message counted or recorded."""

    sets: dict[str, int] = field(default_factory=dict)
    adds: set[tuple[str, str, int]] = field(default_factory=set)
    sent_at: float = 0.0
    # Its place among this bot's messages.
    number: int = 0
    # The tallies in the settings it carries, if it does.
    tallies: set[str] | None = None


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
    """One bot's side of sync, for one server.

    The rule that keeps the bots the same: a bot's records are what the sync channel says, as far as
    the bot has read it, with its own changes that haven't come back through the channel yet on top.
    Those changes are newer than anything else it reads before them, as they go out after it. So:

    - another bot's value for a thing this bot changed since doesn't replace this bot's;
    - when another bot's value replaces a tally's counts or someone's days, the messages this bot
      counted or recorded that haven't come back yet are added on top again (they still go out);
    - a value goes out after the messages counted or recorded since it changed, as it includes them,
      so a bot applying the message counts each of them once.

    send returns the sent message's ID, so the bot knows its own messages when they come back.
    """

    def __init__(
        self,
        store: Store,
        guild_id: int,
        self_id: int,
        peers: tuple[int, ...],
        send: Callable[[str, bytes], Awaitable[int | None]],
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
        self._outbox: deque[tuple[str, bytes, _Carried]] = deque()
        # This bot's changes that haven't come back through the channel: each thing set, with the
        # number of its latest change, and each message counted or recorded.
        self._changes = 0  # pragma: no mutate (only their order matters)
        self._messages = 0  # pragma: no mutate (only their order matters)
        self._unread_sets: dict[str, tuple[int, Change]] = {}
        self._unread_adds: dict[tuple[str, str, int], _Unread] = {}
        # The number of the latest change of each of those things whose value is fixed: in a message
        # built already, so what this bot reads before it can't be in it. Numbers only grow, so an
        # entry left from a change that came back never matches a newer one.
        self._built: dict[str, int] = {}
        # Whether the channel has a file on someone this bot enlisted, as far as it has read: until
        # its enlisting goes out, another bot's record for them counts only if so.
        self._channel_file: dict[int, bool] = {}
        # The people whose files this bot deleted, with the number of the change, until it comes
        # back: the others lose what's recorded for them until then.
        self._forgets: dict[int, int] = {}
        # The people whose days this bot set, by key, with the number of the latest such change,
        # until it comes back: what goes out of their file includes all of them.
        self._days_set: dict[str, int] = {}
        # This bot's sent messages, by ID, until they come back.
        self._sent: dict[int, _Carried] = {}
        # While applying a message: the tallies' counts and people's days it replaced, and those this
        # bot put back as they were after a push.
        self._replaced: set[str]
        self._put_back: set[str]
        # The tallies the channel has, as far as this bot has read, by name in lower case; None
        # until it has read settings.
        self._channel_tallies: set[str] | None = None
        store.listener = self.changed

    # Sending (spec 13.3)

    def changed(self, guild_id: int, change: Change) -> None:
        if guild_id != self.guild_id:
            return
        self._changes += 1
        if change["kind"] in ("count", "record"):
            self._unread_adds[_add_key(change)] = _Unread(self._changes, change)
            # The value that holds this message goes out after it, as it's read when it's sent and
            # includes it. Without days, a file goes before: peers record only for someone with one.
            holder = self._sets.get(_holder(change))
            later = {}
            if holder is not None and (holder["kind"] == "counts" or holder["days"]):
                later[_holder(change)] = self._sets.pop(_holder(change))
            if self._sets:
                # A message's counts and records go first (spec 13.3), so a tally or a file made
                # since the last message goes out in one before, or peers would skip this.
                self._earlier.append((self._adds, self._sets))
                self._adds = []
            self._sets = later
            self._adds.append(change)
            return
        key = thing(change)
        if change["kind"] == "dossier":
            user = change["user"]
            forgot = self.store.enlisted_at(guild_id, user) is None
            if forgot:
                self._forgets[user] = self._changes
            if change["days"]:
                self._days_set[key] = self._changes
            if forgot or not change["days"]:
                # Deleting the file, or enlisting them, as there's none: the channel has none, once
                # this bot's message is read.
                self._channel_file[user] = False
        if change["kind"] == "dossier" and key in self._sets:
            change = {**change, "days": change["days"] or self._sets[key]["days"]}
        # Keeps the place it first changed in: settings that make a tally stay before its counts.
        self._sets[key] = change
        self._unread_sets[key] = (self._changes, change)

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
            # Each event, with what it carries of this bot's changes.
            events: list[tuple[dict[str, Any], str | tuple[str, str, int]]] = []
            whats: list[tuple[str | tuple[str, str, int], Change]] = [(_add_key(c), c) for c in adds]
            for what, change in [*whats, *sets.items()]:
                event = self._event(change, now)
                if event is not None:
                    events.append((event, what))
                elif what in self._unread_sets:
                    self._nothing_sent(what)
            for i in range(0, len(events), MAX_EVENTS):
                chunk = events[i : i + MAX_EVENTS]
                self._messages += 1
                carried = _Carried(number=self._messages)
                for _, what in chunk:
                    if isinstance(what, tuple):
                        carried.adds.add(what)
                    elif what in self._unread_sets:
                        # The value is read now: that of the latest change.
                        carried.sets[what] = self._built[what] = self._unread_sets[what][0]
                        if what == "settings":
                            carried.tallies = {tally.name.lower() for tally in self.store.tallies(self.guild_id)}
                text, body = self._payload([event for event, _ in chunk])
                self._outbox.append((text, body, carried))

    def _nothing_sent(self, key: str) -> None:
        """A change of this bot's that goes out as nothing: a deleted tally's counts, as the settings
        delete them. The messages counted into them before are gone with them."""
        # Any counted into a tally made again since went out in its counts, or this would be one.
        del self._unread_sets[key]
        for add, unread in list(self._unread_adds.items()):
            if _holder(unread.change) == key:
                del self._unread_adds[add]

    async def flush(self, now: float) -> bool:
        """Sends everything waiting, oldest first. False if a send failed: it's tried again next time."""
        self.build(now)
        self._expire(now)
        while self._outbox:
            text, body, carried = self._outbox[0]
            try:
                sent = await self.send(text, body)
            except Exception:
                logger.exception("Could not send a sync message; trying again later")
                return False
            self._outbox.popleft()
            carried.sent_at = now
            if sent is None:
                self._read_back(carried)  # nothing to know it by when it comes back
            else:
                self._sent[sent] = carried
        return True

    def _read_back(self, carried: _Carried) -> None:
        """This bot's changes in a message that came back: the channel has them now."""
        for key, number in carried.sets.items():
            if key in self._unread_sets and self._unread_sets[key][0] == number:
                del self._unread_sets[key]
            if key.startswith("dossier:"):
                user = int(key.split(":")[1])
                if self._forgets.get(user, number + 1) <= number:
                    del self._forgets[user]
                if self._days_set.get(key, number + 1) <= number:
                    del self._days_set[key]

        if carried.tallies is not None:
            self._channel_tallies = carried.tallies
        for add in carried.adds:
            self._unread_adds.pop(add, None)

    def _expire(self, now: float) -> None:
        """Stops waiting for sent messages that haven't come back in UNREAD_S: one that got lost
        mustn't hold back other bots' changes for good."""
        for sent, carried in list(self._sent.items()):
            if now - carried.sent_at > UNREAD_S:
                logger.warning(
                    "Sync message %d of this bot's hasn't come back through the channel; "
                    "if the bots differ, /cia-admin sync push makes them the same",
                    sent,
                )
                del self._sent[sent]
                self._read_back(carried)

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
        mine = self._sent.pop(message_id, None)
        self._replaced, self._put_back = set(), set()
        with self.store.quietly():
            for position, event in enumerate(payload["events"]):
                try:
                    self._apply(event, (message_id, position), now, mine)
                except (data_file.DataError, settings_file.FileError, SyncError, ValueError) as e:
                    logger.warning("Skipped sync event %d of message %d: %s", position, message_id, e)
            if mine is not None:
                self._read_back(mine)
            self._add_unread(_day(now))
        self.store.remember(g, "sync", "", message_id)
        self.store.set_sync_cursor(g, message_id)

    def _add_unread(self, today: int) -> None:
        """Adds this bot's counted and recorded messages that haven't come back yet to the counts and
        days the message replaced, or to a tally or file that's back: they still go out after it, and
        the other bots will add them then."""
        g = self.guild_id
        for key, unread in self._unread_adds.items():
            number, change = unread.number, unread.change
            holder = _holder(change)
            if holder in self._put_back:
                unread.out = False  # read with them in it
                continue
            # A change of this bot's to the tally's counts or the person's file after this message
            # goes out after it: a value replaces it, so it is as this bot's value has it.
            later = self._unread_sets.get(holder)
            if later is not None and later[0] > number:
                # A value of this bot's after it replaces it, or deleted the file it was in.
                continue
            if change["kind"] == "count":
                there = self.store.tally(g, change["tally"]) is not None and (
                    # The other bots have it when they read the message, as this bot's settings
                    # with it go out before, or are back by then.
                    not self._channel_lacks(change["tally"]) or self._settings_before(key)
                )
            else:
                there = self.store.enlisted_at(g, change["user"]) is not None and today - WINDOW_DAYS < change["day"]
            if not there:
                unread.out = True
            elif unread.out or holder in self._replaced or FLOOR in self._replaced:
                unread.out = False
                if change["kind"] == "count":
                    self.store.add_count(g, change["tally"], change["user"], change["at"], change["message"])
                else:
                    self.store.add_day(g, change["user"], change["day"], change["totals"], change["message"])

    def _settings_before(self, add: tuple[str, str, int]) -> bool:
        """Whether a message of this bot's with its settings goes out before the one with this
        counted message, among those that haven't come back yet. In one message, the counted
        messages go before the settings (spec 13.3)."""
        # Each message by its place: those built, then one for each batch of changes still waiting.
        places = [(c.number, "settings" in c.sets, add in c.adds) for c in self._sent.values()]
        places += [(c.number, "settings" in c.sets, add in c.adds) for _, _, c in self._outbox]
        for number, (adds, sets) in enumerate([*self._earlier, (self._adds, self._sets)], self._messages + 1):
            places.append((number, "settings" in sets, any(_add_key(change) == add for change in adds)))
        at = min(number for number, _, here in places if here)
        return any(settings and number < at for number, settings, _ in places)

    def _newer(self, version: tuple[int, int], *keys: str) -> bool:
        """Whether version is newer than the last push and the things named."""
        known = [self.store.version(self.guild_id, key) for key in (FLOOR, *keys)]
        return all(k is None or version > k for k in known)

    def _apply(self, event: Any, version: tuple[int, int], now: float, mine: _Carried | None) -> None:
        if not isinstance(event, dict):
            raise SyncError("an event must be an object")
        kind = event.get("type")
        g, today = self.guild_id, _day(now)
        if kind == "count":
            name = _text(event, "tally")
            user, message, at = _id(event, "user"), _id(event, "message"), _time(event, "at")
            if self.store.tally(g, name) is None or self._channel_lacks(name):
                raise SyncError(f"this server has no tally {name}")
            if message_time(message) < now - REMEMBER_S or self.store.seen(g, "count", name, message):
                return
            if self._held(f"counts:{name}"):
                self.store.remember(g, "count", name, message)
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
            if self._held(f"dossier:{user}"):
                self.store.remember(g, "record", "", message)
                return
            self.store.add_day(g, user, day, totals, message)
        elif kind in ("settings", "pause", "counts", "dossier", "raads"):
            self._set(kind, event, version, today, mine)
        elif kind == "state":
            self._state(event, version, now)
        # Anything else is from a newer version of the spec: skipped quietly.

    def _held(self, key: str) -> bool:
        """Whether another bot's message counted or recorded into key stays out of this bot's records:
        this bot's own value for it, which goes out after, already went without it, or there's no
        file on the person in the channel for it to go in."""
        unread = self._unread_sets.get(key)
        if unread is None:
            return False
        number, change = unread
        if change["kind"] == "counts" or change["days"]:
            return self._built.get(key) == number
        return change["user"] in self._forgets or not self._channel_file[change["user"]]

    def _set(
        self, kind: str, event: dict[str, Any], version: tuple[int, int] | None, today: int, mine: _Carried | None
    ) -> None:
        """Sets one thing. version None: this bot's own value, put back after a push."""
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
            if self.store.tally(g, name) is None or self._channel_lacks(name):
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
        if version is not None:
            if not self._newer(version, key):
                return
            self.store.set_version(g, key, version)
            if kind == "dossier" and user in self._channel_file:
                self._channel_file[user] = enlisted is not None
            unread = self._unread_sets.get(key)
            if unread is not None and (mine is None or mine.sets.get(key) != unread[0]):
                # This bot changed it since: its own value goes out after this one. An enlisting
                # carries no days, so until it goes out the person's days are the channel's.
                if kind == "dossier" and not unread[1]["days"] and user not in self._forgets:
                    self._channel_days(user, enlisted, files)
                elif kind == "settings":
                    self._lose_tallies(loaded.tallies or [])
                return
        if kind == "settings":
            self.store.import_settings(loaded.settings, loaded.tallies or [])
            self._channel_tallies = {tally.name.lower() for tally in loaded.tallies or []}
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
        if kind == "counts" or (kind == "dossier" and (files is not None or enlisted is None)):
            self._replaced.add(key)

    def _channel_lacks(self, name: str) -> bool:
        """Whether the other bots have no tally of this name as far as this bot has read the channel,
        though this bot has: its own settings with it haven't reached them yet."""
        return self._channel_tallies is not None and name.lower() not in self._channel_tallies

    def _lose_tallies(self, kept: list[Tally]) -> None:
        """The tallies in the channel, from another bot's settings that this bot's own go out after.
        The ones they leave out are deleted with their counts on the other bots until this bot's
        settings make them again, without: so are this bot's counts of them, and the messages it
        counted into them that haven't come back count only where the others have the tally."""
        g = self.guild_id
        self._channel_tallies = {tally.name.lower() for tally in kept}
        for tally in self.store.tallies(g):
            if self._channel_lacks(tally.name):
                self.store.import_data(g, counts={tally.name: []})
                self._replaced.add(f"counts:{tally.name}")

    def _channel_days(self, user: int, enlisted: float | None, files: Any) -> None:
        """Someone's days as the channel has them, under this bot's own file on them, which it
        enlisted them in and hasn't read back yet: that keeps the days it finds (spec 13.4)."""
        g = self.guild_id
        mine = self.store.enlisted_at(g, user)
        if mine is None:
            return
        if enlisted is None:
            self.store.forget(g, user)
        elif files is not None:
            self.store.import_data(g, files=files)
        else:
            return
        self.store.set_enlisted(g, user, mine)
        self._replaced.add(f"dossier:{user}")

    def _settings(self, text: Any) -> settings_file.Loaded:
        if not isinstance(text, str):
            raise SyncError("`file` must be a settings file, as text")
        return settings_file.load(settings_file.read(text.encode()), self.store.guild(self.guild_id))

    def _state(self, event: dict[str, Any], version: tuple[int, int], now: float) -> None:
        """Makes the server exactly like the sender (spec 13.5), with this bot's changes that haven't
        come back yet on top."""
        g, today = self.guild_id, _day(now)
        if not self._newer(version):
            return
        loaded = self._settings(event.get("settings"))
        data = data_file.from_object(event.get("data"), today=today)
        # This bot's own values, read before they're replaced, as they go out.
        own = [
            (key, self._event({**change, "days": True} if key in self._days_set else change, now))
            for key, (_, change) in self._unread_sets.items()
        ]
        self.store.import_settings(loaded.settings, loaded.tallies or [])
        self._channel_tallies = {tally.name.lower() for tally in loaded.tallies or []}
        data_file.apply(self.store, g, data)
        self.store.keep_only(
            g,
            tallies=set(data.counts or {}),
            agents={user for user, _, _ in data.files or []},
            raads={user for user, _ in data.raads or []},
        )
        self.store.set_version(g, FLOOR, version)
        self._replaced.add(FLOOR)
        files = {user for user, _, _ in data.files or []}
        for user in self._channel_file:
            self._channel_file[user] = user in files
        for key, mine in own:
            if mine is None:
                continue
            try:
                self._set(mine.pop("type"), mine, None, today, None)
            except (data_file.DataError, settings_file.FileError, SyncError, ValueError) as e:
                logger.warning("Couldn't put back a change of this bot's after a push: %s", e)
                continue
            if key.startswith("counts:") or "days" in mine:
                # Read with the messages this bot counted or recorded into it: not added again.
                self._put_back.add(key)
            elif key == "settings":
                # The tallies the push left out are back, but only from this bot's settings on.
                self._lose_tallies(loaded.tallies or [])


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
