import asyncio
import random
import re
from datetime import UTC, datetime, timedelta
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import discord
import pytest
from discord import app_commands

from ciabot.bot import CiaBot, reaction_emoji, reply_to, skip_reason, upload_limit, video_fetcher, webhook_username
from ciabot.embeds import Rule
from ciabot.matching import Term
from ciabot.media import MediaError, NoH264, NoVideo, Reencode, TooBig, Video
from ciabot.reactions import ReactionRule
from ciabot.replay import ReplyTo
from ciabot.store import FEATURES, CachedWebhook, Exclusion, Tally
from ciabot.topics import Topics

from .conftest import (
    GUILD_ID,
    FakeWebhook,
    fake_embed,
    make_channel,
    make_config,
    make_message,
    make_thread,
    run,
    sent_message,
)


@pytest.fixture
def bot(tmp_path, store):
    b = CiaBot(make_config(tmp_path), store)
    b._connection.user = discord.Object(id=999)  # what channel.webhooks() compares against
    b.fake_rng = FIRST  # fake tracking tokens the tests can predict
    return b


# Picks the first of whatever it's offered, like a random source that always draws 0.
FIRST = SimpleNamespace(choice=lambda options: options[0])


def always_redact(store, *words):
    def change(s):
        s.triggers = [Term(w) for w in words]
        s.base_chance = s.max_chance = 1.0
        s.random_chance = 1.0 if not words else 0
        s.random_word_chance = 1.0

    store.update_guild(GUILD_ID, change)


def never_redact(store):
    def change(s):
        s.random_chance = 0

    store.update_guild(GUILD_ID, change)


def test_replays_through_webhook_then_deletes(bot, store):
    always_redact(store, "secret")
    msg = make_message("the secret is @everyone")
    run(bot.on_message(msg))
    hook = msg.channel.webhook
    content, kwargs = hook.sent[0]
    assert re.fullmatch(r"the `[^`]+` is @everyone", content)
    assert kwargs["username"] == "Agent Smith"
    assert kwargs["avatar_url"] == "https://cdn.example/avatar.png"
    assert kwargs["allowed_mentions"].everyone is False
    assert kwargs["wait"] is True  # without it, Discord doesn't return the replay
    msg.delete.assert_awaited_once()
    assert store.webhook(msg.channel.id).id == hook.id


def test_failed_replay_keeps_original(bot, store):
    always_redact(store, "secret")
    msg = make_message("secret")

    async def fail(*a, **k):
        raise discord.HTTPException(response=type("R", (), {"status": 500, "reason": "x"})(), message="boom")

    msg.channel.webhook.send = fail
    run(bot.on_message(msg))
    msg.delete.assert_not_awaited()


def test_too_long_replay_leaves_the_message_alone(bot, store, caplog):
    caplog.set_level("INFO")
    always_redact(store)
    msg = make_message(" ".join(["word"] * 900))
    run(bot.on_message(msg))
    assert msg.channel.webhook.sent == []
    msg.delete.assert_not_awaited()
    assert f"The replacement for message {msg.id} would be too long; leaving it alone" in caplog.messages


def test_failed_delete_takes_the_replay_down(bot, store):
    always_redact(store, "secret")
    msg = make_message("secret")
    msg.delete.side_effect = discord.HTTPException(
        response=type("R", (), {"status": 500, "reason": "x"})(), message="boom"
    )
    replays = []
    send = msg.channel.webhook.send

    async def keep(content, **kwargs):
        replays.append(await send(content, **kwargs))
        return replays[-1]

    msg.channel.webhook.send = keep
    run(bot.on_message(msg))
    replays[0].delete.assert_awaited_once()


@pytest.mark.parametrize(
    "extra",
    [
        {"type": discord.MessageType.pins_add},
        {"message_snapshots": [object()]},
        {"reference": discord.MessageReference(message_id=1, channel_id=2, type=discord.MessageReferenceType.forward)},
        {"stickers": [object()]},
    ],
    ids=["system message", "forward snapshot", "forward reference", "sticker"],
)
def test_messages_never_redacted(bot, store, extra):
    always_redact(store, "secret")
    msg = make_message("secret", **extra)
    run(bot.on_message(msg))
    assert msg.channel.webhook.sent == []


def test_bypass_prefix(bot, store):
    always_redact(store, "secret")
    msg = make_message(">>secret")
    run(bot.on_message(msg))
    msg.delete.assert_not_awaited()

    # An empty prefix turns the bypass off (spec 2.2), rather than matching every message.
    def change(s):
        s.bypass_prefix = ""

    store.update_guild(GUILD_ID, change)
    msg = make_message(">>secret")
    run(bot.on_message(msg))
    msg.delete.assert_awaited_once()


def test_forum_post_opener_is_left_alone(bot, store):
    always_redact(store, "secret")
    parent = make_channel(700)
    thread = make_thread(parent, thread_id=800)
    thread.parent = MagicMock(spec=discord.ForumChannel)
    thread.parent.id = 700
    opener = make_message("secret", channel=thread, id=800)
    run(bot.on_message(opener))
    assert parent.webhook.sent == []
    # The post's other messages are like any other.
    assert skip_reason(opener) == "opens a forum or media post"
    assert skip_reason(make_message(poll=object())) == "has attachments, stickers or a poll"
    assert skip_reason(make_message("secret", channel=thread, id=801)) is None


def test_without_manage_webhooks_posts_as_bot(bot, store, caplog):
    always_redact(store, "secret")
    store.update_guild(GUILD_ID, lambda s: setattr(s, "styles", ["[X]"]))
    channel = make_channel(perms=discord.Permissions(manage_messages=True))
    msg = make_message("secret @everyone", channel=channel)
    run(bot.on_message(msg))
    channel.send.assert_awaited_once()
    assert channel.send.call_args.kwargs.get("reference") is None
    assert channel.send.call_args.args == ("<@100>:\n`[X]` @everyone",)
    assert channel.send.call_args.kwargs["allowed_mentions"].to_dict() == {"parse": []}  # pings no one
    msg.delete.assert_awaited_once()
    assert "Channel 500: missing the Manage Webhooks permission" in caplog.text


def test_posting_as_bot_replies_where_the_original_replied(bot, store):
    always_redact(store, "secret")
    store.update_guild(GUILD_ID, lambda s: setattr(s, "styles", ["[X]"]))
    channel = make_channel(perms=discord.Permissions(manage_messages=True))
    reference = discord.MessageReference(message_id=42, channel_id=501, guild_id=GUILD_ID)
    msg = make_message("secret", channel=channel, type=discord.MessageType.reply, reference=reference)
    run(bot.on_message(msg))
    call = channel.send.call_args
    assert call.args == ("<@100>:\n`[X]`",)
    ref = call.kwargs["reference"]
    # Still posted if the replied-to message is gone.
    assert (ref.message_id, ref.channel_id, ref.fail_if_not_exists) == (42, 501, False)
    assert call.kwargs["allowed_mentions"].to_dict() == {"parse": []}


def test_thread_whose_parent_isnt_cached_posts_as_bot(bot, store):
    always_redact(store, "secret")
    thread = make_thread(make_channel(500))
    thread.parent = None
    msg = make_message("secret", channel=thread)
    run(bot.on_message(msg))
    assert thread.send.call_args.args[0].startswith("<@100>:\n")
    msg.delete.assert_awaited_once()


def test_without_manage_messages_leaves_message_alone(bot, store, caplog):
    always_redact(store, "secret")
    channel = make_channel(perms=discord.Permissions(manage_webhooks=True))
    msg = make_message("secret", channel=channel)
    run(bot.on_message(msg))
    assert channel.webhook.sent == [] and channel.send.await_count == 0
    msg.delete.assert_not_awaited()
    assert "Channel 500: missing the Manage Messages permission; not replacing" in caplog.text


def bots_member_only(channel, perms):
    """Gives perms to the bot's own member only, as Discord answers for whoever is asked about."""
    me = channel.guild.me
    channel.permissions_for = lambda member: perms if member is me else discord.Permissions.none()
    return channel


def test_permissions_are_the_bots_own(bot, store):
    always_redact(store, "secret")
    channel = bots_member_only(make_channel(), discord.Permissions(manage_messages=True, manage_webhooks=True))
    msg = make_message("secret", channel=channel)
    run(bot.on_message(msg))
    assert channel.webhook.sent
    msg.delete.assert_awaited_once()


def test_thread_uses_parent_webhook(bot, store):
    always_redact(store, "secret")
    parent = make_channel(500)
    thread = make_thread(parent)
    msg = make_message("secret", channel=thread)
    run(bot.on_message(msg))
    assert parent.webhook.sent[0][1]["thread"] is thread
    parent.create_webhook.assert_awaited_once_with(name="CIABot")


def test_reply_gets_quote_line(bot, store):
    always_redact(store, "secret")
    reference = discord.MessageReference(message_id=42, channel_id=500, guild_id=GUILD_ID)
    msg = make_message("secret", type=discord.MessageType.reply, reference=reference)
    run(bot.on_message(msg))
    # The replied-to message isn't known: link only.
    link = f"https://discord.com/channels/{GUILD_ID}/500/42"
    assert re.fullmatch(rf"> ↪ Replying to {re.escape(link)}\n`[^`]+`", msg.channel.webhook.sent[0][0])

    replied = MagicMock(spec=discord.Message)
    replied.author.id, replied.webhook_id = 7, None
    reference.resolved = replied
    msg = make_message("secret", type=discord.MessageType.reply, reference=reference, channel=make_channel(501))
    run(bot.on_message(msg))
    content, kwargs = msg.channel.webhook.sent[-1]
    assert re.fullmatch(rf"> ↪ Replying to <@7>: {re.escape(link)}\n`[^`]+`", content)
    assert kwargs["allowed_mentions"].users is False


def test_deleted_webhook_is_recreated(bot, store, monkeypatch):
    from ciabot.store import CachedWebhook

    always_redact(store, "secret")
    channel = make_channel()
    store.save_webhook(channel.id, CachedWebhook(1, "stale"))

    class Gone:
        async def send(self, *a, **k):
            raise discord.NotFound(response=type("R", (), {"status": 404, "reason": "x"})(), message="gone")

    monkeypatch.setattr(discord.Webhook, "partial", lambda *a, **k: Gone())
    msg = make_message("secret", channel=channel)
    run(bot.on_message(msg))
    assert channel.webhook.sent and store.webhook(channel.id).id == channel.webhook.id
    msg.delete.assert_awaited_once()


@pytest.mark.parametrize(
    "extra",
    [{"attachments": [object()]}, {"stickers": [object()]}, {"poll": object()}, {"content": ">>secret"}],
)
def test_skipped_messages(bot, store, extra):
    always_redact(store, "secret")
    msg = make_message(**({"content": "secret"} | extra))
    run(bot.on_message(msg))
    assert msg.channel.webhook.sent == []
    msg.delete.assert_not_awaited()


def test_ignores_bots_webhooks_and_dms(bot, store):
    always_redact(store, "secret")
    for msg in (make_message("secret"), make_message("secret", webhook_id=5), make_message("secret", guild=None)):
        if msg.webhook_id is None and msg.guild is not None:
            msg.author.bot = True
        run(bot.on_message(msg))
        assert msg.channel.webhook.sent == []


def test_channel_lists_cover_threads(bot, store):
    always_redact(store, "secret")
    store.update_guild(GUILD_ID, lambda s: (setattr(s, "channel_mode", "deny"), s.channels.add(500)))
    msg = make_message("secret js", channel=make_thread(make_channel(500)))
    run(bot.on_message(msg))
    assert msg.channel.parent.webhook.sent == []
    # The channel list stops redaction only: the js tally still counts.
    msg.add_reaction.assert_awaited()


def test_allow_list(bot, store):
    always_redact(store, "secret")
    store.update_guild(GUILD_ID, lambda s: (setattr(s, "channel_mode", "allow"), s.channels.add(600)))
    outside, inside = (
        make_message("secret", channel=make_channel(500)),
        make_message("secret", channel=make_channel(600)),
    )
    run(bot.on_message(outside))
    run(bot.on_message(inside))
    assert outside.channel.webhook.sent == [] and inside.channel.webhook.sent


def test_pause_and_disable(bot, store):
    always_redact(store, "secret")
    store.update_guild(GUILD_ID, lambda s: setattr(s, "paused_until", 2**40))
    msg = make_message("secret js")
    run(bot.on_message(msg))
    assert msg.channel.webhook.sent == []
    store.update_guild(GUILD_ID, lambda s: (setattr(s, "paused_until", 0), setattr(s, "enabled", False)))
    msg = make_message("secret js")
    run(bot.on_message(msg))
    assert msg.channel.webhook.sent == []
    # Pausing and turning redaction off don't stop tallies.
    assert msg.add_reaction.await_count > 0
    assert store.leaderboard(GUILD_ID, "js")[0][1] == 2


def test_test_instance_only_acts_in_debug_channel(tmp_path, store):
    always_redact(store, "secret")
    bot = CiaBot(make_config(tmp_path, is_production=False, debug_channel_id=42), store)
    elsewhere, debug = make_message("secret"), make_message("secret", channel=make_channel(42))
    run(bot.on_message(elsewhere))
    run(bot.on_message(debug))
    assert elsewhere.channel.webhook.sent == [] and debug.channel.webhook.sent


def test_js_tally_reacts_and_counts(bot, store):
    never_redact(store)
    msg = make_message("I love nodejs")
    run(bot.on_message(msg))
    assert [c.args[0] for c in msg.add_reaction.call_args_list] == ["🇧", "🇦", "🇩"]
    assert store.leaderboard(GUILD_ID, "js") == [(100, 1)]


def test_js_tally_skips_messages_with_links(bot, store):
    never_redact(store)
    msg = make_message("js https://example.com/app.js")
    run(bot.on_message(msg))
    msg.add_reaction.assert_not_awaited()


def test_tally_reaction_goes_on_the_replacement(bot, store):
    always_redact(store, "secret")
    msg = make_message("secret js")
    replays = []
    send = msg.channel.webhook.send

    async def keep(content, **kwargs):
        replays.append(await send(content, **kwargs))
        return replays[-1]

    msg.channel.webhook.send = keep
    run(bot.on_message(msg))
    msg.add_reaction.assert_not_awaited()
    (replacement,) = msg.channel.partials.values()
    assert replacement.id == replays[0].id
    assert replacement.add_reaction.await_count == 3


def give_reactions(store, *rules):
    store.update_guild(GUILD_ID, lambda s: setattr(s, "reactions", list(rules)))


def test_reactions_to_people(bot, store):
    never_redact(store)
    give_reactions(store, ReactionRule(7, "🇱🇮🇧", 20), ReactionRule(8, "👀", 100))
    draws = iter([19, 20])
    bot.rng.randrange = lambda n: next(draws)
    hit, miss = make_message("anything", author_id=7), make_message("anything", author_id=7)
    run(bot.on_message(hit))
    run(bot.on_message(miss))
    assert [c.args[0] for c in hit.add_reaction.call_args_list] == ["🇱", "🇮", "🇧"]
    miss.add_reaction.assert_not_awaited()


def test_reactions_follow_tallies_and_ignore_redaction_settings(bot, store):
    never_redact(store)
    give_reactions(store, ReactionRule(100, "👀", 100))
    store.update_guild(GUILD_ID, lambda s: setattr(s, "enabled", False))
    msg = make_message("nodejs")
    run(bot.on_message(msg))
    assert [c.args[0] for c in msg.add_reaction.call_args_list] == ["🇧", "🇦", "🇩", "👀"]


def test_a_persons_word_never_runs_into_a_tallys(bot, store):
    # The default js tally spells 🇧🇦🇩; a second word after it would read as one (spec 9.2).
    never_redact(store)
    give_reactions(store, ReactionRule(100, "🇱🇮🇧", 100), ReactionRule(100, "👀", 100))
    msg = make_message("nodejs")
    run(bot.on_message(msg))
    assert [c.args[0] for c in msg.add_reaction.call_args_list] == ["🇧", "🇦", "🇩", "👀"]
    # Without a tally's word, the person's word goes on.
    other = make_message("anything")
    run(bot.on_message(other))
    assert [c.args[0] for c in other.add_reaction.call_args_list] == ["🇱", "🇮", "🇧", "👀"]


def test_reactions_go_on_the_replacement(bot, store):
    always_redact(store, "secret")
    give_reactions(store, ReactionRule(100, "👀", 100))
    msg = make_message("secret")
    run(bot.on_message(msg))
    (replacement,) = msg.channel.partials.values()
    assert [c.args[0] for c in replacement.add_reaction.call_args_list] == ["👀"]


def test_reactions_switch(bot, store):
    never_redact(store)
    give_reactions(store, ReactionRule(100, "👀", 100))
    store.update_guild(GUILD_ID, lambda s: setattr(s, "reactions_enabled", False))
    msg = make_message("anything")
    run(bot.on_message(msg))
    msg.add_reaction.assert_not_awaited()


def test_reaction_emoji():
    assert reaction_emoji("🇧🇦🇩") == ["🇧", "🇦", "🇩"]
    assert reaction_emoji("🟣") == ["🟣"]
    (custom,) = reaction_emoji("<:dotnet:123456789012345678>")
    assert custom.id == 123456789012345678 and custom.name == "dotnet"


def test_webhook_username():
    assert webhook_username("Discord Fan") == "Fan"
    assert webhook_username("clyde") == "Citizen"
    assert len(webhook_username("x" * 100)) == 80


@pytest.mark.parametrize(
    ("name", "sent"),
    [
        ("disdiscordcord", "Citizen"),
        ("clclydeyde", "Citizen"),
        ("DisDISCORDcord Fan", "Fan"),
        ("cldiscordyde fan", "fan"),
        ("dis clyde cord", "dis  cord"),
        ("Clyde" * 20 + "x", "x"),
        ("  Fan  ", "Fan"),
    ],
)
def test_a_webhook_name_never_holds_a_refused_word(name, sent):
    assert webhook_username(name) == sent


def forbidden():
    response = type("R", (), {"status": 403, "reason": "Forbidden"})()
    return discord.Forbidden(response, {"code": 50001, "message": "Missing Access"})


def test_command_sync_failure_doesnt_stop_the_bot(tmp_path, store, caplog):
    # A server the bot isn't in used to crash it at startup, and Docker restarted it into the same error.
    b = CiaBot(make_config(tmp_path, guild_id=1111), store)
    b.tree.sync = AsyncMock(side_effect=forbidden())
    run(b.setup_hook())
    assert "isn't in it" in caplog.text and "1111" in caplog.text

    b = CiaBot(make_config(tmp_path), store)
    b.tree.sync = AsyncMock(side_effect=forbidden())
    run(b.setup_hook())
    assert "Couldn't register slash commands" in caplog.text


def test_global_mode_clears_stale_guild_commands(tmp_path, store, caplog):
    b = CiaBot(make_config(tmp_path), store)
    old = SimpleNamespace(name="old")
    b.tree.fetch_commands = AsyncMock(side_effect=[[old, old], []])
    b.tree.sync = AsyncMock(return_value=[])
    with_stale, without = discord.Object(id=1), discord.Object(id=2)

    async def go():
        for guild in (with_stale, without, with_stale):  # the repeat is a reconnect: not checked again
            b.clear_stale_commands(guild)
        await asyncio.gather(*b._background)

    caplog.set_level("INFO")
    run(go())
    assert [c.kwargs for c in b.tree.fetch_commands.await_args_list] == [{"guild": with_stale}, {"guild": without}]
    # Only the server that had some gets written to.
    b.tree.sync.assert_awaited_once_with(guild=with_stale)
    assert "Removed 2 old server-only slash commands from server 1" in caplog.text


def test_the_deploy_command_isnt_stale(tmp_path, store):
    """/cia-deploy is the one server-only command global mode registers (deploy.py)."""
    b = CiaBot(make_config(tmp_path), store)
    guild = discord.Object(id=1)
    b.tree.add_command(app_commands.Group(name="cia-deploy", description="d"), guild=guild)
    b.tree.fetch_commands = AsyncMock(return_value=[SimpleNamespace(name="cia-deploy")])
    b.tree.sync = AsyncMock(return_value=[])

    async def go():
        b.clear_stale_commands(guild)
        await asyncio.gather(*b._background)

    run(go())
    b.tree.sync.assert_not_awaited()


def test_failed_stale_check_is_retried(tmp_path, store):
    b = CiaBot(make_config(tmp_path), store)
    b.tree.fetch_commands = AsyncMock(side_effect=[forbidden(), []])
    guild = discord.Object(id=1)

    async def go():
        b.clear_stale_commands(guild)
        await asyncio.gather(*b._background)
        b.clear_stale_commands(guild)
        await asyncio.gather(*b._background)

    run(go())
    assert b.tree.fetch_commands.await_count == 2


def test_guild_mode_leaves_server_commands_alone(tmp_path, store):
    b = CiaBot(make_config(tmp_path, guild_id=1111), store)
    b.tree.fetch_commands = AsyncMock()
    b.clear_stale_commands(discord.Object(id=1))
    b.tree.fetch_commands.assert_not_awaited()


def test_tally_counts_at_the_message_time(bot, store):
    never_redact(store)

    def cooldown(t):
        t.cooldown_s = 60
        store.save_tally(t)

    cooldown(store.tally(GUILD_ID, "js"))
    first = make_message("nodejs", created_at=datetime(2026, 1, 1, 12, 0, tzinfo=UTC))
    # Arriving late doesn't matter: 30 seconds after the first by Discord's clock is inside the cooldown.
    second = make_message("nodejs", created_at=datetime(2026, 1, 1, 12, 0, 30, tzinfo=UTC))
    third = make_message("nodejs", created_at=datetime(2026, 1, 1, 12, 1, 1, tzinfo=UTC))
    for msg in (first, second, third):
        run(bot.on_message(msg))
    assert store.leaderboard(GUILD_ID, "js") == [(100, 2)]
    # The reaction goes on whether or not the cooldown let it count.
    assert second.add_reaction.await_count == 3


def test_failed_letter_skips_the_rest_of_its_word(bot, store):
    msg = make_message()
    http_error = discord.HTTPException(response=type("R", (), {"status": 400, "reason": "x"})(), message="bad")
    msg.add_reaction = AsyncMock(side_effect=[None, http_error, None])
    run(bot.react(msg, [["🇧", "🇦", "🇩"], ["😀"]]))
    assert [c.args[0] for c in msg.add_reaction.call_args_list] == ["🇧", "🇦", "😀"]


REEL = "https://www.instagram.com/reel/DgtXpWsukeY/?avpt=dTh0bmJrdGt2dmFk"
# The fixed reel, its tracking token faked by FIRST: a for lowercase, A for uppercase, 0 for digits.
FIXED = "https://kkinstagram.com/reel/DgtXpWsukeY/?avpt=aAa0aaAaaAa0aaAa"
CAN_FIX = discord.Permissions(send_messages=True, embed_links=True, manage_messages=True, manage_webhooks=True)


@pytest.fixture
def fixer(bot, store):
    # Reply mode (spec 8.3), as servers stored before replace mode existed have it.
    store.update_guild(GUILD_ID, lambda s: setattr(s, "embeds_mode", "reply"))
    bot.suppress_embeds = AsyncMock()
    return bot


@pytest.fixture
def replacer(bot):
    # Replace mode (spec 8.5): what new servers start with.
    bot.suppress_embeds = AsyncMock()
    return bot


def test_embed_fix_replies_and_hides_the_preview(fixer, store):
    never_redact(store)
    msg = make_message(f"can this power be learned? {REEL}", channel=make_channel(perms=CAN_FIX))
    run(fixer.on_message(msg))
    (call,) = msg.channel.send.call_args_list
    assert call.args == (FIXED,)
    reference = call.kwargs["reference"]
    assert (reference.message_id, reference.channel_id, reference.guild_id) == (msg.id, msg.channel.id, GUILD_ID)
    mentions = call.kwargs["allowed_mentions"]
    assert mentions.replied_user is False and mentions.everyone is False
    fixer.suppress_embeds.assert_awaited_once_with(msg.channel.id, msg.id)


def test_embed_fixes_go_out_in_one_reply_a_line_each(fixer, store):
    never_redact(store)
    msg = make_message(f"{REEL} and https://x.com/a/status/1", channel=make_channel(perms=CAN_FIX))
    run(fixer.on_message(msg))
    (call,) = msg.channel.send.call_args_list
    assert call.args == (f"{FIXED}\nhttps://fxtwitter.com/a/status/1",)


def test_a_failed_fix_reply_is_logged_with_the_message(fixer, store, caplog):
    never_redact(store)
    channel = make_channel(perms=CAN_FIX)
    channel.send = AsyncMock(side_effect=discord.HTTPException(SimpleNamespace(status=500, reason="x"), "boom"))
    msg = make_message(REEL, channel=channel)
    assert run(fixer.fix_embeds(msg, msg, store.ensure_guild(GUILD_ID))) is False
    assert f"Could not post embed fixes for message {msg.id}" in caplog.messages
    fixer.suppress_embeds.assert_not_awaited()


def test_previews_that_wont_hide_are_logged_with_the_message(fixer, store, caplog):
    never_redact(store)
    fixer.suppress_embeds = AsyncMock(
        side_effect=discord.HTTPException(SimpleNamespace(status=500, reason="x"), "boom")
    )
    msg = make_message(REEL, channel=make_channel(perms=CAN_FIX))
    assert run(fixer.fix_embeds(msg, msg, store.ensure_guild(GUILD_ID))) is True
    assert f"Could not hide the previews of message {msg.id}" in caplog.messages


def test_embed_fix_keeps_other_previews(fixer, store):
    never_redact(store)
    msg = make_message(f"{REEL} https://youtu.be/xyz", channel=make_channel(perms=CAN_FIX))
    run(fixer.on_message(msg))
    assert msg.channel.send.call_args.args == (FIXED,)
    fixer.suppress_embeds.assert_not_awaited()


def test_embed_fix_needs_embed_links(fixer, store, caplog):
    never_redact(store)
    perms = discord.Permissions(send_messages=True, manage_messages=True)
    msg = make_message(REEL, channel=make_channel(perms=perms))
    run(fixer.on_message(msg))
    msg.channel.send.assert_not_awaited()
    assert "Channel 500: missing the Send Messages or Embed Links permission" in caplog.text


def test_embed_fix_without_manage_messages_still_replies(fixer, store, caplog):
    never_redact(store)
    msg = make_message(REEL, channel=make_channel(perms=discord.Permissions(send_messages=True, embed_links=True)))
    run(fixer.on_message(msg))
    assert msg.channel.send.call_args.args == (FIXED,)
    fixer.suppress_embeds.assert_not_awaited()
    assert "Channel 500: missing the Manage Messages permission to hide link previews" in caplog.text


def test_embed_fix_can_be_turned_off(fixer, store):
    never_redact(store)

    def off(s):
        s.embed_fixes = []

    store.update_guild(GUILD_ID, off)
    msg = make_message(REEL, channel=make_channel(perms=CAN_FIX))
    run(fixer.on_message(msg))
    msg.channel.send.assert_not_awaited()


def test_embed_fix_ignores_redaction_settings(fixer, store):
    never_redact(store)

    def pause(s):
        s.enabled = False

    store.update_guild(GUILD_ID, pause)
    msg = make_message(REEL, channel=make_channel(perms=CAN_FIX))
    run(fixer.on_message(msg))
    assert msg.channel.send.call_args.args == (FIXED,)


def test_bypass_prefix_makes_the_bot_ignore_the_message(fixer, store):
    # Spec 4.1, item 3: not just redaction, nothing at all.
    always_redact(store, "secret")
    give_reactions(store, ReactionRule(100, "👀", 100))
    channel = make_channel(perms=CAN_FIX)
    for text in (">>secret nodejs", f">>secret {REEL}"):
        msg = make_message(text, channel=channel)
        run(fixer.on_message(msg))
        msg.add_reaction.assert_not_awaited()
    assert channel.webhook.sent == []
    channel.send.assert_not_awaited()
    assert store.leaderboard(GUILD_ID, "js") == []


def test_embed_fix_goes_on_the_replay(fixer, store):
    always_redact(store, "learned")
    msg = make_message(f"can this power be learned? {REEL}", channel=make_channel(perms=CAN_FIX))
    run(fixer.on_message(msg))
    msg.delete.assert_awaited_once()
    (replay_id,) = msg.channel.partials  # the replay, looked up to react and reply to
    assert msg.channel.send.call_args.kwargs["reference"].message_id == replay_id
    fixer.suppress_embeds.assert_awaited_once_with(msg.channel.id, replay_id)


def test_forwards_and_system_messages_are_not_looked_at(fixer, store):
    # Spec 4.1 items 1, 2 and 8: no tallies, no embed fixes.
    never_redact(store)
    forward = make_message(f"nodejs {REEL}", channel=make_channel(perms=CAN_FIX), message_snapshots=[object()])
    pin = make_message(f"nodejs {REEL}", channel=make_channel(perms=CAN_FIX), type=discord.MessageType.pins_add)
    for msg in (forward, pin):
        run(fixer.on_message(msg))
        msg.channel.send.assert_not_awaited()
        msg.add_reaction.assert_not_awaited()
    assert store.leaderboard(GUILD_ID, "js") == []


def test_switches_stop_tallies_and_embed_fixes(fixer, store):
    never_redact(store)

    def off(s):
        s.tallies_enabled = s.embeds_enabled = False

    store.update_guild(GUILD_ID, off)
    tallied, linked = make_message("nodejs"), make_message(REEL, channel=make_channel(perms=CAN_FIX))
    run(fixer.on_message(tallied))
    run(fixer.on_message(linked))
    tallied.add_reaction.assert_not_awaited()
    linked.channel.send.assert_not_awaited()
    assert store.leaderboard(GUILD_ID, "js") == []


def test_channel_list_can_cover_everything(fixer, store):
    always_redact(store, "secret")

    def everything(s):
        s.channel_mode, s.channels, s.channels_cover = "deny", {500}, "everything"

    store.update_guild(GUILD_ID, everything)
    denied = make_thread(make_channel(500, perms=CAN_FIX))
    tallied, linked = make_message("secret js", channel=denied), make_message(REEL, channel=denied)
    run(fixer.on_message(tallied))
    run(fixer.on_message(linked))
    assert denied.parent.webhook.sent == []
    tallied.add_reaction.assert_not_awaited()
    denied.send.assert_not_awaited()
    assert store.leaderboard(GUILD_ID, "js") == []
    # Outside the denied channel, everything still happens.
    other = make_channel(600, perms=CAN_FIX)
    run(fixer.on_message(make_message("secret js", channel=other)))
    run(fixer.on_message(make_message(REEL, channel=other)))
    assert other.webhook.sent and other.send.await_count == 1
    assert store.leaderboard(GUILD_ID, "js") == [(100, 1)]


def test_production_leaves_the_debug_channel_to_the_test_instance(tmp_path, store):
    always_redact(store, "secret")
    bot = CiaBot(make_config(tmp_path, debug_channel_id=42), store)
    elsewhere, debug = make_message("secret"), make_message("secret js", channel=make_channel(42))
    run(bot.on_message(elsewhere))
    run(bot.on_message(debug))
    assert elsewhere.channel.webhook.sent and debug.channel.webhook.sent == []
    debug.add_reaction.assert_not_awaited()


def test_replace_mode_replays_with_fixed_links(replacer, store):
    never_redact(store)
    msg = make_message(f"can this power be learned? {REEL}", channel=make_channel(perms=CAN_FIX))
    run(replacer.on_message(msg))
    ((content, kwargs),) = msg.channel.webhook.sent
    assert content == f"can this power be learned? {FIXED}"
    assert kwargs["username"] == "Agent Smith"
    msg.delete.assert_awaited_once()
    msg.channel.send.assert_not_awaited()  # no reply
    replacer.suppress_embeds.assert_not_awaited()  # the original is gone


def test_replace_mode_and_redaction_share_one_replay(replacer, store):
    always_redact(store, "learned")
    msg = make_message(f"can this power be learned? {REEL}", channel=make_channel(perms=CAN_FIX))
    run(replacer.on_message(msg))
    ((content, _),) = msg.channel.webhook.sent
    assert re.fullmatch(rf"can this power be `[^`]+`\? {re.escape(FIXED)}", content)
    msg.delete.assert_awaited_once()
    msg.channel.send.assert_not_awaited()


def test_replace_mode_ignores_redaction_settings(replacer, store):
    never_redact(store)
    store.update_guild(GUILD_ID, lambda s: (setattr(s, "enabled", False), setattr(s, "paused_until", 2**40)))
    msg = make_message(REEL, channel=make_channel(perms=CAN_FIX))
    run(replacer.on_message(msg))
    assert msg.channel.webhook.sent[0][0] == FIXED


def test_replace_mode_without_fixable_links_does_nothing(replacer, store):
    never_redact(store)
    msg = make_message("https://youtu.be/xyz?si=tracking", channel=make_channel(perms=CAN_FIX))
    run(replacer.on_message(msg))
    assert msg.channel.webhook.sent == []
    msg.delete.assert_not_awaited()
    msg.channel.send.assert_not_awaited()


@pytest.mark.parametrize(
    "perms, extra",
    [
        (discord.Permissions(send_messages=True, embed_links=True, manage_messages=True), {}),  # no webhooks
        (CAN_FIX, {"attachments": [object()]}),
    ],
    ids=["without Manage Webhooks", "with an attachment"],
)
def test_replace_mode_falls_back_to_replying(replacer, store, perms, extra):
    never_redact(store)
    msg = make_message(REEL, channel=make_channel(perms=perms), **extra)
    run(replacer.on_message(msg))
    assert msg.channel.webhook.sent == []
    msg.delete.assert_not_awaited()
    assert msg.channel.send.call_args.args == (FIXED,)
    assert msg.channel.send.call_args.kwargs["reference"].message_id == msg.id


def test_replace_mode_too_long_keeps_the_redaction_and_replies(replacer, store):
    always_redact(store, "secret")
    store.update_guild(GUILD_ID, lambda s: setattr(s, "styles", ["[X]"]))
    # "`[X]` " plus the link fits in 2000 characters; with the 8 characters fixing adds, it doesn't.
    long_link = "https://x.com/" + "a" * 1976
    fixed_link = "https://fxtwitter.com/" + "a" * 1976
    channel = make_channel(perms=CAN_FIX)
    replacer.webhook_for = AsyncMock(return_value=channel.webhook)  # both attempts use the same webhook
    msg = make_message(f"secret {long_link}", channel=channel)
    run(replacer.on_message(msg))
    ((content, _),) = msg.channel.webhook.sent
    assert content.endswith(long_link)
    (replay_id,) = msg.channel.partials
    assert msg.channel.send.call_args.args == (fixed_link,)
    assert msg.channel.send.call_args.kwargs["reference"].message_id == replay_id


STICKER = 4242


def set_sticker(store, sticker=STICKER):
    store.update_guild(GUILD_ID, lambda s: setattr(s, "tracking_sticker", sticker))


def sticker_sends(channel):
    return [c for c in channel.send.call_args_list if "stickers" in c.kwargs]


def test_tracking_sticker_replies_to_the_replay(replacer, store):
    never_redact(store)
    set_sticker(store)
    msg = make_message(REEL, channel=make_channel(perms=CAN_FIX))  # REEL has ?avpt=...
    run(replacer.on_message(msg))
    (replay_id,) = msg.channel.partials
    (sent,) = sticker_sends(msg.channel)
    assert [s.id for s in sent.kwargs["stickers"]] == [STICKER]
    assert sent.args == () and sent.kwargs["reference"].message_id == replay_id
    assert sent.kwargs["allowed_mentions"].replied_user is False


def test_tracking_sticker_in_reply_mode(fixer, store):
    never_redact(store)
    set_sticker(store)
    msg = make_message(REEL, channel=make_channel(perms=CAN_FIX))
    run(fixer.on_message(msg))
    links, sticker = msg.channel.send.call_args_list
    assert links.args == (FIXED,)
    assert sticker.kwargs["reference"].message_id == msg.id


def test_no_tracking_sticker_for_clean_links(replacer, store):
    never_redact(store)
    set_sticker(store)
    msg = make_message("https://www.instagram.com/reel/DgtXpWsukeY/", channel=make_channel(perms=CAN_FIX))
    run(replacer.on_message(msg))
    assert msg.channel.partials  # the fix went out
    assert sticker_sends(msg.channel) == []


def test_no_tracking_sticker_when_unset(replacer, store):
    never_redact(store)
    msg = make_message(REEL, channel=make_channel(perms=CAN_FIX))
    run(replacer.on_message(msg))
    assert msg.channel.partials
    assert sticker_sends(msg.channel) == []


def test_no_tracking_sticker_when_the_fix_didnt_go_out(fixer, store):
    never_redact(store)
    set_sticker(store)
    msg = make_message(REEL, channel=make_channel(perms=discord.Permissions(send_messages=True)))  # no Embed Links
    run(fixer.on_message(msg))
    msg.channel.send.assert_not_awaited()


def test_failed_tracking_sticker_is_only_logged(replacer, store, caplog):
    never_redact(store)
    set_sticker(store)
    channel = make_channel(perms=CAN_FIX)

    async def send(content=None, **kwargs):
        raise discord.HTTPException(SimpleNamespace(status=400, reason="Unknown Sticker"), "Unknown Sticker")

    channel.send = AsyncMock(side_effect=send)
    msg = make_message(REEL, channel=channel)
    run(replacer.on_message(msg))
    assert "Could not send the tracking sticker" in caplog.text


def sticker_settings(store, **changes):
    def change(s):
        s.tracking_sticker = STICKER
        for key, value in changes.items():
            setattr(s, f"tracking_sticker_{key}", value)

    store.update_guild(GUILD_ID, change)


class Rolls:
    """Hands out the given draws in order; asking for more fails the test."""

    def __init__(self, *rolls):
        self.rolls = list(rolls)
        self.stops = []

    def randrange(self, stop):
        self.stops.append(stop)
        assert self.rolls, "no draw was expected"
        value = self.rolls.pop(0)
        assert 0 <= value < stop
        return value


def tracked(minutes, author_id=100):
    sent = datetime(2026, 12, 11, tzinfo=UTC) + timedelta(minutes=minutes)
    return make_message(REEL, author_id=author_id, channel=make_channel(perms=CAN_FIX), created_at=sent)


@pytest.mark.parametrize(("roll", "sent"), [(49, True), (50, False)])
def test_tracking_sticker_chance(fixer, store, roll, sent):
    never_redact(store)
    sticker_settings(store, chance=50)
    fixer.rng = Rolls(roll)
    msg = tracked(0)
    run(fixer.on_message(msg))
    assert bool(sticker_sends(msg.channel)) is sent
    assert fixer.rng.rolls == [] and fixer.rng.stops == [100]  # the chance is a percentage


def test_tracking_sticker_cooldown_is_per_person(fixer, store):
    never_redact(store)
    sticker_settings(store, cooldown=3600)
    fixer.rng = Rolls(0, 0, 0)  # one draw per sticker sent: none during a cooldown
    got = []
    for minutes, author in [(0, 100), (30, 100), (30, 200), (59, 100), (60, 100)]:
        msg = tracked(minutes, author)
        run(fixer.on_message(msg))
        got.append(bool(sticker_sends(msg.channel)))
    assert got == [True, False, True, False, True]
    assert fixer.rng.rolls == []


def test_a_failed_sticker_starts_no_cooldown(fixer, store):
    never_redact(store)
    sticker_settings(store, cooldown=3600)
    first = tracked(0)

    async def send(content=None, **kwargs):
        if "stickers" in kwargs:
            raise discord.HTTPException(SimpleNamespace(status=400, reason="Unknown Sticker"), "Unknown Sticker")
        return sent_message(content)

    first.channel.send = AsyncMock(side_effect=send)
    run(fixer.on_message(first))
    second = tracked(1)
    run(fixer.on_message(second))
    assert sticker_sends(second.channel)


# Topics (spec 11), with the fake model from conftest.


@pytest.fixture
def topical(bot, store):
    bot.topics, bot.topics_state = Topics(fake_embed), "ready"
    never_redact(store)
    store.save_tally(Tally(GUILD_ID, "pets", [], "🐾", topic=["pets", "dog"], topic_threshold=50), new=True)
    return bot


def reactions_on(msg):
    return [c.args[0] for c in msg.add_reaction.call_args_list]


def test_topic_tally_counts_messages_about_it(topical, store):
    msg = make_message("taking my hamster to the vet")
    run(topical.on_message(msg))
    assert reactions_on(msg) == ["🐾"]
    assert store.leaderboard(GUILD_ID, "pets") == [(100, 1)]


def test_topic_tally_skips_other_topics_and_short_messages(topical, store):
    for text in ("pizza for dinner again", "cat"):
        msg = make_message(text)
        run(topical.on_message(msg))
        assert reactions_on(msg) == []
    assert store.leaderboard(GUILD_ID, "pets") == []


def test_topic_tally_counts_once_with_words_and_topic(topical, store):
    store.save_tally(Tally(GUILD_ID, "pets", [Term("vet")], "🐾", topic=["pets"], topic_threshold=50))
    msg = make_message("my dog hates the vet")
    run(topical.on_message(msg))
    assert reactions_on(msg) == ["🐾"]
    assert store.leaderboard(GUILD_ID, "pets") == [(100, 1)]


def test_without_the_model_topic_tallies_count_only_words(topical, store):
    topical.topics, topical.topics_state = None, "failed"
    msg = make_message("taking my hamster to the vet")
    run(topical.on_message(msg))
    assert reactions_on(msg) == []


def test_keyword_redaction_redacts_the_key_word(topical, store):
    def change(s):
        s.random_chance, s.random_word_chance, s.random_mode, s.styles = 1.0, 0, "keywords", ["[X]"]

    store.update_guild(GUILD_ID, change)
    msg = make_message("so my cat knocked the coffee over")
    run(topical.on_message(msg))
    content, _ = msg.channel.webhook.sent[0]
    assert content == "so my `[X]` knocked the coffee over"


def test_censor_hides_the_key_word_only_in_keyword_mode(topical, store):
    def change(s):
        s.random_chance, s.random_word_chance, s.styles = 1.0, 0, ["[X]"]

    store.update_guild(GUILD_ID, change)
    msg = make_message("so my cat knocked the coffee over")
    # The same choices pick some other word in random mode.
    topical.rng = random.Random(0)
    assert topical.censor(msg, store.guild(GUILD_ID)) != "so my `[X]` knocked the coffee over"
    store.update_guild(GUILD_ID, lambda s: setattr(s, "random_mode", "keywords"))
    topical.rng = random.Random(0)
    assert topical.censor(msg, store.guild(GUILD_ID)) == "so my `[X]` knocked the coffee over"


def test_keyword_mode_without_the_model_picks_random_words(topical, store):
    topical.topics, topical.topics_state = None, "loading"

    def change(s):
        s.random_chance, s.random_word_chance, s.random_mode, s.styles = 1.0, 1.0, "keywords", ["[X]"]

    store.update_guild(GUILD_ID, change)
    msg = make_message("my cat")
    run(topical.on_message(msg))
    content, _ = msg.channel.webhook.sent[0]
    assert content == "`[X]` `[X]`"


@pytest.mark.parametrize(("loaded", "state"), [(True, "ready"), (False, "failed")])
def test_topic_model_loads_in_the_background(tmp_path, store, monkeypatch, loaded, state):
    import dataclasses

    import ciabot.bot

    model = Topics(fake_embed) if loaded else None
    asked = []
    monkeypatch.setattr(ciabot.bot, "load_topics", lambda name, folder: asked.append((name, folder)) or model)
    config = dataclasses.replace(make_config(tmp_path), topic_model="some-model", model_dir=tmp_path / "models")
    bot = CiaBot(config, store)
    assert bot.topics_state == "loading"
    run(bot.load_topics())
    assert (bot.topics, bot.topics_state) == (model, state)
    assert asked == [("some-model", tmp_path / "models")]


def exclude(store, kind, target, *features):
    def change(s):
        s.exclusions.append(Exclusion(kind, target, frozenset(features or FEATURES)))

    store.update_guild(GUILD_ID, change)


def test_excluded_users_are_left_out_of_everything(fixer, store):
    always_redact(store, "secret")
    give_reactions(store, ReactionRule(100, "👀", 100))
    store.update_guild(GUILD_ID, lambda s: setattr(s, "tracking_sticker", 5))
    exclude(store, "user", 100)
    msg = make_message(f"secret nodejs {REEL}?igsh=abc", channel=make_channel(perms=CAN_FIX))
    run(fixer.on_message(msg))
    assert msg.channel.webhook.sent == []
    msg.delete.assert_not_awaited()
    msg.add_reaction.assert_not_awaited()
    msg.channel.send.assert_not_awaited()  # no embed fix, so no sticker either
    assert store.leaderboard(GUILD_ID, "js") == []
    # Someone else still gets the works.
    other = make_message("secret", author_id=101)
    run(fixer.on_message(other))
    assert other.channel.webhook.sent


@pytest.mark.parametrize("feature", ["redaction", "tallies", "embeds", "reactions"])
def test_exclusions_are_per_feature(fixer, store, feature):
    always_redact(store, "secret")
    give_reactions(store, ReactionRule(100, "👀", 100))
    exclude(store, "user", 100, feature)
    # The js tally skips messages with links, so links go in a message of their own.
    msg, linked = make_message("secret nodejs"), make_message(REEL, channel=make_channel(perms=CAN_FIX))
    run(fixer.on_message(msg))
    run(fixer.on_message(linked))
    redacted = bool(msg.channel.webhook.sent)
    (target,) = msg.channel.partials.values() if redacted else (msg,)
    reacted = [c.args[0] for c in target.add_reaction.call_args_list]
    assert redacted is (feature != "redaction")
    assert ("🇧" in reacted) is (feature != "tallies")
    assert ("👀" in reacted) is (feature != "reactions")
    assert linked.channel.send.await_count == (0 if feature == "embeds" else 1)
    assert bool(store.leaderboard(GUILD_ID, "js")) is (feature != "tallies")


def test_excluded_roles_cover_their_members(bot, store):
    never_redact(store)
    exclude(store, "role", 55, "tallies")
    member, other = make_message("nodejs"), make_message("nodejs", author_id=101)
    member.author.roles = [SimpleNamespace(id=GUILD_ID), SimpleNamespace(id=55)]
    other.author.roles = [SimpleNamespace(id=GUILD_ID)]
    run(bot.on_message(member))
    run(bot.on_message(other))
    member.add_reaction.assert_not_awaited()
    assert store.leaderboard(GUILD_ID, "js") == [(101, 1)]


# Video uploads (spec 8.8).
CAN_UPLOAD = discord.Permissions(
    send_messages=True, embed_links=True, attach_files=True, manage_messages=True, manage_webhooks=True
)
# Where the reel's video is fetched from: its own site, without the tracking query.
REEL_SOURCE = "https://www.instagram.com/reel/DgtXpWsukeY/"


class FakeVideos:
    """Answers each source with a video, or raises what it's given for it."""

    def __init__(self, answers=None, delay=0.0):
        self.answers = answers or {}
        self.delay = delay
        self.fetched: list[tuple[str, int]] = []

    async def fetch(self, source, limit):
        self.fetched.append((source, limit))
        await asyncio.sleep(self.delay)
        answer = self.answers.get(source, Video("DgtXpWsukeY.mp4", b"video", "progressive"))
        if isinstance(answer, Exception):
            raise answer
        return answer


@pytest.fixture
def uploader(fixer):
    fixer.videos = FakeVideos()
    return fixer


def sends(channel):
    """What went out in the channel: the file name of a video reply, else the text."""
    return [c.kwargs["file"].filename if "file" in c.kwargs else c.args[0] for c in channel.send.call_args_list]


def test_upload_posts_the_video_instead_of_the_link(uploader, store):
    never_redact(store)
    msg = make_message(f"look {REEL}", channel=make_channel(perms=CAN_UPLOAD))
    run(uploader.on_message(msg))
    assert uploader.videos.fetched == [(REEL_SOURCE, 20 << 20)]
    (call,) = msg.channel.send.call_args_list
    assert call.args == () and call.kwargs["file"].filename == "DgtXpWsukeY.mp4"
    assert call.kwargs["file"].fp.read() == b"video"
    assert call.kwargs["reference"].message_id == msg.id
    assert call.kwargs["allowed_mentions"].replied_user is False
    msg.channel.typing.assert_awaited()
    # An uploaded link counts as fixed.
    uploader.suppress_embeds.assert_awaited_once_with(msg.channel.id, msg.id)


def test_upload_videos_first_then_the_other_links(uploader, store):
    never_redact(store)
    msg = make_message(
        f"https://x.com/a/status/1 {REEL} https://instagram.com/p/AbC/", channel=make_channel(perms=CAN_UPLOAD)
    )
    uploader.videos.answers["https://instagram.com/p/AbC/"] = Video("AbC.mp4", b"v2", "progressive")
    run(uploader.on_message(msg))
    assert [s for s, _ in uploader.videos.fetched] == [REEL_SOURCE, "https://instagram.com/p/AbC/"]
    assert sends(msg.channel) == ["DgtXpWsukeY.mp4", "AbC.mp4", "https://fxtwitter.com/a/status/1"]


@pytest.mark.parametrize(
    "failure",
    [NoVideo(), TooBig("too big"), MediaError("yt-dlp: login required"), RuntimeError("bug")],
    ids=["no video", "too big", "fetch fails", "unexpected error"],
)
def test_upload_falls_back_to_the_link(uploader, store, failure):
    never_redact(store)
    uploader.videos.answers[REEL_SOURCE] = failure
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    run(uploader.on_message(msg))
    assert sends(msg.channel) == [FIXED]
    uploader.suppress_embeds.assert_awaited_once()


def test_failed_video_reply_falls_back_to_the_link(uploader, store):
    never_redact(store)
    channel = make_channel(perms=CAN_UPLOAD)

    async def send(content=None, **kwargs):
        if "file" in kwargs:
            raise discord.HTTPException(SimpleNamespace(status=413, reason="Payload Too Large"), "too big")
        return sent_message(content)

    channel.send = AsyncMock(side_effect=send)
    msg = make_message(REEL, channel=channel)
    run(uploader.on_message(msg))
    assert channel.send.call_args.args == (FIXED,)


def test_upload_needs_attach_files(uploader, store, caplog):
    never_redact(store)
    msg = make_message(REEL, channel=make_channel(perms=CAN_FIX))
    run(uploader.on_message(msg))
    assert uploader.videos.fetched == []
    assert sends(msg.channel) == [FIXED]
    assert "Channel 500: missing the Attach Files permission" in caplog.text


@pytest.mark.parametrize(
    "link",
    [
        "https://www.instagram.com/someone/",  # a profile, not a video
        "https://site.example/v/1",  # a site uploads don't cover
    ],
)
def test_links_uploads_dont_cover_get_their_fixed_link_at_once(uploader, store, caplog, link):
    never_redact(store)
    store.update_guild(
        GUILD_ID, lambda s: s.embed_fixes.append(Rule("site.example", "fixsite.example", keep_query=True, upload=True))
    )
    # Not even the permission to attach a file is asked about: there won't be one.
    msg = make_message(link, channel=make_channel(perms=CAN_FIX))
    run(uploader.on_message(msg))
    assert uploader.videos.fetched == [] and "Attach Files" not in caplog.text
    (sent,) = sends(msg.channel)
    assert sent.startswith(("https://kkinstagram.com/someone/", "https://fixsite.example/v/1"))
    msg.channel.typing.assert_not_called()


def test_upload_only_for_rules_that_upload(uploader, store):
    never_redact(store)
    store.update_guild(GUILD_ID, lambda s: setattr(s, "embed_fixes", [Rule("instagram.com", "kkinstagram.com")]))
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    run(uploader.on_message(msg))
    assert uploader.videos.fetched == [] and sends(msg.channel) == [FIXED]


def test_no_uploads_without_yt_dlp(fixer, store):
    never_redact(store)
    assert fixer.videos is None  # CIABOT_YTDLP=off in tests
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    run(fixer.on_message(msg))
    assert sends(msg.channel) == [FIXED]


@pytest.mark.parametrize("perms", [CAN_UPLOAD, CAN_UPLOAD & ~discord.Permissions(manage_webhooks=True)])
def test_replace_mode_never_uploads(replacer, store, perms):
    # Replaced or, without Manage Webhooks, replied to: in replace mode the links preview as usual.
    never_redact(store)
    replacer.videos = FakeVideos()
    msg = make_message(REEL, channel=make_channel(perms=perms))
    run(replacer.on_message(msg))
    assert replacer.videos.fetched == []


@pytest.mark.parametrize("tier, limit", [(0, 20 << 20), (1, 20 << 20), (2, 50 << 20), (3, 100 << 20)])
def test_upload_limit_follows_the_boost_level(uploader, store, tier, limit):
    never_redact(store)
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    msg.guild.premium_tier = tier
    run(uploader.on_message(msg))
    assert uploader.videos.fetched == [(REEL_SOURCE, limit)]
    assert upload_limit(tier) == limit


def test_slow_uploads_fall_back_to_links(uploader, store, monkeypatch):
    never_redact(store)
    monkeypatch.setattr("ciabot.bot.UPLOAD_TIMEOUT", 0.05)
    uploader.videos.delay = 1
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    run(uploader.on_message(msg))
    assert sends(msg.channel) == [FIXED]


def offer(video=None, error=None, delay=0.0, secs=111.0):
    """fetch's offer to re-encode: its run makes video after delay, or raises error."""
    runs = []

    async def make(_offer):
        runs.append(1)
        await asyncio.sleep(delay)
        if error:
            raise error
        return video or Video("DgtXpWsukeY.mp4", b"re-encoded", "re-encoded 360p 515 kbps", "0")

    o = Reencode(TooBig(size=30 << 20), make, secs)
    o.runs = runs  # type: ignore[attr-defined]
    return o


def test_upload_takes_the_offer_to_re_encode(uploader, store, caplog):
    never_redact(store)
    uploader.videos.answers[REEL_SOURCE] = o = offer()
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    with caplog.at_level("INFO"):
        run(uploader.on_message(msg))
    assert o.runs == [1]
    (call,) = msg.channel.send.call_args_list
    assert call.kwargs["file"].fp.read() == b"re-encoded"
    uploader.suppress_embeds.assert_awaited_once()
    assert "Re-encoding the video from" in caplog.text and "111 s of video re-encoded in" in caplog.text


def test_re_encode_outlives_the_message_deadline(uploader, store, monkeypatch):
    # A re-encode takes minutes: it isn't held to the message's time for its videos, only to its own
    # budget.
    never_redact(store)
    monkeypatch.setattr("ciabot.bot.UPLOAD_TIMEOUT", 0.05)
    uploader.videos.answers[REEL_SOURCE] = offer(delay=0.2)
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    run(uploader.on_message(msg))
    assert sends(msg.channel) == ["DgtXpWsukeY.mp4"]


@pytest.mark.parametrize(
    "o, budget",
    [
        (lambda: offer(error=TooBig("the video doesn't fit the upload limit: the re-encode came out at 9 bytes")), 1.0),
        (lambda: offer(error=MediaError("the re-encode came out cut short: 7.1 s of 30.0")), 1.0),
        (lambda: offer(error=RuntimeError("bug")), 1.0),
        (lambda: offer(delay=1), 0.05),
    ],
    ids=["over the limit", "cut short", "unexpected error", "over its budget"],
)
def test_failed_re_encode_falls_back_to_the_link(uploader, store, monkeypatch, o, budget):
    never_redact(store)
    monkeypatch.setattr("ciabot.bot.ENCODE_BUDGET", budget)
    uploader.videos.answers[REEL_SOURCE] = o()
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    run(uploader.on_message(msg))
    assert sends(msg.channel) == [FIXED]


def test_an_offer_not_taken_is_its_cause(uploader, store):
    # Code that doesn't know offers sees a MediaError like any other, and says why.
    o = offer()
    assert (
        isinstance(o, MediaError)
        and str(o) == "the video doesn't fit the upload limit: 31457280 bytes (a re-encode may fit)"
    )
    assert isinstance(Reencode(NoH264(), o._run).cause, NoH264)


def test_re_encode_holds_the_upload_slot(uploader, store):
    # One video at a time is fetched, encoded and in memory: the second message waits.
    never_redact(store)
    order = []

    async def fetch(source, limit):
        order.append("fetch")

        async def make(_offer):
            order.append("encode start")
            await asyncio.sleep(0.05)
            order.append("encode end")
            return Video("DgtXpWsukeY.mp4", b"re-encoded", "re-encoded", "0")

        raise Reencode(TooBig(size=1), make)

    uploader.videos.fetch = fetch

    async def go():
        msgs = [make_message(REEL, channel=make_channel(perms=CAN_UPLOAD)) for _ in range(2)]
        await asyncio.gather(*(uploader.on_message(m) for m in msgs))
        return msgs

    msgs = run(go())
    assert order == ["fetch", "encode start", "encode end"] * 2
    assert all(sends(m.channel) == ["DgtXpWsukeY.mp4"] for m in msgs)


def test_one_upload_at_a_time(uploader, store):
    never_redact(store)
    uploader.videos.delay = 0.05
    running = 0
    most = 0
    fetch = uploader.videos.fetch

    async def counting(source, limit):
        nonlocal running, most
        running += 1
        most = max(most, running)
        try:
            return await fetch(source, limit)
        finally:
            running -= 1

    uploader.videos.fetch = counting

    async def go():
        msgs = [make_message(REEL, channel=make_channel(perms=CAN_UPLOAD)) for _ in range(3)]
        await asyncio.gather(*(uploader.on_message(m) for m in msgs))
        return msgs

    msgs = run(go())
    assert most == 1
    assert all(sends(m.channel) == ["DgtXpWsukeY.mp4"] for m in msgs)


def test_tracking_sticker_after_an_upload(uploader, store):
    never_redact(store)
    store.update_guild(GUILD_ID, lambda s: setattr(s, "tracking_sticker", 42))
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    uploader.rng = SimpleNamespace(randrange=lambda n: 0)
    run(uploader.on_message(msg))
    assert msg.channel.send.call_args.kwargs["stickers"][0].id == 42


def test_video_fetcher(tmp_path, caplog):
    assert video_fetcher("OFF") is None
    f = video_fetcher(str(tmp_path / "yt-dlp"))
    assert f is not None and f.tools.ytdlp == str(tmp_path / "yt-dlp")


# More of what the bot does with a message.


def test_reactions_already_added_are_skipped(bot):
    msg = make_message()
    run(bot.react(msg, [["🇧", "🇦", "🇩"], ["🇦", "😀"]]))
    assert reactions_on(msg) == ["🇧", "🇦", "🇩", "😀"]


def test_missing_reaction_permission_stops_reacting(bot, caplog):
    msg = make_message()
    msg.add_reaction = AsyncMock(side_effect=forbidden())
    run(bot.react(msg, [["🇧", "🇦"], ["😀"]]))
    assert msg.add_reaction.await_count == 1
    assert "Channel 500: missing the Add Reactions or Use External Emojis permission" in caplog.text


def test_a_warning_repeats_hourly_per_channel_and_problem(bot, monkeypatch, caplog):
    clock = [1000.0]
    monkeypatch.setattr("ciabot.bot.time.monotonic", lambda: clock[0])
    for now, channel, problem in [
        (1000, 500, "a"),
        (4599, 500, "a"),
        (4600, 500, "a"),
        (4600, 501, "a"),
        (4600, 500, "b"),
    ]:
        clock[0] = now
        bot.warn_once(channel, problem)
    assert [r.getMessage() for r in caplog.records] == [
        "Channel 500: a",
        "Channel 500: a",
        "Channel 501: a",
        "Channel 500: b",
    ]


@pytest.mark.parametrize(
    ("extra", "expected"),
    [
        # Discord can leave the server out of the reference: it's the message's own.
        (
            {"type": discord.MessageType.reply, "reference": discord.MessageReference(message_id=42, channel_id=501)},
            ReplyTo(GUILD_ID, 501, 42),
        ),
        ({"type": discord.MessageType.reply, "reference": None}, None),
        ({"reference": discord.MessageReference(message_id=42, channel_id=501, guild_id=GUILD_ID)}, None),
    ],
    ids=["reply", "reply without a reference", "not a reply"],
)
def test_reply_to(extra, expected):
    assert reply_to(make_message(**extra)) == expected


def test_hiding_previews_sets_the_suppress_embeds_flag(bot):
    bot.http.edit_message = AsyncMock()
    run(bot.suppress_embeds(500, 42))
    bot.http.edit_message.assert_awaited_once()
    args, kwargs = bot.http.edit_message.await_args
    assert args == (500, 42) and kwargs["params"].payload == {"tts": False, "flags": 4}


def test_a_cached_webhook_is_used_as_is(bot, store):
    store.save_webhook(500, CachedWebhook(1, "token"))
    bot.http._HTTPClient__session = object()  # what a logged-in client has
    channel = make_channel()
    hook = run(bot.webhook_for(channel))
    assert (hook.id, hook.token) == (1, "token") and hook._state is bot._connection
    channel.webhooks.assert_not_awaited()
    channel.create_webhook.assert_not_awaited()


def test_the_bots_own_webhook_is_reused(bot, store):
    channel = make_channel()
    theirs, tokenless, mine = FakeWebhook(78), FakeWebhook(79, token=None), FakeWebhook(80)
    theirs.user = SimpleNamespace(id=5)
    channel.webhooks = AsyncMock(return_value=[theirs, tokenless, mine])
    assert run(bot.webhook_for(channel)) is mine
    channel.create_webhook.assert_not_awaited()
    assert store.webhook(500) == CachedWebhook(80, "secret")


@pytest.mark.parametrize("as_bot", [True, False])
def test_a_deleted_webhook_that_cant_be_made_again(replacer, store, monkeypatch, as_bot):
    class Gone:
        async def send(self, *a, **k):
            raise discord.NotFound(response=SimpleNamespace(status=404, reason="x"), message="gone")

    monkeypatch.setattr(discord.Webhook, "partial", lambda *a, **k: Gone())
    if as_bot:
        always_redact(store, "secret")
        store.update_guild(GUILD_ID, lambda s: setattr(s, "styles", ["[X]"]))
    else:
        never_redact(store)
    channel = make_channel(perms=discord.Permissions(send_messages=True, embed_links=True, manage_messages=True))
    store.save_webhook(channel.id, CachedWebhook(1, "stale"))
    msg = make_message("secret" if as_bot else REEL, channel=channel)
    run(replacer.on_message(msg))
    if as_bot:
        # The cover-up posts the copy itself.
        assert channel.send.call_args.args == ("<@100>:\n`[X]`",)
        msg.delete.assert_awaited_once()
    else:
        # A fix alone falls back to replying.
        assert channel.send.call_args.args == (FIXED,)
        msg.delete.assert_not_awaited()


def test_redaction_and_fixed_links_go_out_as_the_bot_without_webhooks(replacer, store):
    always_redact(store, "learned")
    store.update_guild(GUILD_ID, lambda s: setattr(s, "styles", ["[X]"]))
    perms = discord.Permissions(send_messages=True, embed_links=True, manage_messages=True)
    msg = make_message(f"can this power be learned? {REEL}", channel=make_channel(perms=perms))
    run(replacer.on_message(msg))
    (call,) = msg.channel.send.call_args_list
    assert call.args == (f"<@100>:\ncan this power be `[X]`? {FIXED}",)
    msg.delete.assert_awaited_once()


def test_redaction_draws_from_the_bots_random_source(bot, store):
    always_redact(store, "secret")
    store.update_guild(GUILD_ID, lambda s: setattr(s, "styles", ["[X]"]))
    bot.rng = Rolls(99, 0)  # the trigger's draw, then its style's
    msg = make_message("secret")
    run(bot.on_message(msg))
    assert msg.channel.webhook.sent[0][0] == "`[X]`"
    assert bot.rng.rolls == []


@pytest.mark.parametrize(
    ("perms", "sent"),
    [
        (discord.Permissions(send_messages_in_threads=True, embed_links=True), True),
        (discord.Permissions(send_messages=True, embed_links=True), False),
    ],
    ids=["send in threads", "send in channels only"],
)
def test_embed_fixes_in_threads_need_send_messages_in_threads(fixer, store, perms, sent):
    never_redact(store)
    thread = make_thread(make_channel(perms=perms))
    run(fixer.on_message(make_message(REEL, channel=thread)))
    assert thread.send.await_count == int(sent)


@pytest.mark.parametrize(
    ("content", "perms"),
    [
        (f"{REEL} https://youtu.be/xyz", CAN_FIX),  # a preview stays
        (REEL, discord.Permissions(send_messages=True, embed_links=True)),  # can't hide previews
    ],
    ids=["previews kept", "without Manage Messages"],
)
def test_tracking_sticker_when_previews_stay(fixer, store, content, perms):
    never_redact(store)
    set_sticker(store)
    msg = make_message(content, channel=make_channel(perms=perms))
    run(fixer.on_message(msg))
    assert msg.channel.send.call_args_list[0].args == (FIXED,)
    assert sticker_sends(msg.channel)


def test_no_reply_without_links_to_fix(fixer, store):
    # A link in <> shows no preview, so it isn't fixed.
    msg = make_message(f"<{REEL}> https://youtu.be/xyz", channel=make_channel(perms=CAN_FIX))
    assert run(fixer.fix_embeds(msg, msg, store.ensure_guild(GUILD_ID))) is False
    msg.channel.send.assert_not_awaited()


def test_an_uploaded_video_counts_as_fixed_when_the_link_reply_fails(uploader, store):
    never_redact(store)
    set_sticker(store)
    channel = make_channel(perms=CAN_UPLOAD)

    async def send(content=None, **kwargs):
        if content is not None:
            raise discord.HTTPException(SimpleNamespace(status=500, reason="x"), "boom")
        return sent_message(content)

    channel.send = AsyncMock(side_effect=send)
    msg = make_message(f"https://x.com/a/status/1 {REEL}", channel=channel)
    run(uploader.on_message(msg))
    assert "file" in channel.send.call_args_list[0].kwargs
    assert sticker_sends(channel)


def test_no_time_for_the_upload_slot_posts_the_link(uploader, store, monkeypatch):
    never_redact(store)
    monkeypatch.setattr("ciabot.bot.UPLOAD_TIMEOUT", 0.05)
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))

    async def go():
        await uploader._upload_slot.acquire()  # another message's video
        await asyncio.wait_for(uploader.on_message(msg), 5)

    run(go())
    assert uploader.videos.fetched == []
    assert sends(msg.channel) == [FIXED]


def test_a_slow_fetch_posts_the_link(uploader, store, monkeypatch):
    never_redact(store)
    monkeypatch.setattr("ciabot.bot.FETCH_TIMEOUT", 0.05)
    uploader.videos.delay = 1
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    run(uploader.on_message(msg))
    assert sends(msg.channel) == [FIXED]


def test_no_time_left_to_post_a_re_encoded_video_posts_the_link(uploader, store, monkeypatch):
    never_redact(store)
    monkeypatch.setattr("ciabot.bot.POST_TIMEOUT", -1)
    uploader.videos.answers[REEL_SOURCE] = offer()
    msg = make_message(REEL, channel=make_channel(perms=CAN_UPLOAD))
    run(uploader.on_message(msg))
    assert sends(msg.channel) == [FIXED]


def test_a_slow_video_post_falls_back_to_the_link(uploader, store, monkeypatch):
    never_redact(store)
    monkeypatch.setattr("ciabot.bot.POST_TIMEOUT", 0.05)
    uploader.videos.answers[REEL_SOURCE] = offer()
    channel = make_channel(perms=CAN_UPLOAD)

    async def send(content=None, **kwargs):
        if "file" in kwargs:
            await asyncio.sleep(1)
        return sent_message(content)

    channel.send = AsyncMock(side_effect=send)
    msg = make_message(REEL, channel=channel)
    run(uploader.on_message(msg))
    assert [c.args for c in channel.send.call_args_list][-1] == (FIXED,)


def test_a_failed_typing_indicator_doesnt_stop_uploads(uploader, store):
    never_redact(store)
    channel = make_channel(perms=CAN_UPLOAD)
    channel.typing = AsyncMock(side_effect=discord.HTTPException(SimpleNamespace(status=500, reason="x"), "boom"))
    msg = make_message(REEL, channel=channel)
    run(uploader.on_message(msg))
    assert sends(channel) == ["DgtXpWsukeY.mp4"]


def enlist(store, author_id=100):
    store.update_guild(GUILD_ID, lambda s: setattr(s, "dossiers_enabled", True))
    store.enlist(GUILD_ID, author_id)


def dossier_today(store, msg, author_id=100):
    return store.dossier(GUILD_ID, author_id, int(msg.created_at.timestamp() // 86400))


def test_a_channel_without_parent_id(bot, store):
    # discord.TextChannel has no parent_id; only threads do.
    never_redact(store)
    enlist(store)
    channel = make_channel()
    del channel.parent_id
    msg = make_message("nodejs", channel=channel)
    run(bot.on_message(msg))
    assert store.leaderboard(GUILD_ID, "js") == [(100, 1)]
    assert dossier_today(store, msg).channels == {500: 1}


def test_a_message_is_recorded_once(bot, store):
    # The message's ID goes with the record, which is how sync and a second look know it.
    never_redact(store)
    enlist(store)
    msg = make_message("hello")
    run(bot.on_message(msg))
    run(bot.on_message(msg))
    assert dossier_today(store, msg).messages == 1


def test_a_cover_up_that_didnt_go_out_isnt_recorded_as_one(bot, store):
    always_redact(store, "secret")
    enlist(store)
    msg = make_message("secret", channel=make_channel(perms=discord.Permissions(manage_webhooks=True)))
    run(bot.on_message(msg))
    t = dossier_today(store, msg)
    assert (t.messages, t.redactions) == (1, 0)


def test_a_persons_spelled_word_keeps_the_interests_off(bot, store):
    never_redact(store)
    enlist(store)
    bot.topics, bot.topics_state = Topics(fake_embed), "ready"
    give_reactions(store, ReactionRule(100, "🇱🇮🇧", 100))
    store.update_guild(GUILD_ID, lambda s: s.dossier_reactions.update({"pets": "🇵🇪🇹"}))
    msg = make_message("my cats and dogs")
    run(bot.on_message(msg))
    assert reactions_on(msg) == ["🇱", "🇮", "🇧"]
