"""Data files: what a settings file leaves out, for moving a server to another bot account.

When someone else starts running the bot for the same server, /cia-admin export data:true gives
them two files: the settings file (settings_file.py) and this one, JSON, with the pause, every
tally's counts, every RAADS-R score and the dossiers. Everything a
feature saves for a server goes in it (spec 2.5): no feature keeps its records out. Importing it
replaces what it holds and nothing else:

- `pause`, when it's there, replaces the pause.
- Each tally in `tallies` that the server has gets exactly these counts. A tally the server doesn't
  have is skipped (import the settings file first), and tallies left out keep their counts.
- Each person in `dossiers` gets exactly this file, with the days still in the window. People left
  out keep theirs.
- Each person in `raads` gets exactly this RAADS-R score. People left out keep theirs.

Webhooks aren't in it: each bot account makes its own, and their tokens shouldn't travel. Like a
settings file, unknown keys are ignored and listed, and a file with any problem changes nothing.
"""

from __future__ import annotations

import json
import math
from dataclasses import dataclass, field
from typing import Any

from .dossiers import WINDOW_DAYS, Totals
from .raads import MAX_SCORE, MIN_SCORE
from .store import FOREVER, TALLY_NAME, Store

KIND = "ciabot_data"
FORMAT = 1
# Below Discord's 10 MB upload limit, so an export always fits.
MAX_DATA_SIZE = 8 * 1024 * 1024
TOTAL_KEYS = ("messages", "scored", "redactions", "hours", "interests", "channels", "replies")

Count = tuple[int, int, float]  # user ID, count, when last counted (Unix time)
DossierFile = tuple[int, float, dict[int, Totals]]  # user ID, when they enlisted, totals by day


class DataError(ValueError):
    """A data file that can't be loaded. The message lists every problem, for a moderator."""


@dataclass
class Data:
    # The pause as paused_until (0: none, FOREVER: until resumed), or None when the file has none.
    paused_until: float | None = None
    counts: dict[str, list[Count]] = field(default_factory=dict)
    # None: the file has no dossiers, so the server's stay as they are.
    files: list[DossierFile] | None = None
    # (user ID, RAADS-R score); None: the file has none, so the server's stay as they are.
    raads: list[tuple[int, int]] | None = None
    ignored: list[str] = field(default_factory=list)


def is_data(data: bytes) -> bool:
    """Whether an attachment looks like a data file rather than a settings file. A TOML file can't
    start with a brace, so this never takes a settings file for one."""
    return data.lstrip(b"\xef\xbb\xbf \t\r\n").startswith(b"{")


def dump(store: Store, guild_id: int, *, now: float) -> str:
    """Everything the bot saves for the server (spec 2.5): nothing can be left out."""
    s = store.guild(guild_id)
    pause: str | float | None = None
    if s.paused_until >= FOREVER:
        pause = "forever"
    elif s.is_paused(now):
        pause = s.paused_until
    tallies = [
        {
            "name": t.name,
            "counts": [
                {"user": str(user), "count": count, "last": last}
                for user, count, last in store.tally_counts(guild_id, t.name)
            ],
        }
        for t in store.tallies(guild_id)
    ]
    raads = [{"user": str(user), "score": score} for user, score in sorted(store.raads_board(guild_id))]
    # Dividing with / instead picks the same days: they're whole numbers.
    today = int(now // 86400)  # pragma: no mutate
    dossiers = [
        {
            "user": str(user),
            "enlisted": enlisted_at,
            "days": [
                {"day": day, "totals": totals.as_dict()}
                for day, totals in sorted(days.items())
                if day > today - WINDOW_DAYS
            ],
        }
        for user, enlisted_at, days in store.dossier_files(guild_id)
    ]
    # One tally or file per line: small enough to send, and still readable.
    lines = [f'  "{KIND}": {FORMAT}', f'  "pause": {json.dumps(pause)}']
    for key, items in (("tallies", tallies), ("raads", raads), ("dossiers", dossiers)):
        # ensure_ascii=None would be false too.
        shown = [f"    {json.dumps(item, ensure_ascii=False)}" for item in items]  # pragma: no mutate
        lines.append(f'  "{key}": [' + ("\n" + ",\n".join(shown) + "\n  ]" if shown else "]"))
    return "{\n" + ",\n".join(lines) + "\n}\n"


def load(data: bytes, *, today: int) -> Data:
    """Parses and checks a data file, or raises DataError listing every problem. Dossier days
    before the window are dropped (they'd be deleted anyway)."""
    if len(data) > MAX_DATA_SIZE:
        raise DataError(f"the file is over {MAX_DATA_SIZE // (1024 * 1024)} MB")
    try:
        # Codec names ignore case, so "UTF-8-SIG" would do the same.
        raw = json.loads(data.decode("utf-8-sig"))  # pragma: no mutate
    except UnicodeDecodeError as e:
        raise DataError("the file isn't UTF-8 text") from e
    except json.JSONDecodeError as e:
        raise DataError(f"it isn't valid JSON: {e}") from e
    return from_object(raw, today=today)


def from_object(raw: Any, *, today: int) -> Data:
    """Checks a data file that's already parsed, like one inside a sync message (spec 13)."""
    if not isinstance(raw, dict) or type(raw.get(KIND)) is not int:
        raise DataError(f'it isn\'t a data file: it needs `"{KIND}": {FORMAT}` at the top')
    if raw[KIND] > FORMAT:
        raise DataError(f"it's format {raw[KIND]}, from a newer version of the bot; this one reads format {FORMAT}")
    reader = _Reader()
    out = Data(ignored=reader.ignored)
    for key, value in raw.items():
        if key == KIND:
            continue
        if key == "pause":
            out.paused_until = reader.pause(value)
        elif key == "tallies":
            out.counts = reader.tallies(value)
        elif key == "dossiers":
            out.files = reader.dossiers(value, today)
        elif key == "raads":
            out.raads = reader.raads(value)
        else:
            reader.ignored.append(key)
    if reader.problems:
        raise DataError("; ".join(reader.problems))
    return out


class _Reader:
    def __init__(self) -> None:
        self.problems: list[str] = []
        self.ignored: list[str] = []

    def problem(self, where: str, what: str) -> None:
        self.problems.append(f"`{where}` must be {what}")

    def items(self, where: str, value: Any, keys: tuple[str, ...]) -> list[tuple[str, dict[str, Any]]]:
        """The objects of a list, with where each is, listing unknown keys and missing ones."""
        if not isinstance(value, list):
            self.problem(where, "a list")
            return []
        found = []
        for i, item in enumerate(value):
            here = f"{where}[{i}]"
            if not isinstance(item, dict):
                self.problem(here, "an object")
                continue
            self.ignored += [f"{here}.{k}" for k in item if k not in keys]
            missing = [k for k in keys if k not in item]
            if missing:
                self.problems.append(f"`{here}` needs {', '.join(f'`{k}`' for k in missing)}")
                continue
            found.append((here, item))
        return found

    def user(self, where: str, value: Any) -> int | None:
        if isinstance(value, str) and value.isascii() and value.isdigit() and int(value) > 0:
            return int(value)
        self.problem(where, "a user ID, as text")
        return None

    def number(self, where: str, value: Any, what: str = "a time, in Unix seconds") -> float | None:
        if isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value) and value >= 0:
            return float(value)
        self.problem(where, what)
        return None

    def whole(self, where: str, value: Any, least: int = 0) -> int | None:
        if type(value) is int and value >= least:
            return value
        self.problem(where, f"a whole number, at least {least}")
        return None

    def pause(self, value: Any) -> float | None:
        if value is None:
            return 0
        if value == "forever":
            return FOREVER
        return self.number("pause", value, 'null, "forever", or a time in Unix seconds')

    def tallies(self, value: Any) -> dict[str, list[Count]]:
        out: dict[str, list[Count]] = {}
        for here, item in self.items("tallies", value, ("name", "counts")):
            name = item["name"]
            if not isinstance(name, str) or not TALLY_NAME.fullmatch(name):
                self.problem(f"{here}.name", "a tally name")
                continue
            if name in out:
                self.problems.append(f"tally `{name}` is listed twice")
                continue
            counts, users = [], set()
            for where, c in self.items(f"{here}.counts", item["counts"], ("user", "count", "last")):
                user = self.user(f"{where}.user", c["user"])
                count = self.whole(f"{where}.count", c["count"], 1)
                last = self.number(f"{where}.last", c["last"])
                if user in users:
                    self.problems.append(f"tally `{name}` counts user {user} twice")
                elif user is not None and count is not None and last is not None:
                    users.add(user)
                    counts.append((user, count, last))
            out[name] = counts
        return out

    def dossiers(self, value: Any, today: int) -> list[DossierFile]:
        files: list[DossierFile] = []
        users: set[int] = set()
        for here, item in self.items("dossiers", value, ("user", "enlisted", "days")):
            user = self.user(f"{here}.user", item["user"])
            enlisted = self.number(f"{here}.enlisted", item["enlisted"])
            days: dict[int, Totals] = {}
            for where, d in self.items(f"{here}.days", item["days"], ("day", "totals")):
                day = self.whole(f"{where}.day", d["day"])
                totals = self.totals(f"{where}.totals", d["totals"])
                if day in days:
                    self.problems.append(f"`{here}` has day {day} twice")
                elif day is not None and totals is not None and day > today - WINDOW_DAYS:
                    days[day] = totals
            if user in users:
                self.problems.append(f"user {user} has two dossiers")
            elif user is not None and enlisted is not None:
                users.add(user)
                files.append((user, enlisted, days))
        return files

    def raads(self, value: Any) -> list[tuple[int, int]]:
        scores: dict[int, int] = {}
        for here, item in self.items("raads", value, ("user", "score")):
            user = self.user(f"{here}.user", item["user"])
            score = item["score"]
            if type(score) is not int or not MIN_SCORE <= score <= MAX_SCORE:
                self.problem(f"{here}.score", f"a whole number from {MIN_SCORE} to {MAX_SCORE}")
            elif user in scores:
                self.problems.append(f"user {user} has two RAADS-R scores")
            elif user is not None:
                scores[user] = score
        return list(scores.items())

    def totals(self, where: str, value: Any) -> Totals | None:
        if not isinstance(value, dict):
            self.problem(where, "an object")
            return None
        before = len(self.problems)
        self.ignored += [f"{where}.{k}" for k in value if k not in TOTAL_KEYS]
        for key in ("messages", "scored", "redactions"):
            if key in value:
                self.whole(f"{where}.{key}", value[key])
        if "hours" in value:
            hours = value["hours"]
            if not isinstance(hours, list) or len(hours) != 24 or any(type(h) is not int or h < 0 for h in hours):
                self.problem(f"{where}.hours", "24 whole numbers")
        for key in ("interests", "channels", "replies"):
            counts = value.get(key, {})
            if not isinstance(counts, dict) or any(type(n) is not int or n < 1 for n in counts.values()):
                self.problem(f"{where}.{key}", "an object of whole numbers, at least 1")
            elif key != "interests" and not all(k.isascii() and k.isdigit() and int(k) > 0 for k in counts):
                self.problem(f"{where}.{key}", "keyed by IDs")
        if len(self.problems) > before:
            return None
        return Totals.from_dict(value)


def describe(store: Store, guild_id: int, data: Data, now: float) -> tuple[list[str], list[str]]:
    """What importing the file would change, and notes on what it leaves out."""
    changes, notes = [], []
    if data.ignored:
        notes.append(f"Ignored, as this bot doesn't know them: {', '.join(f'`{k}`' for k in data.ignored)}.")
    s = store.guild(guild_id)
    if data.paused_until is not None:
        old, new = show_pause(s.paused_until, now), show_pause(data.paused_until, now)
        if old != new:
            changes.append(f"Pause: {old} → {new}")
    for name, counts in data.counts.items():
        if store.tally(guild_id, name) is None:
            notes.append(f"Skipped tally `{name}`: this server has none by that name. Import the settings file first.")
            continue
        current = store.tally_counts(guild_id, name)
        if sorted(counts) == current:
            continue
        if counts:
            was = people(len(current))
            changes.append(f"Tally `{name}`: counts for {people(len(counts))} replace the counts for {was}")
        else:
            changes.append(f"Tally `{name}`: its counts for {people(len(current))} are cleared")
    if data.files is not None:
        current_files = {user: (at, days) for user, at, days in store.dossier_files(guild_id)}
        changed = [f for f in data.files if current_files.get(f[0]) != (f[1], f[2])]
        if changed:
            replacing = sum(f[0] in current_files for f in changed)
            line = f"Dossiers: {plural(len(changed), 'file')}"
            changes.append(line + (f", replacing {plural(replacing, 'file')} this bot has" if replacing else ""))
            if not s.dossiers_enabled:
                notes.append("Dossiers are off in this server: the files are kept, but not recorded or shown.")
    if data.raads:
        current = dict(store.raads_board(guild_id))
        changed = [user for user, score in data.raads if current.get(user) != score]
        if changed:
            replacing = sum(user in current for user in changed)
            line = f"RAADS-R scores: {people(len(changed))}"
            changes.append(line + (f", replacing the scores of {people(replacing)}" if replacing else ""))
    return changes, notes


def show_pause(paused_until: float, now: float) -> str:
    if paused_until >= FOREVER:
        return "until resumed"
    if paused_until > now:
        return f"until <t:{int(paused_until)}:f>"
    return "none"


def people(n: int) -> str:
    return "1 person" if n == 1 else f"{n} people"


def plural(n: int, word: str) -> str:
    return f"{n} {word}{'' if n == 1 else 's'}"


def apply(store: Store, guild_id: int, data: Data) -> None:
    store.import_data(guild_id, paused_until=data.paused_until, counts=data.counts, files=data.files, raads=data.raads)
