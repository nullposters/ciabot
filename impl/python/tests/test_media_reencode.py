"""The last resort: when no version of a video can be posted as it is, fetch offers to re-encode one
to fit, and the offer's run makes it (media.py), as the Go bot's reencode_test.go checks it."""

from __future__ import annotations

import asyncio
import io
import json
import os
from types import SimpleNamespace

import pytest

from ciabot import media
from ciabot.media import (
    MAX_ENCODE_SECS,
    MAX_ENCODE_SOURCE,
    Fetcher,
    Format,
    MediaError,
    NoH264,
    NoVideo,
    Reencode,
    Target,
    TooBig,
    Tools,
    Video,
    check_video,
    encode_plan,
    encode_source,
    encode_target,
    input_args,
    video_command,
)
from ciabot.media_sites import Site, site_for
from tests.conftest import run
from tests.media_fakes import FakeTools, Server, fetcher, memory_sources, mp4, serving, sound
from tests.test_media import cause_of, dash_files, dash_only, info_json
from tests.test_media_formats import (
    FACEBOOK_REEL,
    FIXTURE_CDN,
    FIXTURE_COOKIE_HEADER,
    FIXTURE_COOKIES,
    TIKTOK_VIDEO,
    file,
    fixture,
    fixture_files,
    fixture_formats,
    no_tools,
)

MIB = 1 << 20


@pytest.fixture(autouse=True)
def sources(monkeypatch) -> list[str]:
    """Every source a job streams is an H.264 MP4 with its header first, a sound track's an MP4 of
    sound, and no server is asked; the addresses asked for come back."""
    return memory_sources(monkeypatch, lambda url: sound() if "audio" in url or "snd" in url else mp4("avc1", 4000))


# An upload limit that tiktok_single_h264's one H.264 file (14,688,135 bytes) is over.
TIKTOK_LIMIT = 8 * MIB


def probing(source: str, made: str):
    """An ffprobe that answers source for a source, which comes on stdin or from a file the bot put
    it in, and made for what a re-encode made."""
    return lambda args: source if args[-1] == "pipe:0" or "ciabot-source-" in args[-1] else made


def fetch_error(tools: FakeTools, tmp_path, link: str, limit: int, ffmpeg=True, **kw) -> MediaError:
    """What fetching link ends in, with no server: yt-dlp gives every size, so nothing's asked."""

    async def go():
        with pytest.raises(MediaError) as e:
            await fetcher(tools, tmp_path, ffmpeg=ffmpeg, **kw).fetch(link, limit)
        return e.value

    return run(go())


def offer_of(err: MediaError) -> Reencode:
    assert isinstance(err, Reencode), f"{err!r}: want an offer to re-encode"
    return err


def no_offer(err: MediaError) -> None:
    assert not isinstance(err, Reencode), f"{err!r}: want no offer"


def tiktok_offer(tools: FakeTools, tmp_path) -> Reencode:
    """The offer for tiktok_single_h264 at TIKTOK_LIMIT. The video is 111 s by yt-dlp's word; a
    re-encode is planned for 112 s, so 360p at 515 kbit/s."""
    tools.info = fixture("tiktok_single_h264")
    return offer_of(fetch_error(tools, tmp_path, TIKTOK_VIDEO, TIKTOK_LIMIT))


def run_offer(offer: Reencode) -> Video | MediaError:
    async def go():
        try:
            return await offer.run()
        except MediaError as e:
            return e

    return run(go())


def temp_files(tmp_path) -> list[str]:
    return os.listdir(tmp_path)


@pytest.mark.parametrize(
    "secs, limit, want",
    [
        (180, 20 * MIB, Target(810, 96, 854, 480)),
        (272, 20 * MIB, Target(501, 96, 854, 480)),
        (273, 20 * MIB, Target(530, 64, 640, 360)),  # 480p would get under 500 kbit/s
        (442, 20 * MIB, Target(300, 64, 640, 360)),
        (443, 20 * MIB, None),  # 360p would get under 300
        (10, 20 * MIB, Target(2500, 96, 854, 480)),  # more room than 480p has use for
        (270, 20 * MIB, Target(506, 96, 854, 480)),  # the longest video that's tried
        (270, 50 * MIB, Target(1419, 96, 854, 480)),  # at a boosted server's limit
        (112, 8 * MIB, Target(515, 64, 640, 360)),
        (121, 8 * MIB, Target(472, 64, 640, 360)),
        (121, 10 * MIB, Target(576, 96, 854, 480)),
        (0.5, 100_000, Target(1465, 96, 854, 480)),
        (60, 60_000, None),  # less than the MP4's own tables
        (0, 20 * MIB, None),
        (-5, 20 * MIB, None),
        (10, 768_756, Target(500, 96, 854, 480)),  # 480p at exactly 500 kbit/s
        (10, 768_755, Target(531, 64, 640, 360)),
        (100, 20_978_368, Target(1542, 96, 854, 480)),  # 1100 bytes a second for the tables, not 1101
        (100, 20_978_367, Target(1541, 96, 854, 480)),
    ],
)
def test_encode_plan(secs, limit, want):
    got = encode_plan(secs, limit)
    assert got == want
    if got:  # what's planned fits: the bitrates over the video's length, and the tables
        assert (got.v + got.a) * 125 * secs + 1100 * secs <= limit


def test_encode_target():
    cause = TooBig(size=14688135)
    # A length yt-dlp gave is planned a second longer; one ffprobe measured, as it is.
    assert encode_target(cause, 111, False, 8 * MIB) == Target(515, 64, 640, 360)
    assert encode_target(cause, 111, True, 8 * MIB) == Target(521, 64, 640, 360)
    # The cap is on the video's own length, not the padded one, and a refusal still is its cause.
    encode_target(cause, MAX_ENCODE_SECS, False, 50 * MIB)
    with pytest.raises(TooBig, match="14688135 bytes, and it's too long to re-encode$"):
        encode_target(cause, MAX_ENCODE_SECS + 0.1, True, 50 * MIB)
    with pytest.raises(NoH264, match="unwatchable"):
        encode_target(NoH264(), 200, True, 5 * MIB)
    assert str(cause) == "the video doesn't fit the upload limit: 14688135 bytes"  # unchanged


def whole(id_, vcodec, height=0, tbr=0.0, **kw):
    return Format(
        id=id_,
        url="https://cdn.test/" + id_,
        protocol="https",
        vcodec=vcodec or None,
        acodec="aac",
        width=height * 9 // 16,
        height=height,
        tbr=tbr,
        **kw,
    )


def rung(id_, vcodec, height=0, tbr=0.0, **kw):
    f = whole(id_, vcodec, height, tbr, **kw)
    return Format(**{**f.__dict__, "acodec": "none"})


def changed(f: Format, **kw) -> Format:
    return Format(**{**f.__dict__, **kw})


SOUND = Format(id="a", url="https://cdn.test/a", protocol="https", vcodec="none", acodec="mp4a.40.2", tbr=128)
MUSIC = Format(id="a2", url="https://cdn.test/a2", protocol="https", vcodec="none", acodec="mp3", tbr=64)
NO_PAIRING = Site("default,-generic", no_pairing=True)


@pytest.mark.parametrize(
    "fs, site, sizes, secs, want",
    [
        (
            [whole("hevc", "h265", 1080, 900), whole("lo", "h264", 540, 600), whole("hi", "avc1.64001f", 720, 1000)],
            None,
            None,
            0,
            "hi",
        ),
        ([whole("hevc", "hev1", 1080, 900), whole("0", "")], None, None, 0, "0"),
        ([whole("hevc", "H.265", 1080, 900), whole("site", "H.264", 540, 600)], None, None, 0, "site"),
        ([whole("hevc", "hev1", 1080, 900), changed(whole("empty", ""), vcodec="")], None, None, 0, "empty"),
        ([whole("hevc", "hev1", 1080, 900), changed(whole("who", ""), vcodec="unknown")], None, None, 0, "who"),
        ([whole("vp9", "vp09.00.31.08", 720, 800), whole("av1", "av01.0.08M.08", 1080, 900)], None, None, 0, "av1"),
        ([whole("sd", "", quality=-3), whole("hd", "", quality=-2)], None, None, 0, "hd"),
        ([whole("download", "h264", note="watermarked"), whole("hevc", "h265", 720, 500)], None, None, 0, "hevc"),
        ([whole("download", "h264", note="Watermarked")], None, None, 0, ""),
        (
            [whole("big", "h264", 720, filesize=MAX_ENCODE_SOURCE + 1), whole("hevc", "h265", 540)],
            None,
            None,
            0,
            "hevc",
        ),
        ([whole("big", "h264", 720, filesize=MAX_ENCODE_SOURCE)], None, None, 0, "big"),
        ([whole("hd", ""), whole("sd", "")], None, {"hd": MAX_ENCODE_SOURCE + 1, "sd": 9 * MIB}, 0, "sd"),
        ([whole("v", "h264", 720, filesize=9 * MIB)], None, {"v": MAX_ENCODE_SOURCE + 1}, 0, "v"),
        ([whole("fat", "h264", 1080, 10000), whole("thin", "h265", 720, 800)], None, None, 200, "thin"),
        ([whole("fat", "h264", 1080, 10000), whole("thin", "h265", 720, 800)], None, None, 100, "fat"),
        ([whole("fat", "h264", 1080, 10000)], None, {"fat": 9 * MIB}, 200, "fat"),
        ([whole("fat", "h264", 1080, 10000)], None, None, 0, "fat"),
        ([whole("0", "")], None, None, 200, "0"),
        (
            [changed(whole("4k", "h264"), width=2160, height=3840), whole("hevc", "h265", 720, 500)],
            None,
            None,
            0,
            "hevc",
        ),
        ([changed(whole("4k", "h264"), width=3840, height=2160)], None, None, 0, ""),
        ([changed(whole("wide", "h264"), width=2560, height=1440)], None, None, 0, ""),
        ([changed(whole("tall", "h264"), width=1440, height=2560)], None, None, 0, ""),
        ([changed(whole("full", "h264"), width=1080, height=1920)], None, None, 0, "full"),
        ([changed(whole("wide", "h264"), width=1920, height=1080)], None, None, 0, "wide"),
        # By its bitrate: 12,570 kbit/s over 100 s is 157,125,000 bytes, just under the cap; 12,590 is
        # over it. A length under a second counts as it is.
        ([whole("v", "h264", 720, 12_570)], None, None, 100, "v"),
        ([whole("v", "h264", 720, 12_590)], None, None, 100, ""),
        ([whole("v", "h264", 720, 2_000_000)], None, None, 0.5, "v"),
        ([whole("v", "h264", 720, 2_600_000)], None, None, 0.5, ""),
        (
            [
                rung("vp9", "vp09.00.31.08", 720, 800),
                rung("av1", "av01.0.08M.08", 1080, 900),
                rung("avc", "avc1.4d401e", 360, 300),
                MUSIC,
                SOUND,
            ],
            None,
            None,
            0,
            "avc+a",
        ),
        (
            [rung("vp9", "vp09.00.31.08", 720, 800), rung("av1", "av01.0.08M.08", 1080, 900), SOUND],
            None,
            None,
            0,
            "av1+a",
        ),
        ([rung("vp9", "vp09.00.31.08", 720, 800)], None, None, 0, "vp9"),
        (
            [
                changed(rung("4k", "av01.0.12M.08", tbr=4500), width=2160, height=3840),
                rung("big", "vp09", 1080, 3000, filesize=MAX_ENCODE_SOURCE + 1),
                rung("ok", "vp09", 720, 800),
                SOUND,
            ],
            None,
            None,
            0,
            "ok+a",
        ),
        (
            [whole("big", "h264", 720, filesize=MAX_ENCODE_SOURCE + 1), rung("vp9", "vp09.00.31.08", 720, 800), SOUND],
            None,
            None,
            0,
            "",
        ),
        ([rung("hevc", "h265", 720, 400), SOUND], NO_PAIRING, None, 0, ""),
        ([whole("v", "h264", 720, 1000), rung("hevc", "h265", 720, 400), SOUND], NO_PAIRING, None, 0, "v"),
        ([SOUND], None, None, 0, ""),
        ([], None, None, 0, ""),
    ],
)
def test_encode_source(fs, site, sizes, secs, want):
    got = encode_source(fs, site or Site("Instagram"), sizes or {}, secs)
    if not want:
        assert got is None
        return
    assert got is not None
    video, audio = got
    assert video.id + (f"+{audio.id}" if audio else "") == want


@pytest.mark.parametrize(
    "name, want",
    [
        ("tiktok_single_h264", "h264_720p_1055599-0"),
        ("tiktok_long", "h264_720p_995528-0"),
        ("tiktok_hevc_first", "h264_540p_1143283-0"),
    ],
)
def test_encode_source_tiktok(name, want):
    # The H.264 file, never the watermarked copy, the HEVC files or the music.
    got = encode_source(fixture_formats(name), site_for("www.tiktok.com"), {}, 100)
    assert got is not None and got[0].id == want and got[1] is None


def test_reencode_args(tmp_path, sources):
    tools = FakeTools(secs="111.0\n", remuxed=b"re-encoded")
    v = run_offer(tiktok_offer(tools, tmp_path))
    assert isinstance(v, Video), v
    [ff] = tools.ran("ffmpeg")
    want = [
        "ffmpeg",
        *("-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-threads", "1"),
        *input_args("pipe", "pipe:0"),
        *("-map", "0:v:0", "-map", "0:a:0?"),
        "-vf",
        "scale=w='min(iw,if(gte(iw,ih),640,360))':h='min(ih,if(gte(iw,ih),360,640))'"
        ":force_original_aspect_ratio=decrease:force_divisible_by=2:flags=bicubic,setsar=1,format=yuv420p",
        *("-filter_threads", "1", "-fpsmax", "30"),
        *("-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-threads", "1"),
        *("-b:v", "515k", "-maxrate", "515k", "-bufsize", "1030k"),
        *("-c:a", "aac", "-b:a", "64k", "-ac", "2", "-map_metadata", "-1", "-sn", "-dn"),
        *("-movflags", "+faststart", "-fs", "8388608", "-f", "mp4"),
    ]
    assert ff[:-1] == want
    out = ff[-1]
    assert os.path.dirname(out) == str(tmp_path) and os.path.basename(out).startswith("ciabot-video-")
    assert out.endswith(".mp4")
    # The bot asked for the source, and ffmpeg got its bytes as they came.
    assert sources == [FIXTURE_CDN + "/h264_720p_1055599-0.mp4"] and tools.fed == [mp4("avc1", 4000)]
    # What came out is measured as a file, without any of the options an input gets.
    assert tools.ran("ffprobe") == [
        ["ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", "-i", out]
    ]
    assert temp_files(tmp_path) == []


def test_reencode_args_for_a_rendition_without_sound():
    video = rung("v", "vp09", 720, 800)
    inputs = media.Inputs(video=input_args("pipe", "pipe:0"))
    args = media.encode_args(inputs, video, Target(500, 96, 854, 480), MIB, "out.mp4")
    i = args.index("-vf")
    assert args[:i] == [
        *("-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-threads", "1"),
        *input_args("pipe", "pipe:0"),
        *("-map", "0:v:0"),
    ]


@pytest.mark.parametrize(
    "size, ok",
    [(TIKTOK_LIMIT + 1, False), (TIKTOK_LIMIT + 98_235, False), (TIKTOK_LIMIT, True)],
    ids=["a byte over", "what -fs leaves", "the limit"],
)
def test_reencode_refuses_over_limit(tmp_path, size, ok):
    tools = FakeTools(secs="111.0\n", remuxed=bytes(size))
    v = run_offer(tiktok_offer(tools, tmp_path))
    if ok:
        assert isinstance(v, Video) and len(v.data) == size
        return
    assert isinstance(v, TooBig) and f"the re-encode came out at {size} bytes" in str(v)
    assert tools.ran("ffprobe") == []  # no need to measure a file that's over anyway
    assert temp_files(tmp_path) == []


@pytest.mark.parametrize(
    "made, ok",
    [
        ("111.03\n", True),
        ("112.4\n", True),  # yt-dlp's whole seconds, rounded down
        ("108.9\n", True),  # 2%: up to 2.22 s short
        ("108.6\n", False),
        ("64.2\n", False),
        ("0.04\n", False),
        ("N/A\n", False),
        ("", False),
    ],
)
def test_reencode_refuses_cut_short(tmp_path, made, ok):
    # ffmpeg ends well when its source ends early, with a video that stops there.
    tools = FakeTools(remuxed=b"re-encoded", probe=probing("unused", made))
    v = run_offer(tiktok_offer(tools, tmp_path))
    if ok:
        assert isinstance(v, Video) and v.data == b"re-encoded"
    else:
        assert isinstance(v, MediaError) and not isinstance(v, TooBig)
    if made == "64.2\n":
        assert str(v) == "the re-encode came out cut short: 64.2 s of 111.0"
    assert temp_files(tmp_path) == []


@pytest.mark.parametrize("made, ok", [("8.0", True), ("7.9", False)])
def test_reencode_short_video_may_be_two_seconds_short(tmp_path, made, ok):
    info = json.dumps(
        {
            "id": "x",
            "duration": 10,
            "formats": [
                {
                    "format_id": "v",
                    "url": "https://cdn.test/v.mp4",
                    "protocol": "https",
                    "vcodec": "h264",
                    "acodec": "aac",
                    "filesize": 3_000_000,
                }
            ],
        }
    )
    tools = FakeTools(info, remuxed=b"re-encoded", probe=probing("unused", made))
    v = run_offer(offer_of(fetch_error(tools, tmp_path, "https://www.instagram.com/reel/AbC_1-x/", MIB)))
    assert isinstance(v, Video) is ok


def test_reencode_removes_temp_file_when_ffmpeg_fails(tmp_path):
    tools = FakeTools(secs="111.0\n", ff_error=MediaError("ffmpeg: exit status 1: boom"))
    v = run_offer(tiktok_offer(tools, tmp_path))
    assert isinstance(v, MediaError) and "boom" in str(v)
    assert temp_files(tmp_path) == []


def test_reencode_failing_after_removing_its_file(tmp_path):
    # Removing a file that's gone already doesn't hide why ffmpeg failed.
    def ffmpeg(args):
        os.remove(args[-1])
        raise MediaError("ffmpeg: exit status 1: boom")

    v = run_offer(tiktok_offer(FakeTools(secs="111.0\n", ffmpeg_fn=ffmpeg), tmp_path))
    assert type(v) is MediaError and str(v) == "ffmpeg: exit status 1: boom"


def test_reencode_removes_temp_file_when_cancelled(tmp_path):
    started = asyncio.Event()

    async def hang(tool, *args):
        if tool.path == "ffmpeg":
            started.set()
            await asyncio.sleep(60)
        return b""

    tools = FakeTools(fixture("tiktok_single_h264"))
    f = Fetcher(Tools("yt-dlp", "ffmpeg", "ffprobe"), run=tools.run, temp_dir=str(tmp_path))

    async def go():
        with pytest.raises(Reencode) as e:
            await f.fetch(TIKTOK_VIDEO, TIKTOK_LIMIT)
        f.run = hang
        task = asyncio.create_task(e.value.run())
        await started.wait()
        assert len(temp_files(tmp_path)) == 1
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task

    run(go())
    assert temp_files(tmp_path) == []


STREAMS_INFO = json.dumps(
    {
        "id": "x",
        "duration": 30,
        "formats": [
            {
                "format_id": "hi",
                "url": "https://cdn.test/hi.mp4",
                "protocol": "https",
                "vcodec": "vp09.00.31.08",
                "acodec": "none",
                "tbr": 900,
            },
            {
                "format_id": "snd",
                "url": "https://cdn.test/snd.mp4",
                "protocol": "https",
                "vcodec": "none",
                "acodec": "mp4a.40.2",
                "tbr": 128,
            },
        ],
    }
)


@pytest.mark.parametrize(
    "picture, sound, want",
    [
        ("30.000000\n", "29.98\n", ""),
        ("28.0\n", "28.4\n", ""),
        ("7.066667\n", "30.0\n", "the re-encode came out cut short: its picture is 7.1 s of 30.0"),
        ("27.9\n", "30.0\n", "the re-encode came out cut short: its picture is 27.9 s of 30.0"),
        ("30.0\n", "9.78\n", "the re-encode came out cut short: its sound is 9.8 s of 30.0"),
        ("N/A\n", "30.0\n", "read what came out"),
        ("30.0\n", "\n", "read what came out"),
    ],
)
def test_reencode_measures_picture_and_sound(tmp_path, picture, sound, want):
    # Made from a rendition and an audio track, the video is as long as the longer of the two: the
    # picture and the sound are each measured.
    def probe(args):
        if "-select_streams" not in args:
            return "30.0\n"
        return {"v:0": picture, "a:0": sound}[args[args.index("-select_streams") + 1]]

    tools = FakeTools(STREAMS_INFO, remuxed=b"re-encoded", probe=probe)
    v = run_offer(offer_of(fetch_error(tools, tmp_path, "https://www.instagram.com/reel/AbC_1-x/", 20 * MIB)))
    if want:
        assert isinstance(v, MediaError) and want in str(v) and not isinstance(v, TooBig)
    else:
        assert isinstance(v, Video) and v.data == b"re-encoded" and v.format == "hi+snd"
    out = tools.ran("ffmpeg")[0][-1]

    def stream(which):
        return [
            "ffprobe",
            "-v",
            "error",
            "-select_streams",
            which,
            "-show_entries",
            "stream=duration",
            "-of",
            "csv=p=0",
            "-i",
            out,
        ]

    probes = tools.ran("ffprobe")
    assert probes[0] == stream("v:0") and probes[1:] in ([], [stream("a:0")])
    if not want:
        assert len(probes) == 2
    assert temp_files(tmp_path) == []


def test_offer_after_the_remux_came_out_too_big(tmp_path):
    # Instagram's shape. ffprobe measured the 10 s for the smaller version, so the re-encode is
    # planned for 10 s as they are: 1465 kbit/s into 2,000,000 bytes.
    limit = 2_000_000
    made = []

    def ffmpeg(args):
        made.append(args)
        out = bytes(limit + 1) if len(made) == 1 else b"re-encoded"  # the remux, then the re-encode
        with open(args[-1], "wb") as f:
            f.write(out)

    async def go():
        async with serving(Server(dash_files(mp4("avc1", limit + 1)))) as srv:
            tools = FakeTools(info_json(srv.url), secs="10.0\n", ffmpeg_fn=ffmpeg)
            with pytest.raises(Reencode) as e:
                await fetcher(tools, tmp_path).fetch("https://www.instagram.com/reel/AbC_1-x/", limit)
            ran_before = len(tools.commands)
            return srv, tools, e.value, ran_before, await e.value.run()

    srv, tools, offer, ran_before, v = run(go())
    assert isinstance(offer.cause, TooBig)
    assert str(offer).endswith("the remux came out at 2000001 bytes (a re-encode may fit)")
    assert offer.secs == 10 and ran_before == 3  # yt-dlp, ffprobe and the remux
    assert (v.data, v.name, v.how, v.format) == (b"re-encoded", "AbC_1-x.mp4", "re-encoded 480p 1465 kbps", "0")
    args = " ".join(made[1])
    for want in (
        "-threads 1 -protocol_whitelist pipe -f mov -i pipe:0 -map 0:v:0 -map 0:a:0? ",
        " -b:v 1465k -maxrate 1465k -bufsize 2930k ",
        " -b:a 96k ",
        " -fs 2000000 ",
        "),854,480))'",
    ):
        assert want in args
    assert args.count(" -i ") == 1
    # The whole file, too big to post, is what the re-encode reads: the bot asks for it again.
    assert srv.paths[-1] == "/prog.mp4" and tools.fed[-1] == mp4("avc1", limit + 1)
    assert temp_files(tmp_path) == []


def test_offer_after_the_remux_plans_for_yt_dlp_s_length(tmp_path):
    # As above, with the 10 s from yt-dlp: they may be whole seconds, so 11 are planned for.
    limit = 2_000_000

    def ffmpeg(args):
        with open(args[-1], "wb") as f:
            f.write(bytes(limit + 1) if "copy" in args else b"re-encoded")

    tools = FakeTools(dash_only("https://cdn.test", duration=10), secs="10.0\n", ffmpeg_fn=ffmpeg)
    offer = offer_of(fetch_error(tools, tmp_path, "https://www.instagram.com/reel/AbC_1-x/", limit))
    assert offer.secs == 10 and tools.ran("ffprobe") == []
    v = run_offer(offer)
    assert isinstance(v, Video) and v.how == "re-encoded 480p 1322 kbps"


@pytest.mark.parametrize("duration, probe", [(None, "0.5\n"), (0.5, "unused")])
def test_offer_for_a_video_under_a_second(tmp_path, duration, probe):
    # The length the smaller version needed, measured or yt-dlp's, is the offer's: it isn't asked
    # for again.
    limit = 2_000_000

    def ffmpeg(args):
        with open(args[-1], "wb") as f:
            f.write(bytes(limit + 1) if "copy" in args else b"re-encoded")

    extra = {} if duration is None else {"duration": duration}
    tools = FakeTools(dash_only("https://cdn.test", **extra), ffmpeg_fn=ffmpeg, probe=probing(probe, "0.5\n"))
    offer = offer_of(fetch_error(tools, tmp_path, "https://www.instagram.com/reel/AbC_1-x/", limit))
    assert offer.secs == 0.5 and len(tools.ran("ffprobe")) == (duration is None)
    v = run_offer(offer)
    assert isinstance(v, Video) and v.how == "re-encoded 480p 2500 kbps" and v.name == "AbC_1-x.mp4"


def test_offer_for_tiktok(tmp_path):
    tools = FakeTools(secs="111.4\n", remuxed=b"re-encoded")
    offer = tiktok_offer(tools, tmp_path)
    assert isinstance(offer.cause, TooBig)
    assert str(offer) == "the video doesn't fit the upload limit: 14688135 bytes (a re-encode may fit)"
    assert offer.secs == 111
    no_tools(tools)  # yt-dlp gave the length, and nothing is made before run
    v = run_offer(offer)
    # yt-dlp's seconds are whole, so 112 are planned for: 515 kbit/s where 111 would get 521.
    assert isinstance(v, Video)
    assert (v.data, v.name, v.how, v.format) == (
        b"re-encoded",
        "7000000000000000003.mp4",
        "re-encoded 360p 515 kbps",
        "h264_720p_1055599-0",
    )
    [ff] = tools.ran("ffmpeg")
    assert " ".join(ff).count(" -i pipe:0 ") == 1 and "-cookies" not in ff


def test_offer_when_nobody_said_how_long(tmp_path):
    # No smaller version needed the length and yt-dlp gave none: run asks ffprobe first, and plans
    # for what it measured as it is: 20 s, so 681 kbit/s.
    limit = 2_000_000

    def fetch(srv_url: str, source: str, cookies: bool = False):
        answer = json.loads(info_json(srv_url, with_audio=False))
        if cookies:
            for f in answer["formats"]:
                f["cookies"] = FIXTURE_COOKIES
        tools = FakeTools(json.dumps(answer), remuxed=b"re-encoded", probe=probing(source, "20.02\n"))
        err = fetch_error(tools, tmp_path, "https://www.instagram.com/reel/AbC_1-x/", limit)
        assert isinstance(cause_of(err), TooBig) and "no separate audio track" in str(err)
        no_tools(tools)
        return tools, offer_of(err)

    async def serve():
        srv = Server({"/prog.mp4": mp4("avc1", limit + 1)})
        async with serving(srv):
            results = []
            for source, cookies in (("20.0\n", False), ("20.0\n", True)):
                tools, offer = await asyncio.to_thread(fetch, srv.url, source, cookies)
                v = await offer.run()
                results.append((tools, offer, v))
            refusals = []
            for source in (str(MAX_ENCODE_SECS + 1), "100.0\n", "N/A\n"):
                tools, offer = await asyncio.to_thread(fetch, srv.url, source)
                try:
                    await offer.run()
                except MediaError as e:
                    refusals.append((tools, str(e)))
            return srv, results, refusals

    srv, results, refusals = run(serve())
    asked = [
        "ffprobe",
        "-v",
        "error",
        "-show_entries",
        "format=duration",
        "-of",
        "csv=p=0",
        *input_args("pipe", "pipe:0"),
    ]
    (tools, offer, v), (cookie_tools, _, _) = results
    assert v.how == "re-encoded 480p 681 kbps" and v.format == "0" and offer.secs == 20
    probes = tools.ran("ffprobe")
    assert len(probes) == 2 and probes[0] == asked and tools.fed[0] == mp4("avc1", limit + 1)
    # The cookies go with the bot's requests for the file, and never to ffprobe.
    assert cookie_tools.ran("ffprobe")[0] == asked
    # Each round asks for both whole files, then the source to measure it and to re-encode it.
    assert [h.get("Cookie") for h in srv.headers[:8]] == [None] * 4 + [FIXTURE_COOKIE_HEADER] * 4
    # What it measures can still rule the re-encode out, or be unreadable.
    assert len(refusals) == 3
    for (tools, text), want in zip(
        refusals, ("too long to re-encode", "unwatchable", "read the duration"), strict=True
    ):
        assert want in text and tools.ran("ffmpeg") == []


def test_offer_for_another_codec(tmp_path):
    # One whole file, HEVC by yt-dlp's word: never posted as it is, and no request for it.
    info = json.dumps(
        {
            "id": "x",
            "duration": 30,
            "formats": [
                {
                    "format_id": "hevc",
                    "url": "https://cdn.test/hevc.mp4",
                    "protocol": "https",
                    "vcodec": "hev1.1.6.L93.B0",
                    "acodec": "mp4a.40.2",
                    "width": 1080,
                    "height": 1920,
                    "tbr": 900,
                }
            ],
        }
    )
    tools = FakeTools(info, secs="30.0\n", remuxed=b"re-encoded")
    err = fetch_error(tools, tmp_path, "https://www.instagram.com/reel/AbC_1-x/", 20 * MIB)
    assert isinstance(cause_of(err), NoH264)
    v = run_offer(offer_of(err))
    assert isinstance(v, Video) and v.how == "re-encoded 480p 2500 kbps" and v.format == "hevc"


def test_offer_for_renditions_in_another_codec(tmp_path, sources):
    # No whole file, and no H.264 rendition to copy: the best rendition is re-encoded with the
    # audio track as its sound.
    tools = FakeTools(STREAMS_INFO, secs="30.0\n", remuxed=b"re-encoded")
    err = fetch_error(tools, tmp_path, "https://www.instagram.com/reel/AbC_1-x/", 20 * MIB)
    assert isinstance(cause_of(err), NoH264)
    v = run_offer(offer_of(err))
    assert isinstance(v, Video) and v.format == "hi+snd"
    args = tools.ran("ffmpeg")[0]
    audio = args[args.index("file") + 4]
    assert " ".join(args).endswith(
        f" -threads 1 -protocol_whitelist pipe -f mov -i pipe:0 -threads 1 -protocol_whitelist file -f mov -i {audio}"
        f" -map 0:v:0 -map 1:a:0 -vf {args[args.index('-vf') + 1]}" + " ".join(["", *args[args.index("-vf") + 2 :]])
    )
    assert sources == ["https://cdn.test/snd.mp4", "https://cdn.test/hi.mp4"]
    # A TikTok link never gets that pairing: its audio track is the post's music.
    err = fetch_error(FakeTools(STREAMS_INFO), tmp_path, TIKTOK_VIDEO, 20 * MIB)
    no_offer(err)
    assert isinstance(err, NoH264)


def test_offer_for_renditions_when_nobody_said_how_long(tmp_path, sources):
    # ffprobe measures the rendition when run starts; the audio track still goes with it.
    info = json.loads(STREAMS_INFO)
    del info["duration"]
    tools = FakeTools(json.dumps(info), secs="30.0\n", remuxed=b"re-encoded")
    offer = offer_of(fetch_error(tools, tmp_path, "https://www.instagram.com/reel/AbC_1-x/", 20 * MIB))
    assert offer.secs == 0 and tools.ran("ffprobe") == []
    v = run_offer(offer)
    assert v == Video("x.mp4", b"re-encoded", "re-encoded 480p 2500 kbps", "hi+snd") and offer.secs == 30
    [ff] = tools.ran("ffmpeg")
    assert ff[ff.index("-vf") - 4 : ff.index("-vf")] == ["-map", "0:v:0", "-map", "1:a:0"]
    # The rendition was measured first, and read again with the audio track.
    assert sources == ["https://cdn.test/hi.mp4", "https://cdn.test/snd.mp4", "https://cdn.test/hi.mp4"]


def test_offer_for_a_file_whose_header_says_another_codec(tmp_path):
    # Both of Facebook's whole files are in other codecs: each was downloaded to find out. The
    # re-encode reads hd again: the bot asks for it, and ffmpeg gets its bytes.
    async def go():
        files = {**fixture_files("facebook_no_dash"), "/hd.mp4": file("vp09", "hd"), "/sd.mp4": file("av01", "sd")}
        async with serving(Server(files)) as srv:
            tools = FakeTools(fixture("facebook_no_dash", srv.url), secs="5.9\n", remuxed=b"re-encoded")
            with pytest.raises(Reencode) as e:
                await fetcher(tools, tmp_path).fetch(FACEBOOK_REEL, 20 * MIB)
            return srv, tools, e.value, await e.value.run()

    srv, tools, offer, v = run(go())
    assert isinstance(offer.cause, NoH264)
    assert v.format == "hd" and v.name == "7000000000000000008.mp4"
    assert tools.ran("ffmpeg") and srv.paths[-1] == "/hd.mp4" and tools.fed == [file("vp09", "hd")]


def one_file(secs: float, size: int, height: int = 1280) -> str:
    """One H.264 file that yt-dlp says is size bytes, of a video secs long."""
    f = {
        "format_id": "v",
        "url": "https://cdn.test/v.mp4",
        "protocol": "https",
        "vcodec": "h264",
        "acodec": "aac",
        "width": 720,
        "height": height,
        "filesize": size,
    }
    return json.dumps({"id": "x", "duration": secs, "formats": [f]})


def past_caps(tmp_path, info: str, limit: int, ffmpeg: bool = True) -> MediaError:
    return fetch_error(
        FakeTools(info), tmp_path, "https://www.instagram.com/reel/AbC_1-x/", limit, ffmpeg=ffmpeg, max_bytes=100 * MIB
    )


def test_no_offer_past_caps(tmp_path):
    # TikTok's 367 s.
    tools = FakeTools(fixture("tiktok_long"))
    err = fetch_error(tools, tmp_path, TIKTOK_VIDEO, 20 * MIB)
    no_offer(err)
    assert str(err) == "the video doesn't fit the upload limit: 45773140 bytes, and it's too long to re-encode"
    no_tools(tools)
    # The longest video that's tried, whatever the limit.
    assert offer_of(past_caps(tmp_path, one_file(MAX_ENCODE_SECS, 60 * MIB), 50 * MIB)).secs == MAX_ENCODE_SECS
    err = past_caps(tmp_path, one_file(MAX_ENCODE_SECS + 0.5, 60 * MIB), 50 * MIB)
    no_offer(err)
    assert isinstance(err, TooBig) and "too long to re-encode" in str(err)
    # A source known to be over the size cap.
    offer_of(past_caps(tmp_path, one_file(60, MAX_ENCODE_SOURCE), 20 * MIB))
    err = past_caps(tmp_path, one_file(60, MAX_ENCODE_SOURCE + 1), 20 * MIB)
    no_offer(err)
    assert str(err) == f"the video doesn't fit the upload limit: {MAX_ENCODE_SOURCE + 1} bytes"
    # A picture over the longest side.
    no_offer(past_caps(tmp_path, one_file(60, 30 * MIB, height=1921), 20 * MIB))
    # The quality floor: 5 MiB over 200 s isn't worth watching; over 100 s it is.
    err = past_caps(tmp_path, one_file(200, 30 * MIB), 5 * MIB)
    no_offer(err)
    assert (
        str(err)
        == "the video doesn't fit the upload limit: 31457280 bytes, and a re-encode to fit would be unwatchable"
    )
    offer_of(past_caps(tmp_path, one_file(100, 30 * MIB), 5 * MIB))
    # No ffmpeg.
    err = past_caps(tmp_path, one_file(60, 30 * MIB), 20 * MIB, ffmpeg=False)
    no_offer(err)
    assert str(err) == "the video doesn't fit the upload limit: 31457280 bytes"
    # A post without a video.
    err = fetch_error(FakeTools(fixture("tiktok_slideshow")), tmp_path, TIKTOK_VIDEO, 20 * MIB)
    no_offer(err)
    assert isinstance(err, NoVideo)


def test_offer_uses_the_size_a_download_learnt(tmp_path):
    # A file that names no codec and no size, at 100 Mbit/s over 20 s: past the cap by that
    # estimate. Downloaded to read its header, it says HEVC, and its real size counts.
    def answer(base: str, query: str = "", vcodec: dict | None = None) -> str:
        f = {"format_id": "v", "url": f"{base}/v.mp4{query}", "protocol": "https", "tbr": 100_000, **(vcodec or {})}
        return json.dumps({"id": "x", "duration": 20, "formats": [f]})

    async def go(files, info_for, limit):
        async with serving(Server(files)) as srv:
            tools = FakeTools(info_for(srv.url))
            with pytest.raises(MediaError) as e:
                await fetcher(tools, tmp_path).fetch("https://www.instagram.com/reel/AbC_1-x/", limit)
            return srv, e.value

    srv, err = run(go({"/v.mp4": mp4("hvc1")}, answer, MIB))
    assert isinstance(cause_of(err), NoH264)
    offer_of(err)
    assert srv.paths == ["/v.mp4"]

    # The server says how big the file really is: that counts, not the estimate. Cut off without a
    # size, nobody learnt one, and the estimate stands.
    h264 = {"vcodec": "h264", "acodec": "aac"}
    _, err = run(go({"/v.mp4": bytes(MIB + 1)}, lambda base: answer(base, vcodec=h264), MIB))
    assert isinstance(cause_of(err), TooBig) and cause_of(err).size == MIB + 1
    offer_of(err)
    _, err = run(go({"/v.mp4": bytes(MIB + 1)}, lambda base: answer(base, "?chunked=1", h264), MIB))
    no_offer(err)
    assert str(err) == "the video doesn't fit the upload limit: over 1048576 bytes"


# The video command


class FakeFetcher:
    def __init__(self, result):
        self.result = result

    async def fetch(self, link, limit):
        if isinstance(self.result, BaseException):
            raise self.result
        return self.result


def test_check_video():
    out = io.StringIO()
    assert run(check_video(FakeFetcher(Video("x.mp4", bytes(MIB), "progressive", "hd")), "l", MIB, out)) == 0  # type: ignore[arg-type]
    assert out.getvalue().startswith("ok: x.mp4, 1.00 MiB, progressive, format hd, ")

    async def made(_offer):
        return Video("x.mp4", b"v", "re-encoded 360p 515 kbps", "v")

    out = io.StringIO()
    offer = Reencode(TooBig(size=5), made)
    assert run(check_video(FakeFetcher(offer), "l", MIB, out)) == 0  # type: ignore[arg-type]
    lines = out.getvalue().splitlines()
    assert lines[0] == "re-encoding: the video doesn't fit the upload limit: 5 bytes"
    assert lines[1].startswith("ok: x.mp4, 0.00 MiB, re-encoded 360p 515 kbps, format v, ")

    out = io.StringIO()
    assert run(check_video(FakeFetcher(NoVideo()), "l", MIB, out)) == 1  # type: ignore[arg-type]
    assert out.getvalue().startswith("no video after ") and out.getvalue().endswith(": the post has no video\n")


def test_video_command(monkeypatch):
    out = io.StringIO()
    monkeypatch.setenv("CIABOT_YTDLP", "off")
    assert video_command(["https://www.instagram.com/reel/AbC_1-x/"], out) == 2
    assert "off" in out.getvalue()
    monkeypatch.setenv("CIABOT_YTDLP", "/nowhere/yt-dlp")
    out = io.StringIO()
    assert video_command(["https://www.instagram.com/reel/AbC_1-x/"], out) == 1
    assert out.getvalue().splitlines()[-1].endswith(": yt-dlp: not found")
    with pytest.raises(SystemExit):
        video_command(["--limit", "0", "https://www.instagram.com/reel/AbC_1-x/"], io.StringIO())

    seen = {}

    async def fake_check(fetcher, link, limit, out):
        seen.update(fetcher=fetcher, link=link, limit=limit)
        return 0

    monkeypatch.setattr(media, "check_video", fake_check)
    monkeypatch.setattr(media, "find_tools", lambda ytdlp=None: Tools("yt-dlp", "ffmpeg", "ffprobe"))
    out = io.StringIO()
    assert video_command(["--limit", "8", "https://www.instagram.com/reel/AbC_1-x/"], out) == 0
    assert (
        seen["link"] == "https://www.instagram.com/reel/AbC_1-x/"
        and seen["limit"] == 8 * MIB
        and seen["fetcher"].max_bytes == 8 * MIB
    )
    assert out.getvalue() == "yt-dlp yt-dlp, ffmpeg ffmpeg, ffprobe ffprobe\n"


class Hanging:
    """A fetcher whose fetch never ends."""

    async def fetch(self, link, limit):
        await asyncio.Event().wait()


def clock(monkeypatch, *times: float) -> None:
    """Makes check_video's clock read times, one after the other."""
    monkeypatch.setattr(media, "time", SimpleNamespace(monotonic=iter(times).__next__))


def test_check_video_says_how_long_it_took(monkeypatch):
    out = io.StringIO()
    clock(monkeypatch, 100.0, 102.5)
    run(check_video(FakeFetcher(Video("x.mp4", bytes(MIB), "progressive", "hd")), "l", MIB, out))  # type: ignore[arg-type]
    assert out.getvalue() == "ok: x.mp4, 1.00 MiB, progressive, format hd, 2.5 s\n"
    out = io.StringIO()
    clock(monkeypatch, 100.0, 100.25)
    run(check_video(FakeFetcher(NoVideo()), "l", MIB, out))  # type: ignore[arg-type]
    assert out.getvalue() == "no video after 0.2 s: the post has no video\n"


def test_check_video_gives_up_after_its_timeouts(monkeypatch):
    monkeypatch.setattr(media, "VIDEO_FETCH_TIMEOUT", 0.01)
    out = io.StringIO()
    clock(monkeypatch, 100.0, 220.0)
    assert run(asyncio.wait_for(check_video(Hanging(), "l", MIB, out), 2)) == 1  # type: ignore[arg-type]
    assert out.getvalue() == "no video after 120.0 s: timed out\n"
    # The re-encode gets a budget of its own.
    monkeypatch.setattr(media, "ENCODE_BUDGET", 0.01)

    async def hang(_offer):
        await asyncio.Event().wait()

    out = io.StringIO()
    clock(monkeypatch, 100.0, 280.0)
    offer = Reencode(TooBig(size=5), hang)
    assert run(asyncio.wait_for(check_video(FakeFetcher(offer), "l", MIB, out), 2)) == 1  # type: ignore[arg-type]
    assert out.getvalue() == (
        "re-encoding: the video doesn't fit the upload limit: 5 bytes\nno video after 180.0 s: timed out\n"
    )


USAGE = "usage: python -m ciabot video [-h] [--limit LIMIT] link\n"


def test_video_command_help(monkeypatch, capsys):
    monkeypatch.setenv("COLUMNS", "200")
    for limit in ("0", "101"):
        with pytest.raises(SystemExit) as e:
            video_command(["--limit", limit, "https://www.instagram.com/reel/AbC_1-x/"], io.StringIO())
        assert e.value.code == 2
        assert capsys.readouterr().err == USAGE + "python -m ciabot video: error: --limit must be 1 to 100\n"
    with pytest.raises(SystemExit):
        video_command(["--help"], io.StringIO())
    shown = capsys.readouterr().out
    assert shown.startswith(USAGE)
    words = " ".join(shown.split())
    assert " ".join((video_command.__doc__ or "").split()) in words
    assert "--limit LIMIT upload limit in MiB, 1 to 100 (default: 20)" in words


def test_video_command_limits_and_tools(monkeypatch):
    seen: list = []

    async def fake_check(fetcher, link, limit, out):
        seen.append(limit)
        return 0

    def find_tools(ytdlp=None):
        seen.append(ytdlp)
        return Tools("/opt/yt-dlp")

    monkeypatch.setattr(media, "check_video", fake_check)
    monkeypatch.setattr(media, "find_tools", find_tools)
    monkeypatch.delenv("CIABOT_YTDLP", raising=False)
    out = io.StringIO()
    for argv in (["l"], ["--limit", "1", "l"], ["--limit", "100", "l"]):
        assert video_command(argv, out) == 0
    # Without CIABOT_YTDLP, yt-dlp is looked for; the limit is 20 MiB unless given.
    assert seen == [None, 20 * MIB, None, 1 * MIB, None, 100 * MIB]
    assert out.getvalue() == "yt-dlp /opt/yt-dlp, ffmpeg none, ffprobe none\n" * 3


def test_video_command_without_yt_dlp(monkeypatch):
    out = io.StringIO()
    monkeypatch.setenv("CIABOT_YTDLP", " Off ")
    assert video_command(["l"], out) == 2
    assert out.getvalue() == "video uploads are off (CIABOT_YTDLP=off)\n"

    def find_tools(ytdlp=None):
        raise MediaError("yt-dlp not found next to Python or on PATH")

    monkeypatch.setattr(media, "find_tools", find_tools)
    monkeypatch.delenv("CIABOT_YTDLP")
    out = io.StringIO()
    assert video_command(["l"], out) == 2
    assert out.getvalue() == "yt-dlp not found next to Python or on PATH\n"
