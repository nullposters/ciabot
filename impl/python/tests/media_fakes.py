"""What the media tests share: a local https server and a network that reaches it, fake tools,
and MP4 files small enough to write out."""

from __future__ import annotations

import atexit
import contextlib
import functools
import shutil
import ssl
import struct
import subprocess
import tempfile
from pathlib import Path

from aiohttp import web

from ciabot.media import Fetcher, Tools
from ciabot.media_net import Net


@functools.cache
def _tls() -> tuple[str, str]:
    """A certificate for 127.0.0.1 and localhost, and its key, made for this test run."""
    folder = tempfile.mkdtemp(prefix="ciabot-test-tls-")
    atexit.register(shutil.rmtree, folder, True)
    cert, key = f"{folder}/cert.pem", f"{folder}/key.pem"
    subprocess.run(
        [
            *("openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes"),
            *("-days", "2", "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1,DNS:localhost"),
            *("-keyout", key, "-out", cert),
        ],
        check=True,
        capture_output=True,
    )
    return cert, key


@functools.cache
def local_net() -> Net:
    """Where a test's fetcher may go: anywhere, its own server included, over https it trusts."""
    return Net(public_only=False, tls=ssl.create_default_context(cafile=_tls()[0]), local=())


class Server:
    """Serves files by path over https, and records the headers it got. ?chunked=1 leaves out the
    length."""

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
    tls = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH)
    tls.load_cert_chain(*_tls())
    site = web.TCPSite(runner, "127.0.0.1", 0, ssl_context=tls)
    await site.start()
    port = site._server.sockets[0].getsockname()[1]  # type: ignore[union-attr]
    server.url = f"https://127.0.0.1:{port}"
    try:
        yield server
    finally:
        await runner.cleanup()


class FakeTools:
    """Records commands and answers yt-dlp with info, ffprobe with secs (or what probe says for its
    arguments), and ffmpeg by writing remuxed to its output file (or by calling ffmpeg_fn with its
    arguments). What a tool gets on stdin is read to its end, as a tool would, and kept in fed."""

    def __init__(self, info="", secs="", remuxed=b"", ff_error=None, probe=None, ffmpeg_fn=None):
        self.info, self.secs, self.remuxed, self.ff_error = info, secs, remuxed, ff_error
        self.probe, self.ffmpeg_fn = probe, ffmpeg_fn
        self.commands: list[list[str]] = []
        self.tools: list = []
        self.fed: list[bytes] = []

    async def run(self, tool, *args):
        name = tool.path
        self.commands.append([name, *args])
        self.tools.append(tool)
        if tool.stdin is not None:
            data = b""
            while chunk := await tool.stdin.read(1 << 16):
                data += chunk
            self.fed.append(data)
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
    kwargs.setdefault("net", local_net())
    return Fetcher(t, run=tools.run, temp_dir=str(tmp_path), **kwargs)


# MP4 files


def box(typ: str, *inside: bytes) -> bytes:
    body = b"".join(inside)
    return struct.pack(">I", 8 + len(body)) + typ.encode() + body


def track(handler: str, fourcc: str) -> bytes:
    hdlr = box("hdlr", bytes(8), handler.encode(), bytes(12))
    stsd = box("stsd", bytes([0, 0, 0, 0, 0, 0, 0, 1]), box(fourcc, bytes(78)))
    return box(
        "trak",
        box("tkhd", bytes(84)),
        box("mdia", box("mdhd", bytes(24)), hdlr, box("minf", box("vmhd", bytes(12)), box("stbl", stsd))),
    )


FTYP = box("ftyp", b"isom\x00\x00\x02\x00isomiso2mp41")


def moov(*tracks: bytes) -> bytes:
    return box("moov", box("mvhd", bytes(100)), *tracks)


def mp4(fourcc: str = "avc1", size: int = 0, last: bool = False) -> bytes:
    """An MP4 with one video track in fourcc: the smallest file video_codec can read, or one of size
    bytes, its frames filling the rest. With last, the header comes after the frames."""
    header = moov(track("vide", fourcc))
    frames = max(0, size - len(FTYP) - len(header) - 8)
    mdat = box("mdat", bytes(frames) if size else b"frames")
    return FTYP + mdat + header if last else FTYP + header + mdat


def sound() -> bytes:
    """An MP4 with a sound track alone: what a separate audio format is."""
    return FTYP + moov(track("soun", "mp4a")) + box("mdat", b"sound")


# Sources without a server


class _Body:
    def __init__(self, data: bytes):
        self.data = data

    async def read(self, n: int) -> bytes:
        out, self.data = self.data[:n], self.data[n:]
        return out


class _Answer:
    def __init__(self, data: bytes):
        self.content, self.content_length = _Body(data), len(data)

    def release(self) -> None:
        pass


class _Session:
    async def close(self) -> None:
        pass


def memory_sources(monkeypatch, files) -> list[str]:
    """Makes what the fetcher streams to ffmpeg and ffprobe come from files(address), without a
    server, and returns the addresses asked for. Addresses on 127.0.0.1 still go to the test's
    server."""
    from ciabot.media import Stream

    asked: list[str] = []
    real = Fetcher._stream

    async def stream(self, fmt):
        if fmt.url.startswith("https://127.0.0.1:"):
            return await real(self, fmt)
        asked.append(fmt.url)
        return Stream(_Session(), _Answer(files(fmt.url)), None)  # type: ignore[arg-type]

    monkeypatch.setattr(Fetcher, "_stream", stream)
    return asked
