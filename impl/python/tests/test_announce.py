import shutil
import subprocess
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import discord
import pytest

from ciabot.announce import (
    ANNOUNCED_FILE,
    MAX_MESSAGE,
    REPO_URL,
    Build,
    Change,
    announcement,
    build_command,
    change_of,
    parse_build_info,
    read_announced,
    read_build_info,
    write_announced,
)
from ciabot.bot import CiaBot
from ciabot.config import Config, ConfigError

from .conftest import make_config, run

A, B, C, D = (c * 40 for c in "abcd")
STARTED = 1_765_000_000


def info(*lines: str) -> str:
    return "\n".join(["ciabot-build 1", *lines]) + "\n"


SAMPLE = info(
    f"{A}\tMerge pull request #12 from nullposters/features/x\tAdd the thing\x1f\x1fMore words",
    f"{B}\tFix a typo (#11)\t",
    f"{C}\tPushed straight to main\tbody",
    f"{D}\tMerge pull request #9 from nullposters/features/y\t",
)


@pytest.mark.parametrize(
    ("subject", "body", "pr", "title"),
    [
        ("Merge pull request #172 from nullposters/features/exit-node", "Exit node", 172, "Exit node"),
        ("Merge pull request #170 from nullposters/features/announce", "", 170, "nullposters/features/announce"),
        ("Merge pull request #5 from a/b", "\x1f  \x1fTitle after blank lines\x1fbody", 5, "Title after blank lines"),
        ("sign-release: mark it signed (#168)", "long body", 168, "sign-release: mark it signed"),
        ("Just a commit", "", None, "Just a commit"),
        ("Merge branch 'main' into x", "", None, "Merge branch 'main' into x"),
    ],
)
def test_change_of(subject, body, pr, title):
    assert change_of(A, subject, body) == Change(A, pr, title)


def test_parse_build_info():
    build = parse_build_info(SAMPLE)
    assert build.version == A
    assert [c.pr for c in build.history] == [12, 11, None, 9]
    assert build.history[0].title == "Add the thing"
    assert build.changes_since(C) == list(build.history[:2])
    assert build.changes_since(A) == []
    assert build.changes_since("e" * 40) is None


@pytest.mark.parametrize(
    "text",
    ["", "something else\n", info(), info("not-a-hash\tsubject\tbody"), info(f"{A[:39]}\tshort hash\t")],
)
def test_parse_build_info_refuses(text):
    with pytest.raises(ValueError):
        parse_build_info(text)


KEY = "968479A1AFF927E37D1A566BB5690EEEBB952194"
MAINTAINER = "FB607D789CE5D0C882E60C5FE8133FB4606B58E2"


def test_signature():
    assert parse_build_info(SAMPLE).signed is None
    signed = parse_build_info(info(f"signed {KEY}", f"{A}\tx\t"))
    assert (signed.signed, signed.key, signed.version, signed.maintainer) == (True, KEY, A, False)
    assert "Signed by GitHub, checked against key `B5690EEEBB952194`\nUp since" in announcement(signed, "", STARTED)
    maintainer = parse_build_info(info(f"maintainer {MAINTAINER}", f"{A}\tx\t"))
    assert (maintainer.signed, maintainer.key, maintainer.maintainer) == (True, MAINTAINER, True)
    text = announcement(maintainer, "", STARTED)
    assert "Signed by a maintainer's key the server trusts, `E8133FB4606B58E2`, not by GitHub" in text
    unsigned = parse_build_info(info("unsigned", f"{A}\tx\t"))
    assert unsigned.signed is False
    assert "**Not signed by GitHub**" in announcement(unsigned, "", STARTED)
    assert "GitHub's signature not checked" in announcement(parse_build_info(SAMPLE), "", STARTED)


@pytest.mark.parametrize("line", ["signed nothex", f"signed {KEY.lower()}", "maintainer", "maintainer x"])
def test_signature_refuses(line):
    with pytest.raises(ValueError):
        parse_build_info(info(line, f"{A}\tx\t"))


def test_parse_build_info_takes_a_line_without_tabs():
    assert parse_build_info(info(A)).history == (Change(A, None, ""),)


def test_read_build_info(tmp_path, caplog):
    path = tmp_path / "build-info.txt"
    assert read_build_info(path) is None
    path.write_text("garbage")
    assert read_build_info(path) is None
    assert "Can't read the build info" in caplog.text
    path.write_text(SAMPLE)
    assert read_build_info(path).version == A


def test_announced_file_round_trip(tmp_path):
    path = tmp_path / ANNOUNCED_FILE
    assert read_announced(path) == ""
    write_announced(path, A)
    assert path.read_text() == A + "\n"
    assert read_announced(path) == A
    write_announced(path, B)
    assert read_announced(path) == B
    assert [p.name for p in tmp_path.iterdir()] == [ANNOUNCED_FILE]


def test_announcement_lists_the_pull_requests_since_the_last_one():
    text = announcement(parse_build_info(SAMPLE), D, STARTED)
    assert text == "\n".join(
        [
            f"**CIABot (Python) is up on a new build:** commit [`aaaaaaa`](<{REPO_URL}/commit/{A}>)",
            f"Previous: commit [`ddddddd`](<{REPO_URL}/commit/{D}>)",
            "Merged since then (3):",
            f"- [#12](<{REPO_URL}/pull/12>) Add the thing",
            f"- [#11](<{REPO_URL}/pull/11>) Fix a typo",
            f"- [`ccccccc`](<{REPO_URL}/commit/{C}>) Pushed straight to main",
            "GitHub's signature not checked",
            f"Up since <t:{STARTED}:f> (<t:{STARTED}:R>)",
        ]
    )


def test_first_announcement_has_no_list():
    text = announcement(parse_build_info(SAMPLE), "", STARTED)
    assert "Previous" not in text and "Merged" not in text
    assert text.splitlines()[-1] == f"Up since <t:{STARTED}:f> (<t:{STARTED}:R>)"


def test_previous_build_not_in_the_history():
    text = announcement(parse_build_info(SAMPLE), "e" * 40, STARTED)
    assert "Previous: commit [`eeeeeee`]" in text and "not in this build's history" in text
    assert "Merged" not in text


def test_previous_build_that_isnt_a_commit():
    text = announcement(parse_build_info(SAMPLE), "r37-`abc`*", STARTED)
    assert "Previous: `r37-'abc'*`" in text and "Merged" not in text


def test_nothing_merged_in_between():
    build = Build((Change(A, 3, "x"),))
    text = announcement(build, A, STARTED)
    assert "Nothing merged in between" in text


def test_titles_are_escaped_and_shortened():
    title = "**bold** @everyone " + "x" * 200
    text = announcement(Build((Change(A, 2, title), Change(B, 1, "old"))), B, STARTED)
    line = text.splitlines()[3]
    assert line.startswith(f"- [#2](<{REPO_URL}/pull/2>) \\*\\*bold\\*\\* @everyone x")
    assert line.endswith("x…") and len(line) < 150


def test_long_lists_stop_under_discords_limit():
    history = tuple(Change(f"{n:040x}", n, f"Pull request number {n} " + "y" * 60) for n in range(300, 0, -1))
    text = announcement(Build(history), history[-1].commit, STARTED)
    assert len(text) <= MAX_MESSAGE
    lines = text.splitlines()
    assert lines[2] == "Merged since then (299):"
    listed = [line for line in lines if line.startswith("- [#")]
    compare = f"{REPO_URL}/compare/{history[-1].commit[:12]}...{history[0].commit[:12]}"
    assert lines[-3] == f"- …and [{299 - len(listed)} more](<{compare}>)"
    assert len(listed) >= 9
    assert lines[-1].startswith("Up since")


def test_a_list_that_just_fits_has_no_more_line():
    history = tuple(Change(f"{n:040x}", n, "short") for n in range(6, 0, -1))
    text = announcement(Build(history), history[-1].commit, STARTED)
    assert "more" not in text and text.count("- [#") == 5


# The bot.


def make_bot(tmp_path, store, build_text=SAMPLE, channel=123):
    bot = CiaBot(make_config(tmp_path, announce_channel_id=channel), store)
    bot.started = STARTED
    bot.build_info_path = tmp_path / "build-info.txt"
    if build_text is not None:
        bot.build_info_path.write_text(build_text)
    channel_obj = SimpleNamespace(send=AsyncMock())
    bot.get_partial_messageable = MagicMock(return_value=channel_obj)
    return bot, channel_obj


def test_bot_announces_once_and_records_it(tmp_path, store):
    bot, channel = make_bot(tmp_path, store)
    (tmp_path / ANNOUNCED_FILE).write_text(D + "\n")
    run(bot.announce_build(123))
    bot.get_partial_messageable.assert_called_once_with(123)
    text = channel.send.await_args.args[0]
    assert text == announcement(parse_build_info(SAMPLE), D, STARTED)
    assert channel.send.await_args.kwargs["allowed_mentions"].to_dict()["parse"] == []
    assert read_announced(tmp_path / ANNOUNCED_FILE) == A
    run(bot.announce_build(123))
    assert channel.send.await_count == 1


def test_bot_tries_again_after_a_failed_post(tmp_path, store, caplog):
    bot, channel = make_bot(tmp_path, store)
    channel.send.side_effect = discord.Forbidden(SimpleNamespace(status=403, reason="Forbidden"), "Missing Access")
    run(bot.announce_build(123))
    assert not (tmp_path / ANNOUNCED_FILE).exists()
    assert "View Channel and Send Messages" in caplog.text
    channel.send.side_effect = None
    run(bot.announce_build(123))
    assert read_announced(tmp_path / ANNOUNCED_FILE) == A


def test_bot_survives_a_post_that_times_out(tmp_path, store, monkeypatch, caplog):
    import ciabot.bot as bot_module

    monkeypatch.setattr(bot_module, "ANNOUNCE_TIMEOUT", 0.01)
    bot, channel = make_bot(tmp_path, store)

    async def hang(*a, **k):
        import asyncio

        await asyncio.sleep(5)

    channel.send.side_effect = hang
    run(bot.announce_build(123))
    assert not (tmp_path / ANNOUNCED_FILE).exists()
    assert "Couldn't announce" in caplog.text


def test_bot_without_build_info_doesnt_announce(tmp_path, store, caplog):
    bot, channel = make_bot(tmp_path, store, build_text=None)
    run(bot.announce_build(123))
    channel.send.assert_not_awaited()
    assert "no build info" in caplog.text


def test_bot_that_cant_record_says_so(tmp_path, store, monkeypatch, caplog):
    import ciabot.bot as bot_module

    def fail(path, version):
        raise OSError("read-only")

    monkeypatch.setattr(bot_module, "write_announced", fail)
    bot, channel = make_bot(tmp_path, store)
    run(bot.announce_build(123))
    channel.send.assert_awaited_once()
    assert "will be announced again" in caplog.text


def test_ready_announces_once_per_process(tmp_path, store):
    bot, _ = make_bot(tmp_path, store)
    started = []
    bot.in_background = lambda work: (started.append(work), work.close())
    run(bot.on_ready())
    run(bot.on_ready())
    assert len(started) == 1


def test_ready_without_a_channel_doesnt_announce(tmp_path, store):
    bot, _ = make_bot(tmp_path, store, channel=None)
    started = []
    bot.in_background = lambda work: (started.append(work), work.close())
    run(bot.on_ready())
    assert started == []


def test_config(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "t")
    monkeypatch.delenv("CIABOT_ANNOUNCE_CHANNEL_ID", raising=False)
    assert Config.from_env().announce_channel_id is None
    monkeypatch.setenv("CIABOT_ANNOUNCE_CHANNEL_ID", " 1234 ")
    assert Config.from_env().announce_channel_id == 1234
    for bad in ("0", "-5", "abc"):
        monkeypatch.setenv("CIABOT_ANNOUNCE_CHANNEL_ID", bad)
        with pytest.raises(ConfigError, match="CIABOT_ANNOUNCE_CHANNEL_ID"):
            Config.from_env()


# python -m ciabot build


def test_build_command(tmp_path, capsys):
    path = tmp_path / "build-info.txt"
    db = tmp_path / "ciabot.db"
    assert build_command(db, path) == 1
    assert "No build info" in capsys.readouterr().err
    path.write_text(SAMPLE)
    (tmp_path / ANNOUNCED_FILE).write_text(C)
    assert build_command(db, path) == 0
    out = capsys.readouterr().out
    assert out.startswith(f"Build: {A}\nNot announced yet") and "Merged since then (2):" in out
    (tmp_path / ANNOUNCED_FILE).write_text(A)
    assert build_command(db, path) == 0
    assert "Already announced" in capsys.readouterr().out


# deploy/build-info.sh, on a real repository.

SCRIPT = Path(__file__).parent.parent / "deploy" / "build-info.sh"


GIT_ENV = {
    "GIT_AUTHOR_NAME": "a",
    "GIT_AUTHOR_EMAIL": "a@example.com",
    "GIT_COMMITTER_NAME": "a",
    "GIT_COMMITTER_EMAIL": "a@example.com",
    "PATH": "/usr/bin:/bin",
}


def git(repo, *args) -> str:
    """Runs git in repo; returns HEAD afterwards."""
    env = {**GIT_ENV, "HOME": str(repo)}
    subprocess.run(["git", "-C", str(repo), *args], check=True, capture_output=True, env=env)
    head = subprocess.run(["git", "-C", str(repo), "rev-parse", "HEAD"], capture_output=True, text=True, env=env)
    return head.stdout.strip()


@pytest.mark.skipif(shutil.which("git") is None, reason="needs git")
def test_build_info_script(tmp_path):
    repo = tmp_path / "repo"
    py = repo / "impl" / "python"
    (py / "deploy").mkdir(parents=True)
    (py / "ciabot").mkdir()
    shutil.copy(SCRIPT, py / "deploy" / "build-info.sh")
    (repo / "other").mkdir()
    git(repo, "init", "-q", "-b", "main")

    (py / "a.txt").write_text("1")
    git(repo, "add", ".")
    first = git(repo, "commit", "-qm", "First")
    (repo / "other" / "go.txt").write_text("go")
    git(repo, "add", ".")
    git(repo, "commit", "-qm", "Go only (#3)")
    git(repo, "checkout", "-qb", "feature")
    (py / "a.txt").write_text("2")
    git(repo, "add", ".")
    git(repo, "commit", "-qm", "Work on the branch")
    git(repo, "checkout", "-q", "main")
    title = "Tab\there and\nmore"
    merge = git(repo, "merge", "--no-ff", "-q", "feature", "-m", "Merge pull request #4 from me/feature", "-m", title)

    subprocess.run([str(py / "deploy" / "build-info.sh")], check=True, env={"PATH": "/usr/bin:/bin", "HOME": str(repo)})
    out = py / "ciabot" / "build-info.txt"
    assert out.stat().st_mode & 0o777 == 0o644
    build = parse_build_info(out.read_text())
    # The Go-only commit and the branch's own commit aren't Python builds on main's history.
    assert [(c.commit, c.pr, c.title) for c in build.history] == [(merge, 4, "Tab\there and"), (first, None, "First")]
    assert [p.name for p in out.parent.iterdir()] == ["build-info.txt"]


@pytest.mark.skipif(shutil.which("git") is None, reason="needs git")
def test_build_info_script_outside_a_checkout(tmp_path):
    py = tmp_path / "impl" / "python"
    (py / "deploy").mkdir(parents=True)
    (py / "ciabot").mkdir()
    shutil.copy(SCRIPT, py / "deploy" / "build-info.sh")
    (py / "ciabot" / "build-info.txt").write_text("stale")
    env = {"PATH": "/usr/bin:/bin", "HOME": str(tmp_path), "GIT_CEILING_DIRECTORIES": str(tmp_path.parent)}
    subprocess.run([str(py / "deploy" / "build-info.sh")], check=True, env=env)
    assert not (py / "ciabot" / "build-info.txt").exists()
