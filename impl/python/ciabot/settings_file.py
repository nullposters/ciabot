"""Settings files: a server's settings and tallies as TOML, for /cia-admin export and import.

The file uses the spec's setting names and units (spec 2.2 and 5.1): chances in whole percents,
random chances in hundredths of a percent, cooldowns in seconds, IDs as integers. Loading is
lenient about what's left out and strict about what's there:

- A key left out keeps the server's current value. A key that's there replaces that setting whole:
  `[words]` replaces every trigger word, `tallies` replaces every tally.
- A tally, embed fix or reaction in the file is complete: its left-out keys get their defaults.
- Keys the bot doesn't know are ignored and reported, so a file from another implementation, or a
  newer version, still loads.
- Every problem is collected and reported at once; a file with any problem changes nothing.

Tally counts are never in the file (data_file.py moves them). A tally that keeps its name keeps its counts.
"""

from __future__ import annotations

import copy
import tomllib
from collections.abc import Mapping
from dataclasses import dataclass, field
from functools import partial
from typing import Any

import tomli_w

from .dossiers import find_interest, interest_order
from .embeds import Rule, parse_host, parse_site
from .matching import MODES, Term
from .reactions import ReactionRule
from .store import (
    CHANNEL_MODES,
    CHANNELS_COVER,
    DEFAULT_TOPIC_THRESHOLD,
    EMBEDS_MODES,
    FEATURES,
    MAX_TALLIES,
    RANDOM_MODES,
    TALLY_NAME,
    TALLY_NAME_LENGTH,
    Exclusion,
    GuildSettings,
    Tally,
)
from .tallies import spell

FORMAT = 1
MAX_FILE_SIZE = 256 * 1024


class FileError(ValueError):
    """A settings file that can't be loaded. The message lists every problem, for a moderator."""


@dataclass
class Loaded:
    settings: GuildSettings
    # None: the file has no tallies, so the server's stay as they are.
    tallies: list[Tally] | None
    # Keys the bot doesn't know, like "tallies[2].colour".
    ignored: list[str] = field(default_factory=list)
    # Keys some of whose entries were left out, for interests the server won't have (spec 2.3, step 6).
    left_out: list[str] = field(default_factory=list)


def _words(terms: list[Term]) -> dict[str, list[str]]:
    return {mode: [t.text for t in terms if t.mode == mode] for mode in MODES}


def _reaction(value: str) -> str:
    """As the commands read it: a plain word like `bad` is its letter emoji."""
    value = value.strip()
    return spell(value) if value.isascii() and value.isalpha() else value


def dump(settings: GuildSettings, tallies: list[Tally], header: str = "") -> str:
    """The server's settings and tallies as a settings file. header becomes comment lines on top."""
    data = as_data(settings, tallies)
    # Topics are planned in the spec (section 11), so while other implementations lack them (spec 2.3
    # allows this) random_mode is written only when it's not the default; a tally's topic keys are
    # written only when it has a topic.
    if data["random_mode"] == "words":
        del data["random_mode"]
    # Dossiers are planned in the spec (section 10), so while other implementations lack them (spec
    # 2.3 allows this) their keys are written only when set, and an exclusion from every feature
    # leaves out its features, which every implementation reads as all of its own.
    if not data["dossiers_enabled"]:
        del data["dossiers_enabled"]
    for key in ("dossier_interests", "dossier_examples", "dossier_reactions", "dossier_channels"):
        if not data[key]:
            del data[key]
    # Python only, not in the spec yet (#160): written only when a model is picked.
    if not data["dossier_model"]:
        del data["dossier_model"]
    for e in data["exclusions"]:
        if set(e["features"]) == set(FEATURES):
            del e["features"]
    comments = "".join(f"# {line}".rstrip() + "\n" for line in header.splitlines())
    return comments + ("\n" if comments else "") + tomli_w.dumps(data)


def as_data(settings: GuildSettings, tallies: list[Tally]) -> dict[str, Any]:
    """What a settings file holds, as the file's keys and values."""
    s, chances = settings, settings.chances
    return {
        "format": FORMAT,
        "enabled": s.enabled,
        "base_chance": chances.base,
        "escalation": chances.escalation,
        "max_chance": chances.max,
        "random_chance": chances.random,
        "random_word_chance": chances.random_word,
        "random_mode": s.random_mode,
        "bypass_prefix": s.bypass_prefix,
        "styles": list(s.styles),
        "channel_mode": s.channel_mode,
        "channels": sorted(s.channels),
        "channels_cover": s.channels_cover,
        "tallies_enabled": s.tallies_enabled,
        "embeds_enabled": s.embeds_enabled,
        "embeds_mode": s.embeds_mode,
        "reactions_enabled": s.reactions_enabled,
        "dossiers_enabled": s.dossiers_enabled,
        "dossier_interests": list(s.dossier_interests),
        "dossier_examples": [
            {"interest": name, "examples": list(s.dossier_examples[name])}
            for name in interest_order(s.dossier_interests, s.dossier_examples)
        ],
        "dossier_reactions": [
            {"interest": name, "reaction": s.dossier_reactions[name]}
            for name in interest_order(s.dossier_interests, s.dossier_reactions)
        ],
        "dossier_channels": sorted(s.dossier_channels),
        "dossier_model": s.dossier_model,
        "tracking_sticker": s.tracking_sticker or 0,
        "tracking_sticker_chance": s.tracking_sticker_chance,
        "tracking_sticker_cooldown": s.tracking_sticker_cooldown,
        "embed_fixes": [r.to_json() for r in s.embed_fixes],
        "reactions": [{"user": r.user_id, "reaction": r.reaction, "chance": r.chance} for r in s.reactions],
        "exclusions": [{e.kind: e.id, "features": [f for f in FEATURES if f in e.features]} for e in s.exclusions],
        "words": _words(s.triggers),
        "tallies": [_dump_tally(t) for t in tallies],
    }


def _dump_tally(t: Tally) -> dict[str, Any]:
    data: dict[str, Any] = {
        "name": t.name,
        "reaction": t.reaction,
        "header": t.header,
        "cooldown": t.cooldown_s,
        "skip_urls": t.skip_links,
    }
    if t.topic:
        data |= {"topic": list(t.topic), "topic_threshold": t.topic_threshold}
    data["words"] = _words(t.terms)
    return data


def read(data: bytes) -> dict[str, Any]:
    """Parses a settings file, or raises FileError."""
    if len(data) > MAX_FILE_SIZE:
        raise FileError(f"the file is over {MAX_FILE_SIZE // 1024} KB")
    try:
        text = data.decode("utf-8-sig")  # pragma: no mutate (codec names ignore case)
    except UnicodeDecodeError as e:
        raise FileError("the file isn't UTF-8 text") from e
    try:
        raw = tomllib.loads(text)
    except tomllib.TOMLDecodeError as e:
        raise FileError(f"it isn't valid TOML: {e}") from e
    version = raw.get("format")
    if type(version) is not int:
        raise FileError(f"it isn't a settings file: it needs `format = {FORMAT}` at the top")
    if version > FORMAT:
        raise FileError(f"it's format {version}, from a newer version of the bot; this one reads format {FORMAT}")
    return raw


def load(raw: dict[str, Any], settings: GuildSettings, tallies: list[Tally]) -> Loaded:
    """Applies a parsed settings file over a copy of the server's current settings. Raises FileError
    listing every problem: types and values the file itself gets wrong, then the settings rules
    (spec 2.2 and 5.1), which the store checks again when saving."""
    reader = _Reader()
    new = copy.deepcopy(settings)
    loaded = Loaded(new, None, reader.ignored)
    for key, value in raw.items():
        if key in ("format", "tallies"):
            continue
        handler = _SETTINGS.get(key)
        if handler is None:
            reader.ignored.append(key)
            continue
        handler(reader, key, value, new)
    if "channels" in raw or "channel_mode" in raw:
        if new.channel_mode == "all" and new.channels:
            reader.problems.append("`channels` must be empty when `channel_mode` is all")
        elif not new.channels:
            # As with /cia-admin channels clear: an empty list means everywhere.
            new.channel_mode = "all"
    _dossier_entries(reader, new, loaded)
    if "tallies" in raw:
        loaded.tallies = reader.tallies(raw["tallies"], settings.guild_id)
    if not reader.problems:
        try:
            new.validate()
        except ValueError as e:
            reader.problems.append(str(e))
    if reader.problems:
        raise FileError("; ".join(reader.problems))
    return loaded


def _dossier_entries(reader: _Reader, s: GuildSettings, loaded: Loaded) -> None:
    """Matches dossier_examples and dossier_reactions entries, the file's or the server's, to the
    server's interests after the import, spelled as the server spells them. Entries for interests it
    won't have are left out (spec 2.3, step 6); examples for a built-in interest, or two entries for
    one interest, refuse the file."""
    extra = s.dossier_interests
    sources: dict[str, list[tuple[str, Any]]] = {
        "dossier_examples": list(s.dossier_examples.items())
        if reader.dossier_examples is None
        else list(reader.dossier_examples),
        "dossier_reactions": list(s.dossier_reactions.items())
        if reader.dossier_reactions is None
        else list(reader.dossier_reactions),
    }
    for key, entries in sources.items():
        found: dict[str, Any] = {}
        for name, value in entries:
            match = find_interest(name, extra, built_in=key == "dossier_reactions")
            if match is None:
                if find_interest(name) is not None:  # a built-in interest
                    reader.problems.append(
                        f"`{key}`: `{name}` is built in, and only this server's own interests have examples"
                    )
                elif key not in loaded.left_out:
                    loaded.left_out.append(key)
                continue
            if match in found:
                reader.problems.append(f"`{key}` lists `{match}` twice")
                continue
            found[match] = value
        ordered = {name: found[name] for name in interest_order(extra, found)}
        if key == "dossier_examples":
            s.dossier_examples = ordered
        else:
            s.dossier_reactions = ordered


class _Reader:
    def __init__(self) -> None:
        self.problems: list[str] = []
        self.ignored: list[str] = []
        # dossier_examples and dossier_reactions as the file has them, matched to interests once the
        # whole file is read (_dossier_entries). None: the file doesn't have the key.
        self.dossier_examples: list[tuple[str, list[str]]] | None = None
        self.dossier_reactions: list[tuple[str, str]] | None = None

    def check(self, where: str, value: Any, kind: type, what: str) -> bool:
        # bool is an int in Python, but true isn't a number in TOML.
        if isinstance(value, kind) and not (kind is int and isinstance(value, bool)):
            return True
        self.problems.append(f"`{where}` must be {what}")
        return False

    def string_list(self, where: str, value: Any) -> list[str] | None:
        if not self.check(where, value, list, "a list of text") or not all(isinstance(v, str) for v in value):
            if isinstance(value, list):
                self.problems.append(f"`{where}` must be a list of text")
            return None
        return value

    def words(self, where: str, value: Any) -> list[Term] | None:
        if not self.check(where, value, dict, "a table with `word` and `substring` lists"):
            return None
        terms = []
        for mode, texts in value.items():
            if mode not in MODES:
                self.ignored.append(f"{where}.{mode}")
                continue
            texts = self.string_list(f"{where}.{mode}", texts)
            if texts is None:
                return None
            for text in texts:
                term = Term.parse(text, mode)
                if term is None:
                    self.problems.append(f"`{where}.{mode}` has a blank word")
                    return None
                terms.append(term)
        return terms

    def table_list(self, where: str, value: Any, keys: Mapping[str, tuple[type, str]], required: set[str]):
        """Each table of a list, with its known keys type-checked; None when anything is wrong."""
        if not self.check(where, value, list, "a list of tables") or not all(isinstance(v, dict) for v in value):
            if isinstance(value, list):
                self.problems.append(f"`{where}` must be a list of tables")
            return None
        before = len(self.problems)
        for i, item in enumerate(value):
            here = f"{where}[{i + 1}]"
            for key in item.keys() - keys.keys():
                self.ignored.append(f"{here}.{key}")
            for key in required - item.keys():
                self.problems.append(f"`{here}` needs `{key}`")
            for key, (kind, what) in keys.items():
                if key in item:
                    self.check(f"{here}.{key}", item[key], kind, what)
        return value if len(self.problems) == before else None

    def tallies(self, value: Any, guild_id: int) -> list[Tally] | None:
        tables = self.table_list(
            "tallies",
            value,
            {
                "name": (str, "text"),
                "reaction": (str, "text"),
                "header": (str, "text"),
                "cooldown": (int, "whole seconds"),
                "skip_urls": (bool, "true or false"),
                "words": (dict, "a table with `word` and `substring` lists"),
                "topic": (list, "a list of text"),
                "topic_threshold": (int, "a whole percent"),
            },
            {"name", "reaction"},
        )
        if tables is None:
            return None
        tallies = []
        for i, item in enumerate(tables):
            here = f"tallies[{i + 1}]"
            name = item["name"].strip().lower()
            if not TALLY_NAME.fullmatch(name):
                self.problems.append(f"`{here}.name`: tally names are 1 to {TALLY_NAME_LENGTH} letters, digits, - or _")
            terms = self.words(f"{here}.words", item.get("words", {}))
            topic = self.string_list(f"{here}.topic", item.get("topic", []))
            if terms is None or topic is None:
                continue
            tallies.append(
                Tally(
                    guild_id,
                    name,
                    terms,
                    _reaction(item["reaction"]),
                    header=item.get("header", "").strip(),
                    cooldown_s=item.get("cooldown", 0),
                    skip_links=item.get("skip_urls", False),
                    topic=list(dict.fromkeys(" ".join(e.split()) for e in topic)),
                    topic_threshold=item.get("topic_threshold", DEFAULT_TOPIC_THRESHOLD),
                )
            )
        for tally in tallies:
            try:
                tally.validate()
            except ValueError as e:
                self.problems.append(f"tally {tally.name}: {e}")
        names = [t.name for t in tallies]
        if len(set(names)) != len(names):
            self.problems.append("two tallies have the same name")
        if len(tables) > MAX_TALLIES:
            self.problems.append(f"a server can have at most {MAX_TALLIES} tallies")
        return tallies


def _bool(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    if reader.check(key, value, bool, "true or false"):
        setattr(s, key, value)


def _percent(scale: int, reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    """Whole percents (scale 100) or hundredths of a percent (scale 10000), stored as fractions."""
    what = "a whole percent" if scale == 100 else "a whole number of hundredths of a percent"
    if reader.check(key, value, int, what):
        setattr(s, key, value / scale)


def _choice(choices: tuple[str, ...], reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    if reader.check(key, value, str, f"one of {', '.join(choices)}"):
        if value in choices:
            setattr(s, key, value)
        else:
            reader.problems.append(f"`{key}` must be one of {', '.join(choices)}")


def _int(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    if reader.check(key, value, int, "a whole number"):
        setattr(s, key, value)


def _bypass_prefix(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    if reader.check(key, value, str, "text"):
        s.bypass_prefix = value


def _styles(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    styles = reader.string_list(key, value)
    if styles is not None:
        s.styles = [style.strip() for style in styles]


def _interests(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    interests = reader.string_list(key, value)
    if interests is not None:
        s.dossier_interests = [i.strip() for i in interests]


def _dossier_examples(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    keys = {"interest": (str, "text"), "examples": (list, "a list of text")}
    tables = reader.table_list(key, value, keys, {"interest", "examples"})
    if tables is None:
        return
    entries = []
    for i, t in enumerate(tables):
        examples = reader.string_list(f"{key}[{i + 1}].examples", t["examples"])
        if examples is None:
            return
        entries.append((t["interest"], examples))
    reader.dossier_examples = entries


def _dossier_reactions(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    keys = {"interest": (str, "text"), "reaction": (str, "text")}
    tables = reader.table_list(key, value, keys, {"interest", "reaction"})
    if tables is not None:
        reader.dossier_reactions = [(t["interest"], _reaction(t["reaction"])) for t in tables]


def _dossier_channels(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    if not reader.check(key, value, list, "a list of channel IDs"):
        return
    if not all(type(v) is int for v in value):
        reader.problems.append(f"`{key}` must be a list of channel IDs")
        return
    if len(set(value)) != len(value):
        reader.problems.append(f"`{key}` lists a channel twice")
    s.dossier_channels = set(value)


def _dossier_model(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    if reader.check(key, value, str, "an OpenRouter model ID, or empty for the template"):
        s.dossier_model = value.strip()


def _channels(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    if not reader.check(key, value, list, "a list of channel IDs"):
        return
    if not all(type(v) is int for v in value):
        reader.problems.append("`channels` must be a list of channel IDs")
        return
    if len(set(value)) != len(value):
        reader.problems.append("`channels` lists a channel twice")
    s.channels = set(value)


def _sticker(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    if reader.check(key, value, int, "a sticker ID, or 0 for none"):
        s.tracking_sticker = value or None


def _words_setting(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    terms = reader.words(key, value)
    if terms is not None:
        s.triggers = terms


def _embed_fixes(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    keys = {
        "site": (str, "a domain"),
        "host": (str, "a domain"),
        "keep_query": (bool, "true or false"),
        "upload": (bool, "true or false"),
    }
    tables = reader.table_list(key, value, keys, {"site", "host"})
    if tables is None:
        return
    rules = []
    for i, item in enumerate(tables):
        try:
            site = parse_site(item["site"])
            host = parse_host(item["host"], site)
            rules.append(Rule(site, host, item.get("keep_query", False), item.get("upload", False)))
        except ValueError as e:
            reader.problems.append(f"`{key}[{i + 1}]`: {e}")
    s.embed_fixes = rules


def _reactions(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    keys = {"user": (int, "a user ID"), "reaction": (str, "text"), "chance": (int, "a whole percent")}
    tables = reader.table_list(key, value, keys, {"user", "reaction"})
    if tables is not None:
        s.reactions = [ReactionRule(t["user"], _reaction(t["reaction"]), t.get("chance", 100)) for t in tables]


def _exclusions(reader: _Reader, key: str, value: Any, s: GuildSettings) -> None:
    keys = {"user": (int, "a user ID"), "role": (int, "a role ID"), "features": (list, "a list of features")}
    tables = reader.table_list(key, value, keys, set())
    if tables is None:
        return
    exclusions = []
    for i, item in enumerate(tables):
        here = f"{key}[{i + 1}]"
        if ("user" in item) == ("role" in item):
            reader.problems.append(f"`{here}` needs a `user` or a `role`, not both")
            continue
        kind = "user" if "user" in item else "role"
        features = item.get("features", list(FEATURES))
        if not features or not all(f in FEATURES for f in features):
            reader.problems.append(f"`{here}.features` must be some of {', '.join(FEATURES)}")
            continue
        exclusions.append(Exclusion(kind, item[kind], frozenset(features)))
    s.exclusions = exclusions


_SETTINGS = {
    "enabled": _bool,
    "base_chance": partial(_percent, 100),
    "escalation": partial(_percent, 100),
    "max_chance": partial(_percent, 100),
    "random_chance": partial(_percent, 10000),
    "random_word_chance": partial(_percent, 10000),
    "random_mode": partial(_choice, RANDOM_MODES),
    "bypass_prefix": _bypass_prefix,
    "styles": _styles,
    "channel_mode": partial(_choice, CHANNEL_MODES),
    "channels": _channels,
    "channels_cover": partial(_choice, CHANNELS_COVER),
    "tallies_enabled": _bool,
    "embeds_enabled": _bool,
    "embeds_mode": partial(_choice, EMBEDS_MODES),
    "reactions_enabled": _bool,
    "dossiers_enabled": _bool,
    "dossier_interests": _interests,
    "dossier_examples": _dossier_examples,
    "dossier_reactions": _dossier_reactions,
    "dossier_channels": _dossier_channels,
    "dossier_model": _dossier_model,
    "tracking_sticker": _sticker,
    "tracking_sticker_chance": _int,
    "tracking_sticker_cooldown": _int,
    "embed_fixes": _embed_fixes,
    "reactions": _reactions,
    "exclusions": _exclusions,
    "words": _words_setting,
}
