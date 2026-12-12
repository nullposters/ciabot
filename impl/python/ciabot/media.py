"""Fetching a post's video so the bot can upload it (spec/SPEC.md section 8.8). yt-dlp finds the
post's formats; the video is held in memory until it's posted and never kept.

The usual case needs no ffmpeg: Instagram's progressive MP4 already has its audio and is already
faststart, so it's streamed into memory as is. Only when that file is over the limit does the
fetcher pick a smaller DASH rendition that fits and stream-copy it with the audio track into one MP4
(no re-encode). ffmpeg can't write a faststart MP4 to a pipe, so that remux goes through a temp
file, deleted right away.

A Fetcher doesn't limit how many fetches run at once: the caller does, since a video's memory is
only freed once it's posted.
"""

from __future__ import annotations

import asyncio
import contextlib
import json
import os
import re
import shutil
import signal
import sys
import tempfile
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any
from urllib.parse import urljoin

import aiohttp

# The CIABOT_YTDLP value that switches uploads off.
OFF = "off"
# The default cap on a video's size, to bound memory (spec 8.8, step 3, allows a lower limit).
MAX_BYTES = 50 << 20
# Caps yt-dlp's JSON answer. A post's is tens of KiB; a carousel's, a few hundred.
MAX_INFO = 16 << 20
# How long a cancelled command gets to exit after SIGTERM before it's killed.
STOP_GRACE = 5.0
# Bounds one download, on top of the caller's own deadline.
DOWNLOAD_TIMEOUT = 120.0
MAX_REDIRECTS = 10


class MediaError(Exception):
    """The video couldn't be fetched. The message never holds the video's CDN address (it's
    signed); it may hold the post's link."""


class NoVideo(MediaError):
    """The post has no video (a photo, say)."""

    def __init__(self, message: str = "the post has no video") -> None:
        super().__init__(message)


class TooBig(MediaError):
    """No version of the video fits the upload limit."""


@dataclass(frozen=True)
class Video:
    # The file name to upload it as, like "DgtXpWsukeY.mp4".
    name: str
    data: bytes = field(repr=False)
    # How it was made, for logs: "progressive" or "dash <size> <kbps> + audio".
    how: str


@dataclass(frozen=True)
class Tools:
    """The external programs the fetcher uses. ffmpeg and ffprobe are optional: without them, a
    video whose progressive file is too big isn't uploaded."""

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


def last_line(text: str) -> str:
    """The last line of a tool's error output, short, with addresses taken out: ffmpeg's errors
    quote the signed CDN address."""
    line = text.strip().rsplit("\n", 1)[-1]
    return _URL.sub("<address>", line)[:300]


# Runs a command and returns its stdout. run_command in production; tests swap it.
Runner = Callable[..., Awaitable[bytes]]


async def run_command(name: str, *args: str) -> bytes:
    """Runs a command and returns its stdout, at most MAX_INFO bytes. Cancelled, it sends SIGTERM to
    the command's whole process group, then SIGKILL after STOP_GRACE: yt-dlp's standalone build
    is a launcher that runs Python as a child and cleans up what it unpacked only on SIGTERM."""
    proc = await asyncio.create_subprocess_exec(
        name,
        *args,
        stdin=asyncio.subprocess.DEVNULL,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
        start_new_session=True,
    )
    try:
        stdout, stderr, over = await _communicate(proc)
    except BaseException:
        await _stop(proc)
        raise
    tool = Path(name).name
    if proc.returncode != 0:
        raise MediaError(f"{tool}: exit status {proc.returncode}: {last_line(stderr.decode(errors='replace'))}")
    if over:
        raise MediaError(f"{tool}: more than {MAX_INFO} bytes of output")
    return stdout


async def _communicate(proc: asyncio.subprocess.Process) -> tuple[bytes, bytes, bool]:
    """Reads stdout (keeping the first MAX_INFO bytes) and stderr (the last 64 KiB) to the end."""
    assert proc.stdout and proc.stderr

    async def read_out() -> tuple[bytes, bool]:
        assert proc.stdout
        buf = bytearray()
        over = False
        while chunk := await proc.stdout.read(1 << 16):
            room = MAX_INFO - len(buf)
            if len(chunk) > room:
                over = True
                buf += chunk[: max(room, 0)]
            else:
                buf += chunk
        return bytes(buf), over

    async def read_err() -> bytes:
        assert proc.stderr
        buf = b""
        while chunk := await proc.stderr.read(1 << 16):
            buf = (buf + chunk)[-(1 << 16) :]
        return buf

    (out, over), err = await asyncio.gather(read_out(), read_err())
    await proc.wait()
    return out, err, over


async def _stop(proc: asyncio.subprocess.Process) -> None:
    """SIGTERM to the process group, then SIGKILL to what's left after STOP_GRACE."""
    if proc.returncode is None:
        with contextlib.suppress(ProcessLookupError, PermissionError):
            os.killpg(proc.pid, signal.SIGTERM)
        with contextlib.suppress(TimeoutError, asyncio.CancelledError):
            await asyncio.shield(asyncio.wait_for(proc.wait(), STOP_GRACE))
    with contextlib.suppress(ProcessLookupError, PermissionError):
        os.killpg(proc.pid, signal.SIGKILL)  # anything that ignored SIGTERM


@dataclass(frozen=True)
class Format:
    """One entry of yt-dlp's formats."""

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

    @classmethod
    def from_json(cls, raw: dict[str, Any]) -> Format:
        headers = raw.get("http_headers") or {}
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
        )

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
        return self.protocol in ("https", "http") and self.url.startswith(("https://", "http://"))


def _number(value: Any, kind: type) -> Any:
    return kind(value) if isinstance(value, int | float) and not isinstance(value, bool) else kind()


@dataclass(frozen=True)
class Info:
    id: str
    duration: float
    formats: list[Format]


def _has_video(formats: list[Format]) -> bool:
    return any(f.direct and f.has_video for f in formats)


def parse_info(data: bytes) -> Info:
    """yt-dlp's answer. A carousel comes back as a playlist: its first entry with a video is taken."""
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
            return Info(str(item.get("id") or ""), _number(item.get("duration"), float), formats)
    raise NoVideo()


def progressive(formats: list[Format]) -> list[Format]:
    """The single-file formats that hold the video with its audio, best first, at most 3.
    Instagram's come with no size information, best first, so equal ones keep yt-dlp's order."""
    found = [f for f in formats if f.direct and not f.id.startswith("dash-") and f.has_video and not f.video_only]
    found.sort(key=lambda f: (f.height, f.tbr), reverse=True)  # sort is stable
    return found[:3]


def dash(formats: list[Format]) -> tuple[list[Format], Format | None]:
    """The video-only formats by bitrate, best first, and the best audio-only track (or None)."""
    video = []
    audio = None
    for f in formats:
        if not f.direct or not f.known:
            continue
        if f.has_video and not f.has_audio:
            video.append(f)
        elif f.has_audio and not f.has_video and (audio is None or f.tbr > audio.tbr):
            audio = f
    video.sort(key=lambda f: f.tbr, reverse=True)
    return video, audio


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


def input_args(fmt: Format) -> list[str]:
    """ffmpeg's and ffprobe's options for one network input: https only, with yt-dlp's headers."""
    args = ["-protocol_whitelist", "https,tls,tcp"]
    if fmt.headers:
        args += ["-headers", "".join(f"{k}: {fmt.headers[k]}\r\n" for k in sorted(fmt.headers))]
    return [*args, "-i", fmt.url]


def redirect_allowed(start: str, to: str) -> bool:
    """A download that started on https can't be redirected off it."""
    return not start.startswith("https://") or to.startswith("https://")


def _without_url(e: BaseException) -> str:
    """An HTTP error without the request's address: the CDN's is signed."""
    if isinstance(e, aiohttp.ClientResponseError):
        return f"{e.status} {e.message}"
    if isinstance(e, TimeoutError):
        return "timed out"
    return _URL.sub("<address>", f"{type(e).__name__}: {e}")[:300]


class Fetcher:
    """Fetches videos with the given tools."""

    def __init__(
        self,
        tools: Tools,
        *,
        run: Runner = run_command,
        max_bytes: int = MAX_BYTES,
        temp_dir: str | None = None,
    ) -> None:
        self.tools = tools
        self.run = run
        self.max_bytes = max_bytes
        self.temp_dir = temp_dir

    async def version(self) -> str:
        """yt-dlp's version, to check at startup that it runs."""
        return (await self.run(self.tools.ytdlp, "--version")).decode().strip()

    async def fetch(self, url: str, limit: int) -> Video:
        """The video of the post at url, at most limit bytes (capped at max_bytes)."""
        if self.max_bytes > 0:
            limit = min(limit, self.max_bytes)
        info = await self._resolve(url)
        name = file_name(info.id)

        prog_err: MediaError | None = None
        prog = progressive(info.formats)
        for p in prog:
            try:
                return Video(name, await self.download(p, limit), "progressive")
            except TooBig as e:
                prog_err = e
            except MediaError as e:
                prog_err = e
                break  # a failed download won't go better with another copy of the same file

        video, audio = dash(info.formats)
        if not video:
            raise prog_err or NoVideo()
        if prog_err and not isinstance(prog_err, TooBig):
            raise prog_err
        if audio is None and prog:
            # The full file may have sound that no separate track carries: no silent copies.
            raise TooBig(f"{prog_err}, and there's no separate audio track for a smaller version")
        if not self.tools.ffmpeg or not self.tools.ffprobe:
            if prog_err:
                raise TooBig(f"{prog_err}, and there's no ffmpeg to make a smaller version")
            raise MediaError("the video and audio come apart, and there's no ffmpeg to join them")
        secs = info.duration
        if secs <= 0:
            try:
                secs = await self._duration(video[0])
            except MediaError as e:
                raise MediaError(f"read the duration: {e}") from None
        rung = pick_rung(video, audio, secs, limit)
        if rung is None:
            raise TooBig(f"the video doesn't fit the upload limit: {secs:.0f} s is too long for {limit >> 20} MiB")
        data = await self._remux(rung, audio, limit)
        how = f"dash {rung.width}x{rung.height} {rung.tbr:.0f} kbps" + (" + audio" if audio else "")
        return Video(name, data, how)

    async def _resolve(self, url: str) -> Info:
        """The post's formats. Only sites yt-dlp knows are read (no generic extractor), and a
        playlist (a profile link, say) stops at 20 entries, a carousel's most."""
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
            "default,-generic",
            "--",
            url,
        )
        return parse_info(out)

    async def download(self, fmt: Format, limit: int) -> bytes:
        """Streams a format into memory, refusing anything over limit. Redirects can't leave
        https once on it."""
        headers = {k: v for k, v in fmt.headers.items() if k.lower() not in ("accept-encoding", "host")}
        timeout = aiohttp.ClientTimeout(total=DOWNLOAD_TIMEOUT)
        try:
            async with aiohttp.ClientSession(timeout=timeout, trust_env=True) as session:
                url = fmt.url
                for _ in range(MAX_REDIRECTS + 1):
                    async with session.get(url, headers=headers, allow_redirects=False) as resp:
                        if resp.status in (301, 302, 303, 307, 308) and "Location" in resp.headers:
                            nxt = urljoin(url, resp.headers["Location"])
                            if not redirect_allowed(fmt.url, nxt):
                                raise MediaError("download: redirected off https")
                            url = nxt
                            continue
                        if resp.status != 200:
                            raise MediaError(f"download: {resp.status} {resp.reason}")
                        if resp.content_length is not None and resp.content_length > limit:
                            raise TooBig(f"the video doesn't fit the upload limit: {resp.content_length} bytes")
                        buf = bytearray()
                        async for chunk in resp.content.iter_chunked(1 << 16):
                            buf += chunk
                            if len(buf) > limit:
                                raise TooBig(f"the video doesn't fit the upload limit: over {limit} bytes")
                        return bytes(buf)
                raise MediaError("download: too many redirects")
        except (aiohttp.ClientError, TimeoutError, ValueError) as e:
            raise MediaError(f"download: {_without_url(e)}") from None

    async def _duration(self, fmt: Format) -> float:
        assert self.tools.ffprobe
        out = await self.run(
            self.tools.ffprobe, "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", *input_args(fmt)
        )
        text = out.decode(errors="replace").strip()
        try:
            secs = float(text)
        except ValueError:
            secs = 0.0
        if not secs > 0:
            raise MediaError(f"ffprobe gave {text!r}")
        return secs

    async def _remux(self, video: Format, audio: Format | None, limit: int) -> bytes:
        """Stream-copies a DASH video rendition and the audio track into one faststart MP4 of at
        most limit bytes. ffmpeg stops a little past limit (-fs) if the estimate was wrong, so the
        temp file stays bounded, and a file over limit is refused before it's read."""
        assert self.tools.ffmpeg
        fd, path = tempfile.mkstemp(prefix="ciabot-video-", suffix=".mp4", dir=self.temp_dir)
        os.close(fd)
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
