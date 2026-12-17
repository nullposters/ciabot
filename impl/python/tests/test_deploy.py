"""The bot's side of updates (ciabot/deploy.py): the heartbeat, the release feed, /cia-deploy and the
rollback announcement."""

from __future__ import annotations

import json
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import discord
import pytest

from ciabot.bot import CiaBot
from ciabot.config import Config, ConfigError
from ciabot.deploy import (
    ANNOUNCED_FILE,
    Updater,
    beat,
    deploy_commands,
    mentions_release,
    owner_check,
    read_announced,
    rollback_announcement,
    rollback_to_announce,
    status_text,
)

from .conftest import make_config, run

FEED, FEEDER, OWNER = 700, 800, 900
COMMIT = "2" * 40
REPO = "https://github.com/nullposters/ciabot"


@pytest.fixture
def shared(tmp_path):
    """The .deploy folder the updater shares with the bot."""
    (tmp_path / "deploy" / "requests").mkdir(parents=True)
    return Updater(tmp_path / "deploy")


def write_state(updater, **state):
    (updater.dir / "state.json").write_text(json.dumps(state))


def requests(updater):
    return sorted(p.name for p in (updater.dir / "requests").iterdir())


def feed_post(content="", embeds=(), author=FEEDER, channel=FEED):
    return SimpleNamespace(
        content=content,
        embeds=list(embeds),
        author=SimpleNamespace(id=author, bot=True),
        webhook_id=author,
        channel=SimpleNamespace(id=channel),
    )


def test_releases_are_recognized_in_text_and_embeds():
    assert mentions_release(feed_post("New release published: py-r12"))
    embed = discord.Embed(title="[nullposters/ciabot] New release published: py-r7 (Python bot)")
    assert mentions_release(feed_post(embeds=[embed]))
    assert mentions_release(feed_post(embeds=[discord.Embed(url="https://github.com/x/releases/tag/py-r3")]))
    # Go's releases, pull requests and issues aren't Python releases.
    assert not mentions_release(feed_post("New release published: r49"))
    assert not mentions_release(feed_post("Pull request opened: #12 py-rename"))
    # The text counts even when the post has embeds.
    assert mentions_release(feed_post("New release published: py-r12", embeds=[discord.Embed(title="Notes")]))


def test_the_heartbeat_touches_its_file(tmp_path, caplog):
    path = tmp_path / "alive"
    beat(path)
    assert path.exists()
    missing = tmp_path / "missing" / "alive"
    beat(missing)  # logged, never raised
    [logged] = caplog.messages
    assert logged.startswith(f"Can't write the heartbeat file {missing}, so the health check will fail: [Errno 2]")


def test_the_updater_folder(shared, tmp_path, caplog):
    assert shared.available and shared.state() is None
    shared.ask("check")
    assert requests(shared) == ["check"]
    with pytest.raises(ValueError, match="^rm -rf$"):
        shared.ask("rm -rf")
    write_state(shared, held=True)
    assert shared.state() == {"held": True}
    assert not caplog.messages
    (shared.dir / "state.json").write_text("{nope")
    assert shared.state() is None
    [logged] = caplog.messages
    assert logged.startswith("Can't read the updater's state: Expecting property name")
    (shared.dir / "state.json").write_text("[1]")
    assert shared.state() is None
    assert not Updater(tmp_path / "elsewhere").available


def test_the_last_rollback_announced(tmp_path):
    path = tmp_path / ANNOUNCED_FILE
    assert read_announced(path) == ""
    path.write_bytes(b"e1\n")
    assert read_announced(path) == "e1"
    path.write_bytes(b"\xff")
    assert read_announced(path) == ""


def test_status_text():
    assert status_text(None) == "The updater hasn't run yet (no `state.json`)."
    text = status_text(
        {
            "mode": "release",
            "held": True,
            "current": {"label": "py-r12", "commit": COMMIT, "installed_at": 100},
            "previous": {"label": "before"},
            "checked_at": 200,
            "last": {"message": "Rolled back from py-r13: its *health* check failed", "at": 150},
            "skipped": ["py-r13", "py-r14"],
        }
    )
    assert text.split("\n") == [
        f"**Running:** py-r12 ([`2222222`](<{REPO}/commit/{COMMIT}>)), installed <t:100:R>",
        "**Previous:** the build from before release updates",
        "**Updates:** release, **held** · last check <t:200:R>",
        r"**Last:** Rolled back from py-r13: its \*health\* check failed (<t:150:R>)",
        "**Skipped** (rolled back; `update` installs them anyway): py-r13, py-r14",
    ]


def test_status_text_of_an_empty_state():
    want = "**Running:** nothing, installed never\n**Previous:** nothing\n**Updates:** ? · last check never"
    assert status_text({}) == want
    assert status_text({"skipped": []}) == want
    assert status_text({"skipped": "py-r13"}) == want


def test_status_text_names_builds():
    upper = {"label": "py-r9", "commit": "A" * 40}
    text = status_text({"current": {"commit": "a" * 40}, "previous": upper, "mode": "release", "held": False})
    assert text.split("\n")[:3] == [
        f"**Running:** ? ([`aaaaaaa`](<{REPO}/commit/{'a' * 40}>)), installed never",
        "**Previous:** py-r9",
        "**Updates:** release · last check never",
    ]


def test_status_text_cuts_a_long_last_message():
    text = status_text({"last": {"message": "x" * 600}})
    assert text.split("\n")[-1] == "**Last:** " + "x" * 500 + " (never)"


def test_rollback_announcement():
    assert rollback_announcement({}) == "**CIABot (Python) rolled back.** Rolled back"
    long = rollback_announcement({"message": "x" * 1600})
    assert long == "**CIABot (Python) rolled back.** " + "x" * 1500


def test_rollbacks_are_announced_once():
    event = {"id": "e1", "kind": "rolled_back", "message": "Rolled back"}
    assert rollback_to_announce({"last": event}, "") == event
    assert rollback_to_announce({"last": event}, "e1") is None
    assert rollback_to_announce({"last": {**event, "kind": "installed"}}, "") is None
    assert rollback_to_announce(None, "") is None


# /cia-deploy


def interaction(user=OWNER):
    return SimpleNamespace(user=SimpleNamespace(id=user), response=SimpleNamespace(send_message=AsyncMock()))


def call(group, name, user=OWNER):
    i = interaction(user)
    run(group.get_command(name).callback(i))
    return i.response.send_message.await_args


async def only_owner(user_id):
    return user_id == OWNER


def test_deploy_commands_are_for_the_owner(shared):
    group = deploy_commands("cia", shared, only_owner)
    assert group.name == "cia-deploy" and group.default_permissions.administrator
    assert group.description == "This bot's updates (owner only)" and group.guild_only is True
    for name in ("status", "update", "hold", "resume", "rollback"):
        sent = call(group, name, user=1)
        assert sent.args[0] == "Only the bot's owner can do that." and sent.kwargs["ephemeral"]
    assert requests(shared) == []


def test_deploy_commands_ask_the_updater(shared):
    group = deploy_commands("nsa", shared, only_owner)
    assert group.name == "nsa-deploy"
    held = call(group, "hold")
    assert held.args == ("Updates are held: nothing gets installed until `resume`.",)
    assert held.kwargs == {"ephemeral": True}
    call(group, "resume")
    call(group, "update")
    assert requests(shared) == ["hold", "resume", "update"]
    assert "no previous install" in call(group, "rollback").args[0]
    write_state(shared, previous={"label": "py-r11", "commit": COMMIT})
    assert "Rolling back to py-r11" in call(group, "rollback").args[0]
    assert "rollback" in requests(shared)
    assert "**Previous:** py-r11" in call(group, "status").args[0]


def test_a_deploy_command_that_cant_reach_the_updater_says_so(tmp_path):
    group = deploy_commands("cia", Updater(tmp_path / "missing"), only_owner)
    sent = call(group, "update")
    assert sent.args[0].startswith("Couldn't ask the updater: [Errno 2]") and sent.kwargs == {"ephemeral": True}


def test_the_owner_is_the_app_owner_or_its_team():
    client = SimpleNamespace(
        application_info=AsyncMock(return_value=SimpleNamespace(team=None, owner=SimpleNamespace(id=5)))
    )
    is_owner = run(owner_check(client))
    assert run(is_owner(5)) and not run(is_owner(6))
    team = SimpleNamespace(members=[SimpleNamespace(id=7), SimpleNamespace(id=8)])
    client.application_info.return_value = SimpleNamespace(team=team, owner=SimpleNamespace(id=5))
    is_owner = run(owner_check(client))
    assert run(is_owner(8)) and not run(is_owner(5))


# The bot


def make_bot(tmp_path, store, shared, **config):
    bot = CiaBot(make_config(tmp_path, deploy_feed_id=FEED, deploy_feed_author=FEEDER, **config), store)
    bot.updater = shared
    return bot


def test_a_release_in_the_feed_asks_for_a_check(tmp_path, store, shared):
    bot = make_bot(tmp_path, store, shared)
    run(bot.on_message(feed_post("New release published: py-r12")))
    assert requests(shared) == ["check"]


def test_other_feed_posts_are_left_alone(tmp_path, store, shared):
    bot = make_bot(tmp_path, store, shared)
    bot.store = MagicMock()  # the feed never reaches redaction, tallies or dossiers
    run(bot.on_message(feed_post("New release published: py-r12", author=1)))
    run(bot.on_message(feed_post("Pull request merged: #200")))
    assert requests(shared) == []
    bot.store.assert_not_called()
    assert not bot.store.method_calls


def test_the_deploy_command_goes_in_the_feeds_server(tmp_path, store, shared):
    bot = make_bot(tmp_path, store, shared)
    bot.fetch_channel = AsyncMock(return_value=SimpleNamespace(guild=SimpleNamespace(id=4242)))
    bot.application_info = AsyncMock(return_value=SimpleNamespace(team=None, owner=SimpleNamespace(id=OWNER)))
    run(bot.add_deploy_commands())
    assert bot.deploy_guild_id == 4242
    assert bot.tree.get_command("cia-deploy", guild=discord.Object(id=4242)) is not None
    assert bot.tree.get_command("cia-deploy") is None
    # Registered there besides the commands everywhere else.
    bot.tree.sync = AsyncMock(return_value=[])
    run(bot.sync_commands())
    assert [c.kwargs for c in bot.tree.sync.await_args_list] == [{}, {"guild": discord.Object(id=4242)}]


def test_without_the_updater_folder_theres_no_deploy_command(tmp_path, store, caplog):
    bot = make_bot(tmp_path, store, Updater(tmp_path / "missing"))
    bot.fetch_channel = AsyncMock()
    run(bot.add_deploy_commands())
    bot.fetch_channel.assert_not_awaited()
    assert bot.deploy_guild_id is None and "run deploy/setup-server.sh again" in caplog.text


def test_the_bot_announces_a_rollback_once(tmp_path, store, shared):
    bot = make_bot(tmp_path, store, shared, announce_channel_id=123)
    channel = SimpleNamespace(send=AsyncMock())
    bot.get_partial_messageable = MagicMock(return_value=channel)
    write_state(shared, last={"id": "e1", "kind": "rolled_back", "message": "Rolled back from py-r13 to py-r12: oops"})
    run(bot.announce_rollback(123))
    run(bot.announce_rollback(123))
    assert channel.send.await_count == 1
    assert channel.send.await_args.args[0] == "**CIABot (Python) rolled back.** Rolled back from py-r13 to py-r12: oops"
    assert (tmp_path / ANNOUNCED_FILE).read_text().strip() == "e1"


def test_feed_settings_come_together(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.setenv("CIABOT_DEPLOY_FEED", "700")
    with pytest.raises(ConfigError, match="CIABOT_DEPLOY_FEED_AUTHOR must be too"):
        Config.from_env()
    monkeypatch.setenv("CIABOT_DEPLOY_FEED_AUTHOR", "800")
    config = Config.from_env()
    assert (config.deploy_feed_id, config.deploy_feed_author) == (700, 800)
    monkeypatch.delenv("CIABOT_DEPLOY_FEED")
    with pytest.raises(ConfigError, match="CIABOT_DEPLOY_FEED must be too"):
        Config.from_env()
    monkeypatch.setenv("CIABOT_DEPLOY_FEED", "-1")
    with pytest.raises(ConfigError, match="must be an ID"):
        Config.from_env()
