"""Importing emojis and stickers from a message (spec 6.3). The shared cases in
spec/cases/expressions.json are run by test_spec_cases.py; these cover the rest."""

from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import discord
import pytest
from discord import app_commands

from ciabot import expressions
from ciabot.bot import CiaBot
from ciabot.commands import IMPORT_MENU
from ciabot.expressions import Item, Offer

from .conftest import GUILD_ID, make_config, make_interaction, run

CAT = Item("emoji", 100000000000000001, "cat")
PARTY = Item("emoji", 100000000000000002, "party", animated=True)
WAVE = Item("sticker", 200000000000000001, "Wave")
LINK = f"https://discord.com/channels/{GUILD_ID}/500/600"
CAN = discord.Permissions(create_expressions=True)


@pytest.fixture
def tree(tmp_path, store):
    return CiaBot(make_config(tmp_path), store).tree


def http_error(cls=discord.HTTPException, code=0):
    return cls(SimpleNamespace(status=400, reason="Bad Request"), {"code": code, "message": "nope"})


def fake_guild(emojis=(), stickers=(), perms=CAN):
    guild = SimpleNamespace(
        id=GUILD_ID,
        emojis=[SimpleNamespace(id=i, name=n) for i, n in emojis],
        stickers=[SimpleNamespace(id=i, name=n) for i, n in stickers],
        me=SimpleNamespace(guild_permissions=perms),
        create_custom_emoji=AsyncMock(side_effect=lambda *, name, image, reason: f"<:{name}:999>"),
        create_sticker=AsyncMock(),
        get_channel_or_thread=lambda channel_id: None,
        fetch_channel=AsyncMock(side_effect=http_error(discord.NotFound)),
    )
    return guild


def fake_sticker(cls=discord.GuildSticker, fmt=discord.StickerFormatType.png, data=b"sticker", **kwargs):
    sticker = MagicMock(spec=cls)
    sticker.format = fmt
    sticker.read = AsyncMock(return_value=data)
    sticker.description = kwargs.get("description", "A wave")
    if cls is discord.GuildSticker:
        sticker.emoji = kwargs.get("emoji", "wave")
    else:
        sticker.tags = kwargs.get("tags", ["wave", "hi"])
    return sticker


def fake_client(images=(b"image",), sticker=None):
    return SimpleNamespace(
        http=SimpleNamespace(get_from_cdn=AsyncMock(side_effect=list(images))),
        fetch_sticker=AsyncMock(return_value=sticker or fake_sticker()),
    )


def fake_message(text="", reactions=(), stickers=()):
    return SimpleNamespace(
        id=600,
        content=text,
        reactions=[SimpleNamespace(emoji=r) for r in reactions],
        stickers=[SimpleNamespace(id=s.id, name=s.name) for s in stickers],
    )


def emoji_text(*items):
    return " ".join(f"<{'a' if i.animated else ''}:{i.name}:{i.id}>" for i in items)


def mod_interaction(guild, client):
    interaction = make_interaction()
    interaction.guild = guild
    interaction.client = client
    interaction.user = MagicMock(spec=discord.Member)
    interaction.user.id = 200
    interaction.user.__str__.return_value = "mod"
    interaction.response.defer = AsyncMock()
    interaction.response.edit_message = AsyncMock()
    interaction.edit_original_response = AsyncMock()
    interaction.followup = SimpleNamespace(send=AsyncMock())
    return interaction


def sent(interaction):
    """What the command answered: its text and options."""
    answer = interaction.response.send_message.call_args or interaction.followup.send.call_args
    return answer.args[0], answer.kwargs


# The parts


def test_labels():
    assert CAT.label() == "`:cat:`"
    assert PARTY.label() == "`:party:` (animated)"
    assert WAVE.label() == "the sticker **Wave**"


def test_unicode_and_nameless_reactions():
    message = fake_message(
        reactions=["👍", discord.PartialEmoji(name="x", id=None), discord.PartialEmoji(name=None, id=CAT.id)]
    )
    assert expressions.message_offer(message, fake_guild()).items == [Item("emoji", CAT.id, "emoji")]


def test_a_sticker_and_an_emoji_can_share_an_id():
    message = fake_message(emoji_text(CAT), stickers=[Item("sticker", CAT.id, "Cat")])
    found = expressions.message_offer(message, fake_guild(stickers=[(CAT.id, "Cat")]))
    assert (found.items, found.already) == ([CAT], 1)


def test_names_mix_emojis_and_stickers():
    guild = fake_guild(emojis=[(1, "Wave")], stickers=[(2, "cat")])
    assert expressions.names_for([CAT, WAVE, PARTY], guild) == ["cat", "Wave", "party"]
    assert expressions.names_for([WAVE, CAT], guild, "cat") == ["cat_2", "cat"]
    assert expressions.names_for([CAT], guild, "Wave") == ["Wave_2"]


@pytest.mark.parametrize(
    ("perms", "can"),
    [
        (discord.Permissions(create_expressions=True), True),
        (discord.Permissions(manage_expressions=True), True),
        (discord.Permissions(manage_messages=True, manage_webhooks=True), False),
    ],
)
def test_can_import(perms, can):
    assert expressions.can_import(fake_guild(perms=perms)) is can


def test_notes():
    assert expressions.notes(Offer([], 0, 0)) == []
    assert expressions.notes(Offer([], 1, 1)) == [
        "1 was already in this server.",
        "There was 1 more: import again for those.",
    ]
    assert expressions.notes(Offer([], 2, 3)) == [
        "2 were already in this server.",
        "There were 3 more: import again for those.",
    ]


def test_emoji_images_come_from_the_cdn():
    get = AsyncMock(return_value=b"x" * expressions.MAX_EMOJI_BYTES)
    assert run(expressions.emoji_image(get, CAT)) == b"x" * expressions.MAX_EMOJI_BYTES
    get.assert_awaited_once_with(f"https://cdn.discordapp.com/emojis/{CAT.id}.png")
    get = AsyncMock(return_value=b"gif")
    run(expressions.emoji_image(get, PARTY))
    get.assert_awaited_once_with(f"https://cdn.discordapp.com/emojis/{PARTY.id}.gif")


def test_a_big_emoji_is_asked_for_smaller():
    big = b"x" * (expressions.MAX_EMOJI_BYTES + 1)
    get = AsyncMock(side_effect=[big, big, b"small"])
    assert run(expressions.emoji_image(get, CAT)) == b"small"
    url = f"https://cdn.discordapp.com/emojis/{CAT.id}.png"
    assert [c.args[0] for c in get.await_args_list] == [url, f"{url}?size=128", f"{url}?size=96"]


def test_an_emoji_too_big_at_every_size():
    get = AsyncMock(return_value=b"x" * (expressions.MAX_EMOJI_BYTES + 1))
    assert run(expressions.emoji_image(get, CAT)) is None
    assert [c.args[0][-3:] for c in get.await_args_list] == ["png", "128", "=96", "=64", "=48"]


@pytest.mark.parametrize(
    ("error", "item", "why"),
    [
        (http_error(discord.Forbidden), CAT, "I'm missing the Create Expressions permission"),
        (http_error(code=30008), CAT, "the server has no room left for emojis"),
        (http_error(code=30008), PARTY, "the server has no room left for animated emojis"),
        (http_error(code=30039), WAVE, "the server has no room left for stickers"),
        (http_error(code=50045), WAVE, "it's too big"),
        (http_error(code=50138), CAT, "it's too big"),
        (http_error(code=50035), CAT, "Discord refused it"),
    ],
)
def test_refusals(error, item, why):
    assert expressions.refusal(error, item) == why


def test_adding_an_emoji():
    guild, client = fake_guild(), fake_client([b"cat image"])
    line = run(expressions.add(client, guild, CAT, "cat_2", "Imported by mod"))
    assert line == "Added <:cat_2:999> as `:cat_2:`."
    guild.create_custom_emoji.assert_awaited_once_with(name="cat_2", image=b"cat image", reason="Imported by mod")


def test_adding_an_emoji_too_big():
    guild = fake_guild()
    client = fake_client([b"x" * (expressions.MAX_EMOJI_BYTES + 1)] * 5)
    assert (
        run(expressions.add(client, guild, CAT, "cat", "")) == "Couldn't add `:cat:`: it's too big, even made smaller."
    )
    guild.create_custom_emoji.assert_not_called()


@pytest.mark.parametrize(
    ("error", "line"),
    [
        (http_error(discord.NotFound), "Couldn't add `:cat:`: Discord doesn't have it any more."),
        (http_error(code=30008), "Couldn't add `:cat:`: the server has no room left for emojis."),
    ],
)
def test_adding_an_emoji_refused(error, line):
    guild = fake_guild()
    guild.create_custom_emoji.side_effect = error
    assert run(expressions.add(fake_client(), guild, CAT, "cat", "")) == line


def test_an_emoji_gone_from_the_cdn():
    client = fake_client()
    client.http.get_from_cdn.side_effect = http_error(discord.NotFound)
    assert run(expressions.add(client, fake_guild(), CAT, "cat", "")).endswith("Discord doesn't have it any more.")


def test_adding_a_server_sticker():
    guild, sticker = fake_guild(), fake_sticker(data=b"s" * expressions.MAX_STICKER_BYTES, emoji="👋")
    client = fake_client(sticker=sticker)
    assert run(expressions.add(client, guild, WAVE, "Wave_2", "Imported by mod")) == "Added the sticker **Wave_2**."
    client.fetch_sticker.assert_awaited_once_with(WAVE.id)
    kwargs = guild.create_sticker.call_args.kwargs
    file = kwargs.pop("file")
    assert kwargs == {"name": "Wave_2", "description": "A wave", "emoji": "👋", "reason": "Imported by mod"}
    assert (file.filename, file.fp.read()) == ("sticker.png", b"s" * expressions.MAX_STICKER_BYTES)


def test_adding_a_discord_sticker():
    sticker = fake_sticker(discord.StandardSticker, discord.StickerFormatType.gif, tags=["wave", "hi"])
    guild = fake_guild()
    run(expressions.add(fake_client(sticker=sticker), guild, WAVE, "Wave", ""))
    kwargs = guild.create_sticker.call_args.kwargs
    assert (kwargs["emoji"], kwargs["file"].filename) == ("wave,hi", "sticker.gif")


@pytest.mark.parametrize(
    ("description", "kept"), [("ab", "ab"), ("a" * 100, "a" * 100), ("a", ""), ("a" * 101, ""), (None, "")]
)
def test_sticker_descriptions(description, kept):
    guild = fake_guild()
    run(expressions.add(fake_client(sticker=fake_sticker(description=description)), guild, WAVE, "Wave", ""))
    assert guild.create_sticker.call_args.kwargs["description"] == kept


def test_a_sticker_without_tags_is_tagged_with_its_name():
    guild = fake_guild()
    run(expressions.add(fake_client(sticker=fake_sticker(emoji="")), guild, WAVE, "Wave_2", ""))
    assert guild.create_sticker.call_args.kwargs["emoji"] == "Wave_2"


def test_sticker_tags_are_cut_to_fit():
    guild = fake_guild()
    sticker = fake_sticker(discord.StandardSticker, tags=["x" * 150, "y" * 150])
    run(expressions.add(fake_client(sticker=sticker), guild, WAVE, "Wave", ""))
    assert guild.create_sticker.call_args.kwargs["emoji"] == ("x" * 150 + "," + "y" * 150)[:200]


@pytest.mark.parametrize(
    ("sticker", "line"),
    [
        (
            fake_sticker(fmt=discord.StickerFormatType.lottie),
            "Couldn't add the sticker **Wave**: it's a Lottie sticker, which only Discord makes.",
        ),
        (
            fake_sticker(data=b"s" * (expressions.MAX_STICKER_BYTES + 1)),
            "Couldn't add the sticker **Wave**: it's too big.",
        ),
    ],
)
def test_stickers_that_cant_be_added(sticker, line):
    guild = fake_guild()
    assert run(expressions.add(fake_client(sticker=sticker), guild, WAVE, "Wave", "")) == line
    guild.create_sticker.assert_not_called()


def test_a_sticker_refused_by_discord():
    guild = fake_guild()
    guild.create_sticker.side_effect = http_error(code=30039)
    line = run(expressions.add(fake_client(), guild, WAVE, "Wave", ""))
    assert line == "Couldn't add the sticker **Wave**: the server has no room left for stickers."


# The commands


def test_the_commands_are_for_mods_in_servers(tree):
    menu = tree.get_command(IMPORT_MENU, type=discord.AppCommandType.message)
    assert isinstance(menu, app_commands.ContextMenu)
    assert menu.default_permissions == discord.Permissions(manage_messages=True)
    assert menu.guild_only
    group = tree.get_command("cia-admin").get_command("emoji")
    assert group.description == "Custom emojis and stickers: add other servers' to this one"
    assert [c.name for c in group.commands] == ["import"]


def menu(tree, interaction, message):
    callback = tree.get_command(IMPORT_MENU, type=discord.AppCommandType.message).callback
    run(callback(interaction, message))


def test_one_emoji_is_imported_at_once(tree):
    guild, client = fake_guild(emojis=[(100000000000000009, "cat")]), fake_client()
    interaction = mod_interaction(guild, client)
    message = fake_message(f"{emoji_text(CAT)} <:old:100000000000000009>")
    message.channel = SimpleNamespace(fetch_message=AsyncMock(return_value=message))
    menu(tree, interaction, message)
    interaction.response.defer.assert_awaited_once_with(ephemeral=True, thinking=True)
    text, kwargs = sent(interaction)
    assert text == "Added <:cat_2:999> as `:cat_2:`.\n1 was already in this server."
    assert kwargs["ephemeral"] and kwargs["allowed_mentions"].to_dict()["parse"] == []
    assert guild.create_custom_emoji.call_args.kwargs["reason"] == "Imported by mod (200)"
    message.channel.fetch_message.assert_awaited_once_with(600)


def test_the_menu_reads_the_message_again_for_its_reactions(tree):
    interaction = mod_interaction(fake_guild(), fake_client())
    given = fake_message()
    again = fake_message(reactions=[discord.PartialEmoji(name="cat", id=CAT.id)])
    given.channel = SimpleNamespace(fetch_message=AsyncMock(return_value=again))
    menu(tree, interaction, given)
    assert sent(interaction)[0] == "Added <:cat:999> as `:cat:`."


def test_the_menu_uses_the_message_it_was_given_when_it_cant_read_it(tree):
    interaction = mod_interaction(fake_guild(), fake_client())
    given = fake_message(emoji_text(CAT))
    given.channel = SimpleNamespace(fetch_message=AsyncMock(side_effect=http_error(discord.Forbidden)))
    menu(tree, interaction, given)
    assert sent(interaction)[0] == "Added <:cat:999> as `:cat:`."


def import_by_link(tree, interaction, link=LINK, name=None):
    callback = tree.get_command("cia-admin").get_command("emoji").get_command("import").callback
    try:
        run(callback(interaction, link, name))
    except app_commands.AppCommandError as e:
        raise AssertionError("refused by the tree") from e


def readable_channel(message, perms=None):
    channel = MagicMock(spec=discord.TextChannel)
    channel.permissions_for.return_value = perms or discord.Permissions(view_channel=True, read_message_history=True)
    channel.fetch_message = AsyncMock(return_value=message)
    channel.mention = "<#500>"
    return channel


def refusal(tree, interaction, **kwargs):
    from ciabot.commands import UserError

    with pytest.raises(UserError) as e:
        import_by_link(tree, interaction, **kwargs)
    return str(e.value)


def test_import_by_link(tree):
    guild = fake_guild()
    channel = readable_channel(fake_message(stickers=[WAVE]))
    guild.get_channel_or_thread = {500: channel}.get
    interaction = mod_interaction(guild, fake_client())
    import_by_link(tree, interaction, f"<{LINK}>", "  Big wave ")
    assert sent(interaction)[0] == "Added the sticker **Big wave**."
    channel.fetch_message.assert_awaited_once_with(600)
    channel.permissions_for.assert_called_once_with(interaction.user)


def test_import_by_link_fetches_the_channel_when_it_isnt_cached(tree):
    guild = fake_guild()
    guild.fetch_channel = AsyncMock(return_value=readable_channel(fake_message(emoji_text(CAT))))
    interaction = mod_interaction(guild, fake_client())
    import_by_link(tree, interaction)
    guild.fetch_channel.assert_awaited_once_with(500)
    assert sent(interaction)[0] == "Added <:cat:999> as `:cat:`."


NOT_FOUND = "I can't find that message in this server."


@pytest.mark.parametrize(
    "link",
    [f"https://discord.com/channels/{GUILD_ID + 1}/500/600", "https://discord.com/channels/@me/500/600", "600"],
)
def test_links_elsewhere(tree, link):
    text = refusal(tree, mod_interaction(fake_guild(), fake_client()), link=link)
    if "@me" in link or link == "600":
        assert text == "That isn't a message link. Copy one from the message's menu: **Copy Message Link**."
    else:
        assert text == NOT_FOUND


@pytest.mark.parametrize("error", [discord.NotFound, discord.Forbidden])
def test_a_channel_that_cant_be_fetched(tree, error):
    guild = fake_guild()
    guild.fetch_channel = AsyncMock(side_effect=http_error(error))
    assert refusal(tree, mod_interaction(guild, fake_client())) == NOT_FOUND


def test_a_channel_in_another_server(tree):
    guild = fake_guild()
    guild.fetch_channel = AsyncMock(side_effect=discord.InvalidData("Guild ID mismatch"))
    assert refusal(tree, mod_interaction(guild, fake_client())) == NOT_FOUND


def test_a_channel_without_messages(tree):
    guild = fake_guild()
    guild.get_channel_or_thread = {500: MagicMock(spec=discord.CategoryChannel)}.get
    assert refusal(tree, mod_interaction(guild, fake_client())) == NOT_FOUND


@pytest.mark.parametrize(
    "perms", [discord.Permissions(view_channel=True), discord.Permissions(read_message_history=True)]
)
def test_a_channel_the_mod_cant_read(tree, perms):
    guild = fake_guild()
    channel = readable_channel(fake_message(emoji_text(CAT)), perms)
    guild.get_channel_or_thread = {500: channel}.get
    assert refusal(tree, mod_interaction(guild, fake_client())) == NOT_FOUND
    channel.fetch_message.assert_not_called()


def test_a_user_who_isnt_a_member(tree):
    guild = fake_guild()
    guild.get_channel_or_thread = {500: readable_channel(fake_message(emoji_text(CAT)))}.get
    interaction = mod_interaction(guild, fake_client())
    interaction.user = SimpleNamespace(id=200)
    assert refusal(tree, interaction) == NOT_FOUND


def test_a_message_that_isnt_there_or_cant_be_read(tree):
    guild = fake_guild()
    channel = readable_channel(None)
    guild.get_channel_or_thread = {500: channel}.get
    channel.fetch_message.side_effect = http_error(discord.NotFound)
    assert refusal(tree, mod_interaction(guild, fake_client())) == NOT_FOUND
    channel.fetch_message.side_effect = http_error(discord.Forbidden)
    assert refusal(tree, mod_interaction(guild, fake_client())) == "I can't read the messages in <#500>."


def offered(tree, message, guild=None, name=None):
    """Imports from message by link; returns the interaction."""
    guild = guild or fake_guild()
    guild.get_channel_or_thread = {500: readable_channel(message)}.get
    interaction = mod_interaction(guild, fake_client([b"image"] * 30))
    import_by_link(tree, interaction, name=name)
    return interaction


def test_refusals_before_importing(tree):
    def refused(message, guild=None, name=None):
        guild = guild or fake_guild()
        guild.get_channel_or_thread = {500: readable_channel(message)}.get
        return refusal(tree, mod_interaction(guild, fake_client()), name=name)

    assert refused(fake_message(emoji_text(CAT)), fake_guild(perms=discord.Permissions(manage_messages=True))) == (
        "I need the **Create Expressions** permission to add emojis and stickers. Nothing was added."
    )
    assert refused(fake_message("hi 🙂", reactions=["🙂"])) == "That message has no custom emojis or stickers."
    assert refused(fake_message(emoji_text(CAT)), fake_guild(emojis=[(CAT.id, "cat")])) == (
        "Everything that message has is already in this server."
    )
    assert refused(fake_message(emoji_text(CAT, PARTY)), name="x_y") == (
        "`name:` works only for a message with one emoji or sticker to import; that one has 2. "
        "Leave it out to pick which to import."
    )
    assert refused(fake_message(emoji_text(CAT)), name="big cat") == (
        "An emoji's name is 2 to 32 letters, digits and underscores."
    )
    assert refused(fake_message(stickers=[WAVE]), name="w") == "A sticker's name is 2 to 30 characters."


def test_a_name_for_one_emoji(tree):
    guild = fake_guild(emojis=[(1, "kitty")])
    interaction = offered(tree, fake_message(emoji_text(CAT)), guild, name=" kitty ")
    assert sent(interaction)[0] == "Added <:kitty_2:999> as `:kitty_2:`."


def picker(tree):
    """Imports from a message with three to offer: the picker, its menu and the server."""
    guild = fake_guild(emojis=[(100000000000000009, "cat")])
    message = fake_message(f"{emoji_text(CAT, PARTY)} <:cat:100000000000000009>", stickers=[WAVE])
    interaction = offered(tree, message, guild)
    interaction.response.defer.assert_not_called()
    text, kwargs = sent(interaction)
    assert text == (
        "That message has 3 to import:\n- `:cat:`\n- `:party:` (animated)\n- the sticker **Wave**\n"
        "1 was already in this server.\nPick which, then press Import."
    )
    assert kwargs["ephemeral"] and kwargs["allowed_mentions"].to_dict()["parse"] == []
    view = kwargs["view"]
    assert isinstance(view, expressions.PickView) and view.timeout == 600
    [select] = [c for c in view.children if isinstance(c, discord.ui.Select)]
    assert (select.min_values, select.max_values) == (1, 3)
    assert [(o.label, o.value) for o in select.options] == [
        ("cat (emoji)", "0"),
        ("party (animated emoji)", "1"),
        ("Wave (sticker)", "2"),
    ]
    guild.create_custom_emoji.assert_not_called()
    return view, select, guild


def test_several_are_picked_first(tree):
    picker(tree)


def click(view, label):
    button = next(c for c in view.children if getattr(c, "label", None) == label)
    pressed = mod_interaction(fake_guild(), fake_client())
    run(button.callback(pressed))
    return pressed


def pick(select, values):
    picker = mod_interaction(fake_guild(), fake_client())
    select._values = values  # what Discord sends back
    run(select.callback(picker))
    picker.response.defer.assert_awaited_once_with()


def test_importing_what_was_picked(tree):
    view, select, guild = picker(tree)
    pick(select, ["0", "2"])
    pressed = click(view, "Import")
    pressed.response.edit_message.assert_awaited_once_with(content="Importing…", view=None)
    assert pressed.edit_original_response.call_args.kwargs == {
        "content": "Added <:cat_2:999> as `:cat_2:`.\nAdded the sticker **Wave**."
    }
    assert view.is_finished()


def test_import_needs_a_pick(tree):
    view, _, guild = picker(tree)
    pressed = click(view, "Import")
    pressed.response.send_message.assert_awaited_once_with("Pick something to import first.", ephemeral=True)
    assert not view.is_finished()
    guild.create_custom_emoji.assert_not_called()


def test_the_picker_can_be_cancelled_or_time_out(tree):
    view, _, guild = picker(tree)
    pressed = click(view, "Cancel")
    pressed.response.edit_message.assert_awaited_once_with(content="Nothing imported.", view=None)
    assert view.is_finished()
    run(view.on_timeout())
    view.asked.edit_original_response.assert_awaited_once_with(
        content="Nothing imported: nobody pressed Import within 10 minutes.", view=None
    )
    view.asked.edit_original_response.side_effect = http_error(discord.NotFound)
    run(view.on_timeout())  # the message is gone: nothing to say


def test_at_most_25_are_offered(tree):
    items = [Item("emoji", 300000000000000000 + n, f"e{n}") for n in range(27)]
    text, kwargs = sent(offered(tree, fake_message(emoji_text(*items))))
    assert text.endswith("- `:e24:`\nThere were 2 more: import again for those.\nPick which, then press Import.")
    assert len(kwargs["view"].select.options) == 25


def test_long_lists_fit_in_a_message(tree):
    items = [Item("emoji", 300000000000000000 + n, "e" * 30 + f"{n:02}") for n in range(25)]
    guild = fake_guild()
    interaction = offered(tree, fake_message(emoji_text(*items)), guild)
    view = sent(interaction)[1]["view"]
    pick(view.select, [str(n) for n in range(25)])
    pressed = click(view, "Import")
    done = pressed.edit_original_response.call_args.kwargs["content"]
    assert len(done) <= 2000 and done.endswith("more.")
    assert guild.create_custom_emoji.await_count == 25


def test_without_a_server(tree):
    interaction = mod_interaction(None, fake_client())
    assert refusal(tree, interaction) == NOT_FOUND
    from ciabot.commands import UserError, import_expressions

    with pytest.raises(UserError, match=r"^This command requires a server\.$"):
        run(import_expressions(interaction, fake_message(emoji_text(CAT)), None))


def test_a_link_to_another_server_is_refused_before_looking(tree):
    guild = fake_guild()
    channel = readable_channel(fake_message(emoji_text(CAT)))
    guild.get_channel_or_thread = {500: channel}.get
    link = f"https://discord.com/channels/{GUILD_ID + 1}/500/600"
    assert refusal(tree, mod_interaction(guild, fake_client()), link=link) == NOT_FOUND
    channel.fetch_message.assert_not_called()


def test_imports_and_refusals_are_logged(tree, caplog):
    caplog.set_level("INFO")
    guild = fake_guild()
    guild.create_custom_emoji.side_effect = http_error(code=50035)
    offered(tree, fake_message(emoji_text(CAT)), guild)
    assert [r.getMessage() for r in caplog.records] == [
        f"Discord refused to add emoji {CAT.id}: 400 Bad Request (error code: 50035): nope",
        f"mod imported 1 emojis and stickers into server {GUILD_ID}",
    ]


def test_the_picker_asks_what_to_import(tree):
    view, select, _ = picker(tree)
    assert select.placeholder == "Pick what to import"
    assert select.min_values == 1
