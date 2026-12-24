"""python -m ciabot: what each command line starts, the exit codes, signals, and where logs go."""

from __future__ import annotations

import asyncio
import logging
import os
import re
import signal
import sys
import time
from logging.handlers import SysLogHandler
from pathlib import Path
from types import SimpleNamespace

import discord
import pytest

import ciabot.__main__ as entry
from ciabot.config import ConfigError
from ciabot.logging_setup import setup_logging

from .conftest import make_config


@pytest.fixture
def argv(monkeypatch):
    monkeypatch.setattr(entry, "load_dotenv", lambda: None)
    # The tests' own process stays as it is (tests/test_media_net.py runs the real one).
    monkeypatch.setattr(entry, "hide_process", lambda: "")

    def set_args(*args):
        monkeypatch.setattr(sys, "argv", ["ciabot", *args])

    return set_args


@pytest.fixture
def started(tmp_path, monkeypatch, argv):
    """main() with a config, a store and a bot that do nothing; what they were given."""
    config = make_config(tmp_path)
    seen = SimpleNamespace(config=config, logging=[], stores=[], runs=[], fail=None)

    class FakeStore:
        def __init__(self, path):
            self.path, self.closed = path, False
            seen.stores.append(self)

        def close(self):
            self.closed = True

    async def run(config, store):
        seen.runs.append((config, store))
        if seen.fail:
            raise seen.fail

    monkeypatch.setattr(entry.Config, "from_env", classmethod(lambda cls: config))
    monkeypatch.setattr(entry, "setup_logging", seen.logging.append)
    monkeypatch.setattr(entry, "Store", FakeStore)
    monkeypatch.setattr(entry, "run", run)
    argv()
    return seen


def test_video_checks_a_link_with_the_rest_of_the_arguments(argv, monkeypatch):
    calls = []
    monkeypatch.setattr(entry, "video_command", lambda args: calls.append(args) or 7)
    monkeypatch.setattr(entry.Config, "from_env", classmethod(lambda cls: pytest.fail("started the bot")))
    argv("video", "--limit", "8", "https://x.com/a/status/1")
    assert entry.main() == 7
    assert calls == [["--limit", "8", "https://x.com/a/status/1"]]


def test_build_shows_the_build_with_the_database_from_the_environment(argv, monkeypatch):
    calls = []
    monkeypatch.setattr(entry, "db_path_from_env", lambda: Path("/data/ciabot.db"))
    monkeypatch.setattr(entry, "build_command", lambda path: calls.append(path) or 5)
    argv("build")
    assert entry.main() == 5
    assert calls == [Path("/data/ciabot.db")]


@pytest.mark.parametrize("args", [(), ("build", "now"), ("other",)])
def test_anything_else_starts_the_bot(started, argv, args):
    argv(*args)
    assert entry.main() == 0
    assert len(started.runs) == 1


def test_a_process_that_cant_be_hidden_says_so_and_starts(argv, monkeypatch, capsys):
    monkeypatch.setattr(entry, "hide_process", lambda: "Operation not permitted")
    monkeypatch.setattr(entry.Config, "from_env", classmethod(lambda cls: (_ for _ in ()).throw(ConfigError("x"))))
    argv()
    assert entry.main() == 2
    assert capsys.readouterr() == ("", "ciabot: hide the process: Operation not permitted\nConfiguration error: x\n")


def test_a_configuration_error_exits_2_with_the_reason_on_stderr(argv, monkeypatch, capsys):
    def fail(cls):
        raise ConfigError("CIABOT_TOKEN is missing")

    monkeypatch.setattr(entry.Config, "from_env", classmethod(fail))
    argv()
    assert entry.main() == 2
    assert capsys.readouterr() == ("", "Configuration error: CIABOT_TOKEN is missing\n")


def test_the_bot_runs_with_the_config_and_its_database_then_closes_it(started, caplog):
    caplog.set_level("INFO", logger="ciabot")
    assert entry.main() == 0
    config = started.config
    (store,) = started.stores
    assert started.logging == [config]
    assert store.path == config.db_path
    assert started.runs == [(config, store)]
    assert store.closed
    assert caplog.messages == [f"Starting: {config!r}", "Bye"]


def test_a_database_that_wont_open_exits_1(started, monkeypatch, caplog):
    def fail(path):
        raise OSError("read-only")

    monkeypatch.setattr(entry, "Store", fail)
    assert entry.main() == 1
    assert started.runs == []
    (failed,) = [r for r in caplog.records if r.levelname == "ERROR"]
    assert failed.getMessage() == f"Could not open the database at {started.config.db_path}"
    assert failed.exc_info


@pytest.mark.parametrize(
    ("error", "message"),
    [
        (discord.LoginFailure(), "Discord rejected the token. Check CIABOT_TOKEN."),
        (
            discord.PrivilegedIntentsRequired(None),
            "Turn on the Message Content Intent for the bot in the Discord Developer Portal.",
        ),
    ],
)
def test_discord_refusing_the_bot_exits_1_with_what_to_fix(started, caplog, error, message):
    started.fail = error
    assert entry.main() == 1
    assert started.stores[0].closed
    assert caplog.messages[-1] == message
    assert caplog.records[-1].levelname == "ERROR"


class FakeBot:
    """Logs in, then waits for close(); signals itself from inside start."""

    made: list[FakeBot] = []

    def __init__(self, config, store, *, signals=(signal.SIGTERM,), closes=True):
        self.config, self.store, self.signals, self.closes = config, store, signals, closes
        self.token = None
        self.closed = asyncio.Event()
        FakeBot.made.append(self)

    async def __aenter__(self):
        return self

    async def __aexit__(self, *exc):
        return None

    async def start(self, token):
        self.token = token
        for sig in self.signals:
            os.kill(os.getpid(), sig)
            await asyncio.sleep(0.05)
        await asyncio.wait_for(self.closed.wait(), 2)

    async def close(self):
        if self.closes:
            self.closed.set()


@pytest.mark.parametrize("sig", [signal.SIGTERM, signal.SIGINT])
def test_a_signal_closes_the_bot(tmp_path, monkeypatch, caplog, sig):
    caplog.set_level("INFO", logger="ciabot")
    FakeBot.made = []
    monkeypatch.setattr(entry, "CiaBot", lambda config, store: FakeBot(config, store, signals=(sig,)))
    config, store = make_config(tmp_path, token="the-token"), object()
    asyncio.run(entry.run(config, store))
    (bot,) = FakeBot.made
    assert (bot.config, bot.store, bot.token) == (config, store, "the-token")
    assert bot.closed.is_set()
    assert caplog.messages == ["Shutting down"]


def test_a_second_signal_stops_waiting_for_the_bot_to_close(tmp_path, monkeypatch):
    signals = (signal.SIGTERM, signal.SIGINT)
    monkeypatch.setattr(entry, "CiaBot", lambda config, store: FakeBot(config, store, signals=signals, closes=False))
    with pytest.raises(SystemExit) as stopped:
        asyncio.run(entry.run(make_config(tmp_path), object()))
    assert stopped.value.code == 1


@pytest.fixture
def set_up():
    """Runs setup_logging; returns the handlers it added to the root logger (pytest has its own
    there), and takes them away after the test."""
    root = logging.getLogger()
    level, added = root.level, []

    def set_up(config):
        before = root.handlers[:]
        setup_logging(config)
        added.extend(h for h in root.handlers if h not in before)
        return added

    yield set_up
    for handler in added:
        root.removeHandler(handler)
        handler.close()
    root.setLevel(level)


def record(message="hello", created=1765000000.25):
    r = logging.LogRecord("ciabot.test", logging.WARNING, __file__, 1, message, None, None)
    r.created, r.msecs = created, 250.0
    return r


def test_logs_go_to_stdout_from_info_up(tmp_path, set_up):
    logging.getLogger().setLevel(logging.WARNING)
    (console,) = set_up(make_config(tmp_path))
    assert logging.getLogger().level == logging.INFO
    assert type(console) is logging.StreamHandler and console.stream is sys.stdout
    assert console.formatter is not None
    assert re.fullmatch(r"\d{4}-\d\d-\d\d \d\d:\d\d:\d\d,250 WARNING ciabot\.test: hello", console.format(record()))


def test_a_log_destination_also_sends_syslog_lines(tmp_path, set_up, monkeypatch):
    made = []

    class FakeSysLog(logging.Handler):
        LOG_USER = SysLogHandler.LOG_USER

        def __init__(self, **kwargs):
            super().__init__()
            made.append(kwargs)

    monkeypatch.setattr("ciabot.logging_setup.SysLogHandler", FakeSysLog)
    monkeypatch.setattr("ciabot.logging_setup.socket.gethostname", lambda: "box")
    _, syslog = set_up(make_config(tmp_path, log_destination="logs.example", log_port=1514))
    assert made == [{"address": ("logs.example", 1514), "facility": SysLogHandler.LOG_USER}]
    assert isinstance(syslog, FakeSysLog)
    stamp = time.strftime("%b %d %H:%M:%S", time.localtime(1765000000.25))
    assert syslog.format(record()) == f"{stamp} box ciabot: WARNING hello"
