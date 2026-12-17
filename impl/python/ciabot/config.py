"""Startup configuration read from environment variables (and an optional .env file)."""

from __future__ import annotations

import os
import re
from dataclasses import dataclass, field
from pathlib import Path


class ConfigError(RuntimeError):
    """Raised when a required environment variable is missing or malformed."""


def _optional_int(name: str) -> int | None:
    raw = os.getenv(name, "").strip()
    if not raw:
        return None
    try:
        return int(raw)
    except ValueError as e:
        raise ConfigError(f"{name} must be a number, got {raw!r}") from e


def _guild_id() -> int | None:
    for name in ("CIABOT_GUILD_ID", "CIABOT_DEV_GUILD_ID"):
        value = _optional_int(name)
        if value is not None:
            if value <= 0:
                raise ConfigError(f"{name} must be a server ID, got {value}")
            return value
    return None


COMMAND_NAME = re.compile(r"[a-z0-9_-]{1,26}")
TAKEN_NAMES = {"tally", "leaderboard"}


def _command_name() -> str:
    """The name of the bot's own commands: /<name> and /<name>-admin (spec 2.1)."""
    name = os.getenv("CIABOT_COMMAND_NAME", "").strip().lower() or "cia"
    if not COMMAND_NAME.fullmatch(name):
        raise ConfigError(f"CIABOT_COMMAND_NAME must be 1 to 26 of a-z, 0-9, - and _ (room for -admin), got {name!r}")
    if name in TAKEN_NAMES:
        # Tallies and the leaderboard are subcommands now (spec 6), but spec 2.1 keeps these names
        # free, so a renamed bot can't clash with one that still has /tally or /leaderboard.
        raise ConfigError(f"CIABOT_COMMAND_NAME can't be {name!r}: the spec keeps it for a /{name} command")
    return name


def _topic_model() -> str | None:
    """CIABOT_TOPIC_MODEL: a fastembed model name, or off. Default: a small English model."""
    from .topics import DEFAULT_MODEL

    raw = os.getenv("CIABOT_TOPIC_MODEL", "").strip()
    if raw.lower() in {"off", "none", "false", "0"}:
        return None
    return raw or DEFAULT_MODEL


def _openrouter_models() -> tuple[str, ...]:
    """CIABOT_OPENROUTER_MODELS: the OpenRouter models mods may pick for dossiers, separated by
    commas. Empty: any."""
    from .assessor import MODEL_ID

    models = tuple(dict.fromkeys(m.strip() for m in os.getenv("CIABOT_OPENROUTER_MODELS", "").split(",") if m.strip()))
    for m in models:
        if not MODEL_ID.fullmatch(m):
            raise ConfigError(f"CIABOT_OPENROUTER_MODELS: `{m}` isn't an OpenRouter model ID")
    return models


def _raads_url() -> str:
    """CIABOT_RAADS_URL: where /cia raads take sends people (spec 2.1 and 12), or "" for nowhere."""
    from .raads import read_link

    try:
        return read_link(os.getenv("CIABOT_RAADS_URL", ""))
    except ValueError as e:
        raise ConfigError(f"CIABOT_RAADS_URL {e}") from e


def _sync() -> tuple[int | None, tuple[int, ...]]:
    """CIABOT_SYNC_CHANNEL and CIABOT_SYNC_PEERS (spec 2.1 and 13): both or neither."""
    from .sync import read_peers

    channel = _optional_int("CIABOT_SYNC_CHANNEL")
    raw_peers = os.getenv("CIABOT_SYNC_PEERS", "").strip()
    if channel is None and not raw_peers:
        return None, ()
    if channel is None:
        raise ConfigError("CIABOT_SYNC_PEERS is set, so CIABOT_SYNC_CHANNEL must be too")
    if not 0 < channel < 2**63:
        raise ConfigError(f"CIABOT_SYNC_CHANNEL must be a channel ID, got {channel}")
    if not raw_peers:
        raise ConfigError("CIABOT_SYNC_CHANNEL is set, so CIABOT_SYNC_PEERS must be too")
    try:
        return channel, read_peers(raw_peers)
    except ValueError as e:
        raise ConfigError(f"CIABOT_SYNC_PEERS: {e}") from e


def _sync_roles(
    channel: int | None, sync_peers: tuple[int, ...]
) -> tuple[int | None, tuple[str, ...] | None, tuple[int, ...]]:
    from .sync import read_peers
    from .sync_roles import parse_roles

    guild = _optional_int("CIABOT_SYNC_ROLE_GUILD")
    try:
        roles = parse_roles(os.getenv("CIABOT_SYNC_ROLES", ""))
    except ValueError as exc:
        raise ConfigError(f"CIABOT_SYNC_ROLES: {exc}") from exc
    raw_peers = os.getenv("CIABOT_SYNC_ROLE_PEERS", "").strip()
    if guild is None and roles is None and not raw_peers:
        return None, None, ()
    if guild is None or not 0 < guild < 2**63 or roles is None or channel is None:
        raise ConfigError(
            "CIABOT_SYNC_ROLE_GUILD and CIABOT_SYNC_ROLES must be set with CIABOT_SYNC_CHANNEL and CIABOT_SYNC_PEERS"
        )
    try:
        peers = read_peers(raw_peers) if raw_peers else sync_peers
    except ValueError as exc:
        raise ConfigError(f"CIABOT_SYNC_ROLE_PEERS: {exc}") from exc
    return guild, roles, peers


def _deploy_feed() -> tuple[int | None, int | None]:
    """CIABOT_DEPLOY_FEED and CIABOT_DEPLOY_FEED_AUTHOR (deploy.py): both or neither."""
    channel = _optional_int("CIABOT_DEPLOY_FEED")
    author = _optional_int("CIABOT_DEPLOY_FEED_AUTHOR")
    if channel is None and author is None:
        return None, None
    if channel is None:
        raise ConfigError("CIABOT_DEPLOY_FEED_AUTHOR is set, so CIABOT_DEPLOY_FEED must be too")
    if author is None:
        raise ConfigError("CIABOT_DEPLOY_FEED is set, so CIABOT_DEPLOY_FEED_AUTHOR must be too")
    for name, value in (("CIABOT_DEPLOY_FEED", channel), ("CIABOT_DEPLOY_FEED_AUTHOR", author)):
        if not 0 < value < 2**63:
            raise ConfigError(f"{name} must be an ID, got {value}")
    return channel, author


def _sync_act() -> bool:
    """CIABOT_SYNC_ACT (spec 2.1 and 13.6): true or false, nothing else."""
    raw = os.getenv("CIABOT_SYNC_ACT", "").strip().lower()
    if raw in {"", "true"}:
        return True
    if raw == "false":
        return False
    raise ConfigError(f"CIABOT_SYNC_ACT must be true or false, got {raw!r}")


def db_path_from_env() -> Path:
    return Path(os.getenv("CIABOT_DB") or "data/ciabot.db")


def _bool(name: str, default: bool) -> bool:
    raw = os.getenv(name, "").strip().lower()
    if not raw:
        return default
    return raw in {"1", "true", "yes", "on"}


@dataclass(frozen=True)
class Config:
    # Kept out of repr() so the token never ends up in logs.
    token: str = field(repr=False)
    guild_id: int | None
    is_production: bool
    debug_channel_id: int | None
    db_path: Path
    log_destination: str | None
    log_port: int
    # /<command_name> for anyone, /<command_name>-admin for mods.
    command_name: str = "cia"
    # The topic model for keyword redaction and topic tallies (spec 11), or None for off, and
    # where its files are kept. It's only used when requirements-topics.txt is installed.
    topic_model: str | None = None
    model_dir: Path = Path("data/models")
    # yt-dlp for video uploads (spec 8.8): a path, "" to look for it next to Python and on PATH,
    # or "off". from_env looks for it unless CIABOT_YTDLP says otherwise.
    ytdlp: str = "off"
    # OpenRouter, for dossier assessments written by a model the mods pick (assessor.py, #160): the
    # operator's key ("" for off), and the models mods may pick (empty: any).
    openrouter_key: str = field(default="", repr=False)
    openrouter_models: tuple[str, ...] = ()
    # Where the bot says so when it starts on a build it hasn't announced (announce.py), or None.
    announce_channel_id: int | None = None
    # The page /cia raads take links to (spec 12), or "" for none.
    raads_url: str = ""
    # The private channel to sync the shared server through, and the other bots (spec 13); None for off.
    sync_channel_id: int | None = None
    sync_peers: tuple[int, ...] = ()
    # Whether this bot takes turns acting on the synced server's messages (spec 13.6).
    sync_act: bool = True
    sync_role_guild_id: int | None = None
    sync_roles: tuple[str, ...] | None = None
    sync_role_peers: tuple[int, ...] = ()
    # The channel where the repository's feed posts releases, and the webhook or bot that posts them
    # (deploy.py): a release posted there has the server's updater check at once. None for off.
    deploy_feed_id: int | None = None
    deploy_feed_author: int | None = None

    @classmethod
    def from_env(cls) -> Config:
        # CIABOT_SECRET is the token's original name; DISCORD_TOKEN is the Go version's.
        token = os.getenv("CIABOT_TOKEN") or os.getenv("DISCORD_TOKEN") or os.getenv("CIABOT_SECRET") or ""
        if not token.strip():
            raise ConfigError("CIABOT_TOKEN is not set")

        is_production = _bool("IS_PRODUCTION", default=True)
        debug_channel_id = _optional_int("DEBUG_CHANNEL_ID")
        if not is_production and debug_channel_id is None:
            raise ConfigError(
                "IS_PRODUCTION is false, so DEBUG_CHANNEL_ID must be set: "
                "a non-production bot only acts in that channel"
            )

        sync_channel_id, sync_peers = _sync()
        sync_role_guild_id, sync_roles, sync_role_peers = _sync_roles(sync_channel_id, sync_peers)
        deploy_feed_id, deploy_feed_author = _deploy_feed()
        announce_channel_id = _optional_int("CIABOT_ANNOUNCE_CHANNEL_ID")
        if announce_channel_id is not None and announce_channel_id <= 0:
            raise ConfigError(f"CIABOT_ANNOUNCE_CHANNEL_ID must be a channel ID, got {announce_channel_id}")

        return cls(
            token=token.strip(),
            guild_id=_guild_id(),
            is_production=is_production,
            debug_channel_id=debug_channel_id,
            db_path=db_path_from_env(),
            log_destination=os.getenv("LOG_DESTINATION") or None,
            log_port=_optional_int("LOG_PORT") or 514,
            command_name=_command_name(),
            topic_model=_topic_model(),
            model_dir=Path(os.getenv("CIABOT_MODEL_DIR") or "data/models"),
            ytdlp=os.getenv("CIABOT_YTDLP", "").strip(),
            openrouter_key=os.getenv("CIABOT_OPENROUTER_KEY", "").strip(),
            openrouter_models=_openrouter_models(),
            announce_channel_id=announce_channel_id,
            raads_url=_raads_url(),
            sync_channel_id=sync_channel_id,
            sync_peers=sync_peers,
            sync_act=_sync_act(),
            sync_role_guild_id=sync_role_guild_id,
            sync_roles=sync_roles,
            sync_role_peers=sync_role_peers,
            deploy_feed_id=deploy_feed_id,
            deploy_feed_author=deploy_feed_author,
        )
