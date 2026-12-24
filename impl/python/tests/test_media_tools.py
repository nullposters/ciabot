"""Running yt-dlp, ffmpeg and ffprobe (media.run_command): what a tool gets, how much of its output
is kept, and how one that's cancelled is stopped. A fake process stands in for the tool, so its
output comes in known pieces and the signals it gets are recorded."""

from __future__ import annotations

import asyncio
import os
import signal

import pytest

from ciabot import media
from ciabot.media import MediaError, Tool
from tests.conftest import run


class Pipe:
    """A tool's stdout or stderr: its chunks, then the end, or, while the tool runs on, nothing
    more until it's stopped."""

    def __init__(self, proc: FakeProcess, chunks: list[bytes]):
        self.proc, self.chunks = proc, list(chunks)

    async def read(self, n: int) -> bytes:
        assert n > 0
        if self.chunks:
            return self.chunks.pop(0)
        if self.proc.runs_on:
            self.proc.reading.set()
            await self.proc.ended.wait()
        return b""


class FakeProcess:
    pid = 4321

    def __init__(self, out=(), err=(), status=0, runs_on=False, ignores_term=False):
        self.stdout, self.stderr = Pipe(self, out), Pipe(self, err)
        self.status, self.runs_on, self.ignores_term = status, runs_on, ignores_term
        self.returncode: int | None = None
        self.ended = asyncio.Event()
        self.reading = asyncio.Event()  # it's running, and its output is being read
        self.signalled = asyncio.Event()

    def exit(self, status: int) -> None:
        self.returncode = status
        self.ended.set()

    async def wait(self) -> int:
        if not self.runs_on:
            self.exit(self.status)
        await self.ended.wait()
        assert self.returncode is not None
        return self.returncode


@pytest.fixture
def tool(monkeypatch):
    """Makes run_command start the given fake process, and records the signals sent to its group:
    tool(proc, kill_error) returns the list they're recorded in. With kill_error, every signal
    raises it, as when the group is gone or isn't the bot's to signal."""

    def start(proc: FakeProcess, kill_error: type[OSError] | None = None) -> list[int]:
        sent: list[int] = []

        async def exec_(*args, **kwargs):
            return proc

        def killpg(pid, sig):
            assert pid == proc.pid
            sent.append(sig)
            proc.signalled.set()
            if kill_error:
                raise kill_error()
            if proc.returncode is None and (sig == signal.SIGKILL or not proc.ignores_term):
                proc.exit(-sig)

        monkeypatch.setattr(asyncio, "create_subprocess_exec", exec_)
        monkeypatch.setattr(os, "killpg", killpg)
        return sent

    return start


def test_output_up_to_the_cap(tool, monkeypatch):
    monkeypatch.setattr(media, "MAX_INFO", 10)
    tool(FakeProcess(out=[b"0123", b"456789"]))
    assert run(media.run_command(Tool("yt-dlp"), "-J")) == b"0123456789"


def test_output_over_the_cap(tool, monkeypatch):
    monkeypatch.setattr(media, "MAX_INFO", 10)
    proc = FakeProcess(out=[b"0123", b"4567", b"89a", b"more"])
    tool(proc)
    with pytest.raises(MediaError) as e:
        run(media.run_command(Tool("/opt/bin/yt-dlp"), "-J"))
    assert str(e.value) == "yt-dlp: more than 10 bytes of output"
    assert proc.stdout.chunks == []  # read to the end all the same, so the tool can finish


def test_failure_says_the_last_line_of_its_errors(tool):
    tool(FakeProcess(out=[b"{}"], err=[b"WARNING: slow\n", b"ERROR: Unsupported URL\n"], status=1))
    with pytest.raises(MediaError) as e:
        run(media.run_command(Tool("yt-dlp"), "-J"))
    assert str(e.value) == "yt-dlp: exit status 1: ERROR: Unsupported URL"


def test_tool_that_wont_start_without_a_reason(monkeypatch):
    async def exec_(*args, **kwargs):
        raise PermissionError()  # no errno, so no strerror

    monkeypatch.setattr(asyncio, "create_subprocess_exec", exec_)
    with pytest.raises(MediaError) as e:
        run(media.run_command(Tool("/opt/bin/ffmpeg"), "-version"))
    assert str(e.value) == "ffmpeg: PermissionError"


@pytest.mark.skipif(os.name != "posix", reason="file descriptors")
def test_tool_gets_no_input():
    # Whatever the bot's own stdin holds, the tool reads nothing.
    r, w = os.pipe()
    os.write(w, b"typed at the bot")
    os.close(w)
    saved = os.dup(0)
    os.dup2(r, 0)
    try:
        out = run(media.run_command(Tool("cat")))
    finally:
        os.dup2(saved, 0)
        os.close(saved)
        os.close(r)
    assert out == b""


def cancel_while_running(proc: FakeProcess, again: bool = False):
    """Starts the tool, cancels it once it's running (twice with again: once more while it's being
    stopped) and returns how run_command ended."""

    async def go():
        task = asyncio.create_task(media.run_command(Tool("yt-dlp"), "-J"))
        await proc.reading.wait()
        task.cancel()
        if again:
            await proc.signalled.wait()
            task.cancel()
        try:
            await asyncio.wait_for(task, 2)
        except BaseException as e:  # noqa: BLE001 - how it ended is what's checked
            return e
        return None

    return run(go())


def test_cancelled_tool_gets_sigterm_then_sigkill(tool):
    proc = FakeProcess(runs_on=True)
    sent = tool(proc)
    assert isinstance(cancel_while_running(proc), asyncio.CancelledError)
    # SIGKILL goes too, for anything in the group that's still there.
    assert sent == [signal.SIGTERM, signal.SIGKILL] and proc.returncode == -signal.SIGTERM


def test_tool_that_ignores_sigterm_is_killed_after_the_grace(tool, monkeypatch):
    monkeypatch.setattr(media, "STOP_GRACE", 0.01)
    proc = FakeProcess(runs_on=True, ignores_term=True)
    sent = tool(proc)
    assert isinstance(cancel_while_running(proc), asyncio.CancelledError)
    assert sent == [signal.SIGTERM, signal.SIGKILL] and proc.returncode == -signal.SIGKILL


def test_tool_cancelled_again_while_stopping_is_still_killed(tool):
    proc = FakeProcess(runs_on=True, ignores_term=True)
    sent = tool(proc)
    assert isinstance(cancel_while_running(proc, again=True), asyncio.CancelledError)
    assert sent == [signal.SIGTERM, signal.SIGKILL]


@pytest.mark.parametrize("error", [ProcessLookupError, PermissionError])
def test_signals_that_fail_are_let_go(tool, monkeypatch, error):
    # The group may be gone already, or not the bot's to signal: the cancellation is what goes up.
    monkeypatch.setattr(media, "STOP_GRACE", 0.01)
    proc = FakeProcess(runs_on=True)
    sent = tool(proc, error)
    assert isinstance(cancel_while_running(proc), asyncio.CancelledError)
    assert sent == [signal.SIGTERM, signal.SIGKILL]
