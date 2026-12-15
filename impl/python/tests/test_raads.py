"""The RAADS-R tracker (spec 12). The shared cases in spec/cases/raads.json run in test_spec_cases."""

import logging

import pytest
from discord import AppCommandOptionType

from ciabot import data_file, raads
from ciabot.bot import CiaBot
from ciabot.settings_file import dump, load, read
from ciabot.store import Store

from .conftest import GUILD_ID, make_config, make_interaction, run
from .test_commands import command

NOW = 1_765_000_000.0
ME, MOD, OTHER = 123456789012345678, 223456789012345678, 323456789012345678
# A score that shows up nowhere else in these servers' files.
SCORE = 187


LINK = "https://raads.example/test"


@pytest.fixture
def tree(tmp_path, store):
    return CiaBot(make_config(tmp_path, raads_url=LINK), store).tree


PUBLIC = "Anyone in this server can see it with `/cia raads leaderboard`."


def ask(tree, path, *args, user=ME, manage_messages=False, guild_id=GUILD_ID):
    interaction = make_interaction(user, manage_messages=manage_messages, guild_id=guild_id)
    run(command(tree, path).callback(interaction, *args))
    sent = interaction.response.send_message.call_args
    return sent.args[0], sent.kwargs


@pytest.mark.parametrize("score", [None, -1, 241, 1.5, 240.0, "42", True, False, [1]])
def test_invalid_scores_change_nothing(store, score):
    store.set_raads(GUILD_ID, ME, 77)
    assert raads.run(store, GUILD_ID, ME, "set", score) == "Enter a whole number from 0 to 240."
    assert store.raads(GUILD_ID, ME) == 77


def test_invalid_score_saves_nothing(store):
    assert raads.run(store, GUILD_ID, ME, "set", 300) == "Enter a whole number from 0 to 240."
    assert store.raads(GUILD_ID, ME) is None


def test_unknown_command(store):
    with pytest.raises(ValueError) as e:
        raads.run(store, GUILD_ID, ME, "share")
    assert str(e.value) == "unknown RAADS-R command 'share'"


def test_take_without_a_link(store):
    assert raads.run(store, GUILD_ID, ME, "take") == "This bot has no RAADS-R link set up."


@pytest.mark.parametrize(
    ("raw", "problem"),
    [
        ("http://raads.example", "must start with https://"),
        ("https://", "must start with https://"),
        ("https://raads.example/a b", "can't hold whitespace, < or >"),
        ("https://raads.example/<b>", "can't hold whitespace, < or >"),
        ("https://raads.example/" + "a" * 479, "can be at most 500 characters"),
    ],
)
def test_link_problems(raw, problem):
    with pytest.raises(ValueError) as e:
        raads.read_link(raw)
    assert str(e.value) == problem


@pytest.mark.parametrize("raw", ["https://raads.example/" + "a" * 478, " https://eXample.org/XX "])
def test_links(raw):
    assert raads.read_link(raw) == raw.strip()


def test_discord_only_offers_whole_numbers_from_0_to_240(tree):
    [score] = command(tree, "cia raads set").parameters
    assert (score.name, score.type, score.required) == ("score", AppCommandOptionType.integer, True)
    assert (score.min_value, score.max_value) == (0, 240)
    # Nobody else's score is reachable: no target user, no sharing.
    assert command(tree, "cia raads view").parameters == []
    assert command(tree, "cia raads forget").parameters == []
    assert command(tree, "cia raads take").parameters == []
    assert command(tree, "cia raads leaderboard").parameters == []


def test_commands_reply_only_to_the_caller(tree, store):
    for path, args, want in [
        ("cia raads view", (), "No RAADS-R score saved in this server."),
        ("cia raads set", (SCORE,), f"Saved your RAADS-R score: {SCORE}. {PUBLIC}"),
        ("cia raads leaderboard", (), f"RAADS-R leaderboard\n1. <@{ME}> — {SCORE}"),
        ("cia raads view", (), f"Your RAADS-R score: {SCORE}."),
        ("cia raads forget", (), "Deleted your RAADS-R score."),
        ("cia raads forget", (), "No RAADS-R score saved in this server."),
    ]:
        text, kwargs = ask(tree, path, *args)
        assert (text, kwargs["ephemeral"]) == (want, True)


def test_take_links_to_the_configured_page(tree, store, tmp_path):
    store.set_raads(GUILD_ID, ME, SCORE)
    text, kwargs = ask(tree, "cia raads take")
    assert text == f"Take the RAADS-R at <{LINK}>, then save your total with `/cia raads set`."
    assert kwargs["ephemeral"] and store.raads(GUILD_ID, ME) == SCORE
    renamed = CiaBot(make_config(tmp_path, raads_url=LINK, command_name="nsa"), store).tree
    text, _ = ask(renamed, "nsa raads take")
    assert text.endswith("save your total with `/nsa raads set`.")
    unset = CiaBot(make_config(tmp_path), store).tree
    text, kwargs = ask(unset, "cia raads take")
    assert (text, kwargs["ephemeral"]) == ("This bot has no RAADS-R link set up.", True)


def test_leaderboard_shows_everyone_without_pings(tree, store):
    text, kwargs = ask(tree, "cia raads leaderboard")
    assert (text, kwargs["ephemeral"]) == ("Nobody has saved a RAADS-R score in this server yet.", True)
    store.set_raads(GUILD_ID, OTHER, 0)
    store.set_raads(GUILD_ID, ME, SCORE)
    text, kwargs = ask(tree, "cia raads leaderboard")
    assert text == f"RAADS-R leaderboard\n1. <@{ME}> — {SCORE}\n2. <@{OTHER}> — 0"
    assert kwargs["ephemeral"] and not kwargs["allowed_mentions"].users


def test_mods_only_reach_their_own(tree, store):
    store.set_raads(GUILD_ID, ME, SCORE)
    text, _ = ask(tree, "cia raads view", user=MOD, manage_messages=True)
    assert text == "No RAADS-R score saved in this server."
    text, _ = ask(tree, "cia raads forget", user=MOD, manage_messages=True)
    assert text == "No RAADS-R score saved in this server."
    assert store.raads(GUILD_ID, ME) == SCORE


def test_scores_survive_a_restart(tmp_path):
    s = Store(tmp_path / "ciabot.db")
    s.set_raads(GUILD_ID, ME, 0)
    s.close()
    s = Store(tmp_path / "ciabot.db")
    assert s.raads(GUILD_ID, ME) == 0
    s.close()


def exports(store):
    settings = store.ensure_guild(GUILD_ID)
    tallies = store.tallies(GUILD_ID)
    return dump(settings, tallies), data_file.dump(store, GUILD_ID, now=NOW)


def test_data_files_carry_scores_and_settings_files_dont(store):
    store.ensure_guild(GUILD_ID)
    settings_before, data_before = exports(store)
    assert '"raads": []' in data_before
    store.set_raads(GUILD_ID, ME, SCORE)
    store.set_raads(GUILD_ID, OTHER, 0)
    settings_after, data_after = exports(store)
    assert settings_after == settings_before
    assert "raads" not in settings_after.lower()
    loaded = data_file.load(data_after.encode(), today=int(NOW // 86400))
    assert sorted(loaded.raads or []) == sorted([(ME, SCORE), (OTHER, 0)])


def test_data_imports_replace_listed_scores(store, tmp_path):
    source = Store(tmp_path / "source.db")
    source.ensure_guild(GUILD_ID)
    source.set_raads(GUILD_ID, ME, 7)
    _, data_text = exports(source)
    source.close()

    store.ensure_guild(GUILD_ID)
    store.set_raads(GUILD_ID, ME, SCORE)
    store.set_raads(GUILD_ID, OTHER, 0)
    data_file.apply(store, GUILD_ID, data_file.load(data_text.encode(), today=int(NOW // 86400)))
    assert (store.raads(GUILD_ID, ME), store.raads(GUILD_ID, OTHER)) == (7, 0)


def test_settings_imports_leave_scores_alone(store, tmp_path):
    source = Store(tmp_path / "source.db")
    source.ensure_guild(GUILD_ID)
    source.enlist(GUILD_ID, ME, now=NOW)
    source.count(source.tally(GUILD_ID, "js"), ME, now=NOW)
    settings_text, data_text = exports(source)
    source.close()

    store.ensure_guild(GUILD_ID)
    store.set_raads(GUILD_ID, ME, SCORE)
    store.set_raads(GUILD_ID, OTHER, 0)
    loaded = load(read(settings_text.encode()), store.guild(GUILD_ID), store.tallies(GUILD_ID))
    store.import_settings(loaded.settings, loaded.tallies)
    assert (store.raads(GUILD_ID, ME), store.raads(GUILD_ID, OTHER)) == (SCORE, 0)


def test_dossier_forget_leaves_the_score(store):
    store.enlist(GUILD_ID, ME, now=NOW)
    store.set_raads(GUILD_ID, ME, SCORE)
    assert store.forget(GUILD_ID, ME)
    assert store.raads(GUILD_ID, ME) == SCORE


def test_scores_stay_out_of_logs(tree, store, caplog):
    caplog.set_level(logging.DEBUG)
    for path, args in [("cia raads set", (SCORE,)), ("cia raads view", ()), ("cia raads forget", ())]:
        ask(tree, path, *args)
    assert str(SCORE) not in caplog.text
