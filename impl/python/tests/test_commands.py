import time
from types import SimpleNamespace
from unittest.mock import AsyncMock

import discord
import pytest
from discord import app_commands

from ciabot.bot import CiaBot
from ciabot.commands import (
    UserError,
    check_reaction,
    parse_pause,
    parse_terms,
    parse_words,
    show_duration,
    show_words,
)
from ciabot.embeds import Rule
from ciabot.matching import Term
from ciabot.store import FOREVER
from ciabot.tallies import show_reaction
from ciabot.topics import Topics

from .conftest import GUILD_ID, fake_embed, make_config, make_interaction, run

A, B, C = 123456789012345678, 223456789012345678, 323456789012345678


@pytest.fixture
def tree(tmp_path, store):
    return CiaBot(make_config(tmp_path), store).tree


def command(tree, path):
    names = path.split()
    cmd = tree.get_command(names[0])
    for name in names[1:]:
        cmd = cmd.get_command(name)
    return cmd


def call_full(tree, path, *args, **kwargs):
    interaction = make_interaction()
    try:
        run(command(tree, path).callback(interaction, *args, **kwargs))
    except UserError as e:
        return f"ERROR: {e}", {}
    sent = interaction.response.send_message.call_args
    return sent.args[0], sent.kwargs


def call(tree, path, *args, **kwargs):
    return call_full(tree, path, *args, **kwargs)[0]


def channel(channel_id):
    return SimpleNamespace(id=channel_id)


def test_command_names(tree):
    names = {c.qualified_name for c in tree.walk_commands() if isinstance(c, app_commands.Command)}
    assert {"cia status", "cia help", "cia leaderboard"} <= names
    assert {"cia-admin pause", "cia-admin resume", "cia-admin set", "cia-admin export", "cia-admin import"} <= names
    assert "cia-admin words add-bulk" in names
    assert {f"cia-admin embeds {c}" for c in ("add", "remove", "list", "sticker")} <= names
    for group in ("words", "styles", "channels"):
        assert {f"cia-admin {group} list"} <= names
    assert {"cia-admin channels allow", "cia-admin channels deny", "cia-admin channels clear"} <= names
    assert {"cia-admin tally create", "cia-admin tally words-add", "cia-admin tally cooldown"} <= names
    # Spec 6: /cia has nothing that changes settings. Dossiers (spec 10) and RAADS-R scores
    # (spec 12) are each person's own business.
    dossier = {f"cia dossier {c}" for c in ("enlist", "forget", "view")}
    raads = {f"cia raads {c}" for c in ("set", "view", "forget", "take", "leaderboard")}
    everyone = {"cia status", "cia help", "cia leaderboard", *dossier, *raads}
    assert {n for n in names if n.startswith("cia ")} == everyone
    assert {f"cia-admin dossiers {c}" for c in ("add-interest", "remove-interest", "interests")} <= names
    # Everything sits under the two groups: one for anyone, one for mods.
    assert {c.name for c in tree.get_commands()} == {"cia", "cia-admin"}


def test_mod_commands_are_gated_by_discord(tree):
    # Spec 6: who may use them is Discord's call, through default_member_permissions.
    assert tree.get_command("cia-admin").default_permissions == discord.Permissions(manage_messages=True)
    assert tree.get_command("cia").default_permissions is None


def test_status_wording(tree, store):
    assert "**watching**" in call(tree, "cia status")
    assert "Bypass prefix: `>>`" in call(tree, "cia status")
    call(tree, "cia-admin set", bypass_prefix="off")
    assert "Bypass prefix: off" in call(tree, "cia status")
    call(tree, "cia-admin pause", "forever")
    assert "**paused until resumed**" in call(tree, "cia status")
    call(tree, "cia-admin pause", "2h")
    assert "**paused until <t:" in call(tree, "cia status")
    call(tree, "cia-admin set", enabled=False)
    # Off wins over paused.
    assert "**off**" in call(tree, "cia status")


def test_pause_and_resume(tree, store):
    call(tree, "cia-admin pause", "2h")
    assert store.guild(GUILD_ID).paused_until == pytest.approx(time.time() + 7200, abs=5)
    call(tree, "cia-admin pause", "FOREVER")
    assert store.guild(GUILD_ID).paused_until == FOREVER
    assert call(tree, "cia-admin resume") == "The agency is back at work."
    assert not store.guild(GUILD_ID).is_paused()
    assert call(tree, "cia-admin resume") == "Redaction wasn't paused."


def test_set(tree, store):
    assert call(tree, "cia-admin set", base_chance=95).startswith("ERROR: Not saved")
    text = call(tree, "cia-admin set", base_chance=30, random_chance=0.0, bypass_prefix="!!")
    assert "Base chance: 20% → 30%" in text and "→ `!!`" in text
    s = store.guild(GUILD_ID)
    assert (s.base_chance, s.random_chance, s.bypass_prefix) == (0.3, 0.0, "!!")
    assert "→ off" in call(tree, "cia-admin set", bypass_prefix="OFF")
    assert store.guild(GUILD_ID).bypass_prefix == ""
    # Trimmed, like Go; inner spaces are fine.
    assert "→ `a b`" in call(tree, "cia-admin set", bypass_prefix=" a b ")
    assert call(tree, "cia-admin set", bypass_prefix="x" * 11).startswith("ERROR: Not saved")
    assert call(tree, "cia-admin set").startswith("ERROR: Nothing to change")


def test_words(tree, store):
    call(tree, "cia-admin words add", "  Glow ")
    call(tree, "cia-admin words add", "dirty   bomb")
    call(tree, "cia-admin words add", "js", match="substring")
    assert store.guild(GUILD_ID).triggers == [Term("Glow"), Term("dirty bomb"), Term("js", "substring")]
    # Duplicates are found case-insensitively, whatever the mode.
    assert "already a trigger word" in call(tree, "cia-admin words add", "GLOW", match="substring")
    call(tree, "cia-admin words remove", "glow")
    assert "isn't a trigger word" in call(tree, "cia-admin words remove", "glow")
    assert "dirty bomb" in call(tree, "cia-admin words list")


def test_long_lists_are_attached(tree, store):
    for i in range(150):
        call(tree, "cia-admin words add", f"surveillance-word-{i:03}")
    text, kwargs = call_full(tree, "cia-admin words list")
    assert len(text) <= 2000 and "attached" in text
    file = kwargs["file"]
    assert file.filename == "trigger-words.txt"
    assert b"surveillance-word-149" in file.fp.read()


def test_styles(tree, store):
    assert call(tree, "cia-admin styles add", "`[NOPE]`").startswith("ERROR: Not saved")
    call(tree, "cia-admin styles add", "[REDACTED BY THE ILLUMINATI]")
    assert "already a style" in call(tree, "cia-admin styles add", "[REDACTED BY THE ILLUMINATI]")
    call(tree, "cia-admin styles remove", "[REDACTED BY THE ILLUMINATI]")
    assert call(tree, "cia-admin styles remove", "nope").startswith("ERROR")
    for style in list(store.guild(GUILD_ID).styles):
        result = call(tree, "cia-admin styles remove", style)
    assert "last style" in result
    call(tree, "cia-admin styles reset")
    assert len(store.guild(GUILD_ID).styles) == 15


def test_channels(tree, store):
    assert call(tree, "cia-admin channels allow", channel(A)).startswith("Redacting only in")
    call(tree, "cia-admin channels allow", channel(B))
    s = store.guild(GUILD_ID)
    assert (s.channel_mode, s.channels) == ("allow", {A, B})
    # Spec 6.1: the other mode is refused while the list has channels, and so is a listed channel.
    assert "clear` first" in call(tree, "cia-admin channels deny", channel(C))
    assert "already on the list" in call(tree, "cia-admin channels allow", channel(A))
    assert "isn't on the list" in call(tree, "cia-admin channels clear", channel(C))
    assert store.guild(GUILD_ID).channels == {A, B}
    call(tree, "cia-admin channels clear", channel(A))
    call(tree, "cia-admin channels clear", channel(B))
    s = store.guild(GUILD_ID)
    # An emptied list means everywhere, never "nowhere".
    assert (s.channel_mode, s.channels) == ("all", set())
    call(tree, "cia-admin channels deny", channel(C))
    assert (store.guild(GUILD_ID).channel_mode, store.guild(GUILD_ID).channels) == ("deny", {C})
    assert f"<#{C}>" in call(tree, "cia-admin channels list")
    call(tree, "cia-admin channels clear")
    assert store.guild(GUILD_ID).channel_mode == "all"
    assert call(tree, "cia-admin channels list").startswith("Working everywhere")


def test_channel_scope(tree, store):
    reply = call(tree, "cia-admin channels allow", channel(A))
    assert reply == f"Redacting only in <#{A}>. Tallies, embed fixes and reactions work everywhere."
    assert "channels scope` changes that" in call(tree, "cia-admin channels list")
    reply = call(tree, "cia-admin channels scope", "everything")
    assert reply == f"Working only in <#{A}>: the channel list covers everything the bot does."
    assert store.guild(GUILD_ID).channels_cover == "everything"
    assert call(tree, "cia-admin channels list") == f"Working only in:\n- <#{A}>"
    assert "Working only in" in call(tree, "cia status")
    call(tree, "cia-admin channels scope", "redaction")
    assert store.guild(GUILD_ID).channels_cover == "redaction"


def test_feature_switches(tree, store):
    reply = call(tree, "cia-admin set", tallies=False, embeds=False, enabled=False)
    assert reply == "Redaction: on → off\nTallies: on → off\nEmbed fixes: on → off"
    s = store.guild(GUILD_ID)
    assert (s.enabled, s.tallies_enabled, s.embeds_enabled) == (False, False, False)
    assert "Tallies: 1, off · Embed fixes: 6 sites, off" in call(tree, "cia status")
    call(tree, "cia-admin set", tallies=True)
    assert store.guild(GUILD_ID).tallies_enabled


def test_status_names_the_instance_scope(tmp_path, store):
    tree = CiaBot(make_config(tmp_path, debug_channel_id=42), store).tree
    assert "Leaving <#42> to the test instance." in call(tree, "cia status")
    tree = CiaBot(make_config(tmp_path, is_production=False, debug_channel_id=42), store).tree
    assert "Test instance: only acting in <#42>." in call(tree, "cia status")


def test_channel_options_leave_out_threads(tree):
    option = command(tree, "cia-admin channels allow")._params["channel"]
    assert discord.ChannelType.public_thread not in option.channel_types
    assert discord.ChannelType.text in option.channel_types


def test_tallies(tree, store):
    call(
        tree,
        "cia-admin tally create",
        "DotNet",
        "<:dotnet:123456789012345678>",
        ".net, dotnet",
        header="Kings of Microsoft",
    )
    t = store.tally(GUILD_ID, "dotnet")
    assert t.terms == [Term(".net"), Term("dotnet")] and t.header == "Kings of Microsoft"
    assert call(tree, "cia-admin tally create", "dotnet", "bad", "x").startswith("ERROR")
    assert call(tree, "cia-admin tally words-add", "dotnet", "DOTNET, .NET") == (
        "ERROR: All of those are already in `dotnet`: DOTNET, .NET."
    )
    assert call(tree, "cia-admin tally words-add", "dotnet", "csharp, DotNet") == (
        "`dotnet` words: .net, dotnet, csharp\nSkipped, already in it: DotNet."
    )
    assert store.tally(GUILD_ID, "dotnet").terms == [Term(".net"), Term("dotnet"), Term("csharp")]
    got = call(tree, "cia-admin tally cooldown", "dotnet", "1h 30m")
    assert got == "`dotnet` cooldown: each person counts at most once every 1h30m."
    assert store.tally(GUILD_ID, "dotnet").cooldown_s == 5400
    assert "(cooldown 1h30m)" in call(tree, "cia-admin tally list")
    assert call(tree, "cia-admin tally cooldown", "dotnet", "8d").startswith("ERROR: A cooldown can be")
    assert call(tree, "cia-admin tally cooldown", "dotnet", "60").startswith("ERROR: I couldn't read")
    assert call(tree, "cia-admin tally cooldown", "dotnet", "OFF") == "`dotnet` cooldown: off."
    assert store.tally(GUILD_ID, "dotnet").cooldown_s == 0
    call(tree, "cia-admin tally cooldown", "dotnet", "1m")
    store.count(store.tally(GUILD_ID, "dotnet"), 5)
    board, kwargs = call_full(tree, "cia leaderboard", "dotnet")
    assert board.startswith("Kings of Microsoft") and "<@5>: 1" in board
    assert kwargs["ephemeral"] is False and kwargs["allowed_mentions"].users is False
    call(tree, "cia-admin tally delete", "dotnet")
    assert store.tally(GUILD_ID, "dotnet") is None
    missing = call(tree, "cia leaderboard", "dotnet")
    assert missing.startswith("ERROR: There's no tally") and "`/cia-admin tally list`" in missing


def test_help_lists_commands(tree):
    text, kwargs = call_full(tree, "cia help")
    # Longer than one message, so the whole help comes as a file.
    full = kwargs["file"].fp.read().decode() if "file" in kwargs else text
    assert "`/cia-admin pause`" in full and "`/cia-admin tally create`" in full and "`/cia status`" in full
    assert "`/cia-admin embeds add`" in full


def test_parse_pause():
    # The pause cases Go's parsePause accepts.
    assert parse_pause("2h") == 7200
    assert parse_pause("1d12h") == parse_pause("1d 12h") == parse_pause(" 1D 12H ") == 129600
    assert parse_pause("90s") == 90
    assert parse_pause("2w") == 14 * 86400
    assert parse_pause("forever") is None and parse_pause("Forever") is None
    assert parse_pause(f"{100 * 365}d") == 100 * 365 * 86400
    for bad in ("soon", "0m", "", "90", "1x", "1h junk", f"{100 * 365 + 1}d", "-1h", "1.5h"):
        with pytest.raises(UserError):
            parse_pause(bad)


def test_parsers():
    assert parse_terms("Glow, dirty  bomb, glow") == [Term("Glow"), Term("dirty bomb")]
    # A plain word is taken as its letter emoji; the rest follows spec 5.5 (spec/cases/tally.json).
    assert check_reaction(" BAD ") == check_reaction("🇧🇦🇩") == "🇧🇦🇩"
    for bad in ("hello world", "aa", "x" * 11, "", ":smile:"):
        with pytest.raises(UserError):
            check_reaction(bad)


def test_embeds(tree, store):
    assert "Embed fixes: 6 sites" in call(tree, "cia status")
    listed = call(tree, "cia-admin embeds list")
    assert "- instagram.com → kkinstagram.com (fakes the query, uploads videos)" in listed
    assert "x.com → fxtwitter.com" in listed
    # A pasted link works for the site; an existing site's rule is replaced.
    text = call(tree, "cia-admin embeds add", "https://www.instagram.com/reel/x/", " https://InstagramFix.com/ ")
    assert text == "Embed fix for instagram.com: kkinstagram.com → instagramfix.com"
    # Left out, upload keeps the site's setting; a new site starts without it.
    assert store.guild(GUILD_ID).embed_fixes[0] == Rule("instagram.com", "instagramfix.com", upload=True)
    assert call(tree, "cia-admin embeds add", "youtube.com", "yt.example", keep_query=True) == (
        "Added the embed fix youtube.com → yt.example (keeps the query)."
    )
    assert call(tree, "cia-admin embeds add", "instagram.com", "instagramfix.com", upload=False) == (
        "Embed fix for instagram.com: instagramfix.com (fakes the query, uploads videos) → "
        "instagramfix.com (fakes the query)"
    )
    assert call(tree, "cia-admin embeds add", "x.com", "fxtwitter.com", upload=True) == (
        "Embed fix for x.com: fxtwitter.com (fakes the query) → fxtwitter.com (fakes the query, uploads videos)"
    )
    assert "isn't a domain" in call(tree, "cia-admin embeds add", "not a site", "kk.com")
    assert "not a fixer" in call(tree, "cia-admin embeds add", "instagram.com", "m.instagram.com")
    assert len(store.guild(GUILD_ID).embed_fixes) == 7
    assert [r.site for r in store.guild(GUILD_ID).embed_fixes if r.upload] == ["x.com"]
    assert call(tree, "cia-admin embeds remove", "WWW.TikTok.com") == "Links to tiktok.com aren't fixed anymore."
    assert "has no embed fix" in call(tree, "cia-admin embeds remove", "tiktok.com")
    assert [r.site for r in store.guild(GUILD_ID).embed_fixes] == [
        "instagram.com",
        "twitter.com",
        "x.com",
        "reddit.com",
        "bsky.app",
        "youtube.com",
    ]


def test_custom_command_name(tmp_path, store):
    tree = CiaBot(make_config(tmp_path, command_name="nsa"), store).tree
    names = {c.qualified_name for c in tree.walk_commands() if isinstance(c, app_commands.Command)}
    assert {
        "nsa status",
        "nsa help",
        "nsa-admin pause",
        "nsa-admin words list",
        "nsa-admin tally create",
        "nsa leaderboard",
    } <= names
    assert not [n for n in names if n.startswith("cia")]
    assert tree.get_command("nsa-admin").default_permissions == discord.Permissions(manage_messages=True)
    # Replies and help name the commands as they're called here.
    assert "`/nsa-admin resume`" in call(tree, "nsa-admin pause", "forever")
    assert "`/nsa-admin words add`" in call(tree, "nsa-admin words list")
    assert "`/nsa-admin tally list`" in call(tree, "nsa leaderboard", "nope")
    text, kwargs = call_full(tree, "nsa help")
    full = kwargs["file"].fp.read().decode() if "file" in kwargs else text
    assert "`/nsa-admin` needs" in full and "`/nsa-admin embeds add`" in full and "/cia" not in full


def test_embed_fix_changes_name_the_query_only_when_it_changes(tree):
    assert call(tree, "cia-admin embeds add", "x.com", "vxtwitter.com") == (
        "Embed fix for x.com: fxtwitter.com → vxtwitter.com"
    )
    assert call(tree, "cia-admin embeds add", "x.com", "vxtwitter.com", keep_query=True) == (
        "Embed fix for x.com: vxtwitter.com (fakes the query) → vxtwitter.com (keeps the query)"
    )
    unchanged = call(tree, "cia-admin embeds add", "x.com", "vxtwitter.com", keep_query=True)
    assert unchanged == "Embed fix for x.com: no change"


# How replies show 🇱🇮🇧: letters kept apart so 🇱🇮 doesn't read as a flag.
LIB = "🇱 🇮 🇧"


def person(user_id):
    return SimpleNamespace(id=user_id)


def test_reactions(tree, store):
    assert call(tree, "cia-admin reactions list") == "No reactions to people yet: `/cia-admin reactions add`."
    assert call(tree, "cia-admin reactions add", person(7), "lib", 20) == f"Added: <@7> gets {LIB} 20% of the time."
    call(tree, "cia-admin reactions add", person(7), "👀")
    call(tree, "cia-admin reactions add", person(8), "<:dotnet:123456789012345678>", 5)
    # The same user and reaction again changes the chance, in place.
    assert call(tree, "cia-admin reactions add", person(7), "🇱🇮🇧", 50) == f"<@7> {LIB}: 20% → 50%"
    assert [(r.user_id, r.reaction, r.chance) for r in store.guild(GUILD_ID).reactions] == [
        (7, "🇱🇮🇧", 50),
        (7, "👀", 100),
        (8, "<:dotnet:123456789012345678>", 5),
    ]
    text, kwargs = call_full(tree, "cia-admin reactions list")
    assert text.splitlines() == [
        "3 reactions:",
        f"- <@7> gets {LIB} 50% of the time",
        "- <@7> gets 👀 100% of the time",
        "- <@8> gets <:dotnet:123456789012345678> 5% of the time",
    ]
    assert kwargs["allowed_mentions"].users is False
    assert call(tree, "cia-admin reactions add", person(7), "not an emoji").startswith("ERROR")
    assert call(tree, "cia-admin reactions remove", person(7), "🐍") == "ERROR: <@7> doesn't get 🐍."
    assert call(tree, "cia-admin reactions remove", person(9)) == "ERROR: <@9> gets no reactions."
    assert call(tree, "cia-admin reactions remove", person(7), "lib") == f"<@7> no longer gets {LIB}."
    call(tree, "cia-admin reactions add", person(7), "🐍")
    assert call(tree, "cia-admin reactions remove", person(7)) == "<@7> no longer gets 👀, 🐍."
    assert [r.user_id for r in store.guild(GUILD_ID).reactions] == [8]


def test_too_many_reactions_are_refused(tree, store):
    letters = [chr(0x1F1E6 + i) for i in range(26)]
    for letter in letters[:25]:
        call(tree, "cia-admin reactions add", person(7), letter)
    assert call(tree, "cia-admin reactions add", person(7), letters[25]).startswith(
        "ERROR: Not saved: there can be at most 25"
    )


def test_reactions_switch_and_status(tree, store):
    assert call(tree, "cia-admin set", reactions=False) == "Reactions: on → off"
    assert not store.guild(GUILD_ID).reactions_enabled
    assert "Reactions: 0, off" in call(tree, "cia status")


def test_spelled_reactions_never_show_as_flags(tree, store):
    assert show_reaction("🇧🇦🇩") == "🇧 🇦 🇩"
    for value in ("👀", "<:dotnet:123456789012345678>", "🇺"):
        assert show_reaction(value) == value
    store.ensure_guild(GUILD_ID)  # seeds the js tally, which reacts with 🇧🇦🇩
    assert "🇧 🇦 🇩" in call(tree, "cia-admin tally list")


def test_embeds_mode(tree, store):
    assert store.guild(GUILD_ID).embeds_mode == "replace"  # new servers
    assert call(tree, "cia-admin set", embeds_mode="reply") == "Embed fixes by: replace → reply"
    assert store.guild(GUILD_ID).embeds_mode == "reply"
    assert "Embed fixes: 6 sites, on, by reply" in call(tree, "cia status")


def sticker_interaction(*stickers):
    interaction = make_interaction()
    interaction.guild = SimpleNamespace(stickers=[SimpleNamespace(id=i, name=n) for i, n in stickers])
    return interaction


def call_sticker(tree, interaction, *args):
    try:
        run(command(tree, "cia-admin embeds sticker").callback(interaction, *args))
    except UserError as e:
        return f"ERROR: {e}"
    return interaction.response.send_message.call_args.args[0]


def test_embeds_sticker(tree, store):
    stickers = [(11, "Tracking Junk"), (22, "other")]
    assert "tracking sticker off" in call(tree, "cia status")
    got = call_sticker(tree, sticker_interaction(*stickers), "tracking junk")
    assert got == "Links with tracking junk get the **Tracking Junk** sticker every time."
    assert store.guild(GUILD_ID).tracking_sticker == 11
    assert "tracking sticker on" in call(tree, "cia status")
    call_sticker(tree, sticker_interaction(*stickers), "22")  # by ID, as autocomplete gives it
    assert store.guild(GUILD_ID).tracking_sticker == 22
    assert (
        call_sticker(tree, sticker_interaction(*stickers), "nope") == "ERROR: This server has no sticker called nope."
    )
    assert store.guild(GUILD_ID).tracking_sticker == 22
    assert call_sticker(tree, sticker_interaction(*stickers)) == "No more tracking sticker."
    assert store.guild(GUILD_ID).tracking_sticker is None


def test_embeds_sticker_autocomplete(tree):
    interaction = sticker_interaction((11, "Tracking Junk"), (22, "other"))
    choices = run(command(tree, "cia-admin embeds sticker")._params["sticker"].autocomplete(interaction, "TRACK"))
    assert [(c.name, c.value) for c in choices] == [("Tracking Junk", "11")]


def test_random_chances_keep_two_decimals(tree, store):
    text = call(tree, "cia-admin set", random_chance=1.234, random_word_chance=12.5)
    assert text == "Random chance: 0.5% → 1.23%\nRandom word chance: 8% → 12.5%"
    assert store.guild(GUILD_ID).chances.random == 123
    assert store.guild(GUILD_ID).chances.random_word == 1250
    assert "Random chance: 1.23% → 0%" in call(tree, "cia-admin set", random_chance=0.004)
    assert store.guild(GUILD_ID).chances.random == 0


def test_embeds_sticker_chance_and_cooldown(tree, store):
    stickers = [(11, "Tracking Junk")]
    got = call_sticker(tree, sticker_interaction(*stickers), None, 50)
    assert got == "No tracking sticker is picked yet, so nothing is sent. Once one is, it goes out 50% of the time."
    got = call_sticker(tree, sticker_interaction(*stickers), "11", None, "1h30m")
    assert (
        got
        == "Links with tracking junk get the **Tracking Junk** sticker 50% of the time, at most every 1h30m per person."
    )
    s = store.guild(GUILD_ID)
    assert (s.tracking_sticker, s.tracking_sticker_chance, s.tracking_sticker_cooldown) == (11, 50, 5400)
    assert "tracking sticker on (50% of the time, at most every 1h30m per person)" in call(tree, "cia status")
    assert call_sticker(tree, sticker_interaction(*stickers), None, None, "8d").startswith("ERROR: A cooldown can be")
    assert call_sticker(tree, sticker_interaction(*stickers), None, None, "soon").startswith("ERROR: I couldn't read")
    got = call_sticker(tree, sticker_interaction(*stickers), None, 100, "off")
    assert got == "Links with tracking junk get the **Tracking Junk** sticker every time."
    assert call_sticker(tree, sticker_interaction(*stickers)) == "No more tracking sticker."
    s = store.guild(GUILD_ID)
    assert (s.tracking_sticker, s.tracking_sticker_chance) == (None, 100)  # off; the chance stays


def test_show_duration():
    assert [show_duration(n) for n in (0, 59, 5400, 86400 + 60, 7 * 86400)] == ["0s", "59s", "1h30m", "1d1m", "1w"]


# Topics (spec 11)


@pytest.fixture
def topic_bot(tmp_path, store):
    bot = CiaBot(make_config(tmp_path), store)
    bot.topics, bot.topics_state = Topics(fake_embed), "ready"
    return bot


def test_topic_tallies_commands(topic_bot, store):
    tree = topic_bot.tree
    assert call(tree, "cia-admin tally create", "pets", "🐾") == "ERROR: A tally needs `words`, a `topic`, or both."
    call(tree, "cia-admin tally create", "pets", "🐾", topic="pets, dog,, dog ")
    t = store.tally(GUILD_ID, "pets")
    assert (t.terms, t.topic, t.topic_threshold) == ([], ["pets", "dog"], 35)
    assert "**pets** 🐾: topic pets, dog (from 35%)" in call(tree, "cia-admin tally list")
    assert call(tree, "cia-admin tally topic", "pets", None, 60) == "`pets`: topic pets, dog (from 60%)."
    assert call(tree, "cia-admin tally topic", "pets").startswith("ERROR: `pets` has no words")
    call(tree, "cia-admin tally words-add", "pets", "vet")
    call(tree, "cia-admin tally words-remove", "pets", "vet")  # the topic keeps it going
    assert store.tally(GUILD_ID, "pets").terms == []
    call(tree, "cia-admin tally words-add", "pets", "vet")
    assert call(tree, "cia-admin tally topic", "pets") == "`pets` has no topic now."
    assert store.tally(GUILD_ID, "pets").topic == []
    assert call(tree, "cia-admin tally words-remove", "pets", "vet").startswith("ERROR: A tally needs words or a topic")


def test_tally_test_shows_keywords_and_scores(topic_bot, store):
    tree = topic_bot.tree
    call(tree, "cia-admin tally create", "pets", "🐾", topic="pets, dog", threshold=50)
    call(tree, "cia-admin tally create", "food", "🍕", topic="food")
    got = call(tree, "cia-admin tally test", "so my cat knocked the coffee over")
    lines = got.split("\n")
    assert lines[0].startswith("Key words: cat, ")
    assert lines[1].startswith("- `pets`: ") and lines[1].endswith("(counts; from 50%)")
    assert lines[2] == "- `food`: 0% (doesn't count; from 35%)"
    assert "Too short" in call(tree, "cia-admin tally test", "cat")


def test_topic_commands_without_the_model(tree, store):
    assert call(tree, "cia-admin tally test", "my cat").startswith("ERROR: The topic model is off")
    got = call(tree, "cia-admin set", random_mode="keywords")
    assert got.startswith("Random redaction picks: words → keywords\nThe topic model is off")
    assert "Topic model: off" in call(tree, "cia status")
    assert "then its key word goes" in call(tree, "cia status")


def test_words_add_bulk(tree, store):
    call(tree, "cia-admin words add", "glow")
    text = call(tree, "cia-admin words add-bulk", " nuke,, dirty   bomb ,GLOW, Nuke\nblack site," + "x" * 101 + ",")
    assert text == (
        "Added 3 trigger words (whole word). Trigger words: 4 of 1000.\n"
        "Last word added: **black site**.\n"
        "Skipped 1 already listed, 1 listed twice, 1 over 100 characters."
    )
    triggers = store.guild(GUILD_ID).triggers
    assert triggers == [Term("glow"), Term("nuke"), Term("dirty bomb"), Term("black site")]
    assert "(substring)" in call(tree, "cia-admin words add-bulk", "js", match="substring")
    assert call(tree, "cia-admin words add-bulk", " , ,").startswith("ERROR: I couldn't find any words")


def test_words_add_bulk_cuts_off_at_the_limit(tree, store):
    call(tree, "cia-admin words add-bulk", ", ".join(f"w{i}" for i in range(995)))
    text = call(tree, "cia-admin words add-bulk", "a, b, c, d, e, f, g, a")
    assert text == (
        "Added 5 trigger words (whole word). Trigger words: 1000 of 1000.\n"
        "Last word added: **e**.\n"
        "2 cut off: the limit is 1000 trigger words.\n"
        "Skipped 1 listed twice."
    )
    assert call(tree, "cia-admin words add-bulk", "w1, zz").startswith(
        "Added no trigger words (whole word). Trigger words: 1000 of 1000.\n1 cut off"
    )


def guild_interaction(channels=(), stickers=(), roles=()):
    interaction = make_interaction()
    interaction.guild = SimpleNamespace(
        name="Spooks",
        channels=[SimpleNamespace(id=c) for c in channels],
        stickers=[SimpleNamespace(id=s) for s in stickers],
        roles=[SimpleNamespace(id=r) for r in roles],
    )
    interaction.response.edit_message = AsyncMock()
    interaction.edit_original_response = AsyncMock()
    return interaction


def attachment(text, filename="ciabot-settings.toml"):
    data = text.encode()
    return SimpleNamespace(filename=filename, size=len(data), read=AsyncMock(return_value=data))


def run_command(tree, path, interaction, *args):
    try:
        run(command(tree, path).callback(interaction, *args))
    except UserError as e:
        return f"ERROR: {e}", {}
    sent = interaction.response.send_message.call_args
    return sent.args[0], sent.kwargs


def press(view, label):
    button = next(item for item in view.children if item.label == label)
    pressed = guild_interaction()
    run(button.callback(pressed))
    return pressed.response.edit_message.call_args.kwargs["content"]


def test_export(tree, store):
    call(tree, "cia-admin words add", "nuke")
    text, kwargs = run_command(tree, "cia-admin export", guild_interaction())
    assert "load it with `/cia-admin import`" in text and kwargs["ephemeral"]
    [file] = kwargs["files"]
    assert file.filename == "cia-settings.toml"
    content = file.fp.read().decode()
    assert content.startswith("# CIABot settings for Spooks, exported ")
    assert 'word = [\n    "nuke",\n]' in content and 'name = "js"' in content


def test_import_previews_then_saves(tree, store):
    store.ensure_guild(GUILD_ID)
    store.count(store.tally(GUILD_ID, "js"), 7)
    file = attachment(
        "format = 1\nbase_chance = 30\ncolour = 1\nwords = { word = ['nuke', 'black site'] }\n"
        "[[tallies]]\nname = 'pets'\nreaction = '🐾'\nwords = { word = ['cat'] }\n"
    )
    text, kwargs = run_command(tree, "cia-admin import", guild_interaction(), file)
    assert text == (
        "Importing **ciabot-settings.toml** would change:\n"
        "- `base_chance`: 20 → 30\n"
        "- Trigger words: 0 → 2 (2 added)\n"
        "- New tally **pets**\n"
        "- Deleted tally **js**, with its counts\n"
        "Ignored, as this bot doesn't know them: `colour`.\n"
        "Press **Import** to save all of it, or **Cancel**."
    )
    # Nothing changes until Import is pressed.
    assert store.guild(GUILD_ID).base_chance == 0.2
    done = press(kwargs["view"], "Import")
    assert done.startswith("Imported **ciabot-settings.toml**:\n- `base_chance`: 20 → 30\n")
    assert store.guild(GUILD_ID).base_chance == 0.3
    assert [t.name for t in store.tallies(GUILD_ID)] == ["pets"]
    assert store.guild(GUILD_ID).triggers == [Term("nuke"), Term("black site")]


def test_import_can_be_cancelled_or_time_out(tree, store):
    file = attachment("format = 1\nenabled = false\n")
    interaction = guild_interaction()
    _, kwargs = run_command(tree, "cia-admin import", interaction, file)
    assert press(kwargs["view"], "Cancel") == "Not imported. Nothing changed."
    assert store.guild(GUILD_ID).enabled
    run(kwargs["view"].on_timeout())
    assert "nobody pressed Import" in interaction.edit_original_response.call_args.kwargs["content"]


def test_import_applies_to_the_latest_settings(tree, store):
    _, kwargs = run_command(tree, "cia-admin import", guild_interaction(), attachment("format = 1\nenabled = false\n"))
    call(tree, "cia-admin words add", "added meanwhile")
    press(kwargs["view"], "Import")
    s = store.guild(GUILD_ID)
    assert not s.enabled and s.triggers == [Term("added meanwhile")]


def test_import_leaves_out_what_this_server_lacks(tree, store):
    file = attachment("format = 1\nchannel_mode = 'allow'\nchannels = [1, 2]\ntracking_sticker = 9\n")
    text, kwargs = run_command(tree, "cia-admin import", guild_interaction(channels=[2], stickers=[]), file)
    assert "- Channel list: everywhere → only in <#2>" in text
    assert "Left out 1 channel this server doesn't have." in text
    assert "Left out the tracking sticker" in text
    press(kwargs["view"], "Import")
    s = store.guild(GUILD_ID)
    assert (s.channel_mode, s.channels, s.tracking_sticker) == ("allow", {2}, None)
    text, _ = run_command(tree, "cia-admin import", guild_interaction(), file)
    assert "which empties the channel list: the bot works everywhere" in text


def test_import_notes_say_exactly_what_was_left_out(tree, store):
    store.update_guild(GUILD_ID, lambda s: setattr(s, "tracking_sticker", 5))  # not one of the server's
    file = attachment(
        "format = 1\nbase_chance = 30\ncolour = 1\nflavour = 2\nchannel_mode = 'deny'\nchannels = [1]\n"
        "dossier_channels = [3]\n\n"
        "[[dossier_examples]]\ninterest = 'Rust'\nexamples = ['cargo']\n\n"
        "[[dossier_reactions]]\ninterest = 'Rust'\nreaction = '🦀'\n"
    )
    text, kwargs = run_command(tree, "cia-admin import", guild_interaction(stickers=[]), file)
    notes = [line for line in text.split("\n") if line.startswith(("Ignored", "Left out"))]
    assert notes == [
        "Ignored, as this bot doesn't know them: `colour`, `flavour`.",
        "Left out 1 channel this server doesn't have, which empties the channel list: the bot works everywhere.",
        "Left out 1 dossier channel this server doesn't have, which empties the list: dossiers record in every "
        "channel.",
        "Left out examples and reactions for interests this server won't have.",
    ]  # and not the sticker already set: the file didn't name one
    press(kwargs["view"], "Import")
    s = store.guild(GUILD_ID)
    assert s.base_chance == 0.3  # imported
    assert (s.channel_mode, s.channels, s.dossier_channels, s.tracking_sticker) == ("all", set(), set(), 5)


def test_import_keeps_a_sticker_the_server_has(tree, store):
    file = attachment("format = 1\ntracking_sticker = 9\n")
    text, kwargs = run_command(tree, "cia-admin import", guild_interaction(stickers=[9]), file)
    assert "Left out the tracking sticker" not in text
    press(kwargs["view"], "Import")
    assert store.guild(GUILD_ID).tracking_sticker == 9
    text, _ = run_command(tree, "cia-admin import", guild_interaction(stickers=[]), file)
    assert "\nLeft out the tracking sticker: it isn't one of this server's stickers.\n" in text


def test_import_without_the_server_at_hand_leaves_nothing_out(tree, store):
    # Discord can leave a server out of an interaction: nothing is checked against it then.
    interaction = guild_interaction()
    interaction.guild = None
    file = attachment(
        "format = 1\nchannel_mode = 'allow'\nchannels = [1]\ndossier_channels = [2]\n"
        "exclusions = [{ role = 3 }]\ntracking_sticker = 4\n"
    )
    text, kwargs = run_command(tree, "cia-admin import", interaction, file)
    assert "Left out" not in text
    press(kwargs["view"], "Import")
    s = store.guild(GUILD_ID)
    assert (s.channels, s.dossier_channels, s.tracking_sticker) == ({1}, {2}, 4)
    assert [(e.kind, e.id) for e in s.exclusions] == [("role", 3)]


def test_import_errors_and_no_ops(tree, store):
    bad = run_command(tree, "cia-admin import", guild_interaction(), attachment("format = 1\nbase_chance = 'x'\n"))
    assert bad[0] == "ERROR: Not imported: `base_chance` must be a whole percent."
    assert "isn't valid TOML" in run_command(tree, "cia-admin import", guild_interaction(), attachment("x ="))[0]
    same = run_command(tree, "cia-admin import", guild_interaction(), attachment("format = 1\nenabled = true\n"))
    assert same[0] == "**ciabot-settings.toml** matches this server's settings. Nothing to import."
    assert "view" not in same[1]


def role(role_id):
    r = discord.Role.__new__(discord.Role)
    r.id = role_id
    return r


def test_exclude_add_remove_list(tree, store):
    assert call(tree, "cia-admin exclude add", channel(A)) == f"<@{A}> is now left out of everything."
    assert "already left out of tallies" in call(tree, "cia-admin exclude add", channel(A), "tallies")
    assert call(tree, "cia-admin exclude add", role(B), "tallies") == f"<@&{B}> is now left out of tallies."
    assert call(tree, "cia-admin exclude add", role(B), "embeds") == f"<@&{B}> is now left out of tallies and embeds."
    assert call(tree, "cia-admin exclude list") == (f"2 left out:\n- <@{A}>: everything\n- <@&{B}>: tallies and embeds")
    assert "Left out of some features: 1 user and 1 role." in call(tree, "cia status")
    assert call(tree, "cia-admin exclude remove", channel(A), "redaction") == (
        f"<@{A}> is back in redaction, and still left out of tallies, embeds, reactions and dossiers."
    )
    assert "isn't left out of redaction" in call(tree, "cia-admin exclude remove", channel(A), "redaction")
    assert call(tree, "cia-admin exclude remove", role(B)) == f"<@&{B}> is back in everything."
    assert "isn't left out of anything" in call(tree, "cia-admin exclude remove", role(B))
    assert [e.id for e in store.guild(GUILD_ID).exclusions] == [A]
    call(tree, "cia-admin exclude remove", channel(A))
    assert call(tree, "cia-admin exclude list").startswith("Nobody is left out.")
    assert "That's @everyone" in call(tree, "cia-admin exclude add", role(GUILD_ID))


def leaderboard_with(tree, store, members=None):
    store.ensure_guild(GUILD_ID)
    js = store.tally(GUILD_ID, "js")
    for user, times in ((A, 3), (B, 2), (C, 1)):
        for i in range(times):
            store.count(js, user, now=1000 + i)
    interaction = make_interaction()
    interaction.response.defer = AsyncMock()
    interaction.followup = SimpleNamespace(send=AsyncMock())
    deferred = []
    interaction.response.defer.side_effect = lambda **k: deferred.append(True)
    interaction.response.is_done = lambda: bool(deferred)

    async def fetch_member(user_id):
        if user_id not in (members or {}):
            raise discord.NotFound(SimpleNamespace(status=404, reason="gone"), "Unknown Member")
        return SimpleNamespace(roles=[SimpleNamespace(id=r) for r in members[user_id]])

    interaction.guild = SimpleNamespace(id=GUILD_ID, get_member=lambda user_id: None, fetch_member=fetch_member)
    run(command(tree, "cia leaderboard").callback(interaction, "js"))
    sent = interaction.followup.send if deferred else interaction.response.send_message
    return sent.call_args.args[0]


def test_leaderboard_leaves_out_excluded_users_and_keeps_their_counts(tree, store):
    call(tree, "cia-admin exclude add", channel(A), "tallies")
    assert leaderboard_with(tree, store).split("\n")[1:] == [f"1. <@{B}>: 2", f"2. <@{C}>: 1"]
    call(tree, "cia-admin exclude remove", channel(A))
    assert f"1. <@{A}>: 3" in call(tree, "cia leaderboard", "js")


def test_leaderboard_leaves_out_excluded_roles(tree, store):
    call(tree, "cia-admin exclude add", role(55), "tallies")
    call(tree, "cia-admin exclude add", role(66), "embeds")  # other features don't hide anyone
    text = leaderboard_with(tree, store, members={A: [55], B: [66]})
    # C has left the server: no roles, so shown.
    assert text.split("\n")[1:] == [f"1. <@{B}>: 2", f"2. <@{C}>: 1"]


def test_import_leaves_out_roles_this_server_lacks(tree, store):
    file = attachment("format = 1\nexclusions = [{ role = 1 }, { role = 2 }, { user = 3 }]\n")
    text, kwargs = run_command(tree, "cia-admin import", guild_interaction(roles=[2]), file)
    assert "- Users and roles left out: 0 → 2 (2 added)" in text
    assert "Left out 1 excluded role this server doesn't have." in text
    press(kwargs["view"], "Import")
    assert [(e.kind, e.id) for e in store.guild(GUILD_ID).exclusions] == [("role", 2), ("user", 3)]


# Editing a tally with a form (#162)


@pytest.fixture
def js(store):
    # A server starts with the js tally.
    store.ensure_guild(GUILD_ID)


def open_form(tree, name="js", path="cia-admin tally edit"):
    interaction = make_interaction(manage_messages=True)
    interaction.response.send_modal = AsyncMock()
    run(command(tree, path).callback(interaction, name))
    return interaction.response.send_modal.call_args.args[0]


def open_topic_form(tree, name="js"):
    return open_form(tree, name, "cia-admin tally edit-topic")


def submit(form, **fields):
    for key, value in fields.items():
        if key == "links":
            form.links._values = [value]
        else:
            getattr(form, key)._value = value
    interaction = make_interaction(manage_messages=True)
    run(form.on_submit(interaction))
    return interaction.response.send_message.call_args.args[0]


def test_parse_and_show_words():
    terms = parse_words("js (substring), dotnet ,, JS, node (SUBSTRING)\nrust")
    assert terms == [Term("js", "substring"), Term("dotnet"), Term("node", "substring"), Term("rust")]
    assert show_words(terms) == "js (substring), dotnet, node (substring), rust"
    assert parse_words(show_words(terms)) == terms
    assert parse_words("  ") == []


def test_edit_form_is_prefilled(tree, store, js):
    form = open_form(tree)
    assert (form.words.value, form.reaction.value, form.header.value) == (
        "js (substring)",
        "🇧🇦🇩",
        "Biggest JS enjoyers",
    )
    assert form.cooldown.value == ""
    assert [(o.value, o.default) for o in form.links.options] == [("count", False), ("skip", True)]
    assert call(tree, "cia-admin tally edit", "nope").startswith("ERROR: There's no tally called `nope`")


def test_edit_form_saves_every_change_at_once(tree, store, js):
    form = open_form(tree)
    text = submit(form, words="js, typescript (substring)", reaction="bad", header="", cooldown="1h", links="count")
    assert text.splitlines() == [
        "Changed `js`:",
        "- Words: added js, typescript (substring); removed js (substring)",
        "- Header: `Biggest JS enjoyers` → `none`",
        "- Cooldown: off → 1h",
        "- Messages with links: don't count → count",
    ]
    t = store.tally(GUILD_ID, "js")
    assert t.terms == [Term("js"), Term("typescript", "substring")]
    assert (t.header, t.cooldown_s, t.skip_links) == ("", 3600, False)
    # bad is the reaction it already had, spelled in letters, so it isn't a change.
    assert t.reaction == "🇧🇦🇩"
    assert submit(open_form(tree), links="count") == "Nothing changed in `js`."


def test_edit_form_keeps_changes_made_meanwhile(tree, store, js):
    form = open_form(tree)
    t = store.tally(GUILD_ID, "js")
    t.reaction, t.header, t.skip_links = "🐍", "Snakes", False
    store.save_tally(t)
    # The links setting is sent as it was shown, so it doesn't undo the change either.
    assert submit(form, cooldown="30m", links="skip") == "Changed `js`:\n- Cooldown: off → 30m"
    t = store.tally(GUILD_ID, "js")
    assert (t.reaction, t.header, t.cooldown_s, t.skip_links) == ("🐍", "Snakes", 1800, False)


def test_edit_form_refuses_bad_input_and_changes_nothing(tree, store, js):
    before = store.tally(GUILD_ID, "js")
    assert "needs words or a topic" in submit(open_form(tree), words="")
    assert "couldn't read" in submit(open_form(tree), words="node", cooldown="soon")
    assert "at most 7 days" in submit(open_form(tree), cooldown="2w")
    assert submit(open_form(tree), reaction="not an emoji").startswith("The reaction must be")
    assert "at most 50 words" in submit(open_form(tree), words=", ".join(f"w{i}" for i in range(51)))
    assert store.tally(GUILD_ID, "js") == before
    form = open_form(tree)
    store.delete_tally(GUILD_ID, "js")
    assert "was deleted while the form was open" in submit(form, header="x")


def test_topic_form(topic_bot, store, js):
    tree = topic_bot.tree
    form = open_topic_form(tree)
    assert (form.examples.value, form.threshold.value, form.sample.value) == ("", "35", "")
    assert "has no topic yet: add examples too" in submit(form, threshold="50")
    text = submit(open_topic_form(tree), examples="pets, dog", threshold="50%")
    assert text == "Changed `js`:\n- Topic: added pets, dog\n- Threshold: 35% → 50%"
    t = store.tally(GUILD_ID, "js")
    assert (t.topic, t.topic_threshold) == (["pets", "dog"], 50)

    form = open_topic_form(tree)
    assert (form.examples.value, form.threshold.value) == ("pets, dog", "50")
    text = submit(form, sample="so my cat knocked the coffee over")
    assert text.startswith("Nothing changed in `js`.\nThe message scores ")
    assert text.endswith("%: it counts (from 50%).")
    text = submit(open_topic_form(tree), threshold="99", sample="so my cat knocked the coffee over")
    assert text.endswith("%: it doesn't count (from 99%).") and "- Threshold: 50% → 99%" in text
    assert submit(open_topic_form(tree), sample="cat").endswith("too short to score: messages need at least two words.")

    assert "whole percent from 1 to 100" in submit(open_topic_form(tree), threshold="0")
    assert "whole percent from 1 to 100" in submit(open_topic_form(tree), threshold="lots")
    assert "at most 20 examples" in submit(open_topic_form(tree), examples=", ".join(f"e{i}" for i in range(21)))
    assert submit(open_topic_form(tree), examples="") == "Changed `js`:\n- Topic: removed pets, dog"
    assert store.tally(GUILD_ID, "js").topic_threshold == 99


def test_topic_form_keeps_a_tally_with_no_words(topic_bot, store):
    tree = topic_bot.tree
    call(tree, "cia-admin tally create", "pets", "🐾", topic="pets")
    assert "has no words, so it can't lose its topic" in submit(open_topic_form(tree, "pets"), examples="")
    assert store.tally(GUILD_ID, "pets").topic == ["pets"]


def test_topic_form_without_the_model(tree, store, js):
    text = submit(open_topic_form(tree), examples="pets", sample="my kitten bit me")
    assert text.splitlines() == [
        "Changed `js`:",
        "- Topic: added pets",
        "The topic model is off (CIABOT_TOPIC_MODEL is off), so `js` counts only its words until it's ready.",
        "The topic model is off (CIABOT_TOPIC_MODEL is off), so the message couldn't be tried.",
    ]
    assert "has no topic to try the message on" in submit(open_topic_form(tree), examples="", sample="hi there")


def test_header_can_be_cleared_and_skip_urls_set(tree, store, js):
    assert call(tree, "cia-admin tally header", "js") == "`js` has no header now."
    assert store.tally(GUILD_ID, "js").header == ""
    assert call(tree, "cia-admin tally header", "js", "Top") == "`js` header: Top"
    assert call(tree, "cia-admin tally skip-urls", "js", False) == "Messages with a link count too for `js`."
    assert store.tally(GUILD_ID, "js").skip_links is False
    assert call(tree, "cia-admin tally skip-urls", "js", True) == "Messages with a link don't count for `js`."
    assert store.tally(GUILD_ID, "js").skip_links is True


def test_import_leaves_out_dossier_entries_the_server_lacks(tree, store):
    file = attachment(
        "format = 1\ndossier_interests = ['Zelda']\ndossier_channels = [1, 2]\n\n"
        "[[dossier_examples]]\ninterest = 'zelda'\nexamples = ['hyrule']\n\n"
        "[[dossier_reactions]]\ninterest = 'Rust'\nreaction = '🦀'\n"
    )
    text, kwargs = run_command(tree, "cia-admin import", guild_interaction(channels=[2]), file)
    assert "Left out 1 dossier channel this server doesn't have." in text
    assert "Left out reactions for interests this server won't have." in text
    assert "- Interests' examples: 0 → 1 (1 added)" in text
    assert "- Channels dossiers record in: 0 → 1 (1 added)" in text
    press(kwargs["view"], "Import")
    s = store.guild(GUILD_ID)
    assert (s.dossier_examples, s.dossier_reactions, s.dossier_channels) == ({"Zelda": ["hyrule"]}, {}, {2})
    text, _ = run_command(
        tree, "cia-admin import", guild_interaction(), attachment("format = 1\ndossier_channels = [9]\n")
    )
    assert "which empties the list: dossiers record in every channel" in text
