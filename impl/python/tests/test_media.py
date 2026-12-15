"""The video fetcher (spec 8.8), with yt-dlp, ffprobe and ffmpeg faked and a local HTTP server
for the downloads."""

from __future__ import annotations

import asyncio
import contextlib
import json
import os
import sys
from pathlib import Path
from types import SimpleNamespace

import aiohttp
import pytest
from aiohttp import web
from multidict import CIMultiDict

from ciabot import media
from ciabot.media import Fetcher, Format, MediaError, NoH264, NoVideo, Reencode, TooBig, Tools, Video
from tests.conftest import run


class Server:
    """Serves files by path, and records the headers it got. ?chunked=1 leaves out the length."""

    def __init__(self, files: dict[str, bytes] | None = None):
        self.files = files or {}
        self.headers: list[dict[str, str]] = []
        self.paths: list[str] = []
        self.url = ""

    async def handle(self, request: web.Request) -> web.StreamResponse:
        self.headers.append(dict(request.headers))
        self.paths.append(request.path)
        if request.path == "/redirect":
            raise web.HTTPFound(request.query["to"])
        data = self.files.get(request.path)
        if data is None:
            raise web.HTTPNotFound()
        if request.query.get("chunked"):
            resp = web.StreamResponse()
            resp.enable_chunked_encoding()
            await resp.prepare(request)
            await resp.write(data)
            await resp.write_eof()
            return resp
        return web.Response(body=data)


@contextlib.asynccontextmanager
async def serving(server: Server):
    app = web.Application()
    app.router.add_route("GET", "/{tail:.*}", server.handle)
    runner = web.AppRunner(app)
    await runner.setup()
    site = web.TCPSite(runner, "127.0.0.1", 0)
    await site.start()
    port = site._server.sockets[0].getsockname()[1]  # type: ignore[union-attr]
    server.url = f"http://127.0.0.1:{port}"
    try:
        yield server
    finally:
        await runner.cleanup()


class FakeTools:
    """Records commands and answers yt-dlp with info, ffprobe with secs (or what probe says for its
    arguments), and ffmpeg by writing remuxed to its output file (or by calling ffmpeg_fn with its
    arguments)."""

    def __init__(self, info="", secs="", remuxed=b"", ff_error=None, probe=None, ffmpeg_fn=None):
        self.info, self.secs, self.remuxed, self.ff_error = info, secs, remuxed, ff_error
        self.probe, self.ffmpeg_fn = probe, ffmpeg_fn
        self.commands: list[list[str]] = []

    async def run(self, name, *args):
        self.commands.append([name, *args])
        if name == "yt-dlp":
            return self.info.encode()
        if name == "ffprobe":
            return (self.probe(list(args)) if self.probe else self.secs).encode()
        if name == "ffmpeg":
            if self.ff_error:
                raise self.ff_error
            if self.ffmpeg_fn:
                self.ffmpeg_fn(list(args))
                return b""
            Path(args[-1]).write_bytes(self.remuxed)
            return b""
        raise AssertionError(f"unexpected command {name}")

    def ran(self, name):
        return [c for c in self.commands if c[0] == name]


def fetcher(tools: FakeTools, tmp_path, ffmpeg=True, **kwargs) -> Fetcher:
    t = Tools("yt-dlp", "ffmpeg", "ffprobe") if ffmpeg else Tools("yt-dlp")
    return Fetcher(t, run=tools.run, temp_dir=str(tmp_path), **kwargs)


def info_json(base: str, with_audio=True, **extra) -> str:
    """yt-dlp's answer for a post the way Instagram's comes: progressive files with no video codec
    and acodec "none", then the DASH video ladder and an audio track."""
    hdr = {"User-Agent": "ua", "Referer": "https://www.instagram.com/"}
    fs = [
        {"format_id": "0", "url": base + "/prog.mp4", "protocol": "https", "acodec": "none", "http_headers": hdr},
        {"format_id": "1", "url": base + "/prog.mp4", "protocol": "https", "acodec": "none", "http_headers": hdr},
        *(
            {
                "format_id": f"dash-{name}",
                "url": f"{base}/{name}.mp4",
                "protocol": "https",
                "vcodec": "avc1",
                "acodec": "none",
                "width": w,
                "height": h,
                "tbr": tbr,
                "http_headers": hdr,
            }
            for name, w, h, tbr in (("lo", 472, 840, 100.0), ("mid", 720, 1280, 1000.0), ("hi", 720, 1280, 3000.0))
        ),
    ]
    if with_audio:
        fs.append(
            {
                "format_id": "dash-a",
                "url": base + "/a.mp4",
                "protocol": "https",
                "vcodec": "none",
                "acodec": "mp4a",
                "tbr": 128.0,
                "http_headers": hdr,
            }
        )
    return json.dumps({"id": "AbC_1-x", "formats": fs, **extra})


def test_fetch_progressive(tmp_path):
    async def go():
        async with serving(Server({"/prog.mp4": b"the whole video"})) as srv:
            tools = FakeTools(info_json(srv.url))
            v = await fetcher(tools, tmp_path).fetch("https://www.instagram.com/reel/AbC_1-x/", 1 << 20)
            return srv, tools, v

    srv, tools, v = run(go())
    assert (v.data, v.name, v.how) == (b"the whole video", "AbC_1-x.mp4", "progressive")
    assert srv.headers[0]["User-Agent"] == "ua" and srv.headers[0]["Referer"] == "https://www.instagram.com/"
    [yt] = tools.ran("yt-dlp")
    assert yt == [
        *("yt-dlp", "-J", "--no-warnings", "--no-progress", "--ignore-config", "--no-cache-dir"),
        *("--socket-timeout", "20", "--playlist-end", "20", "--use-extractors", "default,-generic"),
        *("--", "https://www.instagram.com/reel/AbC_1-x/"),
    ]
    assert not tools.ran("ffmpeg")


def test_fetch_smaller_version_when_too_big(tmp_path):
    # 10 s fits (1000+128) kbps → 1.48 MB with the 5% margin under 2 MB, not (3000+128) kbps → 4.1 MB.
    limit = 2_000_000

    async def go():
        async with serving(Server({"/prog.mp4": bytes(limit + 1)})) as srv:
            tools = FakeTools(info_json(srv.url), secs="10.0\n", remuxed=b"remuxed")
            return srv, tools, await fetcher(tools, tmp_path).fetch("https://instagram.com/reel/x", limit)

    srv, tools, v = run(go())
    assert v == Video("AbC_1-x.mp4", b"remuxed", "dash 720x1280 1000 kbps + audio", "dash-mid+dash-a")
    [ff] = tools.ran("ffmpeg")
    fs = {f.id: f for f in media.parse_info(info_json(srv.url).encode()).formats}
    assert ff == [
        *("ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y"),
        *media.input_args(fs["dash-mid"]),
        *media.input_args(fs["dash-a"]),
        *("-map", "0:v:0", "-map", "1:a:0", "-c", "copy", "-movflags", "+faststart", "-fs", "3048576"),
        *("-f", "mp4", ff[-1]),
    ]
    args = " ".join(ff)
    for want in (
        f"-i {srv.url}/mid.mp4",
        f"-i {srv.url}/a.mp4",
        "-map 0:v:0 -map 1:a:0",
        "-c copy",
        "+faststart",
        "Referer: https://www.instagram.com/\r\nUser-Agent: ua\r\n",
        "-fs 3048576 ",  # the limit plus 1 MiB: ffmpeg stops there if the estimate was wrong
    ):
        assert want in args
    assert args.count("-protocol_whitelist https,tls,tcp ") == 2
    out = Path(ff[-1])
    assert out.parent == tmp_path and not out.exists()


TOO_BIG = "the video doesn't fit the upload limit"


@pytest.mark.parametrize(
    "audio, ffmpeg, secs, limit, ff_error, want, too_big, offer",
    [
        (
            True,
            False,
            "",
            100,
            None,
            f"{TOO_BIG}: 200000 bytes, and there's no ffmpeg to make a smaller version",
            True,
            False,
        ),
        (
            False,
            True,
            "",
            100,
            None,
            f"{TOO_BIG}: 200000 bytes, and there's no separate audio track for a smaller version (a re-encode may fit)",
            True,
            True,
        ),
        (
            True,
            True,
            "600",
            100_000,
            None,
            f"{TOO_BIG}: 600 s is too long for 0 MiB, and it's too long to re-encode",
            True,
            False,
        ),
        (
            True,
            True,
            "600",
            3 << 20,
            None,
            f"{TOO_BIG}: 600 s is too long for 3 MiB, and it's too long to re-encode",
            True,
            False,
        ),
        (True, True, "1", 100_000, MediaError("ffmpeg: boom"), "ffmpeg: boom", False, False),
        (
            True,
            True,
            "0.5",
            100_000,
            None,
            f"{TOO_BIG}: the remux came out at 100001 bytes (a re-encode may fit)",
            True,
            True,
        ),
    ],
    ids=[
        "no ffmpeg",
        "no separate audio",
        "too long for any rung",
        "too long for 3 MiB",
        "ffmpeg fails",
        "remux comes out too big",
    ],
)
def test_fetch_gives_up(tmp_path, audio, ffmpeg, secs, limit, ff_error, want, too_big, offer):
    # Nothing can be posted as it is. Where a re-encode might still fit, the error offers one, and
    # its cause is what went wrong.
    async def go():
        async with serving(Server({"/prog.mp4": bytes(max(200_000, limit + 1))})) as srv:
            tools = FakeTools(info_json(srv.url, audio), secs=secs, remuxed=bytes(100_001), ff_error=ff_error)
            await fetcher(tools, tmp_path, ffmpeg=ffmpeg).fetch("https://instagram.com/reel/x", limit)

    with pytest.raises(MediaError) as e:
        run(go())
    assert str(e.value) == want
    assert isinstance(e.value, Reencode) is offer
    assert isinstance(cause_of(e.value), TooBig) is too_big


def cause_of(e: MediaError) -> MediaError:
    """What went wrong: the cause of an offer to re-encode, or e itself."""
    return e.cause if isinstance(e, Reencode) else e


def test_fetch_download_failure_is_reported(tmp_path):
    async def go():
        async with serving(Server()) as srv:  # every file 404s
            tools = FakeTools(info_json(srv.url))
            with pytest.raises(MediaError, match="404"):
                await fetcher(tools, tmp_path).fetch("https://instagram.com/reel/x", 1 << 20)
            return tools

    assert not run(go()).ran("ffmpeg")


def test_download_limit_without_content_length():
    async def go():
        async with serving(Server({"/v.mp4": bytes(101)})) as srv:
            f = Fetcher(Tools("yt-dlp"))
            fmt = Format(url=srv.url + "/v.mp4?chunked=1")
            with pytest.raises(TooBig):
                await f.download(fmt, 100)
            return await f.download(fmt, 101)

    assert len(run(go())) == 101


def test_fetch_caps_limit(tmp_path):
    async def go():
        async with serving(Server({"/prog.mp4": bytes(2000)})) as srv:
            tools = FakeTools(info_json(srv.url, False))
            f = fetcher(tools, tmp_path, ffmpeg=False, max_bytes=1000)
            await f.fetch("https://instagram.com/reel/x", 100 << 20)

    with pytest.raises(TooBig):
        run(go())


VIDEO = {"format_id": "0", "url": "https://cdn/v.mp4", "protocol": "https", "acodec": "none"}
AUDIO = {"format_id": "a", "url": "https://cdn/a.m4a", "protocol": "https", "vcodec": "none", "acodec": "mp4a"}


@pytest.mark.parametrize(
    "raw, want",
    [
        ({"id": "a", "formats": [VIDEO]}, "a"),
        (
            {
                "id": "c",
                "entries": [
                    {"id": "photo", "formats": []},
                    {"id": "v1", "formats": [VIDEO]},
                    {"id": "v2", "formats": [VIDEO]},
                ],
            },
            "v1",
        ),
        ({"id": "p", "formats": [AUDIO]}, None),
        ({"id": "s", "formats": [{"format_id": "hls", "url": "https://cdn/x.m3u8", "protocol": "m3u8_native"}]}, None),
    ],
    ids=["single video", "carousel takes the first video", "no video", "streams only"],
)
def test_parse_info(raw, want):
    if want is None:
        with pytest.raises(NoVideo):
            media.parse_info(json.dumps(raw).encode())
    else:
        assert media.parse_info(json.dumps(raw).encode()).id == want
    with pytest.raises(MediaError, match="yt-dlp's answer"):
        media.parse_info(b"not json")


def test_progressive():
    fs = [
        Format(id="0", url="https://a", protocol="https", acodec="none"),  # Instagram's: has sound
        Format(id="137", url="https://b", protocol="https", vcodec="avc1", acodec="none", height=1080),  # video only
        Format(id="18", url="https://c", protocol="https", vcodec="avc1", acodec="mp4a", height=360),  # both
        Format(id="22", url="https://d", protocol="https", vcodec="avc1", acodec="mp4a", height=720),  # both, better
        Format(id="dash-v", url="https://e", protocol="https", vcodec="avc1", acodec="none", height=720),  # DASH rung
        Format(id="hls", url="https://f", protocol="m3u8_native"),
        Format(id="dash-1", url="https://g", protocol="https"),  # a DASH rendition, though it names no codec
    ]
    assert [f.id for f in media.progressive(fs)] == ["22", "18", "0"]


@pytest.mark.parametrize(
    "secs, limit, want",
    [
        (10, 10 << 20, "hi"),  # hi: 4.1 MB
        (60, 10 << 20, "mid"),  # hi: 24.6 MB, mid: 8.9 MB
        (100, 14_805_001, "mid"),  # just over mid's estimate: (1000+128) kbps × 100 s × 1.05
        (100, 14_804_999, "lo"),  # just under it: the margin counts
        (600, 10 << 20, None),  # lo: 18 MB
        (0.001, 1, None),  # nothing fits a byte
        (300, 10 << 20, "lo"),  # lo: 9.0 MB, whatever its size in pixels
    ],
)
def test_pick_rung(secs, limit, want):
    video = [
        Format(id="unknown"),  # no bitrate: can't be estimated
        Format(id="hi", tbr=3000, width=720, height=1280),
        Format(id="mid", tbr=1000, width=720, height=1280),
        Format(id="lo", tbr=100, width=240, height=426),
    ]
    got = media.pick_rung(video, Format(tbr=128), secs, limit)
    assert (got.id if got else None) == want
    if want == "mid" and limit == 14_805_001:
        # Without audio: 1000 kbps × 100 s = 12.5 MB, 13.1 MB with the margin.
        got = media.pick_rung(video, None, 100, 14_100_000 * 105 // 100 + 1)
        assert got and got.id == "mid"


@pytest.mark.parametrize("limit, want", [(13_125_000, "mid"), (13_124_999, "lo")])
def test_pick_rung_without_audio(limit, want):
    # mid alone over 100 s: 1000 kbps × 100 s = 12.5 MB, 13,125,000 bytes with the margin.
    video = [Format(id="mid", tbr=1000), Format(id="lo", tbr=100)]
    got = media.pick_rung(video, None, 100, limit)
    assert got is not None and got.id == want
    # Any bitrate at all can be estimated.
    got = media.pick_rung([Format(id="trickle", tbr=0.5)], None, 100, limit)
    assert got is not None and got.id == "trickle"


@pytest.mark.parametrize("duration", [10, 0.5])
def test_fetch_uses_yt_dlp_duration(tmp_path, duration):
    async def go():
        async with serving(Server({"/prog.mp4": bytes(2_000_001)})) as srv:
            tools = FakeTools(info_json(srv.url, duration=duration), secs="garbage", remuxed=b"remuxed")
            await fetcher(tools, tmp_path).fetch("https://instagram.com/reel/x", 2_000_000)
            return tools

    assert not run(go()).ran("ffprobe")


def test_fetch_ffprobe_fails(tmp_path):
    async def go():
        async with serving(Server({"/prog.mp4": bytes(2_000_001)})) as srv:
            tools = FakeTools(info_json(srv.url), secs="N/A\n")
            with pytest.raises(MediaError) as e:
                await fetcher(tools, tmp_path).fetch("https://instagram.com/reel/x", 2_000_000)
            assert str(e.value) == "read the duration: ffprobe gave 'N/A'"
            return srv, tools

    srv, tools = run(go())
    [probe] = tools.ran("ffprobe")
    hi = next(f for f in media.parse_info(info_json(srv.url).encode()).formats if f.id == "dash-hi")
    assert probe == [
        "ffprobe",
        "-v",
        "error",
        "-show_entries",
        "format=duration",
        "-of",
        "csv=p=0",
        *media.input_args(hi),
    ]
    assert not tools.ran("ffmpeg")


def test_fetch_tries_next_progressive_copy(tmp_path):
    def info(base):
        return json.dumps(
            {
                "id": "x",
                "formats": [
                    {"format_id": "0", "url": base + "/big.mp4", "protocol": "https", "acodec": "none"},
                    {"format_id": "1", "url": base + "/small.mp4", "protocol": "https", "acodec": "none"},
                ],
            }
        )

    async def go():
        srv = Server({"/big.mp4": bytes(2000), "/small.mp4": b"small"})
        async with serving(srv):
            f = fetcher(FakeTools(info(srv.url)), tmp_path, ffmpeg=False)
            v = await f.fetch("https://instagram.com/reel/x", 1000)
            assert v.data == b"small"
            # A copy that fails for another reason isn't retried with the next one.
            srv.files.pop("/big.mp4")
            srv.headers.clear()
            with pytest.raises(MediaError, match="404"):
                await f.fetch("https://instagram.com/reel/x", 1000)
            assert len(srv.headers) == 1

    run(go())


def test_download_drops_headers():
    async def go():
        async with serving(Server({"/v.mp4": b"v"})) as srv:
            headers = {"Accept-Encoding": "identity;q=0.5", "Host": "evil.example", "Referer": "r"}
            await Fetcher(Tools("yt-dlp")).download(Format(url=srv.url + "/v.mp4", headers=headers), 100)
            return srv.headers[0]

    h = run(go())
    assert h["Referer"] == "r" and h.get("Accept-Encoding") != "identity;q=0.5" and h["Host"] != "evil.example"


def test_redirects():
    assert not media.redirect_allowed("https://cdn/a", "http://cdn/x")
    assert media.redirect_allowed("https://cdn/a", "https://cdn2/x")

    async def go():
        async with serving(Server({"/v.mp4": b"v"})) as srv:
            return await Fetcher(Tools("yt-dlp")).download(Format(url=f"{srv.url}/redirect?to=/v.mp4"), 100)

    assert run(go()) == b"v"


def test_errors_hold_no_cdn_address():
    async def go():
        async with serving(Server()) as srv:
            url = srv.url
        # The server is gone: connection refused.
        await Fetcher(Tools("yt-dlp")).download(Format(url=url + "/v.mp4?sig=secret"), 100)

    with pytest.raises(MediaError) as e:
        run(go())
    assert "secret" not in str(e.value)
    got = media.last_line("frame=1\nhttps://cdn.example/v.mp4?sig=secret: Server returned 403 Forbidden")
    assert "secret" not in got and "403" in got


def test_version(tmp_path):
    tools = FakeTools("2026.12.06\n")
    assert run(fetcher(tools, tmp_path).version()) == "2026.12.06"
    assert tools.commands == [["yt-dlp", "--version"]]


def test_file_name():
    assert media.file_name("DgtXpWsukeY") == "DgtXpWsukeY.mp4"
    assert media.file_name("a/../b c") == "abc.mp4"
    assert media.file_name("") == "video.mp4"
    assert media.file_name("../..") == "video.mp4"
    assert media.file_name("x" * 64) == "x" * 64 + ".mp4"
    assert media.file_name("x" * 65) == "video.mp4"


def test_find_tools(tmp_path, monkeypatch):
    assert media.find_tools("/opt/yt-dlp").ytdlp == "/opt/yt-dlp"
    monkeypatch.setenv("PATH", str(tmp_path))
    monkeypatch.setattr(sys, "executable", str(tmp_path / "python"))
    with pytest.raises(MediaError, match="^yt-dlp not found next to Python or on PATH$"):
        media.find_tools()
    # Only a program is taken: not a file that won't run, nor a directory.
    (tmp_path / "yt-dlp").write_text("#!/bin/sh\n")
    (tmp_path / "yt-dlp").chmod(0o644)
    (tmp_path / "ffmpeg").mkdir()
    with pytest.raises(MediaError, match="not found"):
        media.find_tools()
    (tmp_path / "ffmpeg").rmdir()
    for name in ("yt-dlp", "ffmpeg"):
        (tmp_path / name).write_text("#!/bin/sh\n")
        (tmp_path / name).chmod(0o755)
    # ffmpeg without ffprobe isn't enough for the remux.
    assert media.find_tools() == Tools(str(tmp_path / "yt-dlp"))
    (tmp_path / "ffprobe").write_text("#!/bin/sh\n")
    (tmp_path / "ffprobe").chmod(0o755)
    assert media.find_tools() == Tools(*(str(tmp_path / name) for name in ("yt-dlp", "ffmpeg", "ffprobe")))


@pytest.mark.skipif(os.name != "posix", reason="process groups")
def test_run_command(tmp_path):
    assert run(media.run_command("sh", "-c", "echo out; echo err >&2")) == b"out\n"
    with pytest.raises(MediaError, match="sh: exit status 3: see <address>"):
        run(media.run_command("sh", "-c", "echo 'see https://cdn/x?sig=secret' >&2; exit 3"))


def test_run_command_tool_that_wont_start(tmp_path):
    with pytest.raises(MediaError, match="^yt-dlp: No such file or directory$"):
        run(media.run_command(str(tmp_path / "yt-dlp"), "--version"))


@pytest.mark.skipif(os.name != "posix", reason="process groups")
def test_run_command_cancelled_stops_the_group(tmp_path):
    marker = tmp_path / "child-done"

    async def go():
        import asyncio

        # The child would write the marker after 1 s; cancelling stops the whole group first.
        task = asyncio.create_task(media.run_command("sh", "-c", f"(sleep 1; touch {marker}) & wait"))
        await asyncio.sleep(0.3)
        task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await task
        await asyncio.sleep(1.5)

    run(go())
    assert not marker.exists()


# Downloads


class Web(Server):
    """Server, with more ways to answer: /hop/<n> redirects n times before the file; /status/<code>
    answers with that status and the Location ?to= names; /jar redirects to /v.mp4 setting a cookie;
    /slow answers once release is set. It records the Host each request named."""

    def __init__(self):
        super().__init__({"/v.mp4": b"v"})
        self.hosts: list[str] = []
        self.release = asyncio.Event()

    async def handle(self, request: web.Request) -> web.StreamResponse:
        self.hosts.append(request.host)
        self.headers.append(dict(request.headers))
        self.paths.append(request.path)
        part = request.path.split("/")
        if part[1] == "hop":
            if int(part[2]) > 0:
                raise web.HTTPFound(f"/hop/{int(part[2]) - 1}")
            return web.Response(body=b"v")
        if part[1] == "status":
            loc = request.query.get("to")
            return web.Response(status=int(part[2]), headers={"Location": loc} if loc else {}, body=b"page")
        if part[1] == "jar":
            return web.Response(status=302, headers={"Location": "/v.mp4", "Set-Cookie": "jar=1; Path=/"})
        if part[1] == "slow":
            await self.release.wait()
        if request.path not in ("/v.mp4", "/slow"):
            raise web.HTTPNotFound()
        return web.Response(body=b"v")


def download(srv: Server, path: str, host: str = "127.0.0.1") -> bytes | MediaError:
    """What downloading srv's path ends in, asking for it by host, with a limit of 100 bytes."""

    async def go():
        async with serving(srv):
            url = srv.url.replace("127.0.0.1", host) + path
            try:
                return await asyncio.wait_for(Fetcher(Tools("yt-dlp")).download(Format(url=url), 100), 2)
            except MediaError as e:
                return e
            finally:
                if isinstance(srv, Web):
                    srv.release.set()

    return run(go())


@pytest.mark.parametrize("status", [301, 302, 303, 307, 308])
def test_download_follows_redirects(status):
    srv = Web()
    assert download(srv, f"/status/{status}?to=/v.mp4") == b"v"
    assert srv.paths == [f"/status/{status}", "/v.mp4"]


def test_download_takes_only_redirects_with_somewhere_to_go():
    # A Location on an answer that isn't a redirect means nothing; a redirect without one fails.
    assert download(Web(), "/status/200?to=/v.mp4") == b"page"
    got = download(Web(), "/status/301")
    assert isinstance(got, MediaError) and str(got) == "download: 301 Moved Permanently"


@pytest.mark.parametrize("hops, ok", [(10, True), (11, False)])
def test_download_redirects_at_most_ten_times(hops, ok):
    got = download(Web(), f"/hop/{hops}")
    if ok:
        assert got == b"v"
    else:
        assert isinstance(got, MediaError) and str(got) == "download: too many redirects"


@pytest.mark.parametrize("path, want", [("/missing.mp4", "download: 404 Not Found"), ("/status/599", "download: 599")])
def test_download_failure_names_the_status(path, want):
    got = download(Web(), path)
    assert isinstance(got, MediaError) and str(got) == want


def test_download_takes_a_file_of_exactly_the_limit():
    assert download(Server({"/v.mp4": bytes(100)}), "/v.mp4") == bytes(100)
    got = download(Server({"/v.mp4": bytes(101)}), "/v.mp4")
    assert isinstance(got, TooBig) and got.size == 101


def test_download_keeps_no_cookies_of_its_own():
    # A cookie a server sets isn't sent back, even on the same host. (By name, not by address: a
    # cookie jar takes none from an address.)
    srv = Web()
    assert download(srv, "/jar", host="localhost") == b"v"
    assert srv.paths == ["/jar", "/v.mp4"] and "Cookie" not in srv.headers[1]


def test_download_keeps_cookies_off_another_host():
    async def go():
        srv = Web()
        async with serving(srv):
            other = srv.url.replace("127.0.0.1", "localhost") + "/v.mp4"
            fmt = Format(url=f"{srv.url}/status/302?to={other}", cookies="sid=1")
            return srv, await Fetcher(Tools("yt-dlp")).download(fmt, 100)

    srv, got = run(go())
    assert got == b"v" and srv.hosts[1].startswith("localhost:")
    assert srv.headers[0]["Cookie"] == "sid=1" and "Cookie" not in srv.headers[1]


def test_download_gives_up_after_its_timeout(monkeypatch):
    monkeypatch.setattr(media, "DOWNLOAD_TIMEOUT", 0.05)
    got = download(Web(), "/slow")
    assert isinstance(got, MediaError) and str(got) == "download: timed out"


def test_download_goes_through_the_proxy_the_environment_names(monkeypatch):
    for name in ("NO_PROXY", "no_proxy", "http_proxy"):
        monkeypatch.delenv(name, raising=False)

    async def go():
        srv = Web()
        async with serving(srv):
            monkeypatch.setenv("HTTP_PROXY", srv.url)
            return srv, await Fetcher(Tools("yt-dlp")).download(Format(url="http://cdn.invalid/v.mp4"), 100)

    srv, got = run(go())
    assert got == b"v" and srv.hosts == ["cdn.invalid"]


def answering(monkeypatch, answer) -> list[str]:
    """Makes download's requests get answer(url), a response or an error raised, and returns the
    addresses asked for. For what a local server can't do: https, and errors of every kind."""
    asked: list[str] = []

    class Session:
        def __init__(self, **kwargs):
            pass

        async def __aenter__(self):
            return self

        async def __aexit__(self, *exc):
            return None

        @contextlib.asynccontextmanager
        async def get(self, url, **kwargs):
            asked.append(url)
            yield answer(url)

    monkeypatch.setattr(aiohttp, "ClientSession", Session)
    return asked


def redirect(to: str) -> SimpleNamespace:
    return SimpleNamespace(status=302, headers=CIMultiDict(Location=to))


def test_download_never_leaves_https(monkeypatch):
    asked = answering(monkeypatch, lambda url: redirect("http://cdn.test/v.mp4"))
    with pytest.raises(MediaError) as e:
        run(Fetcher(Tools("yt-dlp")).download(Format(url="https://cdn.test/v.mp4"), 100))
    assert str(e.value) == "download: redirected off https" and asked == ["https://cdn.test/v.mp4"]
    # From https to https is fine, if it ends.
    asked = answering(monkeypatch, lambda url: redirect("https://cdn2.test/v.mp4"))
    with pytest.raises(MediaError, match="^download: too many redirects$"):
        run(Fetcher(Tools("yt-dlp")).download(Format(url="https://cdn.test/v.mp4"), 100))
    assert asked == ["https://cdn.test/v.mp4", *["https://cdn2.test/v.mp4"] * 10]


def failing(error: BaseException):
    def answer(url):
        raise error

    return answer


def test_download_errors_hold_no_address(monkeypatch):
    signed = "https://cdn.test/v.mp4?sig=secret"
    for error, want in [
        (aiohttp.ClientResponseError(None, (), status=407), "407 Proxy Authentication Required"),  # type: ignore[arg-type]
        (TimeoutError(), "timed out"),
        (
            aiohttp.ClientConnectionError(f"cannot reach '{signed}' (\"{signed}\") at {signed} " + "y" * 400),
            ("ClientConnectionError: cannot reach '…' ('…') at <address> " + "y" * 400)[:300],
        ),
        (ValueError(f"{signed} is no address"), "ValueError: <address> is no address"),
    ]:
        answering(monkeypatch, failing(error))
        with pytest.raises(MediaError) as e:
            run(Fetcher(Tools("yt-dlp")).download(Format(url=signed), 100))
        assert str(e.value) == "download: " + want


# Fetching


def dash_only(base: str, with_audio=True, **extra) -> str:
    """info_json without the progressive files: only the DASH renditions, and the audio track."""
    answer = json.loads(info_json(base, with_audio, **extra))
    answer["formats"] = [f for f in answer["formats"] if f["format_id"].startswith("dash-")]
    return json.dumps(answer)


def fetch(tools: FakeTools, tmp_path, limit: int, files=None, link="https://www.instagram.com/reel/AbC_1-x/", **kw):
    """What fetching link ends in, the video or the error, with files served where the answer's
    formats are."""

    async def go():
        async with serving(Server(files or {})) as srv:
            tools.info = tools.info.replace("BASE", srv.url)
            try:
                return await fetcher(tools, tmp_path, **kw).fetch(link, limit)
            except MediaError as e:
                return e

    return run(go())


@pytest.mark.parametrize("max_bytes, ok", [(0, True), (1, False), (2, True)])
def test_fetch_max_bytes_of_0_caps_nothing(tmp_path, max_bytes, ok):
    got = fetch(
        FakeTools(info_json("BASE", False)), tmp_path, 1 << 20, {"/prog.mp4": b"ab"}, ffmpeg=False, max_bytes=max_bytes
    )
    assert got == Video("AbC_1-x.mp4", b"ab", "progressive", "0") if ok else isinstance(got, TooBig)


def test_fetch_post_without_a_video_it_can_read(tmp_path):
    # A DASH rendition that names neither codec is no file to post, nor one to copy or re-encode.
    info = json.dumps(
        {"id": "x", "formats": [{"format_id": "dash-v", "url": "https://cdn.test/v", "protocol": "https"}]}
    )
    tools = FakeTools(info)
    got = fetch(tools, tmp_path, 1 << 20)
    assert type(got) is NoVideo and str(got) == "the post has no video"
    assert tools.ran("ffprobe") == []


@pytest.mark.parametrize("tools", [Tools("yt-dlp"), Tools("yt-dlp", "ffmpeg")], ids=["no ffmpeg", "no ffprobe"])
def test_fetch_renditions_without_ffmpeg(tmp_path, tools):
    fake = FakeTools(dash_only("https://cdn.test"))
    f = Fetcher(tools, run=fake.run, temp_dir=str(tmp_path))

    async def go():
        try:
            await f.fetch("https://www.instagram.com/reel/AbC_1-x/", 1 << 20)
        except MediaError as e:
            return e

    got = run(go())
    assert type(got) is MediaError
    assert str(got) == "the video and audio come apart, and there's no ffmpeg to join them"
    assert fake.ran("ffprobe") == [] and fake.ran("ffmpeg") == []


def test_fetch_without_ffprobe_offers_nothing(tmp_path):
    # ffmpeg alone can't make a version to measure: it takes ffprobe too.
    fake = FakeTools()
    f = Fetcher(Tools("yt-dlp", "ffmpeg"), run=fake.run, temp_dir=str(tmp_path))

    async def go():
        async with serving(Server({"/prog.mp4": bytes(200)})) as srv:
            fake.info = info_json(srv.url, False)
            try:
                await f.fetch("https://www.instagram.com/reel/AbC_1-x/", 100)
            except MediaError as e:
                return e

    got = run(go())
    assert type(got) is TooBig
    assert str(got) == f"{TOO_BIG}: 200 bytes, and there's no separate audio track for a smaller version"


def test_fetch_rendition_without_audio(tmp_path):
    # Renditions with no audio track and no whole file: the rendition is all there is.
    tools = FakeTools(dash_only("BASE", False), secs="10.0\n", remuxed=b"remuxed")
    got = fetch(tools, tmp_path, 2_000_000)
    assert got == Video("AbC_1-x.mp4", b"remuxed", "dash 720x1280 1000 kbps", "dash-mid")
    [ff] = tools.ran("ffmpeg")
    assert ff.count("-i") == 1 and "1:a:0" not in ff


def test_fetch_counts_the_audio_in_the_estimate(tmp_path):
    # hi is 3,937,500 bytes over 10 s, under 4,000,000; with the audio, 4,105,500 over it.
    tools = FakeTools(dash_only("BASE", duration=10), remuxed=b"remuxed")
    got = fetch(tools, tmp_path, 4_000_000)
    assert isinstance(got, Video) and got.how == "dash 720x1280 1000 kbps + audio"


def test_fetch_remux_of_exactly_the_limit(tmp_path):
    got = fetch(FakeTools(dash_only("BASE", duration=10), remuxed=bytes(2_000_000)), tmp_path, 2_000_000)
    assert isinstance(got, Video) and len(got.data) == 2_000_000


def test_fetch_remux_that_fails_after_removing_its_file(tmp_path):
    # Removing a file that's gone already doesn't hide why ffmpeg failed.
    def ffmpeg(args):
        os.remove(args[-1])
        raise MediaError("ffmpeg: exit status 1: boom")

    got = fetch(FakeTools(dash_only("BASE", duration=10), ffmpeg_fn=ffmpeg), tmp_path, 2_000_000)
    assert type(got) is MediaError and str(got) == "ffmpeg: exit status 1: boom"


def test_fetch_ffprobe_says_nothing_readable(tmp_path):
    class Garbled(FakeTools):
        async def run(self, name, *args):
            if name == "ffprobe":
                return b"\xff\n"
            return await super().run(name, *args)

    got = fetch(Garbled(dash_only("BASE")), tmp_path, 2_000_000)
    assert type(got) is MediaError and str(got) == "read the duration: ffprobe gave '\ufffd'"


def test_parse_info_edges():
    with pytest.raises(MediaError) as e:
        media.parse_info(b"[]")
    assert str(e.value) == "read yt-dlp's answer: not an object"
    assert media.parse_info(json.dumps({"formats": [VIDEO]}).encode()).id == ""


def test_format_name():
    assert media.format_name("dash-mid", "dash-a") == "dash-mid+dash-a"
    assert media.format_name("a b/../c", "") == "abc+"
    assert media.format_name("a" * 40, "b" * 40) == "a" * 40 + "+" + "b" * 23


def test_default_messages():
    assert str(TooBig()) == "the video doesn't fit the upload limit" and TooBig().size is None
    assert str(TooBig(size=5)) == "the video doesn't fit the upload limit: 5 bytes"
    assert str(NoH264()) == "no version of the video is H.264"
    assert str(NoVideo()) == "the post has no video"
