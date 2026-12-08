"""Runtime settings that admins change with slash commands, persisted to a JSON file."""

from __future__ import annotations

import json
import logging
import os
import re
import tempfile
import time
from dataclasses import asdict, dataclass, field, fields
from pathlib import Path
from typing import Any

logger = logging.getLogger(__name__)

CHANCE_KEYS = ("redaction_chance", "selection_chance", "trigger_word_chance")
CHANNEL_SET_KEYS = ("channel_blacklist", "channel_whitelist")


@dataclass
class Settings:
    # Chance that any message is picked for redaction.
    selection_chance: float = 0.005
    # Chance that each word of a picked message is redacted.
    redaction_chance: float = 0.08
    # Chance that each trigger word in a message is redacted.
    trigger_word_chance: float = 0.1
    trigger_words: set[str] = field(default_factory=set)
    bypass_prefix: str = ">>"
    channel_blacklist: set[int] = field(default_factory=set)
    # When not empty, the bot only redacts in these channels.
    channel_whitelist: set[int] = field(default_factory=set)
    # Unix time until which the bot is in timeout.
    timeout_expiration: float = 0
    # Where a non-production bot acts. None means the DEBUG_CHANNEL_ID variable.
    debug_channel_id: int | None = None

    def is_timed_out(self, now: float | None = None) -> bool:
        return self.timeout_expiration > (time.time() if now is None else now)

    def to_json(self) -> dict[str, Any]:
        data = asdict(self)
        for key, value in data.items():
            if isinstance(value, set):
                data[key] = sorted(value)
        return data

    @classmethod
    def from_json(cls, raw: dict[str, Any]) -> Settings:
        """Builds settings from a saved file, tolerating files written by older versions of the bot."""
        data = {_snake_case(k): _unwrap_jsonpickle(v) for k, v in raw.items()}
        settings = cls()
        known = {f.name for f in fields(cls)}
        for key, value in data.items():
            if key not in known:
                continue
            try:
                setattr(settings, key, _coerce(key, value))
            except (TypeError, ValueError):
                logger.warning("Ignoring invalid saved value for %s: %r", key, value)
        return settings


def _snake_case(key: str) -> str:
    # The .NET version of the bot saved keys in PascalCase.
    return re.sub(r"(?<!^)(?=[A-Z])", "_", key).lower()


def _unwrap_jsonpickle(value: Any) -> Any:
    # The first Python version saved sets with jsonpickle, as {"py/set": [...]}.
    if isinstance(value, dict) and "py/set" in value:
        return value["py/set"]
    return value


def _coerce(key: str, value: Any) -> Any:
    if key in CHANCE_KEYS:
        chance = float(value)
        if not 0 <= chance <= 1:
            raise ValueError(f"{key} must be between 0 and 1")
        return chance
    if key in CHANNEL_SET_KEYS:
        return {int(v) for v in value}
    if key == "trigger_words":
        return {normalize_word(str(v)) for v in value if normalize_word(str(v))}
    if key == "bypass_prefix":
        if not isinstance(value, str) or not value:
            raise ValueError("bypass_prefix must be a non-empty string")
        return value
    if key == "timeout_expiration":
        return float(value or 0)
    if key == "debug_channel_id":
        return int(value) if value not in (None, "") else None
    return value


def normalize_word(word: str) -> str:
    """Lowercases a word and strips the punctuation around it, so 'Glow,' matches the trigger word 'glow'."""
    return word.strip().strip(".,!?;:'\"()[]{}<>*_~`|").lower()


class SettingsStore:
    """Holds the current settings and writes them to disk whenever they change."""

    def __init__(self, path: Path):
        self.path = path
        self.settings = Settings()

    def load(self) -> Settings:
        if self.path.exists():
            try:
                raw = json.loads(self.path.read_text(encoding="utf-8"))
                self.settings = Settings.from_json(raw)
                logger.info("Loaded settings from %s", self.path)
            except (OSError, json.JSONDecodeError):
                logger.exception("Could not read %s; keeping the current settings", self.path)
                raise
        else:
            logger.info("No settings file at %s; using defaults", self.path)
            self.settings = Settings()
            self.save()
        return self.settings

    def save(self) -> None:
        """Writes the settings atomically, so a crash mid-write never leaves a half-written file."""
        self.path.parent.mkdir(parents=True, exist_ok=True)
        fd, tmp = tempfile.mkstemp(dir=self.path.parent, prefix=".settings-", suffix=".tmp")
        try:
            with os.fdopen(fd, "w", encoding="utf-8") as f:
                json.dump(self.settings.to_json(), f, indent=2)
                f.write("\n")
            os.replace(tmp, self.path)
        except BaseException:
            Path(tmp).unlink(missing_ok=True)
            raise
