"""Fetching a post's video so the bot can upload it (spec/SPEC.md section 8.8). yt-dlp finds the
post's formats; the video is held in memory until it's posted and never kept. The same choices as
the Go bot's (impl/go/internal/media).

The usual case needs no ffmpeg: Instagram's progressive MP4 already has its audio and is already
faststart, so it's streamed into memory as is. Only when no such file is H.264 and under the limit
does the fetcher pick a smaller DASH rendition that fits and stream-copy it with the audio track into
one MP4. When there's none either, fetch raises Reencode: an offer to re-encode the video to fit,
which takes minutes, so the caller runs it under a time budget of its own. ffmpeg can't write a
faststart MP4 to a pipe, so the remux and the re-encode go through a temp file, deleted right away.

Every video posted is H.264, the one codec every Discord client plays: by yt-dlp's answer, or by
the file's own header where yt-dlp names no codec.

A Fetcher doesn't limit how many fetches run at once: the caller does, since a video's memory is
only freed once it's posted.
"""

from __future__ import annotations

import argparse
import asyncio
import contextlib
import copy
import http
import json
import math
import os
import re
import shutil
import signal
import sys
import tempfile
import time
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass, field, replace
from pathlib import Path
from typing import Any, TextIO
from urllib.parse import urljoin, urlsplit

import aiohttp
from aiohttp import hdrs

from . import media_sites
from .media_sites import LinkError, Site

# The CIABOT_YTDLP value that switches uploads off.
OFF = "off"
# The default cap on a video's size, to bound memory (spec 8.8, step 3, allows a lower limit).
MAX_BYTES = 50 << 20
# Caps yt-dlp's JSON answer. A post's is tens of KiB; a carousel's, a few hundred.
MAX_INFO = 16 << 20
# How much of a tool's error output is kept, counted from its end: the error is its last line.
MAX_STDERR = 64 << 10
# How long a cancelled command gets to exit after SIGTERM before it's killed.
STOP_GRACE = 5.0
# Bounds one download, on top of the caller's own deadline.
DOWNLOAD_TIMEOUT = 120.0
MAX_REDIRECTS = 10
# How much is read at a time from a tool's output or a download: what memory a read takes, nothing else.
READ_SIZE = 1 << 16  # pragma: no mutate
# How many different files are tried for one video.
MAX_CANDIDATES = 3

# How long one re-encode may take: Reencode.run should be cancelled by then. It is longer than a
# fetch gets, since ffmpeg has to decode and encode the whole video.
ENCODE_BUDGET = 180.0
# The slowest encode that's planned for, in seconds of video per second.
MIN_ENCODE_SPEED = 1.5
# The longest video that's re-encoded: what an encode at MIN_ENCODE_SPEED gets through in
# ENCODE_BUDGET. The README names it, as 4 and a half minutes.
MAX_ENCODE_SECS = ENCODE_BUDGET * MIN_ENCODE_SPEED
# The biggest file a re-encode reads, when its size is known.
MAX_ENCODE_SOURCE = 150 << 20
# The longest side of a source's picture, when it's known: decoding a bigger one about doubles
# ffmpeg's memory.
MAX_ENCODE_SIDE = 1920
# Caps the video's bitrate: a short video has room for more than 480p shows.
MAX_ENCODE_KBPS = 2500
# ffmpeg's and ffprobe's -rw_timeout for a source, in seconds: one that stalls ends the encode
# instead of holding it for the whole budget.
ENCODE_IO_TIMEOUT = 20

# The environment variables that hold the bot's secrets. The tools read files from the internet and
# never need them; everything else stays, so PATH, temp, proxy and certificate settings still work.
SECRET_ENV = frozenset({"CIABOT_TOKEN", "DISCORD_TOKEN", "CIABOT_SECRET", "CIABOT_OPENROUTER_KEY"})


class MediaError(Exception):
    """The video couldn't be fetched. The message never holds the video's CDN address (it's
    signed) or its cookies; it may hold the post's link."""

    def adding(self, more: str) -> MediaError:
        """The same error, of the same kind, with more said after its message."""
        e = copy.copy(self)
        e.args = (f"{self}{more}",)
        return e


class NoVideo(MediaError):
    """The post has no video (a photo, say)."""

    def __init__(self, message: str = "the post has no video") -> None:
        super().__init__(message)


class TooBig(MediaError):
    """No version of the video fits the upload limit. size is the file's size in bytes when it's
    known: yt-dlp or the file's server gave it."""

    def __init__(self, message: str = "", size: int | None = None) -> None:
        if not message:
            message = "the video doesn't fit the upload limit" + (f": {size} bytes" if size is not None else "")
        super().__init__(message)
        self.size = size


class NoH264(MediaError):
    """The video is there, but not as H.264, the one codec every Discord client plays."""

    def __init__(self, message: str = "no version of the video is H.264") -> None:
        super().__init__(message)


class Reencode(MediaError):
    """fetch's offer to re-encode the video to fit: no version of it can be posted as it is, and one
    made to measure could. cause says why (TooBig, NoH264), so a caller that doesn't take the offer
    has its error like any other. What the encode reads (the formats, with their signed addresses
    and their cookies) is only reachable through run, so nothing that prints the offer prints it."""

    def __init__(self, cause: MediaError, run: Callable[[Reencode], Awaitable[Video]], secs: float = 0.0) -> None:
        super().__init__(f"{cause} (a re-encode may fit)")
        self.cause = cause
        # The video's length, for logs; 0 as long as nobody has said (run asks then).
        self.secs = secs
        self._run = run

    async def run(self) -> Video:
        """Makes the version and returns it. It takes minutes, not seconds: cancel it after
        ENCODE_BUDGET."""
        return await self._run(self)


@dataclass(frozen=True)
class Video:
    # The file name to upload it as, like "DgtXpWsukeY.mp4".
    name: str
    data: bytes = field(repr=False)
    # How it was made, for logs: "progressive", "dash <size> <kbps> + audio" or
    # "re-encoded <height>p <kbps> kbps".
    how: str
    # What it was made from, for logs: the id of yt-dlp's format, or of the two that were joined,
    # like "hd" or "dash-mid+dash-a".
    format: str = ""


@dataclass(frozen=True)
class Tools:
    """The external programs the fetcher uses. ffmpeg and ffprobe are optional: without them, a
    video whose progressive file is too big or isn't H.264 isn't uploaded."""

    ytdlp: str
    ffmpeg: str | None = None
    ffprobe: str | None = None


def _look_path(name: str) -> str | None:
    """A program next to the running Python (a venv's bin), then on PATH."""
    beside = Path(sys.executable).parent / name
    if beside.is_file() and os.access(beside, os.X_OK):
        return str(beside)
    return shutil.which(name)


def find_tools(ytdlp: str | None = None) -> Tools:
    """yt-dlp (ytdlp when given), and ffmpeg and ffprobe if both are there. MediaError without
    yt-dlp."""
    path = ytdlp or _look_path("yt-dlp")
    if not path:
        raise MediaError("yt-dlp not found next to Python or on PATH")
    ffmpeg, ffprobe = _look_path("ffmpeg"), _look_path("ffprobe")
    if ffmpeg and ffprobe:
        return Tools(path, ffmpeg, ffprobe)
    return Tools(path)


_URL = re.compile(r"https?://\S+")
_COOKIE = re.compile(r"cookie", re.IGNORECASE)


def last_line(text: str) -> str:
    """The last line of a tool's error output, short, with addresses taken out: ffmpeg's errors
    quote the signed CDN address. The output also ends at the first mention of cookies, since
    ffmpeg's "Error setting option cookies to value ..." goes on to quote them, one to a line."""
    m = _COOKIE.search(text)
    if m:
        text = text[: m.start()]
    line = text.strip().rpartition("\n")[2]
    return _URL.sub("<address>", line)[:300]


def tool_env(environ: Mapping[str, str]) -> dict[str, str]:
    """The bot's environment without its secrets, for the tools."""
    return {k: v for k, v in environ.items() if k.upper() not in SECRET_ENV}


# Runs a command and returns its stdout. run_command in production; tests swap it.
Runner = Callable[..., Awaitable[bytes]]


async def run_command(name: str, *args: str) -> bytes:
    """Runs a command and returns its stdout, at most MAX_INFO bytes. Cancelled, it sends SIGTERM to
    the command's whole process group, then SIGKILL after STOP_GRACE: yt-dlp's standalone build
    is a launcher that runs Python as a child and cleans up what it unpacked only on SIGTERM."""
    tool = Path(name).name
    try:
        proc = await asyncio.create_subprocess_exec(
            name,
            *args,
            stdin=asyncio.subprocess.DEVNULL,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            start_new_session=True,
            env=tool_env(os.environ),
        )
    except OSError as e:
        # A CIABOT_YTDLP that names nothing, or a file that won't run.
        raise MediaError(f"{tool}: {e.strerror or type(e).__name__}") from None
    try:
        stdout, stderr = await _communicate(proc)
    except BaseException:
        await _stop(proc)
        raise
    if proc.returncode != 0:
        raise MediaError(f"{tool}: exit status {proc.returncode}: {last_line(stderr)}")
    if stdout is None:
        raise MediaError(f"{tool}: more than {MAX_INFO} bytes of output")
    return stdout


class StderrTail:
    """Keeps the end of what a tool writes to stderr, the last MAX_STDERR bytes of it."""

    def __init__(self, limit: int = MAX_STDERR) -> None:
        self.buf = bytearray()
        self.limit = limit
        # mid: the start of the output is gone, and what's left starts inside a line. cookie:
        # what's gone mentioned cookies. (None would read as False as well.)
        self.mid = False  # pragma: no mutate
        self.cookie = False  # pragma: no mutate

    def write(self, data: bytes) -> None:
        self.buf += data
        self._drop(len(self.buf) - self.limit)

    def _drop(self, n: int) -> None:
        """Takes the first n bytes off, and notes whether they mentioned cookies: a mention that
        starts in them may end past them."""
        if n <= 0:
            return
        self.cookie = self.cookie or b"cookie" in self.buf[: n + len("cookie") - 1].lower()
        self.mid = self.buf[n - 1] != ord("\n")
        del self.buf[:n]

    def text(self) -> str:
        """The end of the output for last_line, from the start of a line: an address cut in half
        wouldn't be recognized as one. Empty when what's gone mentioned cookies: last_line ends the
        output at the first mention, and after ffmpeg's come the cookies themselves."""
        if self.mid:
            i = self.buf.find(b"\n")
            self._drop(i + 1 if i >= 0 else len(self.buf))
        if self.cookie:
            return ""
        return self.buf.decode(errors="replace")


async def _communicate(proc: asyncio.subprocess.Process) -> tuple[bytes | None, str]:
    """Reads stdout and stderr to the end: stdout, None once it's over MAX_INFO bytes, and the end
    of stderr."""

    async def read_out() -> bytes | None:
        assert proc.stdout
        buf: bytearray | None = bytearray()
        while chunk := await proc.stdout.read(READ_SIZE):
            if buf is not None:
                buf += chunk
                if len(buf) > MAX_INFO:
                    buf = None  # what's left is read all the same, so the tool isn't blocked
        return None if buf is None else bytes(buf)

    async def read_err() -> str:
        assert proc.stderr
        tail = StderrTail()
        while chunk := await proc.stderr.read(READ_SIZE):
            tail.write(chunk)
        return tail.text()

    out, err = await asyncio.gather(read_out(), read_err())
    await proc.wait()
    return out, err


async def _stop(proc: asyncio.subprocess.Process) -> None:
    """SIGTERM to the process group, then SIGKILL to what's left after STOP_GRACE."""
    if proc.returncode is None:
        with contextlib.suppress(ProcessLookupError, PermissionError):
            os.killpg(proc.pid, signal.SIGTERM)
        with contextlib.suppress(TimeoutError, asyncio.CancelledError):
            await asyncio.shield(asyncio.wait_for(proc.wait(), STOP_GRACE))
    with contextlib.suppress(ProcessLookupError, PermissionError):
        os.killpg(proc.pid, signal.SIGKILL)  # anything that ignored SIGTERM


# Cookies


@dataclass(frozen=True)
class Cookie:
    """One of the cookies yt-dlp gives with a format. The site set them while yt-dlp read the post,
    and its CDN wants them back: TikTok's answers 403 without."""

    name: str
    value: str
    domain: str = ""
    path: str = ""


def _breaks_cookie(s: str) -> bool:
    """s holds a control character or a ";", which would end the header, the cookie or the line
    it's written into."""
    return any(c < " " or c == "\x7f" or c == ";" for c in s)


def _cookie_attr(v: str) -> str:
    """A cookie's domain or path, or "" (not given) for one that can't be written safely."""
    return "" if _breaks_cookie(v) or " " in v else v


def unquote_cookie(v: str) -> str:
    """Undoes Python's http.cookies quoting: a value in "..." loses the quotes, and inside them
    \\ooo (octal, 000 to 377) is that byte and \\x is x."""
    if len(v) < 2 or v[0] != '"' or v[-1] != '"':
        return v
    v = v[1:-1]
    out = bytearray()
    i = 0
    while i < len(v):
        c = v[i]
        if c != "\\" or i + 1 == len(v):
            out += c.encode()
        elif i + 3 < len(v) and v[i + 1] in "0123" and v[i + 2] in "01234567" and v[i + 3] in "01234567":
            out.append(int(v[i + 1 : i + 4], 8))
            i += 3
        else:
            out += v[i + 1].encode()
            i += 1
        i += 1
    return out.decode(errors="replace")


def parse_cookies(raw: str) -> list[Cookie]:
    """A format's cookies the way yt-dlp writes them: "name=value; Domain=.x; Path=/; Secure;
    Expires=N; name2=...", each cookie followed by its own attributes and its value quoted the way
    Python's http.cookies quotes. That writes a ";" inside a value as \\073, so a raw one always
    separates. A cookie that could end a header or a line of ffmpeg's cookies is dropped, with the
    attributes that follow it."""
    out: list[Cookie] = []
    last: int | None = None  # the cookie in out the next attributes belong to; None: none, or it was dropped
    for part in raw.split(";"):
        name, eq, value = part.strip().partition("=")
        if not eq:
            continue  # a flag, like Secure
        key = name.lower()
        if key == "domain":
            if last is not None:
                out[last] = replace(out[last], domain=_cookie_attr(value))
        elif key == "path":
            if last is not None:
                out[last] = replace(out[last], path=_cookie_attr(value))
        elif key in ("expires", "max-age", "version", "samesite"):
            pass
        else:
            last = None
            value = unquote_cookie(value)
            if not name or " " in name or _breaks_cookie(name) or _breaks_cookie(value):
                continue
            out.append(Cookie(name, value))
            last = len(out) - 1
    return out


def cookie_header(cookies: list[Cookie]) -> str:
    """The Cookie header for the bot's own request, "" without cookies."""
    return "; ".join(f"{c.name}={c.value}" for c in cookies)


def ffmpeg_cookies(cookies: list[Cookie], host: str) -> str:
    """The value of ffmpeg's and ffprobe's -cookies option, "" without cookies: a line per cookie,
    written like a Set-Cookie header. ffmpeg sends a cookie only to its domain and under its path,
    where a Cookie line in -headers would go wherever a redirect leads. A cookie yt-dlp gave no
    domain is kept to host, the format's own; one with neither is left out."""
    lines = []
    for c in cookies:
        domain = c.domain or _cookie_attr(host)
        if not domain:
            continue
        lines.append(f"{c.name}={c.value}; path={c.path or '/'}; domain={domain};")
    return "\n".join(lines)


# The MP4 header


def _big_endian(data: memoryview) -> int:
    return int.from_bytes(data, "big")  # pragma: no mutate (big is also the default)


def _next_box(data: memoryview) -> tuple[bytes, memoryview, memoryview] | None:
    """The box data starts with: its type, what's inside it, and what follows it. A box begins with
    its size in 32 bits (1: the size follows the type in 64 bits; 0: it runs to the end) and its
    type. None at the end, and for a size smaller than the box's own start or bigger than what's
    left: nothing after it can be trusted. Data too short for a box's start reads as a size that
    doesn't fit it."""
    size, start = _big_endian(data[:4]), 8
    if size == 0:
        size = len(data)
    elif size == 1:
        size, start = _big_endian(data[8:16]), 16
    if not start <= size <= len(data):
        return None
    return bytes(data[4:8]), data[start:size], data[size:]


def _find_box(data: memoryview, want: bytes) -> memoryview | None:
    """What's inside the first box of the given type among the boxes in data."""
    while box := _next_box(data):
        typ, inside, data = box
        if typ == want:
            return inside
    return None


def _track_codec(trak: memoryview) -> str | None:
    """The type of a track's first sample entry, if it's a video track."""
    mdia = _find_box(trak, b"mdia")
    if mdia is None:
        return None
    # hdlr: version and flags, four bytes of nothing, then the handler.
    hdlr = _find_box(mdia, b"hdlr")
    if hdlr is None or bytes(hdlr[8:12]) != b"vide":
        return None
    stsd: memoryview | None = mdia
    for typ in (b"minf", b"stbl", b"stsd"):
        stsd = _find_box(stsd, typ) if stsd is not None else None
    # stsd: version and flags, the number of entries, then the first one's size and type.
    fourcc = bytes(stsd[12:16]) if stsd is not None else b""
    if len(fourcc) < 4:
        return None
    return fourcc.decode("latin-1")  # pragma: no mutate (encoding names ignore case)


def video_codec(data: bytes) -> str | None:
    """The codec of an MP4's first video track from the file's own header: the type of its sample
    entry, like "avc1", "hvc1", "vp09" or "av01". Sites whose whole files come without a codec in
    yt-dlp's answer (Instagram, Facebook) serve more than H.264 under one name. None when data isn't
    an MP4 that says: a file cut short, another container, a header without a video track."""
    moov = _find_box(memoryview(data), b"moov")
    if moov is None:
        return None
    while box := _next_box(moov):
        typ, trak, moov = box
        if typ == b"trak" and (codec := _track_codec(trak)):
            return codec
    return None


def is_h264(codec: str) -> bool:
    """Whether a codec name, yt-dlp's or an MP4's own, is H.264. yt-dlp passes on what the site calls
    it: "avc1.64001f", "h264", "H.264", "x264". No other codec's name starts with "avc" or has "264"
    in it."""
    c = codec.strip().lower()
    return c.startswith("avc") or "264" in c


# yt-dlp's answer


def _number(value: Any, kind: type) -> Any:
    return kind(value) if isinstance(value, int | float) and not isinstance(value, bool) else kind()


def _text(value: Any) -> str:
    return value if isinstance(value, str) else ""


@dataclass(frozen=True)
class Format:
    """One entry of yt-dlp's formats. Values of another type than expected count as not given."""

    id: str = ""
    url: str = ""
    protocol: str = ""
    headers: Mapping[str, str] = field(default_factory=dict)
    # None when yt-dlp doesn't say; "none" when the stream has none.
    vcodec: str | None = None
    acodec: str | None = None
    width: int = 0
    height: int = 0
    # kbit/s
    tbr: float = 0.0
    # The cookies the format's address wants back, as parse_cookies reads them. Like the address,
    # they never go into a log or an error.
    cookies: str = field(default="", repr=False)
    # yt-dlp's remark on the format: TikTok's copy with its logo burnt in is "watermarked".
    note: str = ""
    # The file's size in bytes when the site tells it, 0 when not.
    filesize: float = 0.0
    # yt-dlp's own ranking of the site's formats, higher is better; None if it gave none. Facebook's
    # whole files have nothing else to tell them apart: "sd" is -3 and "hd" -2.
    quality: float | None = None

    @classmethod
    def from_json(cls, raw: dict[str, Any]) -> Format:
        headers = raw.get("http_headers") or {}
        quality = raw.get("quality")
        return cls(
            id=str(raw.get("format_id") or ""),
            url=str(raw.get("url") or ""),
            protocol=str(raw.get("protocol") or ""),
            headers={str(k): str(v) for k, v in headers.items()} if isinstance(headers, dict) else {},
            vcodec=raw.get("vcodec") if isinstance(raw.get("vcodec"), str) else None,
            acodec=raw.get("acodec") if isinstance(raw.get("acodec"), str) else None,
            width=_number(raw.get("width"), int),
            height=_number(raw.get("height"), int),
            tbr=_number(raw.get("tbr"), float),
            cookies=_text(raw.get("cookies")),
            note=_text(raw.get("format_note")),
            filesize=_number(raw.get("filesize"), float),
            quality=float(quality) if isinstance(quality, int | float) and not isinstance(quality, bool) else None,
        )

    @property
    def size(self) -> int:
        """The file's size in bytes as yt-dlp gave it, 0 if it gave none."""
        if self.filesize >= 1 << 62:
            return 1 << 62
        return int(self.filesize) if self.filesize >= 1 else 0

    @property
    def watermarked(self) -> bool:
        """The copy has the site's logo burnt in."""
        return "watermark" in self.note.lower()

    @property
    def has_video(self) -> bool:
        return self.vcodec != "none"

    @property
    def has_audio(self) -> bool:
        return self.acodec != "none"

    @property
    def known(self) -> bool:
        return self.vcodec is not None and self.acodec is not None

    @property
    def video_only(self) -> bool:
        """The format says it's a video stream without audio. Instagram's progressive files come
        with no video codec and acodec "none", though they hold the audio, so only a format that
        names both codecs is taken at its word."""
        return self.known and self.has_video and not self.has_audio

    @property
    def direct(self) -> bool:
        """The format is a file at an http(s) address. An address with white space or a control
        character in it isn't one: a tool's error would quote it with only its start recognized as
        an address (last_line)."""
        return (
            self.protocol in ("https", "http")
            and self.url.startswith(("https://", "http://"))
            and not any(c <= " " or c == "\x7f" for c in self.url)
        )

    @property
    def codec(self) -> str:
        """The video codec yt-dlp names, in lower case: "none" for a format without a picture, and
        "" when it names none (no value, an empty one or "unknown"). The file's own header has to
        say then."""
        c = (self.vcodec or "").strip().lower()
        return "" if c == "unknown" else c


@dataclass(frozen=True)
class Info:
    id: str
    duration: float
    formats: list[Format]


def _has_video(formats: list[Format]) -> bool:
    return any(f.direct and f.has_video for f in formats)


def parse_info(data: bytes) -> Info:
    """yt-dlp's answer. A carousel comes back as a playlist: its first entry with a video is taken.
    A stream on air isn't a video: it has direct formats too, and they never end."""
    try:
        raw = json.loads(data)
    except ValueError as e:
        raise MediaError(f"read yt-dlp's answer: {e}") from None
    if not isinstance(raw, dict):
        raise MediaError("read yt-dlp's answer: not an object")
    entries = [e for e in raw.get("entries") or [] if isinstance(e, dict)]
    for item in [raw, *entries]:
        formats = [Format.from_json(f) for f in item.get("formats") or [] if isinstance(f, dict)]
        if _has_video(formats):
            if item.get("is_live") is True or item.get("live_status") == "is_live":
                raise NoVideo()
            return Info(str(item.get("id") or ""), _number(item.get("duration"), float), formats)
    raise NoVideo()


def single(f: Format) -> bool:
    """The format is one file that holds the video with its sound."""
    return f.direct and not f.id.startswith("dash-") and f.has_video and not f.video_only


def playable(f: Format) -> bool:
    """The format isn't a watermarked copy and names no codec but H.264. A format that names none
    (Instagram's) is taken to be H.264 until its file is there to say."""
    return not f.watermarked and (f.codec == "" or is_h264(f.codec))


def _better(a: Format, b: Format) -> bool:
    """a goes before b in progressive's order. yt-dlp's ranking only counts when it ranks both."""
    if (a.height, a.tbr) > (b.height, b.tbr):
        return True
    if (a.height, a.tbr) < (b.height, b.tbr):
        return False
    return a.quality is not None and b.quality is not None and a.quality > b.quality


def _sorted(formats: list[Format], first: Callable[[Format], bool] = lambda f: False) -> list[Format]:
    """formats in progressive's order, stable, with those first says go first ahead of the rest."""
    out = list(formats)
    # An insertion sort: _better isn't a total order (a ranking counts only between two ranked
    # formats), and equal ones keep yt-dlp's order.
    for i in range(len(out)):
        j = i
        while j > 0 and _before(out[j], out[j - 1], first):
            out[j], out[j - 1] = out[j - 1], out[j]
            j -= 1
    return out


def _before(a: Format, b: Format, first: Callable[[Format], bool]) -> bool:
    if first(a) != first(b):
        return first(a)
    return _better(a, b)


def progressive(formats: list[Format]) -> list[Format]:
    """The single-file formats worth posting, best first: the taller, then the higher bitrate, then
    the one yt-dlp ranks higher when it ranks both (Facebook lists "sd" before "hd" and gives neither
    a height or a bitrate). Instagram's come with nothing to compare, best first, so equal ones keep
    yt-dlp's order."""
    return _sorted([f for f in formats if single(f) and playable(f)])


@dataclass(frozen=True)
class Candidate:
    """A file to try. twin is the same file on another host, to try when the first fails; None if
    yt-dlp listed none."""

    format: Format
    twin: Format | None = None


def candidates(formats: list[Format], limit: int) -> tuple[list[Candidate], int, bool]:
    """The files to try, best first, at most MAX_CANDIDATES. A format yt-dlp says is over limit is
    left out without a request: the second value is the smallest such size, 0 if there's none.
    Formats with a size that agree on it, on the picture's size and on the bitrate are one file on
    several hosts (TikTok lists each twice), so they count once and don't use up the tries. The
    third value says a single file was left out for its codec or its watermark."""
    out: list[Candidate] = []
    too_big = 0
    seen: dict[tuple[int, int, int, float], int] = {}  # a file's place in out
    for f in progressive(formats):
        size = f.size
        if size > limit:
            too_big = min(too_big, size) if too_big else size
            continue
        if size:
            key = (size, f.width, f.height, f.tbr)
            if key in seen:
                i = seen[key]
                if out[i].twin is None:
                    out[i] = Candidate(out[i].format, f)
                continue
            seen[key] = len(out)
        out.append(Candidate(f))
    refused = any(single(f) and not playable(f) for f in formats)
    return out[:MAX_CANDIDATES], too_big, refused


def dash(formats: list[Format]) -> tuple[list[Format], Format | None, bool]:
    """The H.264 video-only formats by bitrate, best first, the best audio-only track (or None), and
    whether a video rendition was left out for its codec."""
    named = [f for f in formats if f.direct and f.known]
    renditions = [f for f in named if f.video_only]
    video = sorted((f for f in renditions if is_h264(f.codec)), key=lambda f: f.tbr, reverse=True)
    refused = len(video) < len(renditions)
    # max keeps the first of equals, yt-dlp's order.
    audio = max((f for f in named if f.has_audio and not f.has_video), key=lambda f: f.tbr, default=None)
    return video, audio, refused


def pick_rung(video: list[Format], audio: Format | None, secs: float, limit: int) -> Format | None:
    """The best video rendition whose estimated size, with the audio, fits limit. Renditions
    without a bitrate can't be estimated and are skipped. The estimate adds 5% for the container
    and bitrate swings; the remux's real size is checked too."""
    audio_kbps = audio.tbr if audio else 0.0
    for v in video:
        if v.tbr > 0 and (v.tbr + audio_kbps) * 1000 / 8 * secs * 1.05 <= limit:
            return v
    return None


_UNSAFE_NAME = re.compile(r"[^A-Za-z0-9_-]+")


def file_name(post_id: str) -> str:
    name = _UNSAFE_NAME.sub("", post_id)
    if not name or len(name) > 64:
        name = "video"
    return name + ".mp4"


def format_name(*ids: str) -> str:
    """A Video's format for the formats with the given ids. A site chooses its formats' ids, so
    only letters, digits, "_" and "-" are kept of each, and 64 characters of the whole."""
    return "+".join(_UNSAFE_NAME.sub("", i) for i in ids)[:64]


def _host(url: str) -> str:
    try:
        return (urlsplit(url).hostname or "").lower()
    except ValueError:
        return ""


def input_args(fmt: Format) -> list[str]:
    """ffmpeg's and ffprobe's options for one network input: https only, the server's certificate
    checked, with yt-dlp's headers and cookies. The tools don't check the certificate unless told to
    (-tls_verify), and would hand the signed address and the cookies to whoever answers. The cookies
    go in -cookies, never as a Cookie line in -headers: the tools send all of -headers again
    wherever a redirect leads, and a cookie only to its own domain and path. A header with a line
    break in it would add one of its own, so it's left out."""
    args = ["-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1"]
    headers = {k: v for k, v in fmt.headers.items() if k.lower() != "cookie" and not any(c in k + v for c in "\r\n")}
    if headers:
        args += ["-headers", "".join(f"{k}: {headers[k]}\r\n" for k in sorted(headers))]
    cookies = ffmpeg_cookies(parse_cookies(fmt.cookies), _host(fmt.url))
    if cookies:
        args += ["-cookies", cookies]
    return [*args, "-i", fmt.url]


def source_args(fmt: Format) -> list[str]:
    """input_args for a source that a re-encode reads, for ffmpeg and for ffprobe: with the I/O
    timeout, since a re-encode has minutes where a fetch has one, and a source that stalls would
    take them all."""
    return ["-rw_timeout", str(ENCODE_IO_TIMEOUT * 1_000_000), *input_args(fmt)]


def redirect_allowed(start: str, to: str) -> bool:
    """A download that started on https can't be redirected off it."""
    return not start.startswith("https://") or to.startswith("https://")


def _keeps_cookies(first_host: str, host: str) -> bool:
    """A redirect from first_host to host may take the cookies along: host is first_host, or a host
    under it."""
    return bool(first_host) and (host == first_host or host.endswith("." + first_host))


def _status(code: int) -> str:
    """An HTTP status by its number and its usual name, not the server's own words for it: those
    can be anything, an address included, and as long as it likes."""
    try:
        return f"{code} {http.HTTPStatus(code).phrase}"
    except ValueError:
        return str(code)


def _without_url(e: BaseException) -> str:
    """An HTTP error without the request's address: the CDN's is signed."""
    if isinstance(e, aiohttp.ClientResponseError):
        return _status(e.status)
    if isinstance(e, TimeoutError):
        return "timed out"
    text = re.sub(r"'[^']*'|\"[^\"]*\"", "'…'", str(e))
    return _URL.sub("<address>", f"{type(e).__name__}: {text}")[:300]


# What a re-encode aims for: the bitrates of the picture and the sound in kbit/s, and the box the
# picture is scaled into, long side by short side.
@dataclass(frozen=True)
class Target:
    v: int
    a: int
    long: int
    short: int


def encode_plan(secs: float, limit: int) -> Target | None:
    """Sizes a re-encode of secs seconds to come out under limit bytes. What limit leaves after the
    MP4's tables (they measured about 1100 bytes a second) goes to 480p with 96 kbit/s of sound if
    that leaves the picture 500 kbit/s, else to 360p with 64 if it leaves 300; under that it isn't
    worth watching, and the answer is None. 2% stays spare for the encoder's overshoot."""
    if secs <= 0:
        return None
    total = (limit - 1100 * secs) * 8 / (1000 * secs)
    v = math.floor((total - 96) * 0.98)
    if v >= 500:
        return Target(min(v, MAX_ENCODE_KBPS), 96, 854, 480)
    v = math.floor((total - 64) * 0.98)
    if v >= 300:
        return Target(v, 64, 640, 360)
    return None


def encode_target(cause: MediaError, secs: float, measured: bool, limit: int) -> Target:
    """encode_plan for a video fetch couldn't post for cause, or cause with what rules a re-encode
    out. measured says ffprobe read secs off the file. yt-dlp's can be whole seconds (TikTok's are),
    and a video up to a second longer than planned for overshoots the little room the plan leaves,
    so one more second is planned for then."""
    if secs > MAX_ENCODE_SECS:
        raise cause.adding(", and it's too long to re-encode")
    plan = encode_plan(secs if measured else secs + 1, limit)
    if plan is None:
        raise cause.adding(", and a re-encode to fit would be unwatchable")
    return plan


def encode_source(
    formats: list[Format], site: Site, sizes: Mapping[str, int], secs: float
) -> tuple[Format, Format | None] | None:
    """What a re-encode reads: a whole file, in any codec, since it's decoded anyway. Not the
    watermarked copy, not a file known to be over MAX_ENCODE_SOURCE, not a picture known to be over
    MAX_ENCODE_SIDE. A file's size is yt-dlp's, else what sizes has for its id (fetch learnt it
    asking for the file), else its bitrate times secs, the video's length if it's known (0 if not).
    A size nobody knows is let through: the length cap, the time budget and the I/O timeout bound
    what is read. H.264 and unnamed codecs go first, being the cheapest to decode, then
    progressive's order.

    Only when the answer has no whole file at all is the source a video rendition with the audio
    track to join it to (None if there's none), the pairing a smaller version trusts too; never for
    a site whose tracks aren't joined. None when there's nothing to read."""

    def usable(f: Format) -> bool:
        if f.watermarked or f.width > MAX_ENCODE_SIDE or f.height > MAX_ENCODE_SIDE:
            return False
        size = f.size or sizes.get(f.id) or f.tbr * 125 * max(secs, 0)
        return size <= MAX_ENCODE_SOURCE

    def easy(f: Format) -> bool:
        return f.codec == "" or is_h264(f.codec)

    def best(kind: Callable[[Format], bool]) -> Format | None:
        found = _sorted([f for f in formats if kind(f) and usable(f)], first=easy)
        return found[0] if found else None

    if any(single(f) for f in formats):
        video = best(single)
        return (video, None) if video else None
    if site.no_pairing:
        return None
    video = best(lambda f: f.direct and f.video_only)
    if video is None:
        return None
    return video, dash(formats)[1]


def encode_args(video: Format, audio: Format | None, to: Target, limit: int, out: str) -> list[str]:
    """ffmpeg's arguments to re-encode video, with the sound of audio when that's a separate track,
    into an H.264/AAC faststart MP4 at out. ffmpeg reads the source from its address, so nothing of
    it is kept in memory or on disk, with one thread to decode and one to encode: the defaults, a
    thread for every core, cost several times the memory. The picture is scaled into the target's
    box whichever way up it is, never enlarged, with even sides and square pixels. -fs stops ffmpeg
    at limit; what it leaves then is a cut video a little over limit, which encode refuses."""

    def source(f: Format) -> list[str]:
        return ["-threads", "1", *source_args(f)]

    args = ["-hide_banner", "-loglevel", "error", "-nostdin", "-y", *source(video)]
    if audio is not None:
        args += [*source(audio), "-map", "0:v:0", "-map", "1:a:0"]
    elif video.video_only:
        args += ["-map", "0:v:0"]  # a rendition without sound, and no track to give it one
    else:
        args += ["-map", "0:v:0", "-map", "0:a:0?"]  # a silent video has no audio to map
    scale = (
        f"scale=w='min(iw,if(gte(iw,ih),{to.long},{to.short}))':h='min(ih,if(gte(iw,ih),{to.short},{to.long}))'"
        ":force_original_aspect_ratio=decrease:force_divisible_by=2:flags=bicubic,setsar=1,format=yuv420p"
    )
    return [
        *args,
        "-vf",
        scale,
        "-filter_threads",
        "1",
        "-fpsmax",
        "30",
        "-c:v",
        "libx264",
        "-preset",
        "veryfast",
        "-tune",
        "zerolatency",
        "-threads",
        "1",
        "-b:v",
        f"{to.v}k",
        "-maxrate",
        f"{to.v}k",
        "-bufsize",
        f"{2 * to.v}k",
        "-c:a",
        "aac",
        "-b:a",
        f"{to.a}k",
        "-ac",
        "2",
        "-map_metadata",
        "-1",
        "-sn",
        "-dn",
        "-movflags",
        "+faststart",
        "-fs",
        str(limit),
        "-f",
        "mp4",
        out,
    ]


class Fetcher:
    """Fetches videos with the given tools."""

    def __init__(
        self,
        tools: Tools,
        *,
        run: Runner = run_command,
        max_bytes: int = MAX_BYTES,
        temp_dir: str | None = None,
        location: Callable[[str], Awaitable[str]] = media_sites.location,
    ) -> None:
        self.tools = tools
        self.run = run
        self.max_bytes = max_bytes
        self.temp_dir = temp_dir
        # Asks where a share link leads; tests swap it.
        self.location = location

    async def version(self) -> str:
        """yt-dlp's version, to check at startup that it runs."""
        return (await self.run(self.tools.ytdlp, "--version")).decode().strip()

    async def fetch(self, url: str, limit: int) -> Video:
        """The video of the post at url, at most limit bytes (capped at max_bytes). The video is
        H.264 as far as yt-dlp says, or its own header where yt-dlp names no codec, with its own
        sound. When no version can be posted as it is and one made to measure could, the error is
        Reencode. Errors never hold the video's CDN address (it's signed) or its cookies; they may
        hold url."""
        if self.max_bytes > 0:
            limit = min(limit, self.max_bytes)
        try:
            target, site = await media_sites.prepare(url, self.location)
        except LinkError as e:
            raise MediaError(str(e)) from None
        info = await self._resolve(target, site.extractors)
        name = file_name(info.id)

        files, too_big, refused = candidates(info.formats, limit)
        size_err: TooBig | None = TooBig(size=too_big) if too_big else None  # the last refusal for size
        # What the files that were asked for turned out to weigh, by format: a re-encode's source
        # is chosen with it.
        sizes: dict[str, int] = {}
        for c in files:
            got = c.format
            try:
                try:
                    data = await self.download(got, limit)
                except TooBig:
                    raise
                except MediaError:
                    if c.twin is None:
                        raise
                    got = c.twin
                    data = await self.download(got, limit)  # the same file on another host
            except TooBig as e:
                if e.size is not None:
                    sizes[got.id] = e.size
                size_err = e
                continue
            # A failed download won't go better with another version: its MediaError goes up.
            if got.codec == "":
                # yt-dlp named no codec, so the file's own header says. One that can't be read is
                # taken to be H.264, as every such file was before.
                codec = video_codec(data)
                if codec is not None and not is_h264(codec):
                    refused = True
                    sizes[got.id] = len(data)
                    continue
            return Video(name, data, "progressive", format_name(got.id))

        video, audio, other_codec = dash(info.formats)
        if site.no_pairing:
            video, audio = [], None  # the site's audio track isn't the video's own sound
        # Why no file went out as it is.
        cause: MediaError = size_err or (NoH264() if refused or other_codec else NoVideo())
        # The video's length once it's known, and whether ffprobe measured it or yt-dlp said so.
        secs, measured = 0.0, False
        if not video:
            pass
        elif audio is None and any(single(f) for f in info.formats):
            # The full file may have sound that no separate track carries: no silent copies.
            cause = cause.adding(", and there's no separate audio track for a smaller version")
        elif not self.tools.ffmpeg or not self.tools.ffprobe:
            if size_err:
                raise cause.adding(", and there's no ffmpeg to make a smaller version")
            raise MediaError("the video and audio come apart, and there's no ffmpeg to join them")
        else:
            secs = info.duration
            if secs <= 0:
                try:
                    secs = await self._probe_seconds(*_DURATION, *input_args(video[0]))
                except MediaError as e:
                    raise MediaError(f"read the duration: {e}") from None
                measured = True
            rung = pick_rung(video, audio, secs, limit)
            if rung is None:
                cause = TooBig(
                    f"the video doesn't fit the upload limit: {secs:.0f} s is too long for {limit >> 20} MiB"
                )
            else:
                try:
                    data = await self._remux(rung, audio, limit)
                except TooBig as e:
                    cause = e
                else:
                    how = f"dash {rung.width}x{rung.height} {rung.tbr:.0f} kbps"
                    if audio:
                        return Video(name, data, how + " + audio", format_name(rung.id, audio.id))
                    return Video(name, data, how, format_name(rung.id))
        # Nothing can be posted as it is: what's left is making a version to measure.
        raise self._offer(cause, info, site, sizes, secs, measured, limit)

    async def _resolve(self, target: str, extractors: str) -> Info:
        """The post's formats. Only the extractors named may read the link (never the generic one),
        and a playlist (a profile link, say) stops at 20 entries, a carousel's most."""
        out = await self.run(
            self.tools.ytdlp,
            "-J",
            "--no-warnings",
            "--no-progress",
            "--ignore-config",
            "--no-cache-dir",
            "--socket-timeout",
            "20",
            "--playlist-end",
            "20",
            "--use-extractors",
            extractors,
            "--",
            target,
        )
        return parse_info(out)

    async def download(self, fmt: Format, limit: int) -> bytes:
        """Streams a format into memory, refusing anything over limit. yt-dlp's headers and cookies
        for the format go with the request; the cookies stay behind if it's redirected to another
        domain. Redirects can't leave https once on it."""
        headers = {k: v for k, v in fmt.headers.items() if k.lower() not in ("accept-encoding", "host", "cookie")}
        cookies = cookie_header(parse_cookies(fmt.cookies))
        first_host = _host(fmt.url)
        timeout = aiohttp.ClientTimeout(total=DOWNLOAD_TIMEOUT)
        try:
            async with aiohttp.ClientSession(
                timeout=timeout, trust_env=True, cookie_jar=aiohttp.DummyCookieJar()
            ) as session:
                url = fmt.url
                for _ in range(MAX_REDIRECTS + 1):
                    sent = dict(headers)
                    if cookies and _keeps_cookies(first_host, _host(url)):
                        sent[hdrs.COOKIE] = cookies
                    async with session.get(
                        url,
                        headers=sent,
                        # None would read as False too.
                        allow_redirects=False,  # pragma: no mutate
                    ) as resp:
                        if resp.status in (301, 302, 303, 307, 308) and hdrs.LOCATION in resp.headers:
                            nxt = urljoin(url, resp.headers[hdrs.LOCATION])
                            if not redirect_allowed(fmt.url, nxt):
                                raise MediaError("download: redirected off https")
                            url = nxt
                            continue
                        if resp.status != 200:
                            raise MediaError(f"download: {_status(resp.status)}")
                        if resp.content_length is not None and resp.content_length > limit:
                            raise TooBig(size=resp.content_length)
                        buf = bytearray()
                        async for chunk in resp.content.iter_chunked(READ_SIZE):
                            buf += chunk
                            if len(buf) > limit:
                                raise TooBig(f"the video doesn't fit the upload limit: over {limit} bytes")
                        return bytes(buf)
                raise MediaError("download: too many redirects")
        except (aiohttp.ClientError, TimeoutError, ValueError) as e:
            raise MediaError(f"download: {_without_url(e)}") from None

    async def _probe_seconds(self, *args: str) -> float:
        """Runs ffprobe with args, which ask it for one length in seconds."""
        assert self.tools.ffprobe
        out = await self.run(self.tools.ffprobe, *args)
        text = out.decode(errors="replace").strip()
        try:
            secs = float(text)
        except ValueError:
            secs = 0.0
        if not secs > 0 or math.isinf(secs):
            raise MediaError(f"ffprobe gave {text!r}")
        return secs

    def _temp_file(self) -> str:
        """A new, empty file for ffmpeg to write a video to. The caller removes it."""
        fd, path = tempfile.mkstemp(prefix="ciabot-video-", suffix=".mp4", dir=self.temp_dir)
        os.close(fd)
        return path

    async def _remux(self, video: Format, audio: Format | None, limit: int) -> bytes:
        """Stream-copies a DASH video rendition and the audio track into one faststart MP4 of at
        most limit bytes. ffmpeg stops a little past limit (-fs) if the estimate was wrong, so the
        temp file stays bounded, and a file over limit is refused before it's read."""
        assert self.tools.ffmpeg
        path = self._temp_file()
        try:
            args = ["-hide_banner", "-loglevel", "error", "-nostdin", "-y", *input_args(video)]
            maps = ["-map", "0:v:0"]
            if audio:
                args += input_args(audio)
                maps += ["-map", "1:a:0"]
            args += [*maps, "-c", "copy", "-movflags", "+faststart", "-fs", str(limit + (1 << 20)), "-f", "mp4", path]
            await self.run(self.tools.ffmpeg, *args)
            size = os.path.getsize(path)
            if size > limit:
                raise TooBig(f"the video doesn't fit the upload limit: the remux came out at {size} bytes")
            with open(path, "rb") as f:
                return f.read()
        finally:
            with contextlib.suppress(OSError):
                os.remove(path)

    def _offer(
        self,
        cause: MediaError,
        info: Info,
        site: Site,
        sizes: Mapping[str, int],
        secs: float,
        measured: bool,
        limit: int,
    ) -> MediaError:
        """Where fetch ends when nothing could be posted as it is, for cause: the offer to re-encode
        the video, or cause, with what rules a re-encode out when something does. secs is the
        video's length if a smaller version already needed it (measured: ffprobe read it), else 0."""
        if not self.tools.ffmpeg or not self.tools.ffprobe:
            return cause
        if secs <= 0:
            secs, measured = info.duration, False
        source = encode_source(info.formats, site, sizes, secs)
        if source is None:
            return cause
        video, audio = source
        name = file_name(info.id)
        if secs <= 0:
            # Nobody has said how long the video is. run asks ffprobe before anything else, and may
            # still find that it's too long, or that what fits isn't worth watching.
            async def probe_then_encode(offer: Reencode) -> Video:
                try:
                    length = await self._probe_seconds(*_DURATION, *source_args(video))
                except MediaError as e:
                    raise MediaError(f"re-encode: read the duration: {e}") from None
                offer.secs = length
                to = encode_target(cause, length, True, limit)
                return await self._encode(video, audio, length, to, name, limit)

            return Reencode(cause, probe_then_encode)
        try:
            to = encode_target(cause, secs, measured, limit)
        except MediaError as e:
            return e

        async def encode(_offer: Reencode) -> Video:
            return await self._encode(video, audio, secs, to, name, limit)

        return Reencode(cause, encode, secs)

    async def _encode(
        self, video: Format, audio: Format | None, secs: float, to: Target, name: str, limit: int
    ) -> Video:
        """Re-encodes video (with audio, when that's a separate track), secs long, to fit limit. A
        file that comes out over limit, or shorter than the video, is never returned: ffmpeg ends
        well either way when -fs stops it or a source ends early or stalls. Made from one file, the
        result ends where that file did, picture and sound alike, and its own length shows it. Made
        from two, it's as long as the longer of them, so its picture and its sound are each
        measured."""
        assert self.tools.ffmpeg
        path = self._temp_file()
        try:
            await self.run(self.tools.ffmpeg, *encode_args(video, audio, to, limit, path))
            size = os.path.getsize(path)
            if size > limit:
                raise TooBig(f"the video doesn't fit the upload limit: the re-encode came out at {size} bytes")
            parts: list[tuple[str, list[str]]] = [("", [*_DURATION, "-i", path])]
            if audio is not None:
                parts = [
                    ("its picture is ", [*_STREAM_DURATION, "v:0", *_STREAM_ENTRIES, "-i", path]),
                    ("its sound is ", [*_STREAM_DURATION, "a:0", *_STREAM_ENTRIES, "-i", path]),
                ]
            for what, args in parts:
                try:
                    got = await self._probe_seconds(*args)
                except MediaError as e:
                    raise MediaError(f"re-encode: read what came out: {e}") from None
                if got < secs - max(2.0, 0.02 * secs):
                    raise MediaError(f"the re-encode came out cut short: {what}{got:.1f} s of {secs:.1f}")
            with open(path, "rb") as f:
                data = f.read()
        finally:
            with contextlib.suppress(OSError):
                os.remove(path)
        fmt = format_name(video.id, audio.id) if audio else format_name(video.id)
        return Video(name, data, f"re-encoded {to.short}p {to.v} kbps", fmt)


# ffprobe's options to ask how many seconds an input lasts; its -i and the input come after.
_DURATION = ("-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0")
# ffprobe's options to ask how long one stream of a file lasts: the stream ("v:0" is its picture,
# "a:0" its sound) goes between the two.
_STREAM_DURATION = ("-v", "error", "-select_streams")
_STREAM_ENTRIES = ("-show_entries", "stream=duration", "-of", "csv=p=0")

# Bounds the fetch of the video command. A re-encode comes on top, with the budget the bot gives it.
VIDEO_FETCH_TIMEOUT = 120.0


async def check_video(fetcher: Fetcher, link: str, limit: int, out: TextIO) -> int:
    """What python -m ciabot video does once it has a fetcher: it fetches link's video, takes the
    offer of a re-encode when the fetch ends in one, as the bot does, and writes to out what it got,
    from which of yt-dlp's formats and how, or why it got nothing. It returns the exit code."""
    start = time.monotonic()
    try:
        try:
            async with asyncio.timeout(VIDEO_FETCH_TIMEOUT):
                video = await fetcher.fetch(link, limit)
        except Reencode as offer:
            print(f"re-encoding: {offer.cause}", file=out)
            async with asyncio.timeout(ENCODE_BUDGET):
                video = await offer.run()
    except (MediaError, TimeoutError) as e:
        print(f"no video after {time.monotonic() - start:.1f} s: {str(e) or 'timed out'}", file=out)
        return 1
    mib = len(video.data) / (1 << 20)
    print(
        f"ok: {video.name}, {mib:.2f} MiB, {video.how}, format {video.format}, {time.monotonic() - start:.1f} s",
        file=out,
    )
    return 0


def video_command(argv: list[str], out: TextIO = sys.stdout) -> int:
    """python -m ciabot video [--limit MiB] <link>: fetches one post's video the way an upload
    would, without Discord, and reports what it got and how it was made; the video isn't kept. For
    checking a host. A small --limit shows the ffmpeg paths working: a smaller rendition where the
    site has one and a re-encode where it doesn't."""
    parser = argparse.ArgumentParser(prog="python -m ciabot video", description=video_command.__doc__)
    parser.add_argument("--limit", type=int, default=20, help="upload limit in MiB, 1 to 100 (default: 20)")
    parser.add_argument("link")
    args = parser.parse_args(argv)
    if not 1 <= args.limit <= 100:
        parser.error("--limit must be 1 to 100")
    ytdlp = os.getenv("CIABOT_YTDLP", "").strip()
    if ytdlp.lower() == OFF:
        print("video uploads are off (CIABOT_YTDLP=off)", file=out)
        return 2
    try:
        tools = find_tools(ytdlp or None)
    except MediaError as e:
        print(e, file=out)
        return 2
    print(f"yt-dlp {tools.ytdlp}, ffmpeg {tools.ffmpeg or 'none'}, ffprobe {tools.ffprobe or 'none'}", file=out)
    limit = args.limit << 20
    return asyncio.run(check_video(Fetcher(tools, max_bytes=limit), args.link, limit, out))
