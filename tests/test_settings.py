import json

import pytest

from ciabot.settings import Settings, SettingsStore


def test_round_trip(tmp_path):
    store = SettingsStore(tmp_path / "data" / "settings.json")
    store.load()
    store.settings.trigger_words.add("glow")
    store.settings.channel_blacklist.add(123456789012345678)
    store.save()

    fresh = SettingsStore(store.path)
    fresh.load()
    assert fresh.settings.trigger_words == {"glow"}
    assert fresh.settings.channel_blacklist == {123456789012345678}


def test_missing_file_creates_defaults(tmp_path):
    store = SettingsStore(tmp_path / "nested" / "settings.json")
    store.load()
    assert store.path.exists()
    assert store.settings == Settings()


def test_reads_first_python_version_file(tmp_path):
    # jsonpickle sets, and channel IDs saved as strings.
    path = tmp_path / "settings.json"
    path.write_text(
        json.dumps(
            {
                "redaction_chance": 0.1,
                "trigger_words": {"py/set": ["Glow"]},
                "channel_blacklist": {"py/set": ["123456789012345678"]},
                "debug_channel_id": "123456789012345679",
            }
        )
    )
    store = SettingsStore(path)
    store.load()
    assert store.settings.redaction_chance == 0.1
    assert store.settings.trigger_words == {"glow"}
    assert store.settings.channel_blacklist == {123456789012345678}
    assert store.settings.debug_channel_id == 123456789012345679


def test_reads_dotnet_version_file(tmp_path):
    path = tmp_path / "settings.json"
    path.write_text(json.dumps({"SelectionChance": 0.02, "BypassPrefix": "!!", "ChannelWhitelist": ["1" * 18]}))
    store = SettingsStore(path)
    store.load()
    assert store.settings.selection_chance == 0.02
    assert store.settings.bypass_prefix == "!!"
    assert store.settings.channel_whitelist == {int("1" * 18)}


def test_invalid_values_fall_back_to_defaults(tmp_path):
    path = tmp_path / "settings.json"
    path.write_text(json.dumps({"redaction_chance": 5, "bypass_prefix": ""}))
    store = SettingsStore(path)
    store.load()
    assert store.settings.redaction_chance == Settings().redaction_chance
    assert store.settings.bypass_prefix == ">>"


def test_corrupt_file_is_not_overwritten(tmp_path):
    path = tmp_path / "settings.json"
    path.write_text("{not json")
    store = SettingsStore(path)
    with pytest.raises(json.JSONDecodeError):
        store.load()
    assert path.read_text() == "{not json"


def test_timeout():
    assert Settings(timeout_expiration=200).is_timed_out(now=100)
    assert not Settings(timeout_expiration=50).is_timed_out(now=100)
