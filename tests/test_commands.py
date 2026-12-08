import time

import pytest
from discord import app_commands

from ciabot.commands import is_admin, parse_channel_ids, parse_words, register_commands

from .conftest import make_config, make_interaction, make_member, run


@pytest.fixture
def tree_and_store(tmp_path, store):
    tree = app_commands.CommandTree.__new__(app_commands.CommandTree)
    commands = {}
    tree.command = lambda name, description: _collector(commands, name, description)
    tree.get_commands = lambda: list(commands.values())
    register_commands(tree, store, make_config(tmp_path, admin_id=1))
    return commands, store


def _collector(commands, name, description):
    def decorator(func):
        cmd = app_commands.Command(name=name, description=description, callback=func)
        commands[name] = cmd
        return cmd

    return decorator


def call(commands, name, user, *args):
    interaction = make_interaction(user)
    run(commands[name].callback(interaction, *args))
    return interaction.response.send_message.call_args.args[0]


def test_is_admin():
    assert is_admin(make_member(1), admin_id=1)
    assert is_admin(make_member(administrator=True), admin_id=1)
    assert is_admin(make_member(manage_messages=True), admin_id=1)
    assert is_admin(make_member(roles=["Moderators"]), admin_id=1)
    assert is_admin(make_member(roles=["mod"]), admin_id=1)
    assert not is_admin(make_member(roles=["Modern Art Fans"]), admin_id=1)
    assert not is_admin(make_member(), admin_id=1)


def test_parsers():
    assert parse_channel_ids("<#123456789012345678>, 223456789012345678 junk 12") == {
        123456789012345678,
        223456789012345678,
    }
    assert parse_words("Glow, CIA  fed") == {"glow", "cia", "fed"}


def test_timeout_needs_admin(tree_and_store):
    commands, store = tree_and_store
    assert "permission" in call(commands, "bot-timeout", make_member(), 30)
    assert not store.settings.is_timed_out()

    call(commands, "bot-timeout", make_member(administrator=True), 30)
    assert store.settings.timeout_expiration == pytest.approx(time.time() + 1800, abs=5)

    assert "already" in call(commands, "bot-timeout", make_member(administrator=True), 30)
    call(commands, "end-timeout", make_member(administrator=True))
    assert not store.settings.is_timed_out()


def test_timeout_range_is_declared(tree_and_store):
    # Discord itself rejects values outside the declared range before the command runs.
    commands, _ = tree_and_store
    (duration,) = commands["bot-timeout"].parameters
    assert (duration.min_value, duration.max_value) == (5, 360)


def test_selection_chance_command_changes_selection_chance(tree_and_store):
    commands, store = tree_and_store
    call(commands, "set-selected-chance", make_member(administrator=True), 2.5)
    assert store.settings.selection_chance == 0.025
    saved = store.path.read_text()
    assert '"selection_chance": 0.025' in saved


def test_whitelist_commands(tree_and_store):
    commands, store = tree_and_store
    admin = make_member(administrator=True)
    call(commands, "add-channels-to-whitelist", admin, "<#123456789012345678> 223456789012345678")
    assert store.settings.channel_whitelist == {123456789012345678, 223456789012345678}
    call(commands, "remove-channels-from-whitelist", admin, "123456789012345678")
    assert store.settings.channel_whitelist == {223456789012345678}


def test_trigger_words_are_normalized(tree_and_store):
    commands, store = tree_and_store
    call(commands, "add-trigger-words", make_member(administrator=True), "Glow, FED")
    assert store.settings.trigger_words == {"glow", "fed"}


def test_failed_save_rolls_back(tree_and_store, monkeypatch):
    commands, store = tree_and_store

    def broken_save():
        raise OSError("read-only file system")

    monkeypatch.setattr(store, "save", broken_save)
    msg = call(commands, "add-trigger-words", make_member(administrator=True), "glow")
    assert "nothing was changed" in msg
    assert store.settings.trigger_words == set()


def test_help_lists_real_command_names(tree_and_store):
    commands, _ = tree_and_store
    text = call(commands, "help", make_member())
    for name in commands:
        assert f"`/{name}`" in text
    assert "/add-trigger-word`" not in text


def test_setting_commands_use_set_verb(tree_and_store):
    # Issue #34: settings are changed with set-* commands, not change-*.
    commands, _ = tree_and_store
    assert not [name for name in commands if name.startswith("change-")]
    assert {"set-bypass-prefix", "set-selected-chance", "set-redacted-chance", "set-trigger-word-chance"} <= set(
        commands
    )
    assert "set-debug-channel-id" in commands
