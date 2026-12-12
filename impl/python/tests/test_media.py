"""The video fetcher (spec 8.8), with yt-dlp, ffprobe and ffmpeg faked and a local HTTP server
for the downloads."""

from __future__ import annotations

import contextlib
import json
import os
import sys
from pathlib import Path

import pytest
from aiohttp import web

from ciabot import media
from ciabot.media import Fetcher, Format, MediaError, NoVideo, Reencode, TooBig, Tools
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
    assert yt[-2:] == ["--", "https://www.instagram.com/reel/AbC_1-x/"]
    assert {"--ignore-config", "--no-cache-dir", "default,-generic"} <= set(yt)
    assert not tools.ran("ffmpeg")


def test_fetch_smaller_version_when_too_big(tmp_path):
    # 10 s fits (1000+128) kbps → 1.48 MB with the 5% margin under 2 MB, not (3000+128) kbps → 4.1 MB.
    limit = 2_000_000

    async def go():
        async with serving(Server({"/prog.mp4": bytes(limit + 1)})) as srv:
            tools = FakeTools(info_json(srv.url), secs="10.0\n", remuxed=b"remuxed")
            return srv, tools, await fetcher(tools, tmp_path).fetch("https://instagram.com/reel/x", limit)

    srv, tools, v = run(go())
    assert v.data == b"remuxed" and v.how == "dash 720x1280 1000 kbps + audio"
    [ff] = tools.ran("ffmpeg")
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


@pytest.mark.parametrize(
    "audio, ffmpeg, secs, limit, ff_error, want, too_big, offer",
    [
        (True, False, "", 100, None, "no ffmpeg", True, False),
        (False, True, "", 100, None, "no separate audio", True, True),
        (True, True, "600", 100_000, None, "too long", True, False),
        (True, True, "1", 100_000, MediaError("ffmpeg: boom"), "boom", False, False),
        (True, True, "0.5", 100_000, None, "remux came out", True, True),
    ],
    ids=["no ffmpeg", "no separate audio", "too long for any rung", "ffmpeg fails", "remux comes out too big"],
)
def test_fetch_gives_up(tmp_path, audio, ffmpeg, secs, limit, ff_error, want, too_big, offer):
    # Nothing can be posted as it is. Where a re-encode might still fit, the error offers one, and
    # its cause is what went wrong.
    async def go():
        async with serving(Server({"/prog.mp4": bytes(200_000)})) as srv:
            tools = FakeTools(info_json(srv.url, audio), secs=secs, remuxed=bytes(100_001), ff_error=ff_error)
            await fetcher(tools, tmp_path, ffmpeg=ffmpeg).fetch("https://instagram.com/reel/x", limit)

    with pytest.raises(MediaError, match=want) as e:
        run(go())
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


def test_fetch_uses_yt_dlp_duration(tmp_path):
    async def go():
        async with serving(Server({"/prog.mp4": bytes(2_000_001)})) as srv:
            tools = FakeTools(info_json(srv.url, duration=10), secs="garbage", remuxed=b"remuxed")
            await fetcher(tools, tmp_path).fetch("https://instagram.com/reel/x", 2_000_000)
            return tools

    assert not run(go()).ran("ffprobe")


def test_fetch_ffprobe_fails(tmp_path):
    async def go():
        async with serving(Server({"/prog.mp4": bytes(2_000_001)})) as srv:
            tools = FakeTools(info_json(srv.url), secs="N/A\n")
            with pytest.raises(MediaError, match="read the duration"):
                await fetcher(tools, tmp_path).fetch("https://instagram.com/reel/x", 2_000_000)
            return srv, tools

    srv, tools = run(go())
    [probe] = tools.ran("ffprobe")
    assert srv.url + "/hi.mp4" in probe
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
    assert run(fetcher(FakeTools("2026.12.06\n"), tmp_path).version()) == "2026.12.06"


def test_file_name():
    assert media.file_name("DgtXpWsukeY") == "DgtXpWsukeY.mp4"
    assert media.file_name("a/../b c") == "abc.mp4"
    assert media.file_name("") == "video.mp4"
    assert media.file_name("../..") == "video.mp4"


def test_find_tools(tmp_path, monkeypatch):
    assert media.find_tools("/opt/yt-dlp").ytdlp == "/opt/yt-dlp"
    monkeypatch.setenv("PATH", str(tmp_path))
    monkeypatch.setattr(sys, "executable", str(tmp_path / "python"))
    with pytest.raises(MediaError, match="yt-dlp not found"):
        media.find_tools()
    for name in ("yt-dlp", "ffmpeg"):
        (tmp_path / name).write_text("#!/bin/sh\n")
        (tmp_path / name).chmod(0o755)
    # ffmpeg without ffprobe isn't enough for the remux.
    assert media.find_tools() == Tools(str(tmp_path / "yt-dlp"))
    (tmp_path / "ffprobe").write_text("#!/bin/sh\n")
    (tmp_path / "ffprobe").chmod(0o755)
    assert media.find_tools().ffprobe == str(tmp_path / "ffprobe")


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
