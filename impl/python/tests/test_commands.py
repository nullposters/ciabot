import time

import pytest
from discord import app_commands

from ciabot.bot import CiaBot
from ciabot.commands import UserError, check_reaction, parse_channel_ids, parse_duration, parse_terms
from ciabot.matching import Term
from ciabot.store import FOREVER

from .conftest import GUILD_ID, make_config, make_interaction, run


@pytest.fixture
def tree(tmp_path, store):
    return CiaBot(make_config(tmp_path, admin_id=1), store).tree


def command(tree, path):
    names = path.split()
    cmd = tree.get_command(names[0])
    for name in names[1:]:
        cmd = cmd.get_command(name)
    return cmd


def call(tree, path, *args, mod=True, **kwargs):
    interaction = make_interaction(manage_messages=mod)
    try:
        run(command(tree, path).callback(interaction, *args, **kwargs))
    except UserError as e:
        return f"ERROR: {e}"
    return interaction.response.send_message.call_args.args[0]


def test_command_names(tree):
    names = {c.qualified_name for c in tree.walk_commands() if isinstance(c, app_commands.Command)}
    assert {"cia status", "cia pause", "cia resume", "cia set", "cia words add", "cia channels allow"} <= names
    assert {"tally create", "tally words-add", "tally cooldown", "leaderboard"} <= names
    # Issue #34: settings are changed with set, not change-*.
    assert not [n for n in names if "change" in n]


def test_settings_need_manage_messages(tree, store):
    assert "Manage Messages" in call(tree, "cia words add", "glow", mod=False)
    assert store.guild(GUILD_ID).triggers == []
    # The bot's owner (CIABOT_ADMIN_ID=1) can always.
    interaction = make_interaction(user_id=1)
    run(command(tree, "cia words add").callback(interaction, "glow"))
    assert store.guild(GUILD_ID).triggers == [Term("glow")]


def test_status_is_for_everyone(tree):
    text = call(tree, "cia status", mod=False)
    assert "**on**" in text and "20%" in text and "Tallies: 1" in text


def test_pause_and_resume(tree, store):
    call(tree, "cia pause", "2h")
    assert store.guild(GUILD_ID).paused_until == pytest.approx(time.time() + 7200, abs=5)
    assert "paused" in call(tree, "cia status", mod=False)
    call(tree, "cia pause", "forever")
    assert store.guild(GUILD_ID).paused_until == FOREVER
    call(tree, "cia resume")
    assert not store.guild(GUILD_ID).is_paused()


def test_set_validates_everything(tree, store):
    msg = call(tree, "cia set", base_chance=95.0)
    assert msg.startswith("ERROR: Nothing was changed") and "max chance" in msg
    call(tree, "cia set", base_chance=30.0, random_chance=0.0, bypass_prefix="!!")
    s = store.guild(GUILD_ID)
    assert (s.base_chance, s.random_chance, s.bypass_prefix) == (0.3, 0.0, "!!")
    assert call(tree, "cia set").startswith("ERROR: Pick at least one")


def test_words(tree, store):
    call(tree, "cia words add", "Glow, dirty  bomb")
    call(tree, "cia words add", "js", match="substring")
    assert store.guild(GUILD_ID).triggers == [Term("glow"), Term("dirty bomb"), Term("js", "substring")]
    call(tree, "cia words remove", "glow")
    assert "dirty bomb" in call(tree, "cia words list")


def test_styles(tree, store):
    call(tree, "cia styles add", "`[REDACTED BY THE ILLUMINATI]`")
    assert "[REDACTED BY THE ILLUMINATI]" in store.guild(GUILD_ID).styles
    call(tree, "cia styles remove", "[REDACTED BY THE ILLUMINATI]")
    assert call(tree, "cia styles remove", "nope").startswith("ERROR")
    for style in list(store.guild(GUILD_ID).styles):
        result = call(tree, "cia styles remove", style)
    assert "at least one style" in result
    call(tree, "cia styles reset")
    assert len(store.guild(GUILD_ID).styles) == 15


def test_channels(tree, store):
    A, B, C = 123456789012345678, 223456789012345678, 323456789012345678
    assert call(tree, "cia channels allow", f"<#{A}> {B}").startswith("Redacting only in")
    s = store.guild(GUILD_ID)
    assert (s.channel_mode, s.channels) == ("allow", {A, B})
    # The other mode is refused while the list has channels, and so is a listed channel.
    assert "Clear it first" in call(tree, "cia channels deny", str(C))
    assert "Already listed" in call(tree, "cia channels allow", str(A))
    assert store.guild(GUILD_ID).channels == {A, B}
    call(tree, "cia channels clear", f"{A} {B}")
    s = store.guild(GUILD_ID)
    # An emptied list means everywhere, never "nowhere".
    assert (s.channel_mode, s.channels) == ("all", set())
    call(tree, "cia channels deny", str(C))
    assert (store.guild(GUILD_ID).channel_mode, store.guild(GUILD_ID).channels) == ("deny", {C})
    call(tree, "cia channels clear")
    assert store.guild(GUILD_ID).channel_mode == "all"
    assert call(tree, "cia channels list", mod=False) == "Redacting everywhere."


def test_tallies(tree, store):
    call(tree, "tally create", "DotNet", ".net, dotnet", "<:dotnet:123456789012345678>", header="Kings of Microsoft")
    t = store.tally(GUILD_ID, "dotnet")
    assert t.terms == [Term(".net"), Term("dotnet")] and t.header == "Kings of Microsoft"
    assert call(tree, "tally create", "dotnet", "x", "bad").startswith("ERROR")
    call(tree, "tally words-add", "dotnet", "csharp")
    call(tree, "tally cooldown", "dotnet", 60)
    assert store.tally(GUILD_ID, "dotnet").cooldown_s == 60
    store.count(store.tally(GUILD_ID, "dotnet"), 5)
    board = call(tree, "leaderboard", "dotnet", mod=False)
    assert board.startswith("Kings of Microsoft") and "<@5>: 1" in board
    call(tree, "tally delete", "dotnet")
    assert store.tally(GUILD_ID, "dotnet") is None
    assert call(tree, "leaderboard", "dotnet", mod=False).startswith("ERROR: There's no tally")


def test_help_lists_commands(tree):
    text = call(tree, "cia help", mod=False)
    assert "`/cia pause`" in text and "`/tally create`" in text


def test_parse_duration():
    assert parse_duration("2h") == 7200
    assert parse_duration("1d 12h") == 129600
    assert parse_duration("90") == 5400
    assert parse_duration("forever") is None
    for bad in ("soon", "0m", ""):
        with pytest.raises(UserError):
            parse_duration(bad)


def test_parsers():
    assert parse_channel_ids("<#123456789012345678>, 223456789012345678 junk 12") == {
        123456789012345678,
        223456789012345678,
    }
    assert parse_terms("Glow, dirty bomb, glow") == [Term("glow"), Term("dirty bomb")]
    assert check_reaction("BAD") == "bad"
    for bad in ("hello world", "aa", "x" * 21, ""):
        with pytest.raises(UserError):
            check_reaction(bad)
