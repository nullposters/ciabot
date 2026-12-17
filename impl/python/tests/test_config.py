from pathlib import Path

import pytest

from ciabot.config import Config, ConfigError

VARIABLES = [
    "CIABOT_TOKEN",
    "DISCORD_TOKEN",
    "CIABOT_SECRET",
    "IS_PRODUCTION",
    "DEBUG_CHANNEL_ID",
    "CIABOT_DB",
    "LOG_DESTINATION",
    "LOG_PORT",
    "CIABOT_GUILD_ID",
    "CIABOT_DEV_GUILD_ID",
    "CIABOT_ANNOUNCE_CHANNEL_ID",
    "CIABOT_OPENROUTER_MODELS",
    "CIABOT_TOPIC_MODEL",
    "CIABOT_SYNC_CHANNEL",
    "CIABOT_SYNC_PEERS",
    "CIABOT_SYNC_ACT",
    "CIABOT_DEPLOY_FEED",
    "CIABOT_DEPLOY_FEED_AUTHOR",
    "CIABOT_COMMAND_NAME",
    "CIABOT_YTDLP",
    "CIABOT_RAADS_URL",
    "CIABOT_MODEL_DIR",
    "CIABOT_OPENROUTER_KEY",
]


@pytest.fixture(autouse=True)
def _clean_env(monkeypatch):
    # Start every test from none of the bot's variables, whatever the machine running them has set.
    for name in VARIABLES:
        monkeypatch.delenv(name, raising=False)


def error() -> str:
    with pytest.raises(ConfigError) as e:
        Config.from_env()
    return str(e.value)


def test_token_never_in_repr(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "super-secret-token")
    config = Config.from_env()
    assert "super-secret-token" not in repr(config) and "super-secret-token" not in str(config)


def test_go_version_names_work(monkeypatch):
    monkeypatch.delenv("CIABOT_TOKEN", raising=False)
    monkeypatch.setenv("DISCORD_TOKEN", "t")
    monkeypatch.setenv("CIABOT_DEV_GUILD_ID", "123")
    config = Config.from_env()
    assert config.token == "t" and config.guild_id == 123


def test_errors(monkeypatch):
    for name in ("CIABOT_TOKEN", "DISCORD_TOKEN", "CIABOT_SECRET"):
        monkeypatch.delenv(name, raising=False)
    with pytest.raises(ConfigError):
        Config.from_env()
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.setenv("IS_PRODUCTION", "false")
    monkeypatch.delenv("DEBUG_CHANNEL_ID", raising=False)
    with pytest.raises(ConfigError, match="DEBUG_CHANNEL_ID"):
        Config.from_env()


def test_guild_id_must_be_a_server_id(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.setenv("CIABOT_GUILD_ID", "0")
    with pytest.raises(ConfigError, match="CIABOT_GUILD_ID"):
        Config.from_env()
    monkeypatch.setenv("CIABOT_GUILD_ID", "abc")
    with pytest.raises(ConfigError, match="CIABOT_GUILD_ID"):
        Config.from_env()


def test_command_name(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.delenv("CIABOT_COMMAND_NAME", raising=False)
    assert Config.from_env().command_name == "cia"
    monkeypatch.setenv("CIABOT_COMMAND_NAME", "  NSA ")
    assert Config.from_env().command_name == "nsa"
    monkeypatch.setenv("CIABOT_COMMAND_NAME", "a" * 26)
    assert Config.from_env().command_name == "a" * 26
    # Discord's 32-character limit, leaving room for -admin; no clash with the bot's other commands.
    for bad in ("a" * 27, "no spaces", "nsa!", "tally", "Leaderboard"):
        monkeypatch.setenv("CIABOT_COMMAND_NAME", bad)
        with pytest.raises(ConfigError, match="CIABOT_COMMAND_NAME"):
            Config.from_env()


def test_ytdlp(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.delenv("CIABOT_YTDLP", raising=False)
    assert Config.from_env().ytdlp == ""  # look for it
    monkeypatch.setenv("CIABOT_YTDLP", " off ")
    assert Config.from_env().ytdlp == "off"


def test_topic_model(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.delenv("CIABOT_TOPIC_MODEL", raising=False)
    monkeypatch.delenv("CIABOT_MODEL_DIR", raising=False)
    config = Config.from_env()
    assert config.topic_model == "sentence-transformers/all-MiniLM-L6-v2"
    assert str(config.model_dir) == "data/models"
    monkeypatch.setenv("CIABOT_TOPIC_MODEL", "Off")
    monkeypatch.setenv("CIABOT_MODEL_DIR", "/app/models")
    config = Config.from_env()
    assert config.topic_model is None and str(config.model_dir) == "/app/models"


def test_raads_url(monkeypatch):
    # The values themselves are in spec/cases/raads.json (links); this checks the variable is read.
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.delenv("CIABOT_RAADS_URL", raising=False)
    assert Config.from_env().raads_url == ""
    monkeypatch.setenv("CIABOT_RAADS_URL", " https://raads.example/test ")
    assert Config.from_env().raads_url == "https://raads.example/test"
    monkeypatch.setenv("CIABOT_RAADS_URL", "http://raads.example/test")
    with pytest.raises(ConfigError, match="CIABOT_RAADS_URL"):
        Config.from_env()


def test_defaults(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", " t ")
    config = Config.from_env()
    assert (config.token, config.guild_id, config.is_production, config.debug_channel_id) == ("t", None, True, None)
    assert (config.db_path, config.log_destination, config.log_port) == (Path("data/ciabot.db"), None, 514)
    monkeypatch.setenv("LOG_DESTINATION", "")
    assert Config.from_env().log_destination is None


def test_every_variable_is_read(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.setenv("IS_PRODUCTION", "false")
    monkeypatch.setenv("DEBUG_CHANNEL_ID", "42")
    monkeypatch.setenv("CIABOT_DB", "/var/lib/ciabot/bot.db")
    monkeypatch.setenv("LOG_DESTINATION", "logs.example")
    monkeypatch.setenv("LOG_PORT", "1514")
    config = Config.from_env()
    assert (config.is_production, config.debug_channel_id) == (False, 42)
    assert (config.db_path, config.log_destination, config.log_port) == (
        Path("/var/lib/ciabot/bot.db"),
        "logs.example",
        1514,
    )


def test_token_names_and_missing_token(monkeypatch):
    monkeypatch.setenv("CIABOT_SECRET", " s ")
    assert Config.from_env().token == "s"
    monkeypatch.setenv("CIABOT_SECRET", "  ")
    assert error() == "CIABOT_TOKEN is not set"


def test_non_production_needs_a_debug_channel(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.setenv("IS_PRODUCTION", "false")
    assert error() == (
        "IS_PRODUCTION is false, so DEBUG_CHANNEL_ID must be set: a non-production bot only acts in that channel"
    )


@pytest.mark.parametrize(
    ("raw", "expected"),
    [
        ("1", True),
        ("true", True),
        (" TRUE ", True),
        ("Yes", True),
        ("on", True),
        ("false", False),
        ("0", False),
        ("no", False),
    ],
)
def test_is_production_values(monkeypatch, raw, expected):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.setenv("DEBUG_CHANNEL_ID", "42")
    monkeypatch.setenv("IS_PRODUCTION", raw)
    assert Config.from_env().is_production is expected


@pytest.mark.parametrize("raw", ["off", "OFF", "none", "None", "false", "FALSE", "0"])
def test_topic_model_off(monkeypatch, raw):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.setenv("CIABOT_TOPIC_MODEL", raw)
    assert Config.from_env().topic_model is None


def test_openrouter_models(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.setenv("CIABOT_OPENROUTER_MODELS", " a/b , ,c/d,a/b")
    assert Config.from_env().openrouter_models == ("a/b", "c/d")
    monkeypatch.setenv("CIABOT_OPENROUTER_MODELS", "a/b,no spaces")
    assert error() == "CIABOT_OPENROUTER_MODELS: `no spaces` isn't an OpenRouter model ID"


@pytest.mark.parametrize("name", ["CIABOT_GUILD_ID", "CIABOT_ANNOUNCE_CHANNEL_ID"])
def test_smallest_ids_are_accepted(monkeypatch, name):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.setenv(name, "1")
    config = Config.from_env()
    assert (config.guild_id if name == "CIABOT_GUILD_ID" else config.announce_channel_id) == 1
    monkeypatch.setenv(name, "0")
    assert error().startswith(f"{name} must be")


# The largest ID Discord can have; one more is out of range.
LARGEST = str(2**63 - 1)
TOO_LARGE = str(2**63)


def test_sync_channel(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.setenv("CIABOT_SYNC_PEERS", "5, 6")
    assert error() == "CIABOT_SYNC_PEERS is set, so CIABOT_SYNC_CHANNEL must be too"
    for good in ("1", LARGEST):
        monkeypatch.setenv("CIABOT_SYNC_CHANNEL", good)
        config = Config.from_env()
        assert (config.sync_channel_id, config.sync_peers) == (int(good), (5, 6))
    for bad in ("0", TOO_LARGE):
        monkeypatch.setenv("CIABOT_SYNC_CHANNEL", bad)
        assert error() == f"CIABOT_SYNC_CHANNEL must be a channel ID, got {bad}"
    monkeypatch.setenv("CIABOT_SYNC_CHANNEL", "1")
    monkeypatch.delenv("CIABOT_SYNC_PEERS")
    assert error() == "CIABOT_SYNC_CHANNEL is set, so CIABOT_SYNC_PEERS must be too"


def test_deploy_feed(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    assert (Config.from_env().deploy_feed_id, Config.from_env().deploy_feed_author) == (None, None)
    monkeypatch.setenv("CIABOT_DEPLOY_FEED_AUTHOR", "7")
    assert error() == "CIABOT_DEPLOY_FEED_AUTHOR is set, so CIABOT_DEPLOY_FEED must be too"
    monkeypatch.delenv("CIABOT_DEPLOY_FEED_AUTHOR")
    monkeypatch.setenv("CIABOT_DEPLOY_FEED", "7")
    assert error() == "CIABOT_DEPLOY_FEED is set, so CIABOT_DEPLOY_FEED_AUTHOR must be too"
    for name, other in (
        ("CIABOT_DEPLOY_FEED", "CIABOT_DEPLOY_FEED_AUTHOR"),
        ("CIABOT_DEPLOY_FEED_AUTHOR", "CIABOT_DEPLOY_FEED"),
    ):
        monkeypatch.setenv(other, "7")
        for good in ("1", LARGEST):
            monkeypatch.setenv(name, good)
            config = Config.from_env()
            assert {config.deploy_feed_id, config.deploy_feed_author} == {int(good), 7}
        for bad in ("0", TOO_LARGE):
            monkeypatch.setenv(name, bad)
            assert error() == f"{name} must be an ID, got {bad}"
        monkeypatch.setenv(name, "7")
