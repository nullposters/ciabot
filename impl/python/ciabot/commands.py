"""Slash commands (spec/SPEC.md section 6).

- /cia: for anyone (status, help, leaderboard, and dossiers: spec section 10).
- /cia-admin: settings and tallies, for mods (spec 6.1).

Tallies sit under /cia-admin and the leaderboard under /cia (spec 6), so each audience has one
command.

Who counts as a mod is Discord's call: /cia-admin sets default_member_permissions to
Manage Messages, so server admins can hand them to other roles or people in Server Settings →
Integrations. Errors meant for the user are raised as UserError; anything else is logged, and the
user gets a short apology. No reply ever pings anyone.
"""

from __future__ import annotations

import asyncio
import contextlib
import io
import logging
import re
import time
from collections.abc import Awaitable, Callable, Iterable
from dataclasses import dataclass, field
from datetime import UTC, datetime
from typing import Any, Literal, TypeVar

import discord
from discord import app_commands

from . import data_file, expressions, raads
from .assessor import MAX_MODEL_LENGTH, Assessor
from .config import Config
from .dossiers import (
    INTERESTS,
    MAX_DOSSIER_CHANNELS,
    MAX_EXAMPLE_LENGTH,
    MAX_INTEREST_EXAMPLES,
    MAX_INTEREST_LENGTH,
    WINDOW_DAYS,
    File,
    describe_interests,
    facts,
    find_interest,
    interests,
    render,
)
from .embeds import Rule, parse_host, parse_site
from .matching import Term
from .reactions import ReactionRule
from .redaction import DEFAULT_STYLES
from .replay import MAX_MESSAGE_LENGTH
from .settings_file import FORMAT, MAX_FILE_SIZE, FileError, Loaded, as_data, dump, load, read
from .store import (
    DEFAULT_TOPIC_THRESHOLD,
    FEATURES,
    FOREVER,
    MAX_BYPASS_PREFIX,
    MAX_COOLDOWN,
    MAX_HEADER_LENGTH,
    MAX_STYLE_LENGTH,
    MAX_TALLY_WORDS,
    MAX_TERM_LENGTH,
    MAX_TERMS,
    MAX_TOPIC_EXAMPLES,
    TALLY_NAME,
    TALLY_NAME_LENGTH,
    ChannelsCover,
    EmbedsMode,
    Exclusion,
    GuildSettings,
    RandomMode,
    Store,
    Tally,
    ValidationError,
)
from .sync import Sync, SyncError
from .tallies import parse_reaction, show_reaction, spell
from .topics import Topics

logger = logging.getLogger(__name__)
_Result = TypeVar("_Result")

PAUSE_UNITS = {"s": 1, "m": 60, "h": 3600, "d": 86400, "w": 7 * 86400}
MAX_PAUSE = 100 * 365 * 86400
# The longest text Discord takes in a string option.
MAX_OPTION_LENGTH = 6000
LEADERBOARD_SIZE = 10
# How many more people the leaderboard looks at when it has to check roles to leave some out.
LEADERBOARD_ROLE_CHECKS = 20
# How long the Import and Cancel buttons wait.
IMPORT_TIMEOUT = 600

Percent = app_commands.Range[float, 0.0, 100.0]
WholePercent = app_commands.Range[int, 0, 100]
RaadsScore = app_commands.Range[int, raads.MIN_SCORE, raads.MAX_SCORE]
MatchMode = Literal["word", "substring"]
FeatureChoice = Literal["everything", "redaction", "tallies", "embeds", "reactions", "dossiers"]
# The channels the allow and deny lists take: anything people post in, except threads.
ListChannel = discord.TextChannel | discord.VoiceChannel | discord.StageChannel | discord.ForumChannel

MODS = discord.Permissions(manage_messages=True)


SYNC_OFF = "Sync isn't set up for this server."
SYNC_PUSHED = "Sent this bot's settings and data to the other bots. Every bot will match this one once it reads them."


class UserError(Exception):
    """A problem with what the user asked for. Its message is shown to them as is."""


# Parsing helpers


def parse_terms(text: str, mode: str = "word") -> list[Term]:
    """Comma-separated words or phrases, for tallies: "glow, dirty bomb"."""
    terms = [t for t in (Term.parse(part, mode) for part in re.split(r"[,\n]", text)) if t]
    if not terms:
        raise UserError("I couldn't find any words in that. Separate words or phrases with commas.")
    if any(len(t.text) > MAX_TERM_LENGTH for t in terms):
        raise UserError(f"Words can be at most {MAX_TERM_LENGTH} characters.")
    unique: dict[str, Term] = {}
    for t in terms:
        unique.setdefault(t.key, t)
    return list(unique.values())


def parse_pause(text: str, resume: str = "/cia-admin resume") -> float | None:
    """Seconds from "30m", "1h30m", "2d 12h" and the like (units s, m, h, d, w), or None for
    "forever". Case and spaces are ignored. Spec 6.1."""
    text = text.strip().lower()
    if text == "forever":
        return None
    parts = re.findall(r"(\d+)([smhdw])", text)
    if not parts or re.sub(r"\d+[smhdw]| ", "", text):
        raise UserError(
            f"I couldn't read “{discord.utils.escape_markdown(text)}” as a duration. "
            "Use something like `30m`, `2h`, `1d12h`, `2w`, or `forever`."
        )
    seconds = sum(int(n) * PAUSE_UNITS[unit] for n, unit in parts)
    if seconds > MAX_PAUSE:
        raise UserError("That's longer than 100 years. Use `forever` instead.")
    if seconds <= 0:
        raise UserError(f"A pause has to be longer than zero. To end a pause, use `{resume}`.")
    return float(seconds)


def parse_cooldown(text: str) -> int:
    """Seconds from "off", "0", or a duration as for pauses, at most 7 days (spec 6.2)."""
    text = text.strip().lower()
    if text in ("off", "0"):
        return 0
    parts = re.findall(r"(\d+)([smhdw])", text)
    if not parts or re.sub(r"\d+[smhdw]| ", "", text):
        raise UserError(
            f"I couldn't read “{discord.utils.escape_markdown(text)}” as a cooldown. "
            "Use something like `30m`, `2h`, `1d`, or `off`."
        )
    seconds = sum(int(n) * PAUSE_UNITS[unit] for n, unit in parts)
    if seconds > MAX_COOLDOWN:
        raise UserError("A cooldown can be at most 7 days (`1w`).")
    return seconds


def show_duration(seconds: int) -> str:
    """Like "1h30m": the units parse_pause and parse_cooldown read."""
    parts = []
    for unit, size in sorted(PAUSE_UNITS.items(), key=lambda u: -u[1]):
        if seconds >= size:
            parts.append(f"{seconds // size}{unit}")
            seconds %= size
    return "".join(parts) or "0s"


def describe_sticker_rate(s: GuildSettings) -> str:
    """How often the tracking sticker goes out, like "50% of the time, at most every 1h per person"."""
    how = "every time" if s.tracking_sticker_chance == 100 else f"{s.tracking_sticker_chance}% of the time"
    if s.tracking_sticker_cooldown:
        how += f", at most every {show_duration(s.tracking_sticker_cooldown)} per person"
    return how


def parse_topic(text: str) -> list[str]:
    """Topic examples from a comma-separated list: trimmed, inner whitespace collapsed, repeats and
    empty entries dropped."""
    examples = list(dict.fromkeys(" ".join(e.split()) for e in text.split(",")))
    examples = [e for e in examples if e]
    if not examples:
        raise UserError("I couldn't find any examples in that. Separate them with commas, like `cat, dog, vet`.")
    if len(examples) > MAX_TOPIC_EXAMPLES:
        raise UserError(f"A topic can have at most {MAX_TOPIC_EXAMPLES} examples.")
    if any(len(e) > MAX_TERM_LENGTH for e in examples):
        raise UserError(f"Topic examples can be at most {MAX_TERM_LENGTH} characters.")
    return examples


def describe_topic(t: Tally) -> str:
    return f"topic {', '.join(t.topic)} (from {t.topic_threshold}%)"


SUBSTRING = "(substring)"
# Discord's limit on a form field's text.
MAX_FIELD_LENGTH = 4000


def show_words(terms: list[Term]) -> str:
    """A tally's words as the edit form shows them: "js (substring), dotnet", like tally list."""
    return ", ".join(map(str, terms))


def parse_words(text: str) -> list[Term]:
    """The edit form's words: comma-separated, a word ending in "(substring)" matches anywhere.
    Empty is no words. Repeats keep the first."""
    terms = []
    for part in re.split(r"[,\n]", text):
        part = part.strip()
        mode: MatchMode = "word"
        if part.lower().endswith(SUBSTRING):
            part, mode = part[: -len(SUBSTRING)], "substring"
        if term := Term.parse(part, mode):
            terms.append(term)
    if any(len(t.text) > MAX_TERM_LENGTH for t in terms):
        raise UserError(f"Words can be at most {MAX_TERM_LENGTH} characters.")
    unique: dict[str, Term] = {}
    for t in terms:
        unique.setdefault(t.key, t)
    return list(unique.values())


@dataclass(frozen=True)
class TallyFields:
    """The fields of /cia-admin tally edit's form: text, and whether messages with links are skipped."""

    words: str
    reaction: str
    header: str
    cooldown: str
    skip_urls: bool

    @classmethod
    def of(cls, t: Tally) -> TallyFields:
        return cls(
            words=show_words(t.terms),
            reaction=t.reaction,
            header=t.header,
            cooldown=show_duration(t.cooldown_s) if t.cooldown_s else "",
            skip_urls=t.skip_links,
        )


@dataclass(frozen=True)
class TopicFields:
    """The fields of /cia-admin tally edit-topic's form, as text."""

    examples: str
    threshold: str

    @classmethod
    def of(cls, t: Tally) -> TopicFields:
        return cls(examples=", ".join(t.topic), threshold=str(t.topic_threshold))


def parse_threshold(text: str) -> int:
    """A topic threshold: a whole percent from 1 to 100, with or without the %."""
    text = text.strip().removesuffix("%").strip()
    if not text.isdigit() or not 1 <= int(text) <= 100:
        raise UserError("The threshold must be a whole percent from 1 to 100, like `40`.")
    return int(text)


def describe_items(what: str, before: list[str], after: list[str]) -> str | None:
    """Like "Words: added node; removed nodejs", or None when nothing changed."""
    if before == after:
        return None
    added = [item for item in after if item not in before]
    removed = [item for item in before if item not in after]
    parts = [f"{how} {', '.join(items)}" for how, items in (("added", added), ("removed", removed)) if items]
    return f"{what}: {'; '.join(parts) if parts else 'same ones, new order'}"


def edit_tally(t: Tally, shown: TallyFields, sent: TallyFields) -> list[str]:
    """Applies the fields a mod changed in the edit form (sent differs from shown) to t, the tally
    as it is now, so a field left alone doesn't undo another mod's change. Returns each change in
    plain words; raises UserError for one that can't be read."""
    changes = []
    if sent.words.strip() != shown.words.strip():
        words = parse_words(sent.words)
        if len(words) > MAX_TALLY_WORDS:
            raise UserError(f"A tally can have at most {MAX_TALLY_WORDS} words.")
        line = describe_items("Words", list(map(str, t.terms)), list(map(str, words)))
        t.terms = words
        if line:
            changes.append(line)
    if sent.reaction.strip() != shown.reaction.strip():
        reaction = check_reaction(sent.reaction)
        if reaction != t.reaction:
            changes.append(f"Reaction: {show_reaction(t.reaction)} → {show_reaction(reaction)}")
            t.reaction = reaction
    if sent.header.strip() != shown.header.strip():
        header = sent.header.strip()
        if len(header) > MAX_HEADER_LENGTH:
            raise UserError(f"The header can be at most {MAX_HEADER_LENGTH} characters.")
        if header != t.header:
            changes.append(f"Header: {show_value(t.header or 'none')} → {show_value(header or 'none')}")
            t.header = header
    if sent.cooldown.strip() != shown.cooldown.strip():
        seconds = parse_cooldown(sent.cooldown) if sent.cooldown.strip() else 0
        if seconds != t.cooldown_s:
            was = show_duration(t.cooldown_s) if t.cooldown_s else "off"
            changes.append(f"Cooldown: {was} → {show_duration(seconds) if seconds else 'off'}")
            t.cooldown_s = seconds
    if sent.skip_urls != shown.skip_urls and sent.skip_urls != t.skip_links:
        how = {False: "count", True: "don't count"}
        changes.append(f"Messages with links: {how[t.skip_links]} → {how[sent.skip_urls]}")
        t.skip_links = sent.skip_urls
    if not t.terms and not t.topic:
        raise UserError("A tally needs words or a topic. Nothing was changed.")
    return changes


def edit_topic(t: Tally, shown: TopicFields, sent: TopicFields) -> list[str]:
    """Like edit_tally, for the topic form: applies the examples or threshold a mod changed to t."""
    changes = []
    examples_changed = sent.examples.strip() != shown.examples.strip()
    if examples_changed:
        topic = parse_topic(sent.examples) if sent.examples.strip() else []
        if line := describe_items("Topic", t.topic, topic):
            changes.append(line)
        t.topic = topic
    if sent.threshold.strip() != shown.threshold.strip():
        threshold = parse_threshold(sent.threshold)
        if threshold != t.topic_threshold:
            if not t.topic and not examples_changed:
                raise UserError(f"`{t.name}` has no topic yet: add examples too. Nothing was changed.")
            changes.append(f"Threshold: {t.topic_threshold}% → {threshold}%")
            t.topic_threshold = threshold
    if not t.terms and not t.topic:
        raise UserError(f"`{t.name}` has no words, so it can't lose its topic. Nothing was changed.")
    return changes


def check_reaction(reaction: str) -> str:
    """A reaction as stored (spec 5.5). A plain word like `bad` is taken as its letter emoji, since
    those are awkward to type."""
    reaction = reaction.strip()
    if reaction.isascii() and reaction.isalpha():
        reaction = spell(reaction)
    try:
        parse_reaction(reaction)
    except ValueError as e:
        raise UserError(f"{str(e).capitalize()}.") from e
    return reaction


def parse_interest_examples(text: str) -> list[str]:
    """A server interest's examples (spec 6.1): comma-separated, trimmed, inner whitespace collapsed,
    repeats and empty entries dropped."""
    examples = [e for e in dict.fromkeys(" ".join(e.split()) for e in text.split(",")) if e]
    if not examples:
        raise UserError("I couldn't find any examples in that. Separate them with commas, like `hyrule, link, ganon`.")
    if len(examples) > MAX_INTEREST_EXAMPLES:
        raise UserError(f"An interest can have at most {MAX_INTEREST_EXAMPLES} examples.")
    if any(len(e) > MAX_EXAMPLE_LENGTH for e in examples):
        raise UserError(f"Examples can be at most {MAX_EXAMPLE_LENGTH} characters.")
    return examples


def describe_dossier_channels(channels: set[int]) -> str:
    if not channels:
        return "Dossiers record in every channel."
    return f"Dossiers record only in {', '.join(f'<#{c}>' for c in sorted(channels))}."


def tally_name(name: str) -> str:
    name = name.strip().lower()
    if not TALLY_NAME.fullmatch(name):
        raise UserError(f"Tally names are 1 to {TALLY_NAME_LENGTH} letters, digits, - or _.")
    return name


# Display helpers


def pct(fraction: float) -> str:
    return f"{fraction * 100:g}%"


def bypass_text(prefix: str) -> str:
    return f"`{prefix}`" if prefix else "off"


def describe_state(s: GuildSettings) -> str:
    """off, paused until resumed, paused until <time>, or watching. Off wins over paused."""
    if not s.enabled:
        return "off"
    if s.paused_until >= FOREVER:
        return "paused until resumed"
    if s.is_paused():
        return f"paused until <t:{int(s.paused_until)}:f>"
    return "watching"


def describe_change(old: Rule, new: Rule) -> str:
    """What changed in a site's embed fix, mentioning the query and uploads only if one changed."""
    if (old.keep_query, old.upload) == (new.keep_query, new.upload):
        return "no change" if old.host == new.host else f"{old.host} → {new.host}"
    return f"{old.fixer} → {new.fixer}"


def describe_channels(s: GuildSettings) -> str:
    listed = ", ".join(f"<#{c}>" for c in sorted(s.channels))
    if s.channel_mode == "allow":
        return f"only in {listed}"
    if s.channel_mode == "deny":
        return f"everywhere except {listed}"
    return "everywhere"


def describe_scope(s: GuildSettings) -> str:
    """Where the bot works, as a sentence."""
    where = describe_channels(s)
    if s.channels_cover == "everything":
        return f"Working {where}: the channel list covers everything the bot does."
    if s.channel_mode == "all":
        return "Working everywhere."
    return f"Redacting {where}. Tallies, embed fixes and reactions work everywhere."


# How a dossier says why it can't show interests, by the topic model's state.
DOSSIER_TOPICS = {"off": "off", "loading": "still loading", "failed": "not available"}

TOPIC_STATES = {
    "off": "off (CIABOT_TOPIC_MODEL is off)",
    "loading": "loading",
    "ready": "ready",
    "failed": "not available (not installed, or it failed to load; see the logs)",
}


def describe_random_pick(s: GuildSettings) -> str:
    if s.random_mode == "keywords":
        return f"then its key word goes, and each next most important one with {pct(s.random_word_chance)}."
    return f"then each word with {pct(s.random_word_chance)}."


def describe_dossier_model(s: GuildSettings, assessor: Assessor | None) -> str:
    if not s.dossier_model:
        return ""
    if assessor is None:
        return f" · assessments by the template (`{s.dossier_model}` is picked, but OpenRouter isn't set up)"
    return f" · assessments by `{s.dossier_model}`"


def on_off(value: bool) -> str:
    return "on" if value else "off"


def sticker_status(s: GuildSettings) -> str:
    if s.tracking_sticker is None:
        return "off"
    return (
        "on"
        if s.tracking_sticker_chance == 100 and not s.tracking_sticker_cooldown
        else f"on ({describe_sticker_rate(s)})"
    )


@dataclass
class BulkAdd:
    """What /cia-admin words add-bulk did with each entry of its list."""

    added: list[Term] = field(default_factory=list)
    listed: int = 0
    repeated: int = 0
    too_long: int = 0
    cut: int = 0


def bulk_entries(text: str, mode: str = "word") -> list[Term]:
    """The words of a comma-separated list, each read like a single word; empty entries dropped.
    Newlines separate too, for lists pasted one per line."""
    return [t for t in (Term.parse(part, mode) for part in re.split(r"[,\n]", text)) if t]


def bulk_add(triggers: list[Term], entries: list[Term]) -> BulkAdd:
    """Adds entries to triggers in order, skipping words already listed, repeats within the list and
    words over the length limit, and cutting off whole words once the list is full (#103)."""
    result = BulkAdd()
    known = {t.key for t in triggers}
    seen: set[str] = set()
    for term in entries:
        if len(term.text) > MAX_TERM_LENGTH:
            result.too_long += 1
        elif term.key in seen:
            result.repeated += 1
        elif term.key in known:
            result.listed += 1
        elif len(triggers) >= MAX_TERMS:
            result.cut += 1
        else:
            triggers.append(term)
            result.added.append(term)
        seen.add(term.key)
    return result


def plural(n: int, word: str) -> str:
    return f"{n} {word}{'' if n == 1 else 's'}"


def describe_bulk_add(result: BulkAdd, mode: str, total: int) -> str:
    how = "whole word" if mode == "word" else "substring"
    added = plural(len(result.added), "trigger word") if result.added else "no trigger words"
    lines = [f"Added {added} ({how}). Trigger words: {total} of {MAX_TERMS}."]
    if result.added:
        lines.append(f"Last word added: **{discord.utils.escape_markdown(result.added[-1].text)}**.")
    if result.cut:
        lines.append(f"{result.cut} cut off: the limit is {MAX_TERMS} trigger words.")
    skipped = [
        f"{n} {what}"
        for n, what in (
            (result.listed, "already listed"),
            (result.repeated, "listed twice"),
            (result.too_long, f"over {MAX_TERM_LENGTH} characters"),
        )
        if n
    ]
    if skipped:
        lines.append(f"Skipped {', '.join(skipped)}.")
    return "\n".join(lines)


def show_value(value: Any) -> str:
    if isinstance(value, bool):
        return "true" if value else "false"
    return f"`{value}`" if isinstance(value, str) else str(value)


def describe_list_change(what: str, before: list, after: list) -> str | None:
    if before == after:
        return None
    added = sum(item not in before for item in after)
    removed = sum(item not in after for item in before)
    if not added and not removed:
        return f"{what}: same ones, new order"
    parts = [f"{n} {how}" for n, how in ((added, "added"), (removed, "removed")) if n]
    return f"{what}: {len(before)} → {len(after)} ({', '.join(parts)})"


def describe_import(old: GuildSettings, old_tallies: list[Tally], loaded: Loaded) -> list[str]:
    """Each change an import makes, in plain words, in the file's order."""
    before = as_data(old, old_tallies)
    after = as_data(loaded.settings, old_tallies if loaded.tallies is None else loaded.tallies)
    lines: list[str | None] = []
    for key, value in after.items():
        was = before[key]
        # The channel list gets one line below, for its mode and channels together.
        if was == value or key in ("format", "channel_mode", "channels"):
            continue
        if key == "words":
            terms = [(mode, t.lower()) for mode, texts in was.items() for t in texts]
            new_terms = [(mode, t.lower()) for mode, texts in value.items() for t in texts]
            lines.append(describe_list_change("Trigger words", terms, new_terms) or "Trigger words: new spelling")
        elif key == "styles":
            lines.append(describe_list_change("Styles", was, value))
        elif key == "embed_fixes":
            old_rules = {r.site: r for r in old.embed_fixes}
            new_rules = {r.site: r for r in loaded.settings.embed_fixes}
            for site, rule in new_rules.items():
                if site not in old_rules:
                    lines.append(f"New embed fix: {rule}")
                elif old_rules[site] != rule:
                    lines.append(f"Embed fix for {site}: {describe_change(old_rules[site], rule)}")
            lines += [f"No more embed fix for {site}" for site in old_rules if site not in new_rules]
            if list(old_rules) != list(new_rules) and old_rules.keys() == new_rules.keys():
                lines.append("Embed fixes: new order")
        elif key == "reactions":
            lines.append(describe_list_change("Reactions to people", was, value))
        elif key == "exclusions":
            lines.append(describe_list_change("Users and roles left out", was, value))
        elif key == "dossier_examples":
            lines.append(describe_list_change("Interests' examples", was, value))
        elif key == "dossier_reactions":
            lines.append(describe_list_change("Interests' reactions", was, value))
        elif key == "dossier_channels":
            lines.append(describe_list_change("Channels dossiers record in", was, value))
        elif key == "tallies":
            old_by_name = {t.name: t for t in old_tallies}
            new_names = {t.name for t in loaded.tallies or []}
            for t in loaded.tallies or []:
                if t.name not in old_by_name:
                    lines.append(f"New tally **{t.name}**")
                elif old_by_name[t.name] != t:
                    lines.append(f"Changed tally **{t.name}** (its counts stay)")
            lines += [f"Deleted tally **{name}**, with its counts" for name in old_by_name if name not in new_names]
        else:
            lines.append(f"`{key}`: {show_value(was)} → {show_value(value)}")
    if (old.channel_mode, old.channels) != (loaded.settings.channel_mode, loaded.settings.channels):
        lines.append(f"Channel list: {describe_channels(old)} → {describe_channels(loaded.settings)}")
    return [line for line in lines if line]


class ImportView(discord.ui.View):
    """The Import and Cancel buttons under an import's preview. apply does the import and returns
    the reply; it runs against the settings as they are when Import is pressed."""

    def __init__(self, apply: Callable[[], str], preview: discord.Interaction):
        super().__init__(timeout=IMPORT_TIMEOUT)
        self.apply = apply
        self.preview = preview

    @discord.ui.button(label="Import", style=discord.ButtonStyle.danger)
    async def confirm(self, interaction: discord.Interaction, button: discord.ui.Button) -> None:
        self.stop()
        try:
            text = self.apply()
        except UserError as e:
            text = str(e)
        await interaction.response.edit_message(content=text, view=None)

    @discord.ui.button(label="Cancel", style=discord.ButtonStyle.secondary)
    async def cancel(self, interaction: discord.Interaction, button: discord.ui.Button) -> None:
        self.stop()
        await interaction.response.edit_message(content="Not imported. Nothing changed.", view=None)

    async def on_timeout(self) -> None:
        with contextlib.suppress(discord.HTTPException):
            await self.preview.edit_original_response(
                content=f"Not imported: nobody pressed Import within {IMPORT_TIMEOUT // 60} minutes.", view=None
            )


def fit(lines: list[str], limit: int) -> list[str]:
    """As many lines as fit in limit characters, with a note for the rest."""
    kept, size = [], 0
    for i, line in enumerate(lines):
        if size + len(line) + 1 > limit - 40:
            return [*kept, f"…and {len(lines) - i} more."]
        kept.append(line)
        size += len(line) + 1
    return kept


def describe_features(features: frozenset[str] | set[str]) -> str:
    if set(features) >= set(FEATURES):
        return "everything"
    names = [f for f in FEATURES if f in features]
    return names[0] if len(names) == 1 else f"{', '.join(names[:-1])} and {names[-1]}"


def mention(e: Exclusion) -> str:
    return f"<@&{e.id}>" if e.kind == "role" else f"<@{e.id}>"


def describe_exclusions(s: GuildSettings) -> str | None:
    users = sum(e.kind == "user" for e in s.exclusions)
    roles = len(s.exclusions) - users
    parts = [plural(n, what) for n, what in ((users, "user"), (roles, "role")) if n]
    return f"Left out of some features: {' and '.join(parts)}." if parts else None


def choices(names: Iterable[str], current: str = "") -> list[app_commands.Choice[str]]:
    """Autocomplete choices: the names containing current, in any case. Discord takes at most 25."""
    found = [n for n in names if current.lower() in n.lower()]
    return [app_commands.Choice(name=n, value=n) for n in found[:25]]


async def reply(interaction: discord.Interaction, text: str, *, public: bool = False, filename: str = "") -> None:
    """Sends text, or, when it doesn't fit in one message, its first line with the rest attached
    as a text file (spec 6.1)."""
    mentions = discord.AllowedMentions.none()
    # After a defer, the answer goes out as a follow-up.
    send = interaction.followup.send if interaction.response.is_done() else interaction.response.send_message
    if len(text) > MAX_MESSAGE_LENGTH:
        first = text.partition("\n")[0][: MAX_MESSAGE_LENGTH - 40]
        file = discord.File(io.BytesIO(text.encode()), filename=filename or "list.txt")
        await send(f"{first}\n(The full list is attached.)", file=file, ephemeral=not public, allowed_mentions=mentions)
    else:
        await send(text, ephemeral=not public, allowed_mentions=mentions)


class _Form(discord.ui.Modal):
    """A form whose submit gets what was shown and what was sent, and returns the reply."""

    shown: Any

    def __init__(self, title: str, submit: Callable[..., Awaitable[str]]):
        super().__init__(title=title[:45])
        self.submit = submit

    def add_field(self, text: str, description: str, field_: discord.ui.Item) -> None:
        self.add_item(discord.ui.Label(text=text, description=description, component=field_))

    def sent(self) -> tuple:
        raise NotImplementedError

    async def on_submit(self, interaction: discord.Interaction) -> None:
        try:
            text = await self.submit(self.shown, *self.sent())
        except UserError as e:
            text = str(e)
        await reply(interaction, text)

    async def on_error(self, interaction: discord.Interaction, error: Exception) -> None:
        logger.error("A tally form failed", exc_info=error)
        text = "Something went wrong; nothing was changed. The details are in the bot's logs."
        if not interaction.response.is_done():
            await interaction.response.send_message(text, ephemeral=True)


class TallyForm(_Form):
    """The form of /cia-admin tally edit, prefilled with the tally's settings but its topic."""

    def __init__(self, t: Tally, submit: Callable[[TallyFields, TallyFields], Awaitable[str]]):
        super().__init__(f"Edit the {t.name} tally", submit)
        self.shown = TallyFields.of(t)
        self.words = discord.ui.TextInput(
            style=discord.TextStyle.paragraph,
            default=self.shown.words,
            placeholder="js (substring), dotnet",
            required=False,
            max_length=MAX_FIELD_LENGTH,
        )
        self.reaction = discord.ui.TextInput(default=self.shown.reaction, placeholder="🐍", max_length=100)
        self.header = discord.ui.TextInput(default=self.shown.header, required=False, max_length=MAX_HEADER_LENGTH)
        self.cooldown = discord.ui.TextInput(
            default=self.shown.cooldown, placeholder="off", required=False, max_length=30
        )
        self.links = discord.ui.Select(
            options=[
                discord.SelectOption(label="Count them", value="count", default=not t.skip_links),
                discord.SelectOption(
                    label="Don't count them",
                    value="skip",
                    description="So a link to a .js file isn't js",
                    default=t.skip_links,
                ),
            ]
        )
        self.add_field(
            "Words", "Separated by commas. Add (substring) after one to match it inside other words.", self.words
        )
        self.add_field(
            "Reaction", "An emoji, a custom emoji, or a short word spelled in letters, like bad", self.reaction
        )
        self.add_field("Leaderboard header", "Shown above the leaderboard. Empty: none", self.header)
        self.add_field(
            "Cooldown",
            "Counts each person at most once per this long, like 30m or 1d (at most 1w). Empty: none",
            self.cooldown,
        )
        self.add_field("Messages with links", "Whether a message with a link counts for this tally", self.links)

    def sent(self) -> tuple[TallyFields]:
        skip = self.links.values[0] == "skip" if self.links.values else self.shown.skip_urls
        return (TallyFields(self.words.value, self.reaction.value, self.header.value, self.cooldown.value, skip),)


class TopicForm(_Form):
    """The form of /cia-admin tally edit-topic: the examples and threshold, and a message to try."""

    def __init__(self, t: Tally, submit: Callable[[TopicFields, TopicFields, str], Awaitable[str]]):
        super().__init__(f"Edit the {t.name} topic", submit)
        self.shown = TopicFields.of(t)
        self.examples = discord.ui.TextInput(
            style=discord.TextStyle.paragraph,
            default=self.shown.examples,
            placeholder="cat, dog, vet",
            required=False,
            max_length=MAX_FIELD_LENGTH,
        )
        self.threshold = discord.ui.TextInput(default=self.shown.threshold, placeholder="35", max_length=4)
        self.sample = discord.ui.TextInput(
            style=discord.TextStyle.paragraph,
            placeholder="my kitten keeps biting me",
            required=False,
            max_length=2000,
        )
        self.add_field(
            "Examples", "Words or phrases the topic is about, separated by commas. Empty: no topic", self.examples
        )
        self.add_field("Threshold (%)", "How close to an example a message must be to count, 1 to 100", self.threshold)
        self.add_field("Try a message", "Optional: the reply shows how it scores with these settings", self.sample)

    def sent(self) -> tuple[TopicFields, str]:
        return TopicFields(self.examples.value, self.threshold.value), self.sample.value


IMPORT_MENU = "Import emojis and stickers"


async def import_expressions(interaction: discord.Interaction, message: discord.Message, name: str | None) -> None:
    """Imports message's custom emojis and stickers into the server (spec 6.3): at once when
    there's one, else after the mod picks them."""
    guild = interaction.guild
    if guild is None:
        raise UserError("This command requires a server.")
    if not expressions.can_import(guild):
        raise UserError("I need the **Create Expressions** permission to add emojis and stickers. Nothing was added.")
    found = expressions.message_offer(message, guild)
    if not found.items:
        if found.already:
            raise UserError("Everything that message has is already in this server.")
        raise UserError("That message has no custom emojis or stickers.")
    if name is not None:
        if len(found.items) > 1:
            raise UserError(
                f"`name:` works only for a message with one emoji or sticker to import; that one has "
                f"{len(found.items)}. Leave it out to pick which to import."
            )
        kind = found.items[0].kind
        name = expressions.typed_name(kind, name)
        if name is None:
            raise UserError(
                "An emoji's name is 2 to 32 letters, digits and underscores."
                if kind == "emoji"
                else "A sticker's name is 2 to 30 characters."
            )
    reason = f"Imported by {interaction.user} ({interaction.user.id})"

    async def run(items: list[expressions.Item]) -> str:
        names = expressions.names_for(items, guild, name)
        lines = await expressions.add_all(interaction.client, guild, items, names, reason)
        logger.info("%s imported %d emojis and stickers into server %s", interaction.user, len(items), guild.id)
        return "\n".join(fit(lines, MAX_MESSAGE_LENGTH))

    notes = expressions.notes(found)
    mentions = discord.AllowedMentions.none()
    if len(found.items) == 1:
        await interaction.response.defer(ephemeral=True, thinking=True)
        text = "\n".join([await run(found.items), *notes])
        await interaction.followup.send(text, ephemeral=True, allowed_mentions=mentions)
        return
    listed = [f"- {item.label()}" for item in found.items]
    lines = [f"That message has {len(found.items)} to import:", *listed, *notes, "Pick which, then press Import."]
    text = "\n".join(fit(lines, MAX_MESSAGE_LENGTH))
    view = expressions.PickView(found, run, interaction)
    await interaction.response.send_message(text, view=view, ephemeral=True, allowed_mentions=mentions)


async def linked_message(interaction: discord.Interaction, link: str) -> discord.Message:
    """The message a link names, when it's in this server and the mod can read it (spec 6.3)."""
    ids = expressions.read_link(link)
    if ids is None:
        raise UserError("That isn't a message link. Copy one from the message's menu: **Copy Message Link**.")
    server, channel_id, message_id = ids
    not_found = UserError("I can't find that message in this server.")
    guild = interaction.guild
    if guild is None or server != guild.id:
        raise not_found
    channel = guild.get_channel_or_thread(channel_id)
    try:
        if channel is None:
            channel = await guild.fetch_channel(channel_id)
    except (discord.NotFound, discord.Forbidden, discord.InvalidData):
        raise not_found from None
    if not isinstance(channel, discord.abc.Messageable) or not isinstance(interaction.user, discord.Member):
        raise not_found
    perms = channel.permissions_for(interaction.user)
    if not (perms.view_channel and perms.read_message_history):
        raise not_found
    try:
        return await channel.fetch_message(message_id)
    except discord.NotFound:
        raise not_found from None
    except discord.Forbidden:
        raise UserError(f"I can't read the messages in {channel.mention}.") from None


def register_commands(
    tree: app_commands.CommandTree,
    store: Store,
    config: Config,
    topics: Callable[[], tuple[Topics | None, str]] = lambda: (None, "off"),
    assessor: Assessor | None = None,
    sync: Callable[[], Sync | None] = lambda: None,
) -> None:
    """topics gives the topic model, if loaded, and its state: off, loading, ready or failed.
    assessor writes dossier assessments with OpenRouter, when the operator set it up."""
    # The bot's own commands are /<name> and /<name>-admin (spec 2.1, CIABOT_COMMAND_NAME).
    user_name = config.command_name
    admin_name = f"{user_name}-admin"

    def guild_id(interaction: discord.Interaction) -> int:
        if interaction.guild_id is None:
            raise UserError("This command requires a server.")
        return interaction.guild_id

    def update(interaction: discord.Interaction, change: Callable[[GuildSettings], _Result]) -> _Result:
        """Applies change to the latest saved settings. Nothing is saved if it raises or if the
        result breaks a rule. Returns what change returned."""
        result: list[_Result] = []

        def apply(s: GuildSettings) -> None:
            result.append(change(s))

        try:
            store.update_guild(guild_id(interaction), apply)
        except ValidationError as e:
            raise UserError(f"Not saved: {e}.") from e
        logger.info(
            "%s (%s) changed the settings of server %s", interaction.user, interaction.user.id, interaction.guild_id
        )
        return result[0]

    def get_tally(interaction: discord.Interaction, name: str) -> Tally:
        tally = store.tally(guild_id(interaction), tally_name(name))
        if tally is None:
            raise UserError(f"There's no tally called `{name}`. `/{admin_name} tally list` shows them all.")
        return tally

    def save_tally(tally: Tally, *, new: bool = False) -> None:
        try:
            store.save_tally(tally, new=new)
        except ValidationError as e:
            raise UserError(f"Not saved: {e}.") from e

    async def tally_names(interaction: discord.Interaction, current: str) -> list[app_commands.Choice[str]]:
        return choices((t.name for t in store.tallies(guild_id(interaction))), current)

    async def style_names(interaction: discord.Interaction, current: str) -> list[app_commands.Choice[str]]:
        return choices(store.guild(guild_id(interaction)).styles, current)

    async def word_names(interaction: discord.Interaction, current: str) -> list[app_commands.Choice[str]]:
        return choices((t.text for t in store.guild(guild_id(interaction)).triggers), current)

    async def leaderboard_rows(interaction: discord.Interaction, t: Tally) -> list[tuple[int, int]]:
        """The top of a tally, leaving out people excluded from tallies. Their counts are kept, so
        they're back once the exclusion goes. A role's members are looked up only when a role is
        excluded, among the next few places."""
        s = store.guild(t.guild_id)
        users = {e.id for e in s.exclusions if e.kind == "user" and "tallies" in e.features}
        roles = {e.id for e in s.exclusions if e.kind == "role" and "tallies" in e.features}
        extra = len(users) + (LEADERBOARD_ROLE_CHECKS if roles else 0)
        rows = store.leaderboard(t.guild_id, t.name, LEADERBOARD_SIZE + extra)
        if roles:
            await interaction.response.defer(thinking=True)
        shown = []
        for user_id, count in rows:
            if user_id in users or (roles and await has_role(interaction.guild, user_id, roles)):
                continue
            shown.append((user_id, count))
            if len(shown) == LEADERBOARD_SIZE:
                break
        return shown

    async def has_role(guild: discord.Guild | None, user_id: int, roles: set[int]) -> bool:
        if guild is None:
            return False
        member = guild.get_member(user_id)
        if member is None:
            try:
                member = await guild.fetch_member(user_id)
            except discord.NotFound:
                return False  # not in the server any more: no roles
            except discord.HTTPException:
                logger.warning("Couldn't look up member %s of server %s for a leaderboard", user_id, guild.id)
                return False
        return any(role.id in roles for role in member.roles)

    @tree.error
    async def on_error(interaction: discord.Interaction, error: app_commands.AppCommandError) -> None:
        original = getattr(error, "original", error)
        if isinstance(original, UserError):
            text = str(original)
        else:
            logger.error(
                "Command %s failed", interaction.command and interaction.command.qualified_name, exc_info=original
            )
            text = "Something went wrong; nothing was changed. The details are in the bot's logs."
        mentions = discord.AllowedMentions.none()
        try:
            if interaction.response.is_done():
                await interaction.followup.send(text, ephemeral=True, allowed_mentions=mentions)
            else:
                await interaction.response.send_message(text, ephemeral=True, allowed_mentions=mentions)
        except discord.NotFound:
            # The interaction expired (Discord waits 3 seconds for a first answer): nobody to tell.
            logger.warning(
                "Couldn't answer /%s: the interaction had expired",
                interaction.command and interaction.command.qualified_name,
            )

    # /cia: for anyone

    cia = app_commands.Group(name=user_name, description="Agency business", guild_only=True)

    @cia.command(name="status", description="Shows what the agency is up to in this server")
    async def status(interaction: discord.Interaction):
        s = store.guild(guild_id(interaction))
        lines = [
            f"The agency is **{describe_state(s)}**.",
            f"Trigger words are redacted with {pct(s.base_chance)} for the first, "
            f"+{pct(s.escalation)} for each next one, up to {pct(s.max_chance)}.",
            f"Other messages are picked {pct(s.random_chance)} of the time; " + describe_random_pick(s),
            f"Trigger words: {len(s.triggers)} · Styles: {len(s.styles)} · "
            f"Bypass prefix: {bypass_text(s.bypass_prefix)}",
            f"Tallies: {len(store.tallies(s.guild_id))}, {on_off(s.tallies_enabled)} · "
            f"Embed fixes: {len(s.embed_fixes)} sites, {on_off(s.embeds_enabled)}, by {s.embeds_mode}, "
            f"tracking sticker {sticker_status(s)} · "
            f"Reactions: {len(s.reactions)}, {on_off(s.reactions_enabled)}",
            describe_scope(s),
            f"Dossiers: {on_off(s.dossiers_enabled)}, {len(store.agents(s.guild_id))} enlisted"
            + describe_dossier_model(s, assessor),
        ]
        if excluded := describe_exclusions(s):
            lines.append(excluded)
        state = topics()[1]
        if state != "off" or s.random_mode == "keywords":
            lines.append(f"Topic model: {TOPIC_STATES[state]}.")
        if not config.is_production:
            lines.append(f"Test instance: only acting in <#{config.debug_channel_id}>.")
        elif config.debug_channel_id:
            lines.append(f"Leaving <#{config.debug_channel_id}> to the test instance.")
        await reply(interaction, "\n".join(lines))

    @cia.command(name="help", description="Shows how to use the bot")
    async def help_command(interaction: discord.Interaction):
        prefix = store.guild(guild_id(interaction)).bypass_prefix
        lines = []
        if prefix:
            lines += [
                f"Start a message with `{prefix}` and the bot leaves it alone: no redaction, tallies, "
                "embed fixes or reactions.",
                f"Example: `{prefix}help I'm being chased by a paramilitary group`",
                "",
            ]
        lines.append(
            f"Everyone can use `/{user_name}`. `/{admin_name}` needs the Manage Messages permission; "
            "server admins can change who gets it in Server Settings → Integrations."
        )
        for command in sorted(tree.walk_commands(), key=lambda c: c.qualified_name):
            if isinstance(command, app_commands.Command):
                lines.append(f"`/{command.qualified_name}`: {command.description}")
        await reply(interaction, "\n".join(lines), filename="help.txt")

    @cia.command(name="leaderboard", description="Shows the top 10 for a tally")
    @app_commands.autocomplete(tally=tally_names)
    async def leaderboard(interaction: discord.Interaction, tally: str):
        t = get_tally(interaction, tally)
        rows = await leaderboard_rows(interaction, t)
        lines = [t.header or f"**{t.name}** leaderboard"]
        lines += [f"{i}. <@{user_id}>: {count}" for i, (user_id, count) in enumerate(rows, start=1)]
        if not rows:
            lines.append("Nobody yet.")
        await reply(interaction, "\n".join(lines), public=True)

    dossier = app_commands.Group(
        name="dossier", description="Your file at the agency, if you enlist (opt-in)", parent=cia
    )

    def dossiers_on(interaction: discord.Interaction) -> GuildSettings:
        s = store.guild(guild_id(interaction))
        if not s.dossiers_enabled:
            raise UserError(f"Dossiers are off in this server. Mods can switch them on with `/{admin_name} set`.")
        return s

    def left_out(s: GuildSettings, who: discord.Member | discord.User) -> bool:
        roles = [r.id for r in getattr(who, "roles", ())]
        return "dossiers" in s.excluded_from(who.id, roles)

    @dossier.command(name="enlist", description="Lets the agency keep a file on you in this server (opt-in)")
    async def dossier_enlist(interaction: discord.Interaction):
        s = dossiers_on(interaction)
        if left_out(s, interaction.user):
            raise UserError("The mods have left you out of dossiers in this server.")
        if not store.enlist(s.guild_id, interaction.user.id):
            raise UserError(
                f"You're already enlisted. `/{user_name} dossier view` shows your file; "
                f"`/{user_name} dossier forget` deletes it."
            )
        logger.info("%s enlisted for a dossier in server %s", interaction.user.id, s.guild_id)
        await reply(
            interaction,
            "You're enlisted. From now on the agency keeps a file on you in this server: for each day, how "
            "many messages you sent, at what hours, in which channels, who you replied to, how many got "
            "redacted, and which interest each message was closest to. No message text is kept, and days "
            f"older than {WINDOW_DAYS} are deleted.\n"
            f"Anyone here can read your file with `/{user_name} dossier view`, and if this server moves to another "
            "bot account, mods can move your file with it. "
            f"`/{user_name} dossier forget` deletes it and takes you off the list.",
        )

    @dossier.command(name="forget", description="Deletes your file and takes you off the list")
    async def dossier_forget(interaction: discord.Interaction):
        # Works even with dossiers off, so nobody is stuck with a file.
        if not store.forget(guild_id(interaction), interaction.user.id):
            raise UserError("You don't have a file here. Nothing to delete.")
        logger.info("%s deleted their dossier in server %s", interaction.user.id, interaction.guild_id)
        await reply(interaction, "Your file is deleted and you're off the list. The agency has no memory of you.")

    @dossier.command(name="view", description="Shows someone's file, or yours")
    @app_commands.describe(
        agent="Whose file (default: yours)", share="Post it in the channel (default: only you see it)"
    )
    async def dossier_view(
        interaction: discord.Interaction, agent: discord.Member | discord.User | None = None, share: bool = False
    ):
        s = dossiers_on(interaction)
        who = agent or interaction.user
        yours = who.id == interaction.user.id
        enlisted = store.enlisted_at(s.guild_id, who.id)
        if enlisted is None or left_out(s, who):
            if yours:
                raise UserError(f"You don't have a file. `/{user_name} dossier enlist` opens one.")
            raise UserError(f"{who.mention} has no file. Files are only kept on people who enlist.")
        now = time.time()
        excluded = s.excluded_from(who.id, [r.id for r in getattr(who, "roles", ())])
        state = topics()[1]
        file = File(
            name=discord.utils.escape_markdown(who.display_name),
            user_id=who.id,
            days_enlisted=int((now - enlisted) // 86400),
            totals=store.dossier(s.guild_id, who.id, int(now // 86400)),
            known_interests=list(interests(s.dossier_interests)),
            topics_missing=DOSSIER_TOPICS.get(state),
            top_tally=None if "tallies" in excluded else store.top_tally(s.guild_id, who.id),
        )
        written = None
        if assessor and s.dossier_model and file.totals.messages:
            # The model can take a few seconds; Discord wants an answer within three.
            await interaction.response.defer(ephemeral=not share, thinking=True)
            written = await assessor.assess(s.dossier_model, facts(file))
        await reply(interaction, render(file, written), public=share)

    # Spec 12. Every reply is ephemeral and pings nobody; only the leaderboard shows others' scores.
    raads_group = app_commands.Group(
        name="raads", description="Your RAADS-R score, and this server's leaderboard", parent=cia
    )

    async def raads_reply(interaction: discord.Interaction, command: str, score: int | None = None) -> None:
        text = raads.run(
            store,
            guild_id(interaction),
            interaction.user.id,
            command,
            score,
            link=config.raads_url,
            command_name=user_name,
        )
        await reply(interaction, text)

    @raads_group.command(name="leaderboard", description="Shows this server's top 10 RAADS-R scores (only to you)")
    async def raads_leaderboard(interaction: discord.Interaction):
        await raads_reply(interaction, "leaderboard")

    @raads_group.command(name="take", description="Links to a page where you can take the RAADS-R")
    async def raads_take(interaction: discord.Interaction):
        await raads_reply(interaction, "take")

    @raads_group.command(
        name="set", description="Saves your RAADS-R score in this server; anyone here can see it on the leaderboard"
    )
    @app_commands.describe(score="Your RAADS-R total, from 0 to 240")
    async def raads_set(interaction: discord.Interaction, score: RaadsScore):
        await raads_reply(interaction, "set", score)

    @raads_group.command(name="view", description="Shows your saved RAADS-R score (only to you)")
    async def raads_view(interaction: discord.Interaction):
        await raads_reply(interaction, "view")

    @raads_group.command(name="forget", description="Deletes your saved RAADS-R score in this server")
    async def raads_forget(interaction: discord.Interaction):
        await raads_reply(interaction, "forget")

    tree.add_command(cia)

    # /cia-admin: settings, for mods (spec 6.1)

    admin = app_commands.Group(
        name=admin_name,
        description="Agency settings for this server (mods)",
        guild_only=True,
        default_permissions=MODS,
    )
    words = app_commands.Group(name="words", description="Trigger words: the bot redacts these", parent=admin)
    styles = app_commands.Group(name="styles", description="What redacted words are replaced with", parent=admin)
    channels = app_commands.Group(name="channels", description="Where the agency works", parent=admin)
    embeds = app_commands.Group(
        name="embeds", description="Embed fixes: replies with links that preview properly", parent=admin
    )
    reactions_group = app_commands.Group(
        name="reactions", description="Reactions to people: react to someone's messages now and then", parent=admin
    )
    exclude = app_commands.Group(
        name="exclude", description="Leave people out: the bot ignores their messages for some features", parent=admin
    )
    dossiers_group = app_commands.Group(
        name="dossiers", description="Dossiers: the interests files are sorted into, and who writes them", parent=admin
    )

    @admin.command(name="pause", description="Pauses redaction in this server (tallies keep counting)")
    @app_commands.describe(duration="Like 30m, 2h, 1d12h or 2w (units s, m, h, d, w), or forever")
    async def pause(interaction: discord.Interaction, duration: str):
        seconds = parse_pause(duration, f"/{admin_name} resume")
        until = FOREVER if seconds is None else time.time() + seconds

        def change(s):
            s.paused_until = until

        update(interaction, change)
        when = f"until `/{admin_name} resume`" if seconds is None else f"until <t:{int(until)}:f> (<t:{int(until)}:R>)"
        await reply(interaction, f"Redaction is paused {when}. Tallies keep counting.")

    # Spec 13.5.
    sync_group = app_commands.Group(
        name="sync", description="Keeps the other bots in this server in step", parent=admin
    )

    @sync_group.command(name="push", description="Makes every synced bot in this server exactly like this one")
    async def sync_push(interaction: discord.Interaction):
        running = sync()
        if running is None or guild_id(interaction) != running.guild_id:
            raise UserError(SYNC_OFF)
        await interaction.response.defer(ephemeral=True, thinking=True)
        try:
            await running.push(time.time())
        except SyncError as e:
            raise UserError(f"Not sent: {e}.") from e
        await reply(interaction, SYNC_PUSHED)

    @admin.command(name="resume", description="Ends a pause")
    async def resume(interaction: discord.Interaction):
        def change(s):
            was = s.is_paused()
            s.paused_until = 0
            return was

        was_paused = update(interaction, change)
        await reply(interaction, "The agency is back at work." if was_paused else "Redaction wasn't paused.")

    @admin.command(name="export", description="Sends this server's settings and tallies as a file to edit or import")
    @app_commands.describe(
        data="Also send everything the bot recorded, dossiers included, to move the server to another bot account",
    )
    async def export(interaction: discord.Interaction, data: bool = False):
        # Discord waits 3 seconds for an answer, and writing a big server's data can take longer.
        await interaction.response.defer(ephemeral=True, thinking=True)
        server_id = guild_id(interaction)
        settings, tallies = store.guild(server_id), store.tallies(server_id)
        server = interaction.guild.name if interaction.guild else str(server_id)
        header = (
            f"CIABot settings for {server}, exported {datetime.now(UTC):%Y-%m-%d %H:%M} UTC.\n"
            f"Load them with /{admin_name} import, in this server or another. A key you leave out keeps its\n"
            "current value; a key that's here replaces it whole (all trigger words, all tallies...).\n"
            "Chances are whole percents, random chances hundredths of a percent (50 is 0.5%), cooldowns\n"
            "seconds; tracking_sticker 0 means none. Tally counts aren't in this file: export data:true\n"
            "sends them, with the pause, in a data file."
        )
        written = dump(settings, tallies, header).encode()
        files = [discord.File(io.BytesIO(written), filename=f"{user_name}-settings.toml")]
        text = (
            f"This server's settings and tallies. Edit the file if you like, and load it with `/{admin_name} import`."
        )
        too_big = ""
        if len(written) > MAX_FILE_SIZE:
            # #240: valid settings can be bigger than an import takes (spec 2.3).
            too_big = (
                f"\n**The settings file can't be imported as it is:** it's {-(-len(written) // 1024)} KB, and an "
                f"import takes at most {MAX_FILE_SIZE // 1024} KB. Split it into smaller files first, each with "
                f"`format = {FORMAT}` at the top: a key left out of a file keeps its value. If one key is too big "
                "by itself, shorten it."
            )
        if data:
            # Spec 2.5: the data file holds everything, with no option to leave anything out.
            content = data_file.dump(store, server_id, now=time.time()).encode()
            if len(content) > data_file.MAX_DATA_SIZE:
                mb = data_file.MAX_DATA_SIZE // (1024 * 1024)
                raise UserError(f"The data file would be over {mb} MB, more than an import takes.")
            files.append(discord.File(io.BytesIO(content), filename=f"{user_name}-data.json"))
            text = (
                "This server's settings and tallies, and its data: the pause, tally counts, RAADS-R scores and "
                "dossiers. To move the server to another bot account, import the settings file there first, then "
                f"the data file, each with `/{admin_name} import`. The data file holds people's activity and "
                "scores: only give it to someone running the bot here."
            )
        await interaction.followup.send(
            text + too_big, files=files, ephemeral=True, allowed_mentions=discord.AllowedMentions.none()
        )

    def prepare_import(interaction: discord.Interaction, raw: dict[str, Any]) -> tuple[Loaded, list[str]]:
        """The file applied over the server's latest settings, and notes on what was left out."""
        server_id = guild_id(interaction)
        try:
            loaded = load(raw, store.guild(server_id))
        except FileError as e:
            raise UserError(f"Not imported: {e}.") from e
        notes = []
        if loaded.ignored:
            notes.append(f"Ignored, as this bot doesn't know them: {', '.join(f'`{k}`' for k in loaded.ignored)}.")
        guild, s = interaction.guild, loaded.settings
        if guild is not None and "channels" in raw:
            known = {c.id for c in guild.channels}
            missing = s.channels - known
            if missing:
                s.channels -= missing
                note = f"Left out {plural(len(missing), 'channel')} this server doesn't have"
                if not s.channels:  # the mode wasn't all: the file had to leave the list empty then
                    s.channel_mode = "all"
                    note += ", which empties the channel list: the bot works everywhere"
                notes.append(note + ".")
        if guild is not None and "dossier_channels" in raw:
            known = {c.id for c in guild.channels}
            missing = s.dossier_channels - known
            if missing:
                s.dossier_channels -= missing
                note = f"Left out {plural(len(missing), 'dossier channel')} this server doesn't have"
                if not s.dossier_channels:
                    note += ", which empties the list: dossiers record in every channel"
                notes.append(note + ".")
        if loaded.left_out:
            what = " and ".join(
                {"dossier_examples": "examples", "dossier_reactions": "reactions"}[k] for k in loaded.left_out
            )
            notes.append(f"Left out {what} for interests this server won't have.")
        if guild is not None and "exclusions" in raw:
            roles = {r.id for r in guild.roles}
            missing = [e for e in s.exclusions if e.kind == "role" and e.id not in roles]
            if missing:
                s.exclusions = [e for e in s.exclusions if e not in missing]
                notes.append(f"Left out {plural(len(missing), 'excluded role')} this server doesn't have.")
        stickers = {x.id for x in guild.stickers} if guild is not None else set()
        if guild is not None and "tracking_sticker" in raw and s.tracking_sticker not in {None, *stickers}:
            s.tracking_sticker = None
            notes.append("Left out the tracking sticker: it isn't one of this server's stickers.")
        return loaded, notes

    @admin.command(name="import", description="Loads settings and tallies, or data, after showing what changes")
    @app_commands.describe(file=f"A settings (.toml) or data (.json) file from /{admin_name} export")
    async def import_settings(interaction: discord.Interaction, file: discord.Attachment):
        if file.size > data_file.MAX_DATA_SIZE:
            raise UserError(f"Not imported: the file is over {data_file.MAX_DATA_SIZE // (1024 * 1024)} MB.")
        content = await file.read()
        name = discord.utils.escape_markdown(file.filename)
        if data_file.is_data(content):
            await import_data(interaction, content, name)
            return
        try:
            raw = read(content)
        except FileError as e:
            raise UserError(f"Not imported: {e}.") from e
        loaded, notes = prepare_import(interaction, raw)
        server_id = loaded.settings.guild_id
        changes = describe_import(store.guild(server_id), store.tallies(server_id), loaded)
        if not changes:
            same = f"**{name}** matches this server's settings. Nothing to import."
            await reply(interaction, "\n".join([same, *notes]))
            return

        def apply() -> str:
            latest, latest_notes = prepare_import(interaction, raw)
            done = describe_import(store.guild(server_id), store.tallies(server_id), latest)
            try:
                store.import_settings(latest.settings, latest.tallies)
            except ValidationError as e:
                raise UserError(f"Not imported: {e}.") from e
            logger.info(
                "%s (%s) imported settings into server %s",
                interaction.user,
                interaction.user.id,
                server_id,
            )
            lines = [f"Imported **{name}**:", *(f"- {line}" for line in done), *latest_notes]
            return "\n".join(fit(lines, MAX_MESSAGE_LENGTH))

        await preview_import(interaction, name, changes, notes, apply)

    async def preview_import(
        interaction: discord.Interaction, name: str, changes: list[str], notes: list[str], apply: Callable[[], str]
    ) -> None:
        lines = [
            f"Importing **{name}** would change:",
            *(f"- {line}" for line in changes),
            *notes,
            "Press **Import** to save all of it, or **Cancel**.",
        ]
        text = "\n".join([*fit(lines[:-1], MAX_MESSAGE_LENGTH - 60), lines[-1]])
        await interaction.response.send_message(
            text,
            view=ImportView(apply, interaction),
            ephemeral=True,
            allowed_mentions=discord.AllowedMentions.none(),
        )

    async def import_data(interaction: discord.Interaction, content: bytes, name: str) -> None:
        server_id = guild_id(interaction)

        def prepare() -> tuple[data_file.Data, list[str], list[str]]:
            now = time.time()
            try:
                # Dividing with / instead picks the same days: they're whole numbers.
                data = data_file.load(content, today=int(now // 86400))  # pragma: no mutate
            except data_file.DataError as e:
                raise UserError(f"Not imported: {e}.") from e
            return data, *data_file.describe(store, server_id, data, now)

        data, changes, notes = prepare()
        if not changes:
            same = f"**{name}** matches this server's data. Nothing to import."
            await reply(interaction, "\n".join([same, *notes]))
            return

        def apply() -> str:
            latest, done, latest_notes = prepare()
            data_file.apply(store, server_id, latest)
            logger.info("%s (%s) imported data into server %s", interaction.user, interaction.user.id, server_id)
            lines = [f"Imported **{name}**:", *(f"- {line}" for line in done or ["nothing changed"]), *latest_notes]
            return "\n".join(fit(lines, MAX_MESSAGE_LENGTH))

        await preview_import(interaction, name, changes, notes, apply)

    @admin.command(name="set", description="Changes chances, the bypass prefix, or switches features on or off")
    @app_commands.describe(
        enabled="Switch redaction on or off",
        tallies="Switch tallies on or off (off: no counting or reactions; the counts are kept)",
        embeds="Switch embed fixes on or off (the sites are kept)",
        embeds_mode="replace: repost the message with fixed links (fakes tracking); reply: reply with them",
        reactions="Switch reactions to people on or off (the rules are kept)",
        dossiers="Switch dossiers on or off: files on people who enlist (off keeps the files, but stops them)",
        bypass_prefix="The bot ignores messages starting with this; off turns it off",
        base_chance="% chance the first trigger word in a message is redacted",
        escalation="% added for each further trigger word in the same message",
        max_chance="The most any trigger word's chance can reach, in %",
        random_chance="% chance a message without trigger words is picked, like 0.5 (0 turns this off)",
        random_word_chance="% chance each word of a picked message is redacted, like 8",
        random_mode="words: random ones; keywords: the message's key word (needs the topic model)",
    )
    async def set_command(
        interaction: discord.Interaction,
        enabled: bool | None = None,
        tallies: bool | None = None,
        embeds: bool | None = None,
        embeds_mode: EmbedsMode | None = None,
        reactions: bool | None = None,
        dossiers: bool | None = None,
        bypass_prefix: app_commands.Range[str, 1, MAX_BYPASS_PREFIX] | None = None,
        base_chance: WholePercent | None = None,
        escalation: WholePercent | None = None,
        max_chance: WholePercent | None = None,
        random_chance: Percent | None = None,
        random_word_chance: Percent | None = None,
        random_mode: RandomMode | None = None,
    ):
        if bypass_prefix is not None:
            bypass_prefix = bypass_prefix.strip()
            if bypass_prefix.lower() == "off":
                bypass_prefix = ""
        changes = {
            "enabled": enabled,
            "tallies_enabled": tallies,
            "embeds_enabled": embeds,
            "embeds_mode": embeds_mode,
            "reactions_enabled": reactions,
            "dossiers_enabled": dossiers,
            "bypass_prefix": bypass_prefix,
            "base_chance": base_chance,
            "escalation": escalation,
            "max_chance": max_chance,
            "random_chance": random_chance,
            "random_word_chance": random_word_chance,
            "random_mode": random_mode,
        }
        changes = {k: v for k, v in changes.items() if v is not None}
        if not changes:
            raise UserError("Nothing to change: pick at least one option.")

        labels = {
            "enabled": "Redaction",
            "tallies_enabled": "Tallies",
            "embeds_enabled": "Embed fixes",
            "embeds_mode": "Embed fixes by",
            "reactions_enabled": "Reactions",
            "dossiers_enabled": "Dossiers",
            "random_mode": "Random redaction picks",
        }

        def show(key, value):
            if key == "bypass_prefix":
                return bypass_text(value)
            if key in ("embeds_mode", "random_mode"):
                return value
            if key in labels:
                return on_off(value)
            return pct(value)

        def change(s):
            lines = []
            for key, value in changes.items():
                old = getattr(s, key)
                if key == "random_mode":
                    new = value
                elif isinstance(value, (int, float)) and key.startswith("random_"):
                    new = round(value * 100) / 10000  # kept in hundredths of a percent (spec 4.6)
                elif isinstance(value, (int, float)) and (key.endswith("chance") or key == "escalation"):
                    new = value / 100
                else:
                    new = value
                setattr(s, key, new)
                label = labels.get(key) or key.replace("_", " ").capitalize()
                lines.append(f"{label}: {show(key, old)} → {show(key, new)}")
            return "\n".join(lines)

        text = update(interaction, change)
        if random_mode == "keywords" and topics()[1] != "ready":
            text += f"\nThe topic model is {TOPIC_STATES[topics()[1]]}, so random words are picked until it's ready."
        await reply(interaction, text)

    def read_domain(parse, *args) -> str:
        try:
            return parse(*args)
        except ValueError as e:
            raise UserError(f"{str(e)[0].upper()}{str(e)[1:]}.") from e

    async def embed_sites(interaction: discord.Interaction, current: str) -> list[app_commands.Choice[str]]:
        return choices((r.site for r in store.guild(guild_id(interaction)).embed_fixes), current)

    @embeds.command(name="add", description="Fixes a site's links with an embed fixer, or changes its fixer")
    @app_commands.describe(
        site="The site whose links to fix, like instagram.com (a pasted link works too)",
        host="The embed fixer, like kkinstagram.com",
        keep_query="Keep what comes after ? in links (default: no, it's usually tracking, so it's faked)",
        upload="Post the video itself when it can, the link if not (default: keep as is; off for a new site)",
    )
    async def embeds_add(
        interaction: discord.Interaction,
        site: app_commands.Range[str, 1, 300],
        host: app_commands.Range[str, 1, 300],
        keep_query: bool = False,
        upload: bool | None = None,
    ):
        site = read_domain(parse_site, site)
        host = read_domain(parse_host, host, site)
        rule = Rule(site, host, keep_query, bool(upload))

        def change(s):
            nonlocal rule
            old = next((r for r in s.embed_fixes if r.site == site), None)
            if old and upload is None:
                rule = Rule(site, host, keep_query, old.upload)
            if old:
                s.embed_fixes = [rule if r.site == site else r for r in s.embed_fixes]
            else:
                s.embed_fixes.append(rule)
            return old

        old = update(interaction, change)
        if old:
            await reply(interaction, f"Embed fix for {site}: {describe_change(old, rule)}")
        else:
            await reply(interaction, f"Added the embed fix {rule}.")

    @embeds.command(name="remove", description="Stops fixing a site's links")
    @app_commands.autocomplete(site=embed_sites)
    async def embeds_remove(interaction: discord.Interaction, site: app_commands.Range[str, 1, 300]):
        site = read_domain(parse_site, site)

        def change(s):
            kept = [r for r in s.embed_fixes if r.site != site]
            if len(kept) == len(s.embed_fixes):
                raise UserError(f"{site} has no embed fix. `/{admin_name} embeds list` shows them.")
            s.embed_fixes = kept

        update(interaction, change)
        await reply(interaction, f"Links to {site} aren't fixed anymore.")

    @embeds.command(name="list", description="Lists the embed fixes")
    async def embeds_list(interaction: discord.Interaction):
        rules = store.guild(guild_id(interaction)).embed_fixes
        if not rules:
            await reply(interaction, f"No embed fixes. Add one with `/{admin_name} embeds add`.")
            return
        lines = [f"{len(rules)} embed fixes:"] + [f"- {r}" for r in rules]
        await reply(interaction, "\n".join(lines), filename="embed-fixes.txt")

    async def sticker_names(interaction: discord.Interaction, current: str):
        stickers = interaction.guild.stickers if interaction.guild else ()
        found = [t for t in stickers if current.lower() in t.name.lower()]
        return [app_commands.Choice(name=t.name[:100], value=str(t.id)) for t in found[:25]]

    def find_sticker(interaction: discord.Interaction, given: str):
        """One of the server's stickers, by ID or by name (case-insensitive)."""
        stickers = interaction.guild.stickers if interaction.guild else ()
        given = given.strip()
        for t in stickers:
            if str(t.id) == given or t.name.lower() == given.lower():
                return t
        raise UserError(f"This server has no sticker called {discord.utils.escape_markdown(given)}.")

    def sticker_name(interaction: discord.Interaction, sticker_id: int) -> str:
        stickers = interaction.guild.stickers if interaction.guild else ()
        found = next((t for t in stickers if t.id == sticker_id), None)
        return f"**{discord.utils.escape_markdown(found.name)}**" if found else f"`{sticker_id}`"

    @embeds.command(
        name="sticker", description="Picks the sticker for links with tracking junk and how often it's sent"
    )
    @app_commands.describe(
        sticker="One of the server's stickers (leave every option out to turn the sticker off)",
        chance="% of the links with tracking junk that get it (default 100)",
        cooldown="How long before the same person can get it again, like 1h or 1d (off: no cooldown)",
    )
    @app_commands.autocomplete(sticker=sticker_names)
    async def embeds_sticker(
        interaction: discord.Interaction,
        sticker: app_commands.Range[str, 1, 100] | None = None,
        chance: app_commands.Range[int, 1, 100] | None = None,
        cooldown: app_commands.Range[str, 1, 30] | None = None,
    ):
        if sticker is None and chance is None and cooldown is None:
            update(interaction, lambda s: setattr(s, "tracking_sticker", None))
            await reply(interaction, "No more tracking sticker.")
            return
        found = find_sticker(interaction, sticker) if sticker is not None else None
        seconds = parse_cooldown(cooldown) if cooldown is not None else None

        def change(s):
            if found is not None:
                s.tracking_sticker = found.id
            if chance is not None:
                s.tracking_sticker_chance = chance
            if seconds is not None:
                s.tracking_sticker_cooldown = seconds
            return s

        s = update(interaction, change)
        if s.tracking_sticker is None:
            text = (
                f"No tracking sticker is picked yet, so nothing is sent. Once one is, it goes out "
                f"{describe_sticker_rate(s)}."
            )
        else:
            name = sticker_name(interaction, s.tracking_sticker)
            text = f"Links with tracking junk get the {name} sticker {describe_sticker_rate(s)}."
        await reply(interaction, text)

    def describe_rule(r: ReactionRule) -> str:
        return f"<@{r.user_id}> gets {show_reaction(r.reaction)} {r.chance}% of the time"

    @reactions_group.command(name="add", description="Reacts to someone's messages, or changes how often")
    @app_commands.describe(
        user="Whose messages",
        reaction="An emoji, a custom emoji, or a short word spelled in letters (lib)",
        chance="% of their messages that get it (default 100)",
    )
    async def reactions_add(
        interaction: discord.Interaction,
        user: discord.User,
        reaction: str,
        chance: app_commands.Range[int, 1, 100] = 100,
    ):
        rule = ReactionRule(user.id, check_reaction(reaction), chance)

        def change(s):
            for i, old in enumerate(s.reactions):
                if (old.user_id, old.reaction) == (rule.user_id, rule.reaction):
                    s.reactions[i] = rule
                    return f"<@{rule.user_id}> {show_reaction(rule.reaction)}: {old.chance}% → {rule.chance}%"
            s.reactions.append(rule)
            return f"Added: {describe_rule(rule)}."

        await reply(interaction, update(interaction, change))

    @reactions_group.command(name="remove", description="Stops reacting to someone's messages")
    @app_commands.describe(user="Whose messages", reaction="Leave out to remove all of their reactions")
    async def reactions_remove(interaction: discord.Interaction, user: discord.User, reaction: str | None = None):
        wanted = check_reaction(reaction) if reaction is not None else None

        def change(s):
            gone = [r for r in s.reactions if r.user_id == user.id and wanted in (None, r.reaction)]
            if not gone:
                raise UserError(
                    f"<@{user.id}> doesn't get {show_reaction(wanted)}."
                    if wanted
                    else f"<@{user.id}> gets no reactions."
                )
            s.reactions = [r for r in s.reactions if r not in gone]
            return ", ".join(show_reaction(r.reaction) for r in gone)

        await reply(interaction, f"<@{user.id}> no longer gets {update(interaction, change)}.")

    @reactions_group.command(name="list", description="Lists the reactions to people")
    async def reactions_list(interaction: discord.Interaction):
        rules = store.guild(guild_id(interaction)).reactions
        if not rules:
            await reply(interaction, f"No reactions to people yet: `/{admin_name} reactions add`.")
            return
        lines = [f"{len(rules)} reactions:"] + [f"- {describe_rule(r)}" for r in rules]
        await reply(interaction, "\n".join(lines), filename="reactions.txt")

    def exclusion_target(interaction: discord.Interaction, who) -> tuple[Literal["user", "role"], int]:
        if isinstance(who, discord.Role):
            if who.id == interaction.guild_id:
                raise UserError(f"That's @everyone. To switch a feature off for everyone, use `/{admin_name} set`.")
            return "role", who.id
        return "user", who.id

    @exclude.command(name="add", description="Leaves a user's or role's messages out of some features, or all")
    @app_commands.describe(
        who="A user, or a role: everyone with it is left out",
        features="What to leave them out of (default: everything). Add again for more",
    )
    async def exclude_add(
        interaction: discord.Interaction,
        who: discord.Member | discord.User | discord.Role,
        features: FeatureChoice = "everything",
    ):
        kind, target = exclusion_target(interaction, who)
        adding = frozenset(FEATURES if features == "everything" else (features,))

        def change(s):
            for i, e in enumerate(s.exclusions):
                if (e.kind, e.id) == (kind, target):
                    if adding <= e.features:
                        raise UserError(f"{mention(e)} is already left out of {describe_features(adding)}.")
                    s.exclusions[i] = Exclusion(kind, target, e.features | adding)
                    return s.exclusions[i]
            s.exclusions.append(Exclusion(kind, target, adding))
            return s.exclusions[-1]

        e = update(interaction, change)
        await reply(interaction, f"{mention(e)} is now left out of {describe_features(e.features)}.")

    @exclude.command(name="remove", description="Lets a user's or role's messages back into some features, or all")
    @app_commands.describe(who="A user or role", features="What to let them back into (default: everything)")
    async def exclude_remove(
        interaction: discord.Interaction,
        who: discord.Member | discord.User | discord.Role,
        features: FeatureChoice = "everything",
    ):
        kind, target = exclusion_target(interaction, who)
        removing = frozenset(FEATURES if features == "everything" else (features,))
        shown = f"<@&{target}>" if kind == "role" else f"<@{target}>"

        def change(s):
            for i, e in enumerate(s.exclusions):
                if (e.kind, e.id) != (kind, target):
                    continue
                if not removing & e.features:
                    raise UserError(f"{shown} isn't left out of {describe_features(removing)}.")
                left = e.features - removing
                if left:
                    s.exclusions[i] = Exclusion(kind, target, left)
                    back = describe_features(removing & e.features)
                    return f"{shown} is back in {back}, and still left out of {describe_features(left)}."
                del s.exclusions[i]
                return f"{shown} is back in everything."
            raise UserError(f"{shown} isn't left out of anything. `/{admin_name} exclude list` shows who is.")

        await reply(interaction, update(interaction, change))

    @exclude.command(name="list", description="Lists the users and roles left out of features")
    async def exclude_list(interaction: discord.Interaction):
        s = store.guild(guild_id(interaction))
        if not s.exclusions:
            await reply(interaction, f"Nobody is left out. Add someone with `/{admin_name} exclude add`.")
            return
        lines = [f"{len(s.exclusions)} left out:"]
        lines += [f"- {mention(e)}: {describe_features(e.features)}" for e in s.exclusions]
        await reply(interaction, "\n".join(lines), filename="exclusions.txt")

    async def interest_names(interaction: discord.Interaction, current: str) -> list[app_commands.Choice[str]]:
        return choices(store.guild(guild_id(interaction)).dossier_interests, current)

    async def all_interest_names(interaction: discord.Interaction, current: str) -> list[app_commands.Choice[str]]:
        return choices([*INTERESTS, *store.guild(guild_id(interaction)).dossier_interests], current)

    @dossiers_group.command(name="add-interest", description="Adds an interest, like a game's name")
    @app_commands.describe(
        text="A word or short phrase; the topic model compares messages with it",
        examples=f"Up to {MAX_INTEREST_EXAMPLES} phrases to compare messages with instead, separated by commas",
    )
    async def dossiers_add_interest(
        interaction: discord.Interaction,
        text: app_commands.Range[str, 1, MAX_INTEREST_LENGTH],
        examples: str | None = None,
    ):
        text = text.strip()
        given = parse_interest_examples(examples) if examples is not None else None

        def change(s):
            if text.lower() in {i.lower() for i in (*INTERESTS, *s.dossier_interests)}:
                raise UserError(f"`{text}` is already an interest.")
            s.dossier_interests.append(text)
            if given:
                s.dossier_examples[text] = given

        update(interaction, change)
        compared = f"its examples: {', '.join(given)}" if given else "its name"
        await reply(
            interaction,
            f"Added the interest `{text}`. Messages from now on can count toward it, compared with {compared}.",
        )

    @dossiers_group.command(name="examples", description="Sets the phrases messages are compared with for an interest")
    @app_commands.describe(
        interest="One of this server's own interests",
        examples=f"Up to {MAX_INTEREST_EXAMPLES} phrases, separated by commas; leave out to use the interest's name",
    )
    @app_commands.autocomplete(interest=interest_names)
    async def dossiers_examples(interaction: discord.Interaction, interest: str, examples: str | None = None):
        given = parse_interest_examples(examples) if examples is not None else None

        def change(s):
            found = find_interest(interest, s.dossier_interests, built_in=False)
            if found is None:
                if find_interest(interest) is not None:
                    raise UserError(f"`{interest.strip()}` is built in, so its examples can't change.")
                raise UserError(f"`{interest.strip()}` isn't one of this server's interests.")
            if given:
                s.dossier_examples[found] = given
            else:
                s.dossier_examples.pop(found, None)
            return found

        found = update(interaction, change)
        if given:
            text = f"Messages are now compared with these for `{found}`: {', '.join(given)}."
        else:
            text = f"Messages are now compared with `{found}`'s name."
        await reply(interaction, text)

    @dossiers_group.command(name="reaction", description="Reacts to messages that count toward an interest")
    @app_commands.describe(
        interest="Any interest, built in or this server's",
        reaction="An emoji, a custom emoji, or a short word spelled in letters; leave out to stop reacting",
    )
    @app_commands.autocomplete(interest=all_interest_names)
    async def dossiers_reaction(interaction: discord.Interaction, interest: str, reaction: str | None = None):
        value = check_reaction(reaction) if reaction is not None else None

        def change(s):
            found = find_interest(interest, s.dossier_interests)
            if found is None:
                raise UserError(f"`{interest.strip()}` isn't one of this server's interests.")
            if value is None:
                if found not in s.dossier_reactions:
                    raise UserError(f"`{found}` has no reaction.")
                del s.dossier_reactions[found]
            else:
                s.dossier_reactions[found] = value
            return found

        found = update(interaction, change)
        if value is None:
            text = f"Messages that count toward `{found}` no longer get a reaction."
        else:
            text = (
                f"Messages from enlisted people that count toward `{found}` now get {show_reaction(value)}. "
                "Anyone in the channel can see it, as they can see the person's file."
            )
        await reply(interaction, text)

    @dossiers_group.command(name="add-channel", description="Records dossiers only in the listed channels")
    @app_commands.describe(channel="A channel or forum; its threads follow it")
    async def dossiers_add_channel(interaction: discord.Interaction, channel: ListChannel):
        def change(s):
            if channel.id in s.dossier_channels:
                raise UserError(f"Dossiers already record in {channel.mention}.")
            if len(s.dossier_channels) >= MAX_DOSSIER_CHANNELS:
                raise UserError(f"Dossiers can record in at most {MAX_DOSSIER_CHANNELS} channels.")
            s.dossier_channels.add(channel.id)
            return s.dossier_channels

        await reply(interaction, describe_dossier_channels(update(interaction, change)))

    @dossiers_group.command(name="remove-channel", description="Takes a channel off the list dossiers record in")
    @app_commands.describe(channel="A listed channel; with none left, dossiers record everywhere")
    async def dossiers_remove_channel(interaction: discord.Interaction, channel: ListChannel):
        def change(s):
            if channel.id not in s.dossier_channels:
                raise UserError(f"{channel.mention} isn't listed. " + describe_dossier_channels(s.dossier_channels))
            s.dossier_channels.discard(channel.id)
            return s.dossier_channels

        await reply(interaction, describe_dossier_channels(update(interaction, change)))

    @dossiers_group.command(name="channels", description="Lists the channels dossiers record in")
    async def dossiers_channels(interaction: discord.Interaction):
        await reply(interaction, describe_dossier_channels(store.guild(guild_id(interaction)).dossier_channels))

    @dossiers_group.command(name="remove-interest", description="Removes an interest this server added")
    @app_commands.autocomplete(text=interest_names)
    async def dossiers_remove_interest(interaction: discord.Interaction, text: str):
        def change(s):
            found = next((i for i in s.dossier_interests if i.lower() == text.strip().lower()), None)
            if found is None:
                if text.strip().lower() in {i.lower() for i in INTERESTS}:
                    raise UserError(f"`{text}` is built in, so it can't be removed.")
                raise UserError(f"`{text}` isn't one of this server's interests.")
            s.dossier_interests.remove(found)
            s.dossier_examples.pop(found, None)
            s.dossier_reactions.pop(found, None)
            return found

        removed = update(interaction, change)
        await reply(interaction, f"Removed the interest `{removed}`. Files stop showing it.")

    async def model_names(interaction: discord.Interaction, current: str) -> list[app_commands.Choice[str]]:
        # The assessor has picked the models matching current already.
        return choices(await assessor.choices(current) if assessor else [])

    @dossiers_group.command(name="model", description="Has a language model write files' assessments, or stops")
    @app_commands.describe(model="An OpenRouter model; leave it out to go back to the template")
    @app_commands.autocomplete(model=model_names)
    async def dossiers_model(
        interaction: discord.Interaction, model: app_commands.Range[str, 1, MAX_MODEL_LENGTH] | None = None
    ):
        model = (model or "").strip()
        if model:
            if assessor is None:
                raise UserError("The bot's operator hasn't set up OpenRouter, so files use the template's assessment.")
            await interaction.response.defer(ephemeral=True, thinking=True)
            if problem := await assessor.check(model):
                raise UserError(problem)

        def change(s):
            was, s.dossier_model = s.dossier_model, model
            return was

        was = update(interaction, change)
        if not model:
            text = "Files use the template's assessment." if was else "Files already use the template's assessment."
        else:
            text = (
                f"Files' assessments are now written by `{model}` through OpenRouter. It only gets each file's "
                "totals: never messages, names or IDs. If it fails, a file shows the template's assessment."
            )
        await reply(interaction, text)

    @dossiers_group.command(name="interests", description="Lists the interests files are sorted into")
    async def dossiers_interests(interaction: discord.Interaction):
        s = store.guild(guild_id(interaction))
        await reply(interaction, describe_interests(s.dossier_interests, s.dossier_examples, s.dossier_reactions))

    @words.command(name="add", description="Adds a trigger word or phrase")
    @app_commands.describe(
        text="The word or phrase", match="Whole words only (default) or anywhere, inside other words"
    )
    async def words_add(
        interaction: discord.Interaction,
        text: app_commands.Range[str, 1, MAX_TERM_LENGTH],
        match: MatchMode = "word",
    ):
        term = Term.parse(text, match)
        if term is None:
            raise UserError("The word can't be empty.")

        key = term.key

        def change(s):
            listed = next((t for t in s.triggers if t.key == key), None)
            if listed:
                raise UserError(f"**{discord.utils.escape_markdown(listed.text)}** is already a trigger word.")
            s.triggers.append(term)
            return len(s.triggers)

        count = update(interaction, change)
        await reply(interaction, f"Added **{discord.utils.escape_markdown(str(term))}**. Trigger words: {count}.")

    @words.command(name="add-bulk", description="Adds many trigger words or phrases at once, separated by commas")
    @app_commands.describe(
        words="Separated by commas, like: nuke, dirty bomb, black site",
        match="Whole words only (default) or anywhere, inside other words",
    )
    async def words_add_bulk(
        interaction: discord.Interaction,
        words: app_commands.Range[str, 1, MAX_OPTION_LENGTH],
        match: MatchMode = "word",
    ):
        entries = bulk_entries(words, match)
        if not entries:
            raise UserError("I couldn't find any words in that. Separate words or phrases with commas.")

        def change(s):
            return bulk_add(s.triggers, entries), len(s.triggers)

        result, total = update(interaction, change)
        await reply(interaction, describe_bulk_add(result, match, total))

    @words.command(name="remove", description="Removes a trigger word or phrase")
    @app_commands.autocomplete(text=word_names)
    async def words_remove(interaction: discord.Interaction, text: str):
        term = Term.parse(text)
        key = term.key if term else ""

        def change(s):
            kept = [t for t in s.triggers if t.key != key]
            if len(kept) == len(s.triggers):
                raise UserError(
                    f"**{discord.utils.escape_markdown(text.strip())}** isn't a trigger word. "
                    f"`/{admin_name} words list` shows them."
                )
            s.triggers = kept
            return len(kept)

        count = update(interaction, change)
        await reply(interaction, f"Removed it. Trigger words: {count}.")

    @words.command(name="list", description="Lists the trigger words")
    async def words_list(interaction: discord.Interaction):
        terms = store.guild(guild_id(interaction)).triggers
        if not terms:
            await reply(interaction, f"No trigger words yet. Add one with `/{admin_name} words add`.")
            return
        lines = [f"{len(terms)} trigger words:"] + [f"- {t}" for t in terms]
        await reply(interaction, "\n".join(lines), filename="trigger-words.txt")

    @styles.command(name="add", description="Adds a replacement style, e.g. [REDACTED BY THE ILLUMINATI]")
    async def styles_add(interaction: discord.Interaction, text: app_commands.Range[str, 1, MAX_STYLE_LENGTH]):
        style = text.strip()

        def change(s):
            if style in s.styles:
                raise UserError(f"`{style}` is already a style.")
            s.styles.append(style)
            return len(s.styles)

        count = update(interaction, change)
        await reply(interaction, f"Added `{style}`. Styles: {count}.")

    @styles.command(name="remove", description="Removes a replacement style")
    @app_commands.autocomplete(text=style_names)
    async def styles_remove(interaction: discord.Interaction, text: str):
        style = text.strip()

        def change(s):
            if style not in s.styles:
                raise UserError(f"`{style}` isn't a style. `/{admin_name} styles list` shows them.")
            if len(s.styles) == 1:
                raise UserError("That's the last style, and at least one is needed. Add another first.")
            s.styles.remove(style)
            return len(s.styles)

        count = update(interaction, change)
        await reply(interaction, f"Removed `{style}`. Styles: {count}.")

    @styles.command(name="list", description="Lists the replacement styles")
    async def styles_list(interaction: discord.Interaction):
        current = store.guild(guild_id(interaction)).styles
        lines = [f"{len(current)} styles:"] + [f"- `{s}`" for s in current]
        await reply(interaction, "\n".join(lines), filename="styles.txt")

    @styles.command(name="reset", description="Goes back to the default styles")
    async def styles_reset(interaction: discord.Interaction):
        def change(s):
            s.styles = list(DEFAULT_STYLES)

        update(interaction, change)
        await reply(interaction, "Back to the default styles.")

    def add_channel(interaction: discord.Interaction, mode: str, channel: discord.abc.GuildChannel) -> str:
        def change(s):
            if s.channels and s.channel_mode != mode:
                raise UserError(
                    f"The channel list is an {s.channel_mode} list right now. "
                    f"Empty it with `/{admin_name} channels clear` first."
                )
            if channel.id in s.channels:
                raise UserError(f"<#{channel.id}> is already on the list.")
            s.channel_mode = mode
            s.channels.add(channel.id)
            return describe_scope(s)

        return update(interaction, change)

    @channels.command(name="allow", description="Works only in the listed channels (and their threads)")
    @app_commands.describe(channel="A channel or forum; its threads follow it")
    async def channels_allow(interaction: discord.Interaction, channel: ListChannel):
        await reply(interaction, add_channel(interaction, "allow", channel))

    @channels.command(name="deny", description="Works everywhere except the listed channels (and their threads)")
    @app_commands.describe(channel="A channel or forum; its threads follow it")
    async def channels_deny(interaction: discord.Interaction, channel: ListChannel):
        await reply(interaction, add_channel(interaction, "deny", channel))

    @channels.command(name="clear", description="Takes a channel off the list, or empties it")
    @app_commands.describe(channel="The channel to take off; leave out to empty the list and redact everywhere")
    async def channels_clear(interaction: discord.Interaction, channel: ListChannel | None = None):
        def change(s):
            if channel is None:
                s.channels = set()
            elif channel.id not in s.channels:
                raise UserError(f"<#{channel.id}> isn't on the list.")
            else:
                s.channels.discard(channel.id)
            if not s.channels:
                s.channel_mode = "all"
            return describe_scope(s)

        await reply(interaction, update(interaction, change))

    @channels.command(name="scope", description="Whether the channel list covers only redaction, or everything")
    @app_commands.describe(
        covers="redaction (default): the rest works everywhere; everything: nothing happens outside the list"
    )
    async def channels_scope(interaction: discord.Interaction, covers: ChannelsCover):
        def change(s):
            s.channels_cover = covers
            return describe_scope(s)

        await reply(interaction, update(interaction, change))

    @channels.command(name="list", description="Shows where the agency works")
    async def channels_list(interaction: discord.Interaction):
        s = store.guild(guild_id(interaction))
        if s.channel_mode == "all":
            await reply(interaction, "Working everywhere: the channel list is empty.")
            return
        what = "Working" if s.channels_cover == "everything" else "Redacting"
        where = "only in" if s.channel_mode == "allow" else "everywhere except"
        lines = [f"{what} {where}:"] + [f"- <#{c}>" for c in sorted(s.channels)]
        if s.channels_cover == "redaction":
            lines.append(
                f"Tallies, embed fixes and reactions work everywhere (`/{admin_name} channels scope` changes that)."
            )
        await reply(interaction, "\n".join(lines), filename="channels.txt")

    # /cia-admin tally: reaction counters

    tally = app_commands.Group(name="tally", description="Counters that react to words and keep score", parent=admin)

    @tally.command(name="create", description="Creates a tally")
    @app_commands.describe(
        name="Short name, e.g. dotnet",
        reaction="An emoji, a custom emoji, or a short word spelled in letters (bad)",
        words="Separated by commas, e.g. .net, dotnet (words, a topic, or both)",
        match="word (default) or substring",
        header="Shown above the leaderboard",
        topic="Examples of the topic, separated by commas, e.g. cat, dog, vet",
        threshold=f"How close to the topic a message must be, in % (default {DEFAULT_TOPIC_THRESHOLD})",
    )
    async def tally_create(
        interaction: discord.Interaction,
        name: str,
        reaction: str,
        words: str | None = None,
        match: MatchMode = "word",
        header: app_commands.Range[str, 1, MAX_HEADER_LENGTH] | None = None,
        topic: str | None = None,
        threshold: app_commands.Range[int, 1, 100] = DEFAULT_TOPIC_THRESHOLD,
    ):
        if words is None and topic is None:
            raise UserError("A tally needs `words`, a `topic`, or both.")
        terms = parse_terms(words, match) if words is not None else []
        new = Tally(guild_id(interaction), tally_name(name), terms, check_reaction(reaction))
        new.header = header or ""
        new.topic = parse_topic(topic) if topic is not None else []
        new.topic_threshold = threshold
        save_tally(new, new=True)
        await reply(interaction, f"Created the `{new.name}` tally.")

    @tally.command(name="delete", description="Deletes a tally and its counts")
    @app_commands.autocomplete(name=tally_names)
    async def tally_delete(interaction: discord.Interaction, name: str):
        t = get_tally(interaction, name)
        store.delete_tally(t.guild_id, t.name)
        await reply(interaction, f"Deleted the `{t.name}` tally.")

    @tally.command(name="reset", description="Clears a tally's counts and keeps its settings")
    @app_commands.autocomplete(name=tally_names)
    async def tally_reset(interaction: discord.Interaction, name: str):
        t = get_tally(interaction, name)
        store.reset_tally(t.guild_id, t.name)
        await reply(interaction, f"The `{t.name}` counts are back to zero.")

    @tally.command(name="list", description="Lists the tallies")
    async def tally_list(interaction: discord.Interaction):
        tallies = store.tallies(guild_id(interaction))
        if not tallies:
            await reply(interaction, f"No tallies yet: `/{admin_name} tally create`.")
            return
        lines = [f"{len(tallies)} tallies:"]
        for t in tallies:
            extras = []
            if t.cooldown_s:
                extras.append(f"cooldown {show_duration(t.cooldown_s)}")
            if t.skip_links:
                extras.append("ignores messages with links")
            suffix = f" ({', '.join(extras)})" if extras else ""
            matches = [", ".join(map(str, t.terms))] if t.terms else []
            matches += [describe_topic(t)] if t.topic else []
            lines.append(f"**{t.name}** {show_reaction(t.reaction)}: {'; '.join(matches)}{suffix}")
        await reply(interaction, "\n".join(lines), filename="tallies.txt")

    @tally.command(name="words-add", description="Adds words to a tally")
    @app_commands.autocomplete(name=tally_names)
    @app_commands.describe(words="Separated by commas", match="word (default) or substring")
    async def tally_words_add(interaction: discord.Interaction, name: str, words: str, match: MatchMode = "word"):
        t = get_tally(interaction, name)
        new = parse_terms(words, match)
        listed = {term.key for term in t.terms}
        # Words already in the tally are skipped, and the rest added (spec 6.2).
        dupes = [term.text for term in new if term.key in listed]
        added = [term for term in new if term.key not in listed]
        if not added:
            raise UserError(f"All of those are already in `{t.name}`: {', '.join(dupes)}.")
        t.terms += added
        save_tally(t)
        text = f"`{t.name}` words: {', '.join(map(str, t.terms))}"
        if dupes:
            text += f"\nSkipped, already in it: {', '.join(dupes)}."
        await reply(interaction, text)

    @tally.command(name="words-remove", description="Removes words from a tally")
    @app_commands.autocomplete(name=tally_names)
    async def tally_words_remove(interaction: discord.Interaction, name: str, words: str):
        t = get_tally(interaction, name)
        gone = {term.key for term in parse_terms(words)}
        remaining = [term for term in t.terms if term.key not in gone]
        if not remaining and not t.topic:
            raise UserError(
                f"A tally needs words or a topic. `/{admin_name} tally delete` removes the whole tally, "
                f"and `/{admin_name} tally topic` gives it a topic."
            )
        t.terms = remaining
        save_tally(t)
        await reply(interaction, f"`{t.name}` words: {', '.join(map(str, t.terms))}")

    @tally.command(name="topic", description="Counts messages about a topic, or stops")
    @app_commands.describe(
        examples="Examples of the topic, separated by commas, e.g. cat, dog, vet (leave out to remove the topic)",
        threshold="How close to the topic a message must be, in %; try /cia-admin tally test to pick one",
    )
    @app_commands.autocomplete(name=tally_names)
    async def tally_topic(
        interaction: discord.Interaction,
        name: str,
        examples: str | None = None,
        threshold: app_commands.Range[int, 1, 100] | None = None,
    ):
        t = get_tally(interaction, name)
        if examples is None and threshold is None:
            if not t.terms:
                raise UserError(f"`{t.name}` has no words, so it needs its topic. Add words first.")
            t.topic = []
            save_tally(t)
            await reply(interaction, f"`{t.name}` has no topic now.")
            return
        if examples is not None:
            t.topic = parse_topic(examples)
        if threshold is not None:
            t.topic_threshold = threshold
        if not t.topic:
            raise UserError(f"`{t.name}` has no topic yet: give `examples` too.")
        save_tally(t)
        text = f"`{t.name}`: {describe_topic(t)}."
        if topics()[1] != "ready":
            text += f" The topic model is {TOPIC_STATES[topics()[1]]}, so it counts only its words until it's ready."
        await reply(interaction, text)

    @tally.command(name="test", description="Shows a message's key words and how it scores on topics")
    @app_commands.describe(text="A message to try")
    async def tally_test(interaction: discord.Interaction, text: app_commands.Range[str, 1, 2000]):
        model, state = topics()
        if model is None:
            raise UserError(f"The topic model is {TOPIC_STATES[state]}.")
        tallies = [t for t in store.tallies(guild_id(interaction)) if t.topic]
        keywords = [text[start:end] for start, end in (spans[0] for spans in model.keywords(text))][:5]
        lines = [f"Key words: {', '.join(keywords) if keywords else 'none'}"]
        if not tallies:
            lines.append(f"No tally has a topic yet: `/{admin_name} tally topic`.")
        else:
            scores = model.scores(text, [t.topic for t in tallies])
            if scores is None:
                lines.append("Too short to score on topics: messages need at least two words.")
            else:
                for t, score in sorted(zip(tallies, scores, strict=True), key=lambda pair: -pair[1]):
                    percent = round(score * 100)
                    verdict = "counts" if score * 100 >= t.topic_threshold else "doesn't count"
                    lines.append(f"- `{t.name}`: {percent}% ({verdict}; from {t.topic_threshold}%)")
        await reply(interaction, "\n".join(lines))

    @tally.command(name="reaction", description="Changes a tally's reaction")
    @app_commands.autocomplete(name=tally_names)
    async def tally_reaction(interaction: discord.Interaction, name: str, reaction: str):
        t = get_tally(interaction, name)
        t.reaction = check_reaction(reaction)
        save_tally(t)
        await reply(interaction, f"`{t.name}` now reacts with {show_reaction(t.reaction)}.")

    @tally.command(name="header", description="Changes the text above a tally's leaderboard, or clears it")
    @app_commands.describe(text="Leave out to have no header")
    @app_commands.autocomplete(name=tally_names)
    async def tally_header(
        interaction: discord.Interaction, name: str, text: app_commands.Range[str, 1, MAX_HEADER_LENGTH] | None = None
    ):
        t = get_tally(interaction, name)
        t.header = (text or "").strip()
        save_tally(t)
        await reply(interaction, f"`{t.name}` header: {t.header}" if t.header else f"`{t.name}` has no header now.")

    @tally.command(name="skip-urls", description="Whether messages with a link count for a tally")
    @app_commands.describe(enabled="true: messages with a link don't count (so a link to a .js file isn't js)")
    @app_commands.autocomplete(name=tally_names)
    async def tally_skip_urls(interaction: discord.Interaction, name: str, enabled: bool):
        t = get_tally(interaction, name)
        t.skip_links = enabled
        save_tally(t)
        how = "Messages with a link don't count" if enabled else "Messages with a link count too"
        await reply(interaction, f"{how} for `{t.name}`.")

    @tally.command(
        name="edit", description="Opens a form with a tally's words, reaction, header, cooldown and links setting"
    )
    @app_commands.autocomplete(name=tally_names)
    async def tally_edit(interaction: discord.Interaction, name: str):
        t = get_tally(interaction, name)
        if len(show_words(t.terms)) > MAX_FIELD_LENGTH:
            raise UserError(
                f"`{t.name}` has too many words to fit in a form. "
                f"Use `/{admin_name} tally words-add` and `words-remove` instead."
            )
        server = guild_id(interaction)

        async def submit(shown: TallyFields, sent: TallyFields) -> str:
            latest = latest_tally(server, t.name)
            return describe_changes(latest, edit_tally(latest, shown, sent))

        await interaction.response.send_modal(TallyForm(t, submit))

    @tally.command(name="edit-topic", description="Opens a form with a tally's topic and threshold, to try messages on")
    @app_commands.autocomplete(name=tally_names)
    async def tally_edit_topic(interaction: discord.Interaction, name: str):
        t = get_tally(interaction, name)
        server = guild_id(interaction)

        async def submit(shown: TopicFields, sent: TopicFields, sample: str) -> str:
            latest = latest_tally(server, t.name)
            changes = edit_topic(latest, shown, sent)
            text = describe_changes(latest, changes)
            if changes and latest.topic and topics()[1] != "ready":
                state = TOPIC_STATES[topics()[1]]
                text += f"\nThe topic model is {state}, so `{t.name}` counts only its words until it's ready."
            if sample.strip():
                text += "\n" + await try_message(latest, sample)
            return text

        await interaction.response.send_modal(TopicForm(t, submit))

    def latest_tally(server: int, name: str) -> Tally:
        # The tally as it is now: another mod may have changed it while the form was open.
        latest = store.tally(server, name)
        if latest is None:
            raise UserError(f"`{name}` was deleted while the form was open. Nothing was changed.")
        return latest

    def describe_changes(t: Tally, changes: list[str]) -> str:
        """Saves t when anything changed, and says what did."""
        if not changes:
            return f"Nothing changed in `{t.name}`."
        save_tally(t)
        return f"Changed `{t.name}`:\n" + "\n".join(f"- {c}" for c in changes)

    async def try_message(t: Tally, sample: str) -> str:
        """How a message scores on t's topic, for the topic form."""
        if not t.topic:
            return f"`{t.name}` has no topic to try the message on."
        model, state = topics()
        if model is None:
            return f"The topic model is {TOPIC_STATES[state]}, so the message couldn't be tried."
        scores = await asyncio.to_thread(model.scores, sample, [t.topic])
        if scores is None:
            return "The message is too short to score: messages need at least two words."
        verdict = "counts" if scores[0] * 100 >= t.topic_threshold else "doesn't count"
        return f"The message scores {round(scores[0] * 100)}%: it {verdict} (from {t.topic_threshold}%)."

    @tally.command(name="cooldown", description="Counts each person at most once per this long (off: no cooldown)")
    @app_commands.describe(duration="Like 30m, 1h or 1d, at most 1w; off turns the cooldown off")
    @app_commands.autocomplete(name=tally_names)
    async def tally_cooldown(interaction: discord.Interaction, name: str, duration: app_commands.Range[str, 1, 30]):
        t = get_tally(interaction, name)
        t.cooldown_s = seconds = parse_cooldown(duration)
        save_tally(t)
        how = f"each person counts at most once every {show_duration(seconds)}" if seconds else "off"
        await reply(interaction, f"`{t.name}` cooldown: {how}.")

    tree.add_command(admin)


def register_import_commands(tree: app_commands.CommandTree, config: Config) -> None:
    """Adds `/<name>-admin emoji import` and the message command (spec 6.3), after register_commands."""
    admin = tree.get_command(f"{config.command_name}-admin")
    assert isinstance(admin, app_commands.Group)
    emoji_group = app_commands.Group(
        name="emoji", description="Custom emojis and stickers: add other servers' to this one", parent=admin
    )

    @emoji_group.command(name="import", description="Adds the custom emojis and stickers of a message to this server")
    @app_commands.describe(
        message="A link to the message: its menu, Copy Message Link",
        name="A name for it, when the message has only one emoji or sticker",
    )
    async def emoji_import(
        interaction: discord.Interaction, message: app_commands.Range[str, 1, 200], name: str | None = None
    ):
        await import_expressions(interaction, await linked_message(interaction, message), name)

    # The message command (spec 6.3): right-click a message, Apps. Discord doesn't put these in groups.
    @app_commands.guild_only()
    @app_commands.default_permissions(manage_messages=True)
    async def import_menu(interaction: discord.Interaction, message: discord.Message):
        # A message given to a command can come without its reactions: read it again when the bot can.
        with contextlib.suppress(discord.HTTPException):
            message = await message.channel.fetch_message(message.id)
        await import_expressions(interaction, message, None)

    tree.add_command(app_commands.ContextMenu(name=IMPORT_MENU, callback=import_menu))
