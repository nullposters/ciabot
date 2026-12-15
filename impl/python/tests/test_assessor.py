"""Dossier assessments written by a model through OpenRouter (assessor.py, #160), with a fake HTTP
session in place of OpenRouter."""

import asyncio
import json
import logging
import time
from collections import Counter
from types import SimpleNamespace
from unittest.mock import AsyncMock

import aiohttp
import discord
import pytest
from aiohttp import web

from ciabot import assessor as assessor_module
from ciabot.assessor import MAX_LENGTH, SYSTEM_PROMPT, Assessor, AssessorError, clean, model_problems
from ciabot.bot import CiaBot
from ciabot.commands import UserError
from ciabot.config import Config, ConfigError
from ciabot.dossiers import Activity, File, Totals, facts, render
from ciabot.settings_file import dump, load, read
from ciabot.store import GuildSettings, ValidationError, default_tallies

from .conftest import GUILD_ID, make_config, make_message, run
from .test_commands import command

AGENT, FRIEND = 123456789012345678, 223456789012345678
MODELS = {"data": [{"id": "anthropic/claude-haiku"}, {"id": "meta-llama/llama-3.1-8b-instruct:free"}, {"id": "x y"}]}


def answer(text):
    return {"choices": [{"message": {"role": "assistant", "content": text}}]}


HEADERS = {"Authorization": "Bearer sk-secret", "X-Title": "ciabot"}


class FakeResponse:
    def __init__(self, status, body, stall=False):
        self.status, self._body, self._stall = status, body, stall

    async def json(self):
        if isinstance(self._body, Exception):
            raise self._body
        return self._body

    async def __aenter__(self):
        if self._stall:
            await asyncio.Event().wait()  # never answers
        return self

    async def __aexit__(self, *exc):
        return False


class FakeOpenRouter:
    """Answers the two endpoints the assessor uses, and records what it was asked."""

    def __init__(self, models=MODELS, chat=None, status=200, fail=None, stall=False):
        self.models, self.chat, self.status, self.fail = models, chat or answer("Subject is watched."), status, fail
        self.stall = stall
        self.requests = []

    def session(self):
        return self

    async def __aenter__(self):
        return self

    async def __aexit__(self, *exc):
        return False

    def _respond(self, method, url, headers, payload=None):
        self.requests.append((method, url, headers, payload))
        if self.fail:
            raise self.fail
        return FakeResponse(self.status, self.models if url.endswith("/models") else self.chat, self.stall)

    def get(self, url, headers):
        return self._respond("GET", url, headers)

    def post(self, url, json, headers):
        return self._respond("POST", url, headers, json)

    @property
    def chats(self):
        return [r for r in self.requests if r[0] == "POST"]


def assessor(fake, allowed=(), clock=time.monotonic):
    return Assessor("sk-secret", allowed, session=fake.session, clock=clock)


# The module


def test_model_ids():
    assert model_problems("") == []
    assert model_problems("anthropic/claude-haiku") == []
    assert model_problems("meta-llama/llama-3.1-8b-instruct:free") == []
    assert model_problems("has space")
    assert model_problems("a" * 101)


def test_clean_keeps_one_plain_line():
    assert (
        clean('  "Subject **likes** cats.\n\nNoted <@123> @everyone <#456> <@&7>."  ') == "Subject likes cats. Noted ."
    )
    long = clean("word " * 200)
    assert len(long) <= MAX_LENGTH + 1 and long.endswith("…")


@pytest.mark.parametrize(
    "text, want",
    [
        ("Subject __likes__ cats", "Subject likes cats"),
        ('"Xavier noted X"', "Xavier noted X"),
        ("a" * MAX_LENGTH, "a" * MAX_LENGTH),
        ("a" * (MAX_LENGTH + 1), "a" * MAX_LENGTH + "…"),
        # Cut after the last whole word, without the punctuation that ended it.
        ("boX; " * 150, "boX; " * 119 + "boX…"),
        ("bo boX; " + "x" * MAX_LENGTH, "bo boX…"),
    ],
)
def test_clean_cuts_at_a_word(text, want):
    assert clean(text) == want


def test_the_key_stays_out_of_repr():
    a = Assessor("sk-secret", ("m/x",))
    assert "sk-secret" not in repr(a)
    config = Config("t", None, True, None, None, None, 514, openrouter_key="sk-secret")
    assert "sk-secret" not in repr(config)


def test_models_are_listed_filtered_and_kept():
    fake, now = FakeOpenRouter(), [0.0]
    a = assessor(fake, clock=lambda: now[0])
    assert run(a.models()) == ["anthropic/claude-haiku", "meta-llama/llama-3.1-8b-instruct:free"]
    run(a.models())
    assert len(fake.requests) == 1
    method, url, headers, _ = fake.requests[0]
    assert (method, url) == ("GET", "https://openrouter.ai/api/v1/models")
    assert headers == HEADERS
    now[0] = 3601
    run(a.models())
    assert len(fake.requests) == 2
    limited = assessor(FakeOpenRouter(), allowed=("anthropic/claude-haiku", "gone/model"))
    assert run(limited.models()) == ["anthropic/claude-haiku"]


def test_models_are_kept_for_an_hour_from_when_they_were_fetched():
    fake, now = FakeOpenRouter(), [10000.0]
    a = assessor(fake, clock=lambda: now[0])
    for now[0] in (10000.0, 13600.0, 13601.0, 17201.0):
        run(a.models())
    assert len(fake.requests) == 2


@pytest.mark.parametrize(
    "fake, error",
    [
        (FakeOpenRouter(status=500), "OpenRouter answered 500 for the list of models"),
        (FakeOpenRouter(fail=aiohttp.ClientConnectionError("down")), "couldn't get OpenRouter's list of models: down"),
        (FakeOpenRouter(models={"nope": 1}), "OpenRouter's list of models isn't in the expected shape"),
    ],
)
def test_models_errors(fake, error):
    with pytest.raises(AssessorError) as e:
        run(assessor(fake).models())
    assert str(e.value) == error


class StallingOpenRouter:
    """An OpenRouter that takes the requests and never answers."""

    def __init__(self):
        self.release = asyncio.Event()
        self.headers = []

    async def handle(self, request):
        self.headers.append(dict(request.headers))
        await self.release.wait()
        return web.json_response(MODELS)


def test_requests_time_out(monkeypatch):
    monkeypatch.setattr(assessor_module, "TIMEOUT", 0.05)

    async def go():
        server = StallingOpenRouter()
        app = web.Application()
        app.router.add_get("/models", server.handle)
        runner = web.AppRunner(app)
        await runner.setup()
        site = web.TCPSite(runner, "127.0.0.1", 0)
        await site.start()
        port = site._server.sockets[0].getsockname()[1]
        monkeypatch.setattr(assessor_module, "API", f"http://127.0.0.1:{port}")
        try:
            with pytest.raises(AssessorError) as e:
                await asyncio.wait_for(Assessor("sk-secret").models(), 2)
        finally:
            server.release.set()
            await runner.cleanup()
        return server, str(e.value)

    server, error = run(go())
    assert error.startswith("couldn't get OpenRouter's list of models:")
    assert server.headers[0]["Authorization"] == "Bearer sk-secret"


def test_choices_for_autocomplete():
    a = assessor(FakeOpenRouter())
    assert run(a.choices("LLAMA")) == ["meta-llama/llama-3.1-8b-instruct:free"]
    # Without OpenRouter, it offers the allowed models.
    down = FakeOpenRouter(fail=aiohttp.ClientConnectionError("down"))
    assert run(assessor(down, allowed=("a/b",)).choices("")) == ["a/b"]
    assert run(assessor(down).choices("")) == []


def test_choices_offer_25_models():
    many = {"data": [{"id": f"m/{i:02}"} for i in range(30)]}
    assert run(assessor(FakeOpenRouter(models=many)).choices("m/")) == [f"m/{i:02}" for i in range(25)]


def test_choices_dont_wait_long_for_the_list(monkeypatch):
    monkeypatch.setattr(assessor_module, "AUTOCOMPLETE_TIMEOUT", 0.01)
    a = assessor(FakeOpenRouter(stall=True), allowed=("a/b",))

    async def go():
        return await asyncio.wait_for(a.choices(""), 2)

    assert run(go()) == ["a/b"]


def test_check():
    a = assessor(FakeOpenRouter())
    assert run(a.check("anthropic/claude-haiku")) is None
    assert "has no model" in run(a.check("anthropic/nope"))
    assert "OpenRouter model ID" in run(a.check("not valid"))
    limited = assessor(FakeOpenRouter(), allowed=("anthropic/claude-haiku",))
    assert "operator allows" in run(limited.check("meta-llama/llama-3.1-8b-instruct:free"))
    down = FakeOpenRouter(fail=aiohttp.ClientConnectionError("down"))
    assert "couldn't be reached" in run(assessor(down).check("anthropic/claude-haiku"))
    assert run(assessor(down, allowed=("anthropic/claude-haiku",)).check("anthropic/claude-haiku")) is None
    # A list in another shape counts as unreachable.
    assert "couldn't be reached" in run(assessor(FakeOpenRouter(models={"nope": 1})).check("a/b"))


def test_check_messages(caplog):
    down = FakeOpenRouter(fail=aiohttp.ClientConnectionError("down"))
    with caplog.at_level(logging.WARNING):
        reply = run(assessor(down).check("anthropic/claude-haiku"))
    assert reply == "OpenRouter couldn't be reached to check the model. Try again in a bit."
    assert caplog.messages == ["couldn't get OpenRouter's list of models: down"]
    limited = assessor(FakeOpenRouter(), allowed=("anthropic/claude-haiku", "meta-llama/x:free"))
    assert run(limited.check("anthropic/nope")) == (
        "`anthropic/nope` isn't one of the models the bot's operator allows: anthropic/claude-haiku, meta-llama/x:free."
    )


def test_assess_sends_the_facts_and_keeps_the_answer():
    fake = FakeOpenRouter(chat=answer("Subject posts at night.\n"))
    a = assessor(fake)
    assert run(a.assess("anthropic/claude-haiku", {"messages": 3})) == "Subject posts at night."
    assert run(a.assess("anthropic/claude-haiku", {"messages": 3})) == "Subject posts at night."
    assert len(fake.chats) == 1
    _, url, headers, payload = fake.chats[0]
    assert url == "https://openrouter.ai/api/v1/chat/completions"
    assert headers == HEADERS
    assert payload == {
        "model": "anthropic/claude-haiku",
        "max_tokens": 300,
        "messages": [
            {"role": "system", "content": SYSTEM_PROMPT},
            {"role": "user", "content": json.dumps({"messages": 3})},
        ],
    }
    # New totals, or another model, ask again.
    run(a.assess("anthropic/claude-haiku", {"messages": 4}))
    run(a.assess("meta-llama/llama-3.1-8b-instruct:free", {"messages": 4}))
    assert len(fake.chats) == 3


def test_the_same_facts_in_another_order_are_not_asked_again():
    fake = FakeOpenRouter()
    a = assessor(fake)
    run(a.assess("anthropic/claude-haiku", {"messages": 3, "channels": 1}))
    run(a.assess("anthropic/claude-haiku", {"channels": 1, "messages": 3}))
    assert len(fake.chats) == 1


def test_assessments_kept_are_the_most_recently_used(monkeypatch):
    monkeypatch.setattr(assessor_module, "CACHE_SIZE", 2)
    fake = FakeOpenRouter()
    a = assessor(fake)
    for n in (1, 2, 1, 3):  # 2 is the least recently used when 3 comes
        run(a.assess("m/x", {"messages": n}))
    assert len(fake.chats) == 3
    run(a.assess("m/x", {"messages": 1}))
    run(a.assess("m/x", {"messages": 3}))
    assert len(fake.chats) == 3
    run(a.assess("m/x", {"messages": 2}))
    assert len(fake.chats) == 4


MODEL = "anthropic/claude-haiku"


@pytest.mark.parametrize(
    "fake, logged",
    [
        (FakeOpenRouter(status=402), f"OpenRouter answered 402 for a dossier with {MODEL}"),
        (
            FakeOpenRouter(fail=aiohttp.ClientConnectionError("down")),
            f"OpenRouter couldn't write a dossier with {MODEL}: down",
        ),
        (FakeOpenRouter(fail=TimeoutError()), f"OpenRouter couldn't write a dossier with {MODEL}: "),
        (FakeOpenRouter(chat=ValueError("not JSON")), f"OpenRouter couldn't write a dossier with {MODEL}: not JSON"),
        (
            FakeOpenRouter(chat={"error": "nope"}),
            f"OpenRouter's answer for a dossier with {MODEL} isn't in the expected shape",
        ),
        (FakeOpenRouter(chat=answer("  ")), None),
        (FakeOpenRouter(chat=answer(None)), None),
    ],
    ids=["refused", "unreachable", "slow", "not json", "wrong shape", "blank", "no content"],
)
def test_assess_gives_none_when_anything_fails(fake, logged, caplog):
    with caplog.at_level(logging.WARNING):
        assert run(assessor(fake).assess(MODEL, {})) is None
    assert caplog.messages == ([logged] if logged else [])


# The file


def busy_file(**changes):
    totals = Totals()
    for i in range(30):
        totals.add(Activity(23, 500 + i % 2, scored=True, interest="pets", replied_to=FRIEND, redacted=i < 2))
    return File(
        **{
            "name": "Agent Smith",
            "user_id": AGENT,
            "days_enlisted": 10,
            "totals": totals,
            "known_interests": ["pets", "food"],
            "top_tally": ("js", 4),
            **changes,
        }
    )


def test_facts_hold_no_names_or_ids():
    f = busy_file()
    sent = facts(f)
    assert sent == {
        "days_enlisted": 10,
        "window_days": 90,
        "messages": 30,
        "messages_per_day": 3.0,
        "interests": {"pets": "100%"},
        "activity": {"pattern": "nocturnal activity", "when": sent["activity"]["when"]},
        "channels": 2,
        "known_associates": 1,
        "redacted_messages": 2,
        "top_tally": {"name": "js", "count": 4},
    }
    text = json.dumps(sent)
    assert "Smith" not in text and str(AGENT) not in text and str(FRIEND) not in text and "500" not in text
    assert facts(busy_file(totals=Totals(messages=1)))["interests"] is None


def test_render_with_a_written_assessment():
    f = busy_file()
    text = render(f, "Subject keeps odd hours")
    assert f"Assessment: Subject keeps odd hours. Frequent contact with <@{FRIEND}> noted. Threat level:" in text
    assert render(f).split("\n")[:-1] == text.split("\n")[:-1]
    alone = busy_file(totals=Totals(messages=3, channels=Counter({500: 3})))
    assert "Assessment: Watched closely! Threat level:" in render(alone, "Watched closely!")


# Settings


def test_stored_model():
    s = GuildSettings(GUILD_ID, dossier_model="anthropic/claude-haiku")
    assert GuildSettings.from_json(GUILD_ID, s.to_json()).dossier_model == "anthropic/claude-haiku"
    assert GuildSettings.from_json(GUILD_ID, GuildSettings(GUILD_ID).to_json()).dossier_model == ""
    with pytest.raises(ValidationError):
        GuildSettings(GUILD_ID, dossier_model="not valid").validate()


def test_settings_file_has_the_model_only_when_picked():
    tallies = default_tallies(GUILD_ID)
    assert "dossier_model" not in dump(GuildSettings(GUILD_ID), tallies)
    text = dump(GuildSettings(GUILD_ID, dossier_model="anthropic/claude-haiku"), tallies)
    assert 'dossier_model = "anthropic/claude-haiku"' in text
    loaded = load(read(text.encode()), GuildSettings(GUILD_ID), tallies)
    assert loaded.settings.dossier_model == "anthropic/claude-haiku"
    assert load(read(b'format = 1\ndossier_model = ""\n'), loaded.settings, tallies).settings.dossier_model == ""
    with pytest.raises(ValueError):
        load(read(b'format = 1\ndossier_model = "not valid"\n'), GuildSettings(GUILD_ID), tallies)


def test_config(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    config = Config.from_env()
    assert (config.openrouter_key, config.openrouter_models) == ("", ())
    monkeypatch.setenv("CIABOT_OPENROUTER_KEY", " sk-secret ")
    monkeypatch.setenv("CIABOT_OPENROUTER_MODELS", "anthropic/claude-haiku, ,meta-llama/x:free,anthropic/claude-haiku")
    config = Config.from_env()
    assert config.openrouter_key == "sk-secret"
    assert config.openrouter_models == ("anthropic/claude-haiku", "meta-llama/x:free")
    monkeypatch.setenv("CIABOT_OPENROUTER_MODELS", "not valid")
    with pytest.raises(ConfigError):
        Config.from_env()


# Commands


def person(user_id, name="Agent Smith"):
    return SimpleNamespace(id=user_id, display_name=name, mention=f"<@{user_id}>", roles=[])


def interaction(user=AGENT):
    done = []

    async def defer(**kwargs):
        done.append(kwargs)

    return SimpleNamespace(
        user=person(user),
        guild_id=GUILD_ID,
        channel_id=500,
        permissions=discord.Permissions(manage_messages=True),
        response=SimpleNamespace(send_message=AsyncMock(), defer=defer, is_done=lambda: bool(done)),
        followup=SimpleNamespace(send=AsyncMock()),
        command=None,
        deferred=done,
    )


def ask(tree, path, *args, **kwargs):
    i = interaction()
    try:
        run(command(tree, path).callback(i, *args, **kwargs))
    except UserError as e:
        return f"ERROR: {e}", i
    sent = (i.followup.send if i.deferred else i.response.send_message).call_args
    return sent.args[0], i


@pytest.fixture
def make_bot(tmp_path, store):
    def make(fake=None, allowed=()):
        store.update_guild(GUILD_ID, lambda s: setattr(s, "dossiers_enabled", True))
        return CiaBot(make_config(tmp_path), store, assessor=assessor(fake, allowed) if fake else None)

    return make


def test_without_openrouter_the_model_is_refused(make_bot, store):
    bot = make_bot()
    assert bot.assessor is None
    assert "hasn't set up OpenRouter" in ask(bot.tree, "cia-admin dossiers model", "anthropic/claude-haiku")[0]
    assert ask(bot.tree, "cia-admin dossiers model")[0] == "Files already use the template's assessment."
    # A model picked elsewhere (an imported file) shows, but isn't used.
    store.update_guild(GUILD_ID, lambda s: setattr(s, "dossier_model", "anthropic/claude-haiku"))
    assert "OpenRouter isn't set up" in ask(bot.tree, "cia status")[0]


def test_the_key_turns_it_on(tmp_path, store, monkeypatch):
    config = make_config(tmp_path)
    object.__setattr__(config, "openrouter_key", "sk-secret")
    object.__setattr__(config, "openrouter_models", ("anthropic/claude-haiku",))
    bot = CiaBot(config, store)
    assert bot.assessor is not None and bot.assessor.allowed == ("anthropic/claude-haiku",)


def test_pick_a_model_and_view_a_file(make_bot, store):
    fake = FakeOpenRouter(chat=answer("Subject is a person of interest."))
    bot = make_bot(fake)
    text, i = ask(bot.tree, "cia-admin dossiers model", "anthropic/claude-haiku")
    assert text.startswith("Files' assessments are now written by `anthropic/claude-haiku`")
    assert i.deferred == [{"ephemeral": True, "thinking": True}]
    assert store.guild(GUILD_ID).dossier_model == "anthropic/claude-haiku"
    assert "has no model" in ask(bot.tree, "cia-admin dossiers model", "anthropic/nope")[0]
    assert store.guild(GUILD_ID).dossier_model == "anthropic/claude-haiku"
    assert "assessments by `anthropic/claude-haiku`" in ask(bot.tree, "cia status")[0]

    # An empty file doesn't ask the model.
    store.enlist(GUILD_ID, AGENT)
    text, i = ask(bot.tree, "cia dossier view")
    assert "No activity on file yet" in text and not fake.chats and not i.deferred

    run(bot.on_message(make_message("hi all", author_id=AGENT)))
    text, i = ask(bot.tree, "cia dossier view")
    assert "Assessment: Subject is a person of interest. Threat level:" in text
    assert i.deferred == [{"ephemeral": True, "thinking": True}]
    assert i.followup.send.call_args.kwargs["allowed_mentions"].users is False
    (_, _, _, payload) = fake.chats[0]
    assert "Smith" not in json.dumps(payload) and str(AGENT) not in json.dumps(payload)

    # A failure falls back to the template.
    fake.status = 500
    run(bot.on_message(make_message("again", author_id=AGENT)))
    text = ask(bot.tree, "cia dossier view")[0]
    assert "Assessment: Subject's profile is unremarkable" in text and "person of interest" not in text

    assert ask(bot.tree, "cia-admin dossiers model")[0] == "Files use the template's assessment."
    assert store.guild(GUILD_ID).dossier_model == ""


def test_autocomplete(make_bot):
    bot = make_bot(FakeOpenRouter(), allowed=("anthropic/claude-haiku",))
    cmd = command(bot.tree, "cia-admin dossiers model")
    choices = run(cmd._params["model"].autocomplete(interaction(), "claude"))
    assert [c.value for c in choices] == ["anthropic/claude-haiku"]
    assert (
        run(command(make_bot().tree, "cia-admin dossiers model")._params["model"].autocomplete(interaction(), "")) == []
    )
