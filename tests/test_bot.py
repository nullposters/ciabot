import discord
import pytest

from ciabot.bot import LIB_REACTION_USER_ID, CiaBot
from ciabot.redaction import MAX_MESSAGE_LENGTH

from .conftest import make_config, make_message, run


@pytest.fixture
def bot(tmp_path, store):
    return CiaBot(make_config(tmp_path), store)


def always_redact(store):
    store.settings.selection_chance = 1.0
    store.settings.redaction_chance = 1.0


def test_redacts_by_posting_copy_then_deleting(bot, store):
    always_redact(store)
    msg = make_message("hello @everyone")
    run(bot.on_message(msg))
    msg.channel.send.assert_awaited_once()
    args, kwargs = msg.channel.send.call_args
    assert args[0].startswith("<@100>:\n")
    assert "@everyone" not in args[0]
    assert kwargs["allowed_mentions"].everyone is False
    msg.delete.assert_awaited_once()


def test_failed_send_keeps_original(bot, store):
    always_redact(store)
    msg = make_message("hello world")
    msg.channel.send.side_effect = discord.HTTPException(response=_response(400), message="too long")
    run(bot.on_message(msg))
    msg.delete.assert_not_awaited()


def test_long_message_is_split(bot, store):
    always_redact(store)
    msg = make_message(" ".join(["word"] * 900))
    run(bot.on_message(msg))
    sent = [c.args[0] for c in msg.channel.send.call_args_list]
    assert len(sent) > 1
    assert all(len(s) <= MAX_MESSAGE_LENGTH for s in sent)
    msg.delete.assert_awaited_once()


@pytest.mark.parametrize(
    "extra",
    [
        {"attachments": [object()]},
        {"stickers": [object()]},
        {"content": ">>secret stuff"},
        {"content": ""},
    ],
)
def test_skipped_messages(bot, store, extra):
    always_redact(store)
    msg = make_message(**({"content": "hello world"} | extra))
    run(bot.on_message(msg))
    msg.channel.send.assert_not_awaited()
    msg.delete.assert_not_awaited()


def test_blacklist_covers_threads(bot, store):
    always_redact(store)
    store.settings.channel_blacklist = {500}
    msg = make_message(channel_id=777, parent_id=500, content="hello js")
    run(bot.on_message(msg))
    msg.channel.send.assert_not_awaited()
    msg.add_reaction.assert_not_awaited()


def test_whitelist(bot, store):
    always_redact(store)
    store.settings.channel_whitelist = {600}
    outside = make_message(channel_id=500)
    inside = make_message(channel_id=600)
    run(bot.on_message(outside))
    run(bot.on_message(inside))
    outside.channel.send.assert_not_awaited()
    inside.channel.send.assert_awaited()


def test_timeout_stops_bot(bot, store):
    always_redact(store)
    store.settings.timeout_expiration = 2**40
    msg = make_message()
    run(bot.on_message(msg))
    msg.channel.send.assert_not_awaited()


def test_non_production_only_acts_in_debug_channel(tmp_path, store):
    always_redact(store)
    bot = CiaBot(make_config(tmp_path, is_production=False, debug_channel_id=42), store)
    elsewhere = make_message(channel_id=500)
    debug = make_message(channel_id=42)
    run(bot.on_message(elsewhere))
    run(bot.on_message(debug))
    elsewhere.channel.send.assert_not_awaited()
    debug.channel.send.assert_awaited()


def test_ignores_bots_and_dms(bot, store):
    always_redact(store)
    from_bot = make_message()
    from_bot.author.bot = True
    dm = make_message(guild=None)
    run(bot.on_message(from_bot))
    run(bot.on_message(dm))
    from_bot.channel.send.assert_not_awaited()
    dm.channel.send.assert_not_awaited()


def test_js_reaction(bot, store):
    store.settings.selection_chance = 0
    msg = make_message("I love JS")
    run(bot.on_message(msg))
    assert [c.args[0] for c in msg.add_reaction.call_args_list] == ["🇧", "🇦", "🇩"]


def test_no_reaction_on_links(bot, store):
    msg = make_message("https://example.com/app.js")
    run(bot.on_message(msg))
    msg.add_reaction.assert_not_awaited()


def test_lib_reaction(bot, store):
    store.settings.selection_chance = 0
    bot.rng.random = lambda: 0.0
    msg = make_message("anything", author_id=LIB_REACTION_USER_ID)
    run(bot.on_message(msg))
    assert [c.args[0] for c in msg.add_reaction.call_args_list] == ["🇱", "🇮", "🇧"]


def _response(status):
    from types import SimpleNamespace

    return SimpleNamespace(status=status, reason="error")
