import pytest

from ciabot.config import Config, ConfigError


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
