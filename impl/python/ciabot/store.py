"""SQLite storage: per-server settings, tallies and their counts, and the webhook cache."""

from __future__ import annotations

import contextlib
import copy
import dataclasses
import json
import logging
import re
import sqlite3
import time
from collections.abc import Callable, Generator, Iterable
from dataclasses import dataclass, field, fields
from pathlib import Path
from typing import Any, Literal

from .assessor import model_problems
from .dossiers import WINDOW_DAYS, Activity, Totals, dossier_setting_problems, interest_problems
from .embeds import DEFAULT_RULES, Rule, rule_problems
from .matching import Term
from .reactions import ReactionRule
from .reactions import rule_problems as reaction_problems
from .redaction import DEFAULT_STYLES, Chances
from .tallies import parse_reaction, spell

logger = logging.getLogger(__name__)

# Pausing "forever" pauses until the year 3000.
FOREVER = 32503680000.0
MAX_TALLIES = 25
MAX_CHANNELS = 500
ChannelMode = Literal["all", "allow", "deny"]
CHANNEL_MODES: tuple[ChannelMode, ...] = ("all", "allow", "deny")
EmbedsMode = Literal["reply", "replace"]
EMBEDS_MODES: tuple[EmbedsMode, ...] = ("reply", "replace")
RandomMode = Literal["words", "keywords"]
RANDOM_MODES: tuple[RandomMode, ...] = ("words", "keywords")
ChannelsCover = Literal["redaction", "everything"]
CHANNELS_COVER: tuple[ChannelsCover, ...] = ("redaction", "everything")
MAX_TERMS = 1000
MAX_STYLES = 50
MAX_TERM_LENGTH = 100
MAX_STYLE_LENGTH = 100
MAX_BYPASS_PREFIX = 10
TALLY_NAME_LENGTH = 32
TALLY_NAME = re.compile(rf"[a-z0-9_-]{{1,{TALLY_NAME_LENGTH}}}")
MAX_TALLY_WORDS = 50
MAX_HEADER_LENGTH = 200
MAX_COOLDOWN = 7 * 86400
MAX_TOPIC_EXAMPLES = 20
MAX_EXCLUSIONS = 500
# The features a user or role can be excluded from (spec 2.2, exclusions).
Feature = Literal["redaction", "tallies", "embeds", "reactions", "dossiers"]
FEATURES: tuple[Feature, ...] = ("redaction", "tallies", "embeds", "reactions", "dossiers")
# The features there were before dossiers: an exclusion stored with all of them meant "everything".
OLD_FEATURES = frozenset(("redaction", "tallies", "embeds", "reactions"))
DEFAULT_TOPIC_THRESHOLD = 35

# SQL is written in triple-quoted strings throughout: SQL ignores case, so the mutation tests
# (README: Mutation testing) leave those alone instead of changing a keyword's case.
MIGRATIONS = [
    """
    CREATE TABLE guild_settings (
        guild_id   INTEGER PRIMARY KEY,
        settings   TEXT NOT NULL,
        updated_at REAL NOT NULL
    );
    CREATE TABLE tallies (
        guild_id   INTEGER NOT NULL,
        name       TEXT NOT NULL,
        words      TEXT NOT NULL,
        reaction   TEXT NOT NULL,
        header     TEXT NOT NULL DEFAULT '',
        cooldown_s INTEGER NOT NULL DEFAULT 0,
        skip_links INTEGER NOT NULL DEFAULT 0,
        PRIMARY KEY (guild_id, name)
    );
    CREATE TABLE tally_counts (
        guild_id INTEGER NOT NULL,
        tally    TEXT NOT NULL,
        user_id  INTEGER NOT NULL,
        count    INTEGER NOT NULL,
        last_at  REAL NOT NULL,
        PRIMARY KEY (guild_id, tally, user_id),
        FOREIGN KEY (guild_id, tally) REFERENCES tallies (guild_id, name) ON DELETE CASCADE ON UPDATE CASCADE
    );
    CREATE TABLE webhooks (
        channel_id INTEGER PRIMARY KEY,
        webhook_id INTEGER NOT NULL,
        token      TEXT NOT NULL
    );
    """,
    # Topic tallies (spec 5.1): example words, as a JSON list, and the threshold in %.
    """
    ALTER TABLE tallies ADD COLUMN topic TEXT NOT NULL DEFAULT '[]';
    ALTER TABLE tallies ADD COLUMN topic_threshold INTEGER NOT NULL DEFAULT 35;
    """,
    # Dossiers (see dossiers.py): who enlisted, and each day's totals for them, as JSON.
    """
    CREATE TABLE dossier_agents (
        guild_id    INTEGER NOT NULL,
        user_id     INTEGER NOT NULL,
        enlisted_at REAL NOT NULL,
        PRIMARY KEY (guild_id, user_id)
    );
    CREATE TABLE dossier_days (
        guild_id INTEGER NOT NULL,
        user_id  INTEGER NOT NULL,
        day      INTEGER NOT NULL,
        totals   TEXT NOT NULL,
        PRIMARY KEY (guild_id, user_id, day),
        FOREIGN KEY (guild_id, user_id) REFERENCES dossier_agents (guild_id, user_id) ON DELETE CASCADE
    );
    CREATE INDEX dossier_days_by_day ON dossier_days (day);
    """,
    # RAADS-R scores (spec 12): one per person per server.
    """
    CREATE TABLE raads_scores (
        guild_id INTEGER NOT NULL,
        user_id  INTEGER NOT NULL,
        score    INTEGER NOT NULL,
        PRIMARY KEY (guild_id, user_id)
    );
    """,
    # Sync with other bots (spec 13): the messages counted or recorded, the version of the newest
    # event applied for each thing, and the newest sync message applied.
    """
    CREATE TABLE sync_seen (
        guild_id   INTEGER NOT NULL,
        kind       TEXT NOT NULL,
        key        TEXT NOT NULL,
        message_id INTEGER NOT NULL,
        PRIMARY KEY (guild_id, kind, key, message_id)
    ) WITHOUT ROWID;
    CREATE TABLE sync_versions (
        guild_id   INTEGER NOT NULL,
        thing      TEXT NOT NULL,
        message_id INTEGER NOT NULL,
        position   INTEGER NOT NULL,
        PRIMARY KEY (guild_id, thing)
    );
    CREATE TABLE sync_cursor (
        guild_id   INTEGER PRIMARY KEY,
        message_id INTEGER NOT NULL
    );
    """,
]

# What a change to a server's records looks like to the sync (spec 13.3): a dict with "kind" (settings,
# pause, count, counts, record, dossier or raads) and what that kind needs.
Change = dict[str, Any]


@dataclass(frozen=True)
class Exclusion:
    """A user or a role whose messages the bot leaves out of some features."""

    kind: Literal["user", "role"]
    id: int
    features: frozenset[str]

    def to_json(self) -> dict[str, Any]:
        return {self.kind: str(self.id), "features": [f for f in FEATURES if f in self.features]}

    @classmethod
    def from_json(cls, raw: dict[str, Any]) -> Exclusion:
        kind = "user" if "user" in raw else "role"
        features = frozenset(str(f) for f in raw["features"])
        if not features or not features <= set(FEATURES):
            raise ValueError(f"bad features: {raw['features']!r}")
        return cls(kind, int(raw[kind]), features)


class ValidationError(ValueError):
    """Settings that can't be saved. The message lists every problem, for showing to a moderator."""


@dataclass
class GuildSettings:
    guild_id: int
    enabled: bool = True
    # Stored as fractions; trigger chances are used as whole percentages, and random chances in
    # hundredths of a percent (see Chances).
    base_chance: float = Chances.base / 100
    escalation: float = Chances.escalation / 100
    max_chance: float = Chances.max / 100
    random_chance: float = Chances.random / 10000
    random_word_chance: float = Chances.random_word / 10000
    # How random redaction picks what to redact: random words (spec 4.6), or the message's key
    # words from the topic model (spec 11; needs the model, else it acts like words).
    random_mode: RandomMode = "words"
    triggers: list[Term] = field(default_factory=list)
    styles: list[str] = field(default_factory=lambda: list(DEFAULT_STYLES))
    bypass_prefix: str = ">>"
    # Where redaction happens: "all" ignores the list, "allow" only in the listed channels,
    # "deny" everywhere but them. A listed channel covers its threads. With channels_cover
    # "everything", the list also decides where tallies count, embeds get fixed and people get
    # reactions; with "redaction", those happen everywhere.
    channel_mode: ChannelMode = "all"
    channels: set[int] = field(default_factory=set)
    channels_cover: ChannelsCover = "redaction"
    # Switches for the features other than redaction (enabled is redaction's switch).
    tallies_enabled: bool = True
    embeds_enabled: bool = True
    # Unix time until which the bot is paused in this server; FOREVER until resumed.
    paused_until: float = 0
    # How embed fixes are delivered (spec 8.3 and 8.5): a reply with the fixed links, or a replay of
    # the message with them. Servers stored before this existed keep replying (see from_json).
    embeds_mode: EmbedsMode = "replace"
    # The server sticker sent when a fixed link had tracking junk (spec 8.6); None: off.
    tracking_sticker: int | None = None
    # How often it's sent (spec 8.6): a whole-percent chance, and how long a person who got it
    # can't get it again, in seconds (0: no cooldown).
    tracking_sticker_chance: int = 100
    tracking_sticker_cooldown: int = 0
    # Embed-fix rules (spec 8), in order.
    embed_fixes: list[Rule] = field(default_factory=lambda: list(DEFAULT_RULES))
    # Reactions to people (spec 9), in order. New servers start with none; see _read_reactions
    # for servers stored before this existed.
    reactions: list[ReactionRule] = field(default_factory=list)
    reactions_enabled: bool = True
    # Users and roles left out of some features, in the order they were added.
    exclusions: list[Exclusion] = field(default_factory=list)
    # Dossiers (spec 10; see dossiers.py): off until a server turns them on, plus the
    # server's own interests on top of the built-in ones.
    dossiers_enabled: bool = False
    dossier_interests: list[str] = field(default_factory=list)
    # A server interest's own examples, a reaction for any interest (keyed by the interest as the
    # server spells it), and the channels dossiers record in, all channels when empty (spec 10).
    dossier_examples: dict[str, list[str]] = field(default_factory=dict)
    dossier_reactions: dict[str, str] = field(default_factory=dict)
    dossier_channels: set[int] = field(default_factory=set)
    # The OpenRouter model that writes files' assessments (assessor.py; Python only, #160), or ""
    # for the template. Only used when the operator set up OpenRouter.
    dossier_model: str = ""

    @property
    def chances(self) -> Chances:
        return Chances(
            round(self.base_chance * 100),
            round(self.escalation * 100),
            round(self.max_chance * 100),
            round(self.random_chance * 10000),
            round(self.random_word_chance * 10000),
        )

    def is_paused(self, now: float | None = None) -> bool:
        return self.paused_until > (time.time() if now is None else now)

    def redacts_in(self, channel_ids: set[int]) -> bool:
        """Whether the channel list lets redaction happen in a channel (given with its parent)."""
        if self.channel_mode == "allow":
            return bool(channel_ids & self.channels)
        if self.channel_mode == "deny":
            return not channel_ids & self.channels
        return True

    def bypassed(self, content: str) -> bool:
        """Whether a message starts with the bypass prefix, which makes the bot ignore it entirely."""
        return bool(self.bypass_prefix) and content.startswith(self.bypass_prefix)

    def works_in(self, channel_ids: set[int]) -> bool:
        """Whether the bot does anything at all in a channel (given with its parent)."""
        return self.channels_cover == "redaction" or self.redacts_in(channel_ids)

    def excluded_from(self, user_id: int, role_ids: Iterable[int] = ()) -> frozenset[str]:
        """The features a user, with these roles, is left out of: by their own entry or a role's."""
        roles = set(role_ids)
        out: set[str] = set()
        for e in self.exclusions:
            if (e.kind == "user" and e.id == user_id) or (e.kind == "role" and e.id in roles):
                out |= e.features
        return frozenset(out)

    def validate(self) -> None:
        problems = []
        for name in ("base_chance", "escalation", "max_chance", "random_chance", "random_word_chance"):
            if not 0 <= getattr(self, name) <= 1:
                problems.append(f"{name.replace('_', ' ')} must be between 0% and 100%")
        if self.max_chance < self.base_chance:
            problems.append("the max chance can't be lower than the base chance")
        if len(self.bypass_prefix) > MAX_BYPASS_PREFIX:
            problems.append(f"the bypass prefix can be at most {MAX_BYPASS_PREFIX} characters")
        if self.bypass_prefix != self.bypass_prefix.strip():
            problems.append("the bypass prefix can't start or end with a space")
        if not self.styles:
            problems.append("there must be at least one style")
        if len(self.styles) > MAX_STYLES:
            problems.append(f"there can be at most {MAX_STYLES} styles")
        if any(len(s) > MAX_STYLE_LENGTH for s in self.styles):
            problems.append(f"styles can be at most {MAX_STYLE_LENGTH} characters")
        if any(not s.strip() for s in self.styles):
            problems.append("a style can't be blank")
        if any("`" in s for s in self.styles):
            problems.append("styles can't contain backticks")
        if len(set(self.styles)) != len(self.styles):
            problems.append("a style is listed twice")
        if len(self.triggers) > MAX_TERMS:
            problems.append(f"there can be at most {MAX_TERMS} trigger words")
        problems += term_problems(self.triggers, "trigger words")
        if self.channel_mode not in CHANNEL_MODES:
            problems.append(f"the channel mode must be one of {', '.join(CHANNEL_MODES)}")
        if self.channels_cover not in CHANNELS_COVER:
            problems.append(f"the channel list must cover one of {', '.join(CHANNELS_COVER)}")
        if self.tracking_sticker is not None and self.tracking_sticker <= 0:
            problems.append("0 isn't a sticker ID")
        if not 1 <= self.tracking_sticker_chance <= 100:
            problems.append("the sticker chance must be between 1% and 100%")
        if not 0 <= self.tracking_sticker_cooldown <= MAX_COOLDOWN:
            problems.append("the sticker cooldown must be between 0 seconds and 7 days")
        if self.random_mode not in RANDOM_MODES:
            problems.append(f"the random mode must be one of {', '.join(RANDOM_MODES)}")
        if self.embeds_mode not in EMBEDS_MODES:
            problems.append(f"the embeds mode must be one of {', '.join(EMBEDS_MODES)}")
        if len(self.channels) > MAX_CHANNELS:
            problems.append(f"there can be at most {MAX_CHANNELS} channels in the list")
        if 0 in self.channels:
            problems.append("0 isn't a channel ID")
        problems += rule_problems(self.embed_fixes)
        problems += reaction_problems(self.reactions)
        problems += exclusion_problems(self.exclusions)
        problems += interest_problems(self.dossier_interests)
        problems += dossier_setting_problems(
            self.dossier_interests, self.dossier_examples, self.dossier_reactions, self.dossier_channels
        )
        problems += model_problems(self.dossier_model)
        if problems:
            raise ValidationError("; ".join(problems))

    def to_json(self) -> dict[str, Any]:
        data = {f.name: getattr(self, f.name) for f in fields(self) if f.name != "guild_id"}
        data["triggers"] = [t.to_json() for t in self.triggers]
        data["channels"] = sorted(self.channels)
        data["embed_fixes"] = [r.to_json() for r in self.embed_fixes]
        data["reactions"] = [r.to_json() for r in self.reactions]
        data["exclusions"] = [e.to_json() for e in self.exclusions]
        data["dossier_examples"] = {k: list(v) for k, v in self.dossier_examples.items()}
        data["dossier_reactions"] = dict(self.dossier_reactions)
        data["dossier_channels"] = sorted(self.dossier_channels)
        return data

    @classmethod
    def from_json(cls, guild_id: int, raw: dict[str, Any]) -> GuildSettings:
        """Decodes over the defaults, so fields added later start at their default."""
        settings = cls(guild_id)
        raw = _upgrade_channel_lists(raw)
        if "reactions" not in raw:
            settings.reactions = list(OLD_REACTIONS)
        if "embeds_mode" not in raw:
            settings.embeds_mode = "reply"
        for f in fields(cls):
            if f.name == "guild_id" or f.name not in raw:
                continue
            value = raw[f.name]
            try:
                if f.name == "triggers":
                    value = [Term.from_json(t) for t in value]
                elif f.name == "channels":
                    value = {int(v) for v in value}
                elif f.name in CHOICES:
                    if value not in CHOICES[f.name]:
                        raise ValueError
                elif f.name == "styles":
                    value = [str(s) for s in value]
                elif f.name == "tracking_sticker":
                    value = None if value is None else int(value)
                elif f.name in ("tracking_sticker_chance", "tracking_sticker_cooldown"):
                    value = int(value)
                elif f.name == "reactions":
                    value = _read_reactions(value, guild_id)
                elif f.name == "exclusions":
                    value = _read_exclusions(value, guild_id)
                    if "dossiers_enabled" not in raw:
                        value = [_with_dossiers(e) for e in value]
                elif f.name == "dossier_interests":
                    if not isinstance(value, list):
                        raise ValueError
                    value = [str(v) for v in value]
                elif f.name == "dossier_examples":
                    value = {str(k): [str(e) for e in v] for k, v in dict(value).items()}
                elif f.name == "dossier_reactions":
                    value = {str(k): str(v) for k, v in dict(value).items()}
                elif f.name == "dossier_channels":
                    value = {int(v) for v in value}
                elif f.name in SWITCHES:
                    value = bool(value)
                elif f.name in ("bypass_prefix", "dossier_model"):
                    value = str(value)
                elif f.name == "embed_fixes":
                    value = _read_embed_fixes(value, guild_id)
                else:
                    value = float(value)
            except (TypeError, ValueError, KeyError):
                logger.warning("Ignoring invalid stored value for %s in server %s", f.name, guild_id)
                continue
            setattr(settings, f.name, value)
        return settings


# Before reactions were settings, one member got a 🇱🇮🇧 reaction 20% of the time in every server, a
# long-standing joke. Servers stored before then keep it, as an ordinary rule mods can change.
OLD_REACTIONS = (ReactionRule(284876500480557056, "🇱🇮🇧", 20),)


def _read_reactions(raw: Any, guild_id: int) -> list[ReactionRule]:
    rules = []
    for item in raw:
        try:
            rules.append(ReactionRule.from_json(item))
        except (TypeError, ValueError, KeyError):
            logger.warning("Ignoring an invalid reaction in server %s: %r", guild_id, item)
    return rules


# The settings that must be one of a few words.
CHOICES: dict[str, tuple[str, ...]] = {
    "channel_mode": CHANNEL_MODES,
    "channels_cover": CHANNELS_COVER,
    "embeds_mode": EMBEDS_MODES,
    "random_mode": RANDOM_MODES,
}
SWITCHES = ("enabled", "tallies_enabled", "embeds_enabled", "reactions_enabled", "dossiers_enabled")


def _with_dossiers(e: Exclusion) -> Exclusion:
    """An exclusion stored before dossiers existed that covered every feature then covers dossiers too."""
    return Exclusion(e.kind, e.id, e.features | {"dossiers"}) if e.features >= OLD_FEATURES else e


def _read_exclusions(raw: Any, guild_id: int) -> list[Exclusion]:
    exclusions = []
    for item in raw:
        try:
            exclusions.append(Exclusion.from_json(item))
        except (TypeError, ValueError, KeyError):
            logger.warning("Ignoring an invalid exclusion in server %s: %r", guild_id, item)
    return exclusions


def exclusion_problems(exclusions: list[Exclusion]) -> list[str]:
    problems = []
    if len(exclusions) > MAX_EXCLUSIONS:
        problems.append(f"there can be at most {MAX_EXCLUSIONS} excluded users and roles")
    if any(e.id <= 0 for e in exclusions):
        problems.append("0 isn't a user or role ID")
    if any(e.kind not in ("user", "role") for e in exclusions):
        problems.append("an exclusion must be for a user or a role")
    if any(not e.features or not e.features <= set(FEATURES) for e in exclusions):
        problems.append(f"an exclusion's features must be some of {', '.join(FEATURES)}")
    if len({(e.kind, e.id) for e in exclusions}) != len(exclusions):
        problems.append("a user or role is excluded twice")
    return problems


def _read_embed_fixes(raw: Any, guild_id: int) -> list[Rule]:
    if isinstance(raw, dict):
        # The first version stored {"instagram": host}, with a missing key meaning off. Those
        # servers get the current defaults, keeping their Instagram choice.
        host = raw.get("instagram")
        return [
            dataclasses.replace(r, host=str(host)) if r.site == "instagram.com" else r
            for r in DEFAULT_RULES
            if r.site != "instagram.com" or host
        ]
    rules = []
    for item in raw:
        try:
            rules.append(Rule.from_json(item))
        except (TypeError, ValueError, KeyError):
            logger.warning("Ignoring an invalid embed fix in server %s: %r", guild_id, item)
    return rules


def _upgrade_channel_lists(raw: dict[str, Any]) -> dict[str, Any]:
    """Settings saved before channel_mode had separate allowed and denied lists. An allow list
    took precedence (only those channels, minus denied ones), so it becomes the new list."""
    if "channel_mode" in raw:
        return raw
    raw = dict(raw)
    try:
        allowed = {int(v) for v in raw.pop("allowed_channels", [])}
        denied = {int(v) for v in raw.pop("denied_channels", [])}
    except (TypeError, ValueError):
        return raw
    if allowed:
        raw["channel_mode"], raw["channels"] = "allow", sorted(allowed - denied)
    elif denied:
        raw["channel_mode"], raw["channels"] = "deny", sorted(denied)
    return raw


@dataclass
class Tally:
    guild_id: int
    name: str
    terms: list[Term]
    # One unicode emoji, a custom emoji (<:name:id>), or a short word spelled in letter emoji.
    reaction: str
    header: str = ""
    cooldown_s: int = 0
    # Ignore messages that contain a link (so links to .js files don't count as "js").
    skip_links: bool = False
    # Example words or phrases for a topic (spec 5.1). A message also counts when the topic model
    # scores it at least topic_threshold % close to one of them.
    topic: list[str] = field(default_factory=list)
    topic_threshold: int = DEFAULT_TOPIC_THRESHOLD

    def validate(self) -> None:
        problems = []
        if len(self.terms) > MAX_TALLY_WORDS:
            problems.append(f"a tally can have at most {MAX_TALLY_WORDS} words")
        if not self.terms and not self.topic:
            problems.append("a tally needs words or a topic")
        if len(self.topic) > MAX_TOPIC_EXAMPLES:
            problems.append(f"a topic can have at most {MAX_TOPIC_EXAMPLES} examples")
        if any(not e.strip() or len(e) > MAX_TERM_LENGTH for e in self.topic):
            problems.append(f"topic examples must be 1 to {MAX_TERM_LENGTH} characters")
        if not 1 <= self.topic_threshold <= 100:
            problems.append("the topic threshold must be between 1% and 100%")
        problems += term_problems(self.terms, "tally words")
        try:
            parse_reaction(self.reaction)
        except ValueError as e:
            problems.append(str(e))
        if len(self.header) > MAX_HEADER_LENGTH:
            problems.append(f"the header can be at most {MAX_HEADER_LENGTH} characters")
        if not 0 <= self.cooldown_s <= MAX_COOLDOWN:
            problems.append("the cooldown must be between 0 seconds and 7 days")
        if problems:
            raise ValidationError("; ".join(problems))


def _upgrade_reaction(reaction: str) -> str:
    """Earlier versions stored spelled-out reactions as plain words ("bad"); now they're the letter
    emoji themselves (spec 5.5)."""
    return spell(reaction) if reaction.isascii() and reaction.isalpha() else reaction


def term_problems(terms: list[Term], what: str) -> list[str]:
    """The word rules shared by trigger words and tally words (spec 2.2 and 5.1)."""
    problems = []
    if any(len(t.text) > MAX_TERM_LENGTH for t in terms):
        problems.append(f"{what} can be at most {MAX_TERM_LENGTH} characters")
    if any(not t.text.strip() or t.text != t.text.strip() for t in terms):
        problems.append(f"{what} can't be blank or start or end with a space")
    if len({t.key for t in terms}) != len(terms):
        problems.append(f"{what} can't be listed twice (ignoring case)")
    return problems


@dataclass(frozen=True)
class CachedWebhook:
    id: int
    token: str = field(repr=False)


def default_tallies(guild_id: int) -> list[Tally]:
    """The Programmer ɴᴜʟʟposting "js bad" running joke: any mention of JS gets 🇧🇦🇩."""
    return [Tally(guild_id, "js", [Term("js", "substring")], "🇧🇦🇩", header="Biggest JS enjoyers", skip_links=True)]


class Store:
    def __init__(self, path: Path | str):
        self.path = Path(path)
        # For ":memory:" this is the current directory, which is there already.
        self.path.parent.mkdir(parents=True, exist_ok=True)
        self.db = sqlite3.connect(str(path), isolation_level=None)
        self.db.execute("""PRAGMA journal_mode = WAL""")
        self.db.execute("""PRAGMA busy_timeout = 5000""")
        self.db.execute("""PRAGMA foreign_keys = ON""")
        self._migrate()
        self._guilds: dict[int, GuildSettings] = {}
        self._tallies: dict[int, list[Tally]] = {}
        # Each server's enlisted people and when they enlisted, loaded on first use.
        self._agents: dict[int, dict[int, float]] = {}
        # Told about every change to a server's records (sync.py, spec 13.3), unless they came from
        # applying sync messages.
        self.listener: Callable[[int, Change], None] | None = None
        self._quiet = 0

    def _changed(self, guild_id: int, kind: str, **details: Any) -> None:
        if self.listener is not None and not self._quiet:
            self.listener(guild_id, {"kind": kind, **details})

    @contextlib.contextmanager
    def quietly(self) -> Generator[None]:
        """Changes made inside aren't passed to the listener: they came from another bot."""
        self._quiet += 1
        try:
            yield
        finally:
            self._quiet -= 1

    @contextlib.contextmanager
    def _transaction(self) -> Generator[None]:
        """What's written inside is written all at once, or not at all if it raises."""
        with self.db:
            self.db.execute("""BEGIN""")
            yield

    def close(self) -> None:
        self.db.close()

    def _migrate(self) -> None:
        version = self.db.execute("""PRAGMA user_version""").fetchone()[0]
        if version > len(MIGRATIONS):
            raise RuntimeError(
                f"{self.path} was written by a newer version of the bot (schema {version}); refusing to touch it"
            )
        for number, sql in enumerate(MIGRATIONS[version:], start=version + 1):
            # executescript commits first, so wrap each migration and its version bump ourselves.
            self.db.executescript(f"BEGIN;\n{sql}\nPRAGMA user_version = {number};\nCOMMIT;")
            logger.info("Database migrated to schema %d", number)

    # Server settings

    def ensure_guild(self, guild_id: int) -> GuildSettings:
        """Loads a server's settings. The first time a server is seen, stores the defaults and
        the default tallies; deleting a default tally later doesn't bring it back."""
        if guild_id in self._guilds:
            return self._guilds[guild_id]
        row = self.db.execute("""SELECT settings FROM guild_settings WHERE guild_id = ?""", (guild_id,)).fetchone()
        if row:
            settings = GuildSettings.from_json(guild_id, json.loads(row[0]))
        else:
            settings = GuildSettings(guild_id)
            with self._transaction():
                self._write_guild(settings)
                for tally in default_tallies(guild_id):
                    self._write_tally(tally)
            logger.info("Set up server %s with the default settings", guild_id)
        self._guilds[guild_id] = settings
        return settings

    guild = ensure_guild

    def update_guild(self, guild_id: int, change: Callable[[GuildSettings], Any]) -> GuildSettings:
        """Applies a change to a copy, validates it and saves it. On any error nothing changes."""
        before = self.ensure_guild(guild_id)
        updated = copy.deepcopy(before)
        change(updated)
        updated.validate()
        with self._transaction():
            self._write_guild(updated)
        self._guilds[guild_id] = updated
        if updated.paused_until != before.paused_until:
            self._changed(guild_id, "pause")
        if dataclasses.replace(updated, paused_until=0) != dataclasses.replace(before, paused_until=0):
            self._changed(guild_id, "settings")
        return updated

    def _write_guild(self, settings: GuildSettings) -> None:
        self.db.execute(
            """
            INSERT INTO guild_settings (guild_id, settings, updated_at) VALUES (?, ?, ?)
            ON CONFLICT (guild_id) DO UPDATE SET settings = excluded.settings, updated_at = excluded.updated_at
            """,
            (settings.guild_id, json.dumps(settings.to_json()), time.time()),
        )

    def import_settings(self, settings: GuildSettings, tallies: list[Tally] | None) -> None:
        """Saves a server's settings and, unless tallies is None, makes its tallies exactly these, all
        at once. A tally that keeps its name keeps its counts; one left out is deleted with its counts.
        On any error nothing changes."""
        settings.validate()
        if tallies is not None:
            problems = []
            for tally in tallies:
                try:
                    tally.validate()
                except ValidationError as e:
                    problems.append(f"tally {tally.name}: {e}")
            if len({t.name for t in tallies}) != len(tallies):
                problems.append("two tallies have the same name")
            if len(tallies) > MAX_TALLIES:
                problems.append(f"a server can have at most {MAX_TALLIES} tallies")
            if problems:
                raise ValidationError("; ".join(problems))
        with self._transaction():
            self._write_guild(settings)
            if tallies is not None:
                names = {t.name for t in tallies}
                for old in self.tallies(settings.guild_id):
                    if old.name not in names:
                        self.db.execute(
                            """DELETE FROM tallies WHERE guild_id = ? AND name = ?""", (settings.guild_id, old.name)
                        )
                for tally in tallies:
                    self._write_tally(tally)
        self._guilds[settings.guild_id] = settings
        self._tallies.pop(settings.guild_id, None)
        self._changed(settings.guild_id, "settings")

    # Tallies

    def tallies(self, guild_id: int) -> list[Tally]:
        if guild_id not in self._tallies:
            rows = self.db.execute(
                """
                SELECT guild_id, name, words, reaction, header, cooldown_s, skip_links, topic, topic_threshold
                FROM tallies WHERE guild_id = ? ORDER BY name
                """,
                (guild_id,),
            ).fetchall()
            self._tallies[guild_id] = [self._tally_from_row(*r) for r in rows]
        return self._tallies[guild_id]

    def tally(self, guild_id: int, name: str) -> Tally | None:
        """A copy of the tally, to change and save_tally: a change that isn't saved (because it's
        refused, say) must not reach the tallies that count messages."""
        found = next((t for t in self.tallies(guild_id) if t.name == name), None)
        return copy.deepcopy(found)

    def save_tally(self, tally: Tally, *, new: bool = False) -> None:
        tally.validate()
        if new and self.tally(tally.guild_id, tally.name):
            raise ValidationError(f"there is already a tally called {tally.name}")
        if new and len(self.tallies(tally.guild_id)) >= MAX_TALLIES:
            raise ValidationError(f"a server can have at most {MAX_TALLIES} tallies")
        with self._transaction():
            self._write_tally(tally)
        self._tallies.pop(tally.guild_id, None)
        self._changed(tally.guild_id, "settings")

    def delete_tally(self, guild_id: int, name: str) -> bool:
        with self._transaction():
            deleted = self.db.execute(
                """DELETE FROM tallies WHERE guild_id = ? AND name = ?""", (guild_id, name)
            ).rowcount
        self._tallies.pop(guild_id, None)
        if deleted:
            self._changed(guild_id, "settings")
            # Its counts went with it: one made again under its name before sync sends starts at none.
            self._changed(guild_id, "counts", tally=name)
        return bool(deleted)

    def reset_tally(self, guild_id: int, name: str) -> None:
        with self._transaction():
            self.db.execute("""DELETE FROM tally_counts WHERE guild_id = ? AND tally = ?""", (guild_id, name))
        self._changed(guild_id, "counts", tally=name)

    def count(self, tally: Tally, user_id: int, now: float | None = None, message_id: int | None = None) -> bool:
        """Adds one to the user's count, unless they're within the tally's cooldown. Call once per
        message; with its ID, the sync remembers it was counted, and a message another bot counted
        already isn't counted again (spec 13.4)."""
        now = time.time() if now is None else now
        if message_id is not None and self.seen(tally.guild_id, "count", tally.name, message_id):
            return False
        with self._transaction():
            row = self.db.execute(
                """SELECT last_at FROM tally_counts WHERE guild_id = ? AND tally = ? AND user_id = ?""",
                (tally.guild_id, tally.name, user_id),
            ).fetchone()
            if row and tally.cooldown_s and now - row[0] < tally.cooldown_s:
                return False
            self.db.execute(
                """
                INSERT INTO tally_counts (guild_id, tally, user_id, count, last_at) VALUES (?, ?, ?, 1, ?)
                ON CONFLICT (guild_id, tally, user_id) DO UPDATE SET count = count + 1, last_at = excluded.last_at
                """,
                (tally.guild_id, tally.name, user_id, now),
            )
            if message_id is not None:
                self._remember(tally.guild_id, "count", tally.name, message_id)
        if message_id is not None:
            self._changed(tally.guild_id, "count", tally=tally.name, user=user_id, message=message_id, at=now)
        return True

    def leaderboard(self, guild_id: int, name: str, limit: int = 10) -> list[tuple[int, int]]:
        """(user_id, count), highest first; ties go to whoever reached the count first."""
        rows = self.db.execute(
            """
            SELECT user_id, count FROM tally_counts WHERE guild_id = ? AND tally = ?
            ORDER BY count DESC, last_at ASC, user_id ASC LIMIT ?
            """,
            (guild_id, name, limit),
        ).fetchall()
        return [(user, count) for user, count in rows]

    def _write_tally(self, t: Tally) -> None:
        self.db.execute(
            """
            INSERT INTO tallies
            (guild_id, name, words, reaction, header, cooldown_s, skip_links, topic, topic_threshold)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT (guild_id, name) DO UPDATE SET
            words = excluded.words, reaction = excluded.reaction, header = excluded.header,
            cooldown_s = excluded.cooldown_s, skip_links = excluded.skip_links, topic = excluded.topic,
            topic_threshold = excluded.topic_threshold
            """,
            (
                t.guild_id,
                t.name,
                json.dumps([term.to_json() for term in t.terms]),
                t.reaction,
                t.header,
                t.cooldown_s,
                int(t.skip_links),
                json.dumps(t.topic),
                t.topic_threshold,
            ),
        )

    @staticmethod
    def _tally_from_row(
        guild_id: int,
        name: str,
        words: str,
        reaction: str,
        header: str,
        cooldown_s: int,
        skip_links: int,
        topic: str,
        topic_threshold: int,
    ) -> Tally:
        return Tally(
            guild_id=guild_id,
            name=name,
            terms=[Term.from_json(t) for t in json.loads(words)],
            reaction=_upgrade_reaction(reaction),
            header=header,
            cooldown_s=cooldown_s,
            skip_links=bool(skip_links),
            topic=[str(e) for e in json.loads(topic)],
            topic_threshold=topic_threshold,
        )

    # Webhook cache

    def webhook(self, channel_id: int) -> CachedWebhook | None:
        row = self.db.execute(
            """SELECT webhook_id, token FROM webhooks WHERE channel_id = ?""", (channel_id,)
        ).fetchone()
        return CachedWebhook(*row) if row else None

    def save_webhook(self, channel_id: int, webhook: CachedWebhook) -> None:
        with self._transaction():
            self.db.execute(
                """
                INSERT INTO webhooks (channel_id, webhook_id, token) VALUES (?, ?, ?) ON CONFLICT (channel_id)
                DO UPDATE SET webhook_id = excluded.webhook_id, token = excluded.token
                """,
                (channel_id, webhook.id, webhook.token),
            )

    def forget_webhook(self, channel_id: int) -> None:
        with self._transaction():
            self.db.execute("""DELETE FROM webhooks WHERE channel_id = ?""", (channel_id,))

    # Dossiers

    def agents(self, guild_id: int) -> dict[int, float]:
        """The people enlisted in a server, with when they enlisted (Unix time)."""
        if guild_id not in self._agents:
            rows = self.db.execute(
                """SELECT user_id, enlisted_at FROM dossier_agents WHERE guild_id = ?""", (guild_id,)
            ).fetchall()
            self._agents[guild_id] = {user: at for user, at in rows}
        return self._agents[guild_id]

    def enlisted_at(self, guild_id: int, user_id: int) -> float | None:
        return self.agents(guild_id).get(user_id)

    def enlist(self, guild_id: int, user_id: int, now: float | None = None) -> bool:
        """Opens a file on someone. False if they already have one."""
        if self.enlisted_at(guild_id, user_id) is not None:
            return False
        now = time.time() if now is None else now
        with self._transaction():
            self.db.execute(
                """INSERT INTO dossier_agents (guild_id, user_id, enlisted_at) VALUES (?, ?, ?)""",
                (guild_id, user_id, now),
            )
        self.agents(guild_id)[user_id] = now
        self._changed(guild_id, "dossier", user=user_id, days=False)
        return True

    def forget(self, guild_id: int, user_id: int) -> bool:
        """Deletes someone's file and everything in it. False if they had none."""
        with self._transaction():
            deleted = self.db.execute(
                """DELETE FROM dossier_agents WHERE guild_id = ? AND user_id = ?""", (guild_id, user_id)
            ).rowcount
        self._agents.pop(guild_id, None)
        if deleted:
            # Their days went too: if they enlist again before this goes out, peers must hear of
            # an empty file, not just a new enlisting date (sync merges the two changes).
            self._changed(guild_id, "dossier", user=user_id, days=True)
        return bool(deleted)

    def record(self, guild_id: int, user_id: int, day: int, activity: Activity, message_id: int | None = None) -> None:
        """Adds a message to its author's totals for the day (days since the Unix epoch, UTC), and
        drops their days that have left the window. Does nothing for someone without a file. With the
        message's ID, the sync remembers it was recorded, and a message another bot recorded already
        isn't recorded again (spec 13.4)."""
        if self.enlisted_at(guild_id, user_id) is None:
            return
        if message_id is not None and self.seen(guild_id, "record", "", message_id):
            return
        added = Totals()
        added.add(activity)
        self.add_day(guild_id, user_id, day, added, message_id)
        if message_id is not None:
            self._changed(guild_id, "record", user=user_id, message=message_id, day=day, totals=added)

    def add_day(self, guild_id: int, user_id: int, day: int, added: Totals, message_id: int | None = None) -> None:
        """Adds totals to someone's day, and drops their days that have left the window."""
        with self._transaction():
            row = self.db.execute(
                """SELECT totals FROM dossier_days WHERE guild_id = ? AND user_id = ? AND day = ?""",
                (guild_id, user_id, day),
            ).fetchone()
            totals = Totals.from_json(row[0]) if row else Totals()
            totals.merge(added)
            if message_id is not None:
                self._remember(guild_id, "record", "", message_id)
            self.db.execute(
                """
                INSERT INTO dossier_days (guild_id, user_id, day, totals) VALUES (?, ?, ?, ?)
                ON CONFLICT (guild_id, user_id, day) DO UPDATE SET totals = excluded.totals
                """,
                (guild_id, user_id, day, totals.to_json()),
            )
            self.db.execute(
                """DELETE FROM dossier_days WHERE guild_id = ? AND user_id = ? AND day <= ?""",
                (guild_id, user_id, day - WINDOW_DAYS),
            )

    def dossier(self, guild_id: int, user_id: int, today: int) -> Totals:
        """Someone's totals over the last WINDOW_DAYS days, today included."""
        rows = self.db.execute(
            """SELECT totals FROM dossier_days WHERE guild_id = ? AND user_id = ? AND day > ?""",
            (guild_id, user_id, today - WINDOW_DAYS),
        ).fetchall()
        totals = Totals()
        for (day_totals,) in rows:
            totals.merge(Totals.from_json(day_totals))
        return totals

    def prune_dossiers(self, today: int) -> int:
        """Deletes every day that has left the window; returns how many."""
        with self._transaction():
            return self.db.execute("""DELETE FROM dossier_days WHERE day <= ?""", (today - WINDOW_DAYS,)).rowcount

    def dossier_days(self, guild_id: int, user_id: int) -> dict[int, Totals]:
        """Someone's totals by day, all the days kept."""
        rows = self.db.execute(
            """SELECT day, totals FROM dossier_days WHERE guild_id = ? AND user_id = ? ORDER BY day""",
            (guild_id, user_id),
        ).fetchall()
        return {day: Totals.from_json(totals) for day, totals in rows}

    def dossier_files(self, guild_id: int) -> list[tuple[int, float, dict[int, Totals]]]:
        """Every file in a server: (user ID, when they enlisted, their totals by day), by user ID."""
        days: dict[int, dict[int, Totals]] = {}
        rows = self.db.execute(
            """SELECT user_id, day, totals FROM dossier_days WHERE guild_id = ? ORDER BY user_id, day""", (guild_id,)
        ).fetchall()
        for user, day, totals in rows:
            days.setdefault(user, {})[day] = Totals.from_json(totals)
        return [(user, at, days.get(user, {})) for user, at in sorted(self.agents(guild_id).items())]

    # RAADS-R scores (spec 12). Everyone in the server sees them on the RAADS-R leaderboard, and data
    # files carry them (spec 2.5); dossiers and tally leaderboards leave them alone, and nothing logs
    # a score.

    def raads(self, guild_id: int, user_id: int) -> int | None:
        """Someone's saved score in a server, or None."""
        row = self.db.execute(
            """SELECT score FROM raads_scores WHERE guild_id = ? AND user_id = ?""", (guild_id, user_id)
        ).fetchone()
        return None if row is None else row[0]

    def set_raads(self, guild_id: int, user_id: int, score: int) -> None:
        """Saves someone's score in a server, replacing the one they had."""
        with self._transaction():
            self.db.execute(
                """
                INSERT INTO raads_scores (guild_id, user_id, score) VALUES (?, ?, ?)
                ON CONFLICT (guild_id, user_id) DO UPDATE SET score = excluded.score
                """,
                (guild_id, user_id, score),
            )
        self._changed(guild_id, "raads", user=user_id)

    def raads_board(self, guild_id: int, limit: int | None = None) -> list[tuple[int, int]]:
        """A server's scores as (user ID, score): highest first, then lower user IDs (spec 12.1)."""
        rows = self.db.execute(
            """SELECT user_id, score FROM raads_scores WHERE guild_id = ? ORDER BY score DESC, user_id""",
            (guild_id,),
        ).fetchall()
        return [(user, score) for user, score in rows[:limit]]

    def forget_raads(self, guild_id: int, user_id: int) -> bool:
        """Deletes someone's score in a server. False if they had none."""
        with self._transaction():
            deleted = self.db.execute(
                """DELETE FROM raads_scores WHERE guild_id = ? AND user_id = ?""", (guild_id, user_id)
            ).rowcount
        if deleted:
            self._changed(guild_id, "raads", user=user_id)
        return bool(deleted)

    def tally_counts(self, guild_id: int, name: str) -> list[tuple[int, int, float]]:
        """A tally's counts: (user ID, count, when they were last counted), by user ID."""
        rows = self.db.execute(
            """SELECT user_id, count, last_at FROM tally_counts WHERE guild_id = ? AND tally = ? ORDER BY user_id""",
            (guild_id, name),
        ).fetchall()
        return [(user, count, last) for user, count, last in rows]

    def import_data(
        self,
        guild_id: int,
        *,
        paused_until: float | None = None,
        counts: dict[str, list[tuple[int, int, float]]] | None = None,
        files: list[tuple[int, float, dict[int, Totals]]] | None = None,
        raads: list[tuple[int, int]] | None = None,
    ) -> None:
        """Moves in a data file, all at once: the pause (None keeps it), each named tally's counts,
        made exactly these, each person's file, made exactly this, and each person's RAADS-R score.
        Tallies the server doesn't have and people left out are untouched."""
        settings = self.ensure_guild(guild_id)
        if paused_until is not None:
            settings = dataclasses.replace(settings, paused_until=paused_until)
        with self._transaction():
            if paused_until is not None:
                self._write_guild(settings)
            for name, rows in (counts or {}).items():
                if self.tally(guild_id, name) is None:
                    continue
                self.db.execute("""DELETE FROM tally_counts WHERE guild_id = ? AND tally = ?""", (guild_id, name))
                self.db.executemany(
                    """INSERT INTO tally_counts (guild_id, tally, user_id, count, last_at) VALUES (?, ?, ?, ?, ?)""",
                    [(guild_id, name, user, count, last) for user, count, last in rows],
                )
            for user, enlisted_at, days in files or []:
                self.db.execute("""DELETE FROM dossier_agents WHERE guild_id = ? AND user_id = ?""", (guild_id, user))
                self.db.execute(
                    """INSERT INTO dossier_agents (guild_id, user_id, enlisted_at) VALUES (?, ?, ?)""",
                    (guild_id, user, enlisted_at),
                )
                self.db.executemany(
                    """INSERT INTO dossier_days (guild_id, user_id, day, totals) VALUES (?, ?, ?, ?)""",
                    [(guild_id, user, day, totals.to_json()) for day, totals in days.items()],
                )
            self.db.executemany(
                """
                INSERT INTO raads_scores (guild_id, user_id, score) VALUES (?, ?, ?)
                ON CONFLICT (guild_id, user_id) DO UPDATE SET score = excluded.score
                """,
                [(guild_id, user, score) for user, score in raads or []],
            )
        self._guilds[guild_id] = settings
        self._agents.pop(guild_id, None)
        if paused_until is not None:
            self._changed(guild_id, "pause")
        for name in counts or {}:
            if self.tally(guild_id, name) is not None:
                self._changed(guild_id, "counts", tally=name)
        for user, _, _ in files or []:
            self._changed(guild_id, "dossier", user=user, days=True)
        for user, _ in raads or []:
            self._changed(guild_id, "raads", user=user)

    def top_tally(self, guild_id: int, user_id: int) -> tuple[str, int] | None:
        """Someone's highest tally count, as (tally, count)."""
        row = self.db.execute(
            """
            SELECT tally, count FROM tally_counts WHERE guild_id = ? AND user_id = ?
            ORDER BY count DESC, tally ASC LIMIT 1
            """,
            (guild_id, user_id),
        ).fetchone()
        return (row[0], row[1]) if row else None

    # Sync (spec 13): applying other bots' changes, and what the sync remembers.

    def add_count(self, guild_id: int, tally: str, user_id: int, at: float, message_id: int) -> None:
        """A message another bot counted: one more, whatever the cooldown, and the later last time."""
        with self._transaction():
            self.db.execute(
                """
                INSERT INTO tally_counts (guild_id, tally, user_id, count, last_at) VALUES (?, ?, ?, 1, ?)
                ON CONFLICT (guild_id, tally, user_id) DO UPDATE SET count = count + 1,
                last_at = MAX(last_at, excluded.last_at)
                """,
                (guild_id, tally, user_id, at),
            )
            self._remember(guild_id, "count", tally, message_id)

    def set_enlisted(self, guild_id: int, user_id: int, at: float) -> None:
        """Opens someone's file at that time, or moves when they enlisted; their days stay."""
        with self._transaction():
            self.db.execute(
                """
                INSERT INTO dossier_agents (guild_id, user_id, enlisted_at) VALUES (?, ?, ?)
                ON CONFLICT (guild_id, user_id) DO UPDATE SET enlisted_at = excluded.enlisted_at
                """,
                (guild_id, user_id, at),
            )
        self._agents.pop(guild_id, None)

    def keep_only(self, guild_id: int, tallies: set[str], agents: set[int], raads: set[int]) -> None:
        """Clears the counts of other tallies, and deletes other people's files and scores."""
        with self._transaction():
            # SQL names ignore case, so changing theirs makes no difference.
            for kept, table, column in (
                (tallies, "tally_counts", "tally"),  # pragma: no mutate
                (agents, "dossier_agents", "user_id"),  # pragma: no mutate
                (raads, "raads_scores", "user_id"),  # pragma: no mutate
            ):
                rows = self.db.execute(f"SELECT DISTINCT {column} FROM {table} WHERE guild_id = ?", (guild_id,))
                gone = [(guild_id, r[0]) for r in rows.fetchall() if r[0] not in kept]
                self.db.executemany(f"DELETE FROM {table} WHERE guild_id = ? AND {column} = ?", gone)
        self._agents.pop(guild_id, None)

    def _remember(self, guild_id: int, kind: str, key: str, message_id: int) -> None:
        self.db.execute(
            """INSERT OR IGNORE INTO sync_seen (guild_id, kind, key, message_id) VALUES (?, ?, ?, ?)""",
            (guild_id, kind, key, message_id),
        )

    def seen(self, guild_id: int, kind: str, key: str, message_id: int) -> bool:
        return (
            self.db.execute(
                """SELECT 1 FROM sync_seen WHERE guild_id = ? AND kind = ? AND key = ? AND message_id = ?""",
                (guild_id, kind, key, message_id),
            ).fetchone()
            is not None
        )

    def remember(self, guild_id: int, kind: str, key: str, message_id: int) -> None:
        with self._transaction():
            self._remember(guild_id, kind, key, message_id)

    def forget_seen(self, before_message_id: int) -> int:
        """Forgets the messages older than this ID; returns how many."""
        with self._transaction():
            return self.db.execute("""DELETE FROM sync_seen WHERE message_id < ?""", (before_message_id,)).rowcount

    def version(self, guild_id: int, thing: str) -> tuple[int, int] | None:
        row = self.db.execute(
            """SELECT message_id, position FROM sync_versions WHERE guild_id = ? AND thing = ?""", (guild_id, thing)
        ).fetchone()
        return None if row is None else (row[0], row[1])

    def set_version(self, guild_id: int, thing: str, version: tuple[int, int]) -> None:
        with self._transaction():
            self.db.execute(
                """
                INSERT INTO sync_versions (guild_id, thing, message_id, position) VALUES (?, ?, ?, ?)
                ON CONFLICT (guild_id, thing) DO UPDATE SET message_id = excluded.message_id,
                position = excluded.position
                """,
                (guild_id, thing, *version),
            )

    def sync_cursor(self, guild_id: int) -> int | None:
        row = self.db.execute("""SELECT message_id FROM sync_cursor WHERE guild_id = ?""", (guild_id,)).fetchone()
        return None if row is None else row[0]

    def set_sync_cursor(self, guild_id: int, message_id: int) -> None:
        with self._transaction():
            self.db.execute(
                """
                INSERT INTO sync_cursor (guild_id, message_id) VALUES (?, ?) ON CONFLICT (guild_id)
                DO UPDATE SET message_id = MAX(message_id, excluded.message_id)
                """,
                (guild_id, message_id),
            )
