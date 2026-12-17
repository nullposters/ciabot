"""What the fetcher tries for TikTok and Facebook posts, and what it sends: H.264 only, mirrors
counted once, cookies kept to their files, the MP4 header read where yt-dlp names no codec. The
answers in tests/data/media come from real posts with every address and id made up, as in the Go
bot's testdata."""

from __future__ import annotations

import json
import re
import struct
from pathlib import Path

import pytest

from ciabot import media
from ciabot.media import (
    Cookie,
    Format,
    MediaError,
    NoH264,
    NoVideo,
    StderrTail,
    TooBig,
    candidates,
    cookie_header,
    dash,
    ffmpeg_cookies,
    input_args,
    is_h264,
    last_line,
    parse_cookies,
    pick_rung,
    progressive,
    tool_env,
    unquote_cookie,
    video_codec,
)
from ciabot.media_sites import FACEBOOK_EXTRACTORS
from tests.conftest import run
from tests.test_media import FakeTools, Server, cause_of, fetcher, info_json, serving

FIXTURES = Path(__file__).parent / "data" / "media"
# The address the fixtures' formats are at, which tests replace with their server's.
FIXTURE_CDN = "https://cdn.test"
# A format's cookies as yt-dlp writes them: the last value came quoted.
FIXTURE_COOKIES = (
    "sid=1%7Cabc%7Cdef; Domain=.cdn.test; Path=/; Secure; Expires=1900000000; csrf=AbCd-EfGh; "
    'Domain=.cdn.test; Path=/; Secure; chain="aB/cD+eF=="; Domain=.cdn.test; Path=/; Secure; Expires=1900000000'
)
FIXTURE_COOKIE_HEADER = "sid=1%7Cabc%7Cdef; csrf=AbCd-EfGh; chain=aB/cD+eF=="
FIXTURE_FFMPEG_COOKIES = (
    "sid=1%7Cabc%7Cdef; path=/; domain=.cdn.test;\n"
    "csrf=AbCd-EfGh; path=/; domain=.cdn.test;\n"
    "chain=aB/cD+eF==; path=/; domain=.cdn.test;"
)
FIXTURE_PAGE = "https://www.site.test/@someone/video/"
TIKTOK_VIDEO = "https://www.tiktok.com/@someone/video/7000000000000000001"
FACEBOOK_REEL = "https://www.facebook.com/reel/1000000000000001"


def fixture(name: str, base: str = FIXTURE_CDN) -> str:
    """tests/data/media/<name>.json, with its formats on base."""
    return (FIXTURES / f"{name}.json").read_text().replace(FIXTURE_CDN, base)


def fixture_formats(name: str) -> list[Format]:
    return [Format.from_json(f) for f in json.loads(fixture(name))["formats"]]


def fixture_files(name: str) -> dict[str, bytes]:
    """Every format of the fixture as a file that holds its id."""
    return {f"/{f.id}.mp4": f.id.encode() for f in fixture_formats(name)}


def ids(fs) -> list[str]:
    return [f.id for f in fs]


def no_tools(tools: FakeTools) -> None:
    assert tools.ran("ffmpeg") == [] and tools.ran("ffprobe") == []


async def no_redirect(asked: str) -> str:
    raise AssertionError(f"asked where {asked} leads")


def fetch_fixture(tmp_path, name: str, link: str, limit: int, files=None, ffmpeg=True, **tools_kw):
    """Serves the fixture's files (changed by files) and fetches link with yt-dlp answering with the
    fixture. Returns the server, the tools, and the video or the error."""

    async def go():
        served = fixture_files(name)
        served.update(files or {})
        served = {k: v for k, v in served.items() if v is not None}
        async with serving(Server(served)) as srv:
            tools = FakeTools(fixture(name, srv.url), **tools_kw)
            f = fetcher(tools, tmp_path, ffmpeg=ffmpeg, location=no_redirect)
            try:
                return srv, tools, await f.fetch(link, limit)
            except MediaError as e:
                return srv, tools, e

    return run(go())


# The MP4 header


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


def mp4(fourcc: str) -> bytes:
    """The smallest file video_codec can read: the header first, one video track in fourcc."""
    return FTYP + moov(track("vide", fourcc)) + box("mdat", b"frames")


def file(fourcc: str, id_: str) -> bytes:
    """An MP4 in fourcc that ends in its format's id."""
    return mp4(fourcc) + id_.encode()


def wide(typ: str, inside: bytes) -> bytes:
    return b"\x00\x00\x00\x01" + typ.encode() + struct.pack(">Q", 16 + len(inside)) + inside


def to_end(typ: str, inside: bytes) -> bytes:
    return b"\x00\x00\x00\x00" + typ.encode() + inside


def sized(n: int, typ: str, inside: bytes = b"") -> bytes:
    return struct.pack(">I", n) + typ.encode() + inside


VIDEO, SOUND = track("vide", "hvc1"), track("soun", "mp4a")
HEADER = mp4("avc1")[: -len(box("mdat", b"frames"))]


@pytest.mark.parametrize(
    "data, want",
    [
        (mp4("avc1"), "avc1"),
        (mp4("avc3"), "avc3"),
        (mp4("hvc1"), "hvc1"),
        (mp4("hev1"), "hev1"),
        (mp4("vp09"), "vp09"),
        (mp4("av01"), "av01"),
        (FTYP + moov(SOUND, VIDEO), "hvc1"),
        (FTYP + moov(track("vide", "av01"), VIDEO), "av01"),
        (FTYP + box("mdat", bytes(1000)) + moov(VIDEO), "hvc1"),
        (FTYP + wide("mdat", bytes(1000)) + moov(VIDEO), "hvc1"),
        (FTYP + wide("moov", VIDEO), "hvc1"),
        (FTYP + to_end("moov", VIDEO), "hvc1"),
        (FTYP + moov(VIDEO) + box("sidx", bytes(32)) + box("moof", bytes(64)) + box("mdat", b"frames"), "hvc1"),
        (FTYP + box("free") + moov(box("udta"), VIDEO), "hvc1"),  # empty boxes are boxes too
        (FTYP + moov(box("trak", box("mdia", box("mdhd", bytes(24)))), VIDEO), "hvc1"),  # no handler: not video
        (
            box(
                "moov",
                box(
                    "trak",
                    box(
                        "mdia",
                        box("hdlr", bytes(8), b"vide"),
                        box("minf", box("stbl", box("stsd", bytes(8), box("avc1")))),
                    ),
                ),
            ),
            "avc1",
        ),  # every box as short as it can be
        (b"", None),
        (b"the whole video", None),
        (bytes(4096), None),
        (FTYP + box("mdat", b"frames"), None),
        (FTYP + to_end("mdat", moov(VIDEO)), None),
        (FTYP + moov(SOUND), None),
        (FTYP + moov(), None),
        (HEADER[:-1], None),
        (FTYP[:6], None),
        (sized(7, "free") + moov(VIDEO), None),
        (sized(1 << 31, "free") + moov(VIDEO), None),
        (b"\x00\x00\x00\x01free" + bytes(8) + moov(VIDEO), None),
        (b"\x00\x00\x00\x01moov\x00\x00", None),
        (b"\x00\x00\x00\x01moov" + b"\xff" * 8, None),
        (box("moov", box("trak", box("mdia", box("hdlr", bytes(8), b"vid")))), None),
        (
            box(
                "moov",
                box(
                    "trak",
                    box(
                        "mdia",
                        box("hdlr", bytes(8), b"vide", bytes(12)),
                        box("minf", box("stbl", box("stsd", bytes(8)))),
                    ),
                ),
            ),
            None,
        ),
        (box("moov", box("trak", box("mdia", box("hdlr", bytes(8), b"vide", bytes(12)), box("minf")))), None),
    ],
)
def test_video_codec(data, want):
    assert video_codec(data) == want


def test_is_h264():
    for codec in ("h264", "H264", "avc1", "avc1.64001f", "avc3.4d401e", "AVC1.42E01E", "H.264", "h.264", "x264"):
        assert is_h264(codec), codec
    for codec in ("libx264", "AVC", "h264 (High)", " avc1.64001F", "H.264\n"):
        assert is_h264(codec), codec
    for codec in ("h265", "H.265", "x265", "hevc", "hev1.1.6.L93.B0", "hvc1", "vp09.00.31.08", "vp9", "av01.0.08M.08"):
        assert not is_h264(codec), codec
    for codec in ("h263", "mp4v.20.3", "none", "unknown", ""):
        assert not is_h264(codec), codec
    # A name that says nothing is no name: the file's own header has to say.
    for name, want in {
        "": "",
        " ": "",
        "unknown": "",
        "Unknown": "",
        " UNKNOWN\n": "",
        "none": "none",
        "H.264": "h.264",
        " avc1.64001F": "avc1.64001f",
    }.items():
        assert Format(vcodec=name).codec == want
    assert Format().codec == ""


# Cookies


@pytest.mark.parametrize(
    "raw, want",
    [
        ("", []),
        (
            FIXTURE_COOKIES,
            [
                Cookie("sid", "1%7Cabc%7Cdef", ".cdn.test", "/"),
                Cookie("csrf", "AbCd-EfGh", ".cdn.test", "/"),
                Cookie("chain", "aB/cD+eF==", ".cdn.test", "/"),
            ],
        ),
        (
            "a=1; Domain=.one.test; Path=/x; b=2; c=3; Path=/z",
            [Cookie("a", "1", ".one.test", "/x"), Cookie("b", "2"), Cookie("c", "3", "", "/z")],
        ),
        (
            "a=1; DOMAIN=.x.test; path=/p; Secure; HttpOnly; Expires=1900000000; Max-Age=5; Version=1; SameSite=Lax",
            [Cookie("a", "1", ".x.test", "/p")],
        ),
        ("a=1;Domain=.x.test;b=2", [Cookie("a", "1", ".x.test"), Cookie("b", "2")]),
        ("a=b=c==", [Cookie("a", "b=c==")]),
        ("a=; b=2", [Cookie("a", ""), Cookie("b", "2")]),
        ("Domain=.x.test; a=1", [Cookie("a", "1")]),
        ("=1; Domain=.x.test; b=2", [Cookie("b", "2")]),
        ("a b=1; c=2", [Cookie("c", "2")]),
        # Python writes a line break as \012 and a semicolon as \073: neither may come back out.
        ('a="x\\015\\012Evil: 1"; Domain=.x.test; b=2', [Cookie("b", "2")]),
        ('a="x\\073 evil=1"; Domain=.x.test; b=2', [Cookie("b", "2")]),
        ("a\x01=1; b=2", [Cookie("b", "2")]),
        ("a=\x7f; b=2", [Cookie("b", "2")]),
        ("a=1; Domain=.one.test; b=\x00; Domain=.two.test; Path=/b", [Cookie("a", "1", ".one.test")]),
        ("a=1; Domain=.x.test evil; Path=/\tp", [Cookie("a", "1")]),
        ("a=1; Path=/p; Domain=.x.test", [Cookie("a", "1", ".x.test", "/p")]),
        ('a="x y"; b=2', [Cookie("a", "x y"), Cookie("b", "2")]),  # a space ends nothing
    ],
)
def test_parse_cookies(raw, want):
    assert parse_cookies(raw) == want


@pytest.mark.parametrize(
    "value, want",
    [
        ("plain", "plain"),
        ('"aB/cD+eF=="', "aB/cD+eF=="),
        ('""', ""),
        ('"', '"'),
        ('"open', '"open'),
        ('close"', 'close"'),
        ('"a\\"b\\\\c"', 'a"b\\c'),
        ('"a\\054b\\073c"', "a,b;c"),
        ('"\\477"', "477"),
        ('"\\08"', "08"),
        ('"\\12"', "12"),
        ('"tail\\"', "tail\\"),
        ('"\\\\101"', "\\101"),
        ("a\\054b", "a\\054b"),
        ('"sp ace (x)<y>@"', "sp ace (x)<y>@"),
        ('"\\101"', "A"),
        ('"a\\101"', "aA"),
        ('"\\X12"', "X12"),
        ('"\\0a7"', "0a7"),
        ('"\\0X7"', "0X7"),
        ('"\\00X"', "00X"),
        ('"\\377"', "\ufffd"),  # not UTF-8
    ],
)
def test_unquote_cookie(value, want):
    assert unquote_cookie(value) == want


def test_cookie_header_and_ffmpeg_cookies():
    assert cookie_header([]) == ""
    assert cookie_header(parse_cookies(FIXTURE_COOKIES)) == FIXTURE_COOKIE_HEADER
    for raw, host, want in [
        ("", "v.cdn.test", ""),
        (FIXTURE_COOKIES, "v.cdn.test", FIXTURE_FFMPEG_COOKIES),
        (
            "a=1; Path=/v; b=2; Domain=.x.test",
            "v.cdn.test",
            "a=1; path=/v; domain=v.cdn.test;\nb=2; path=/; domain=.x.test;",
        ),
        ("a=1; b=2; Domain=.x.test", "", "b=2; path=/; domain=.x.test;"),
        ("a=1", "evil;.cdn.test", ""),
        (
            'a="1\\012evil=2"; Domain=.x.test; b=2; Domain=.x\x0b.test; Path=/\x00',
            "v.cdn.test",
            "b=2; path=/; domain=v.cdn.test;",
        ),
    ]:
        assert ffmpeg_cookies(parse_cookies(raw), host) == want, raw


def test_input_args_without_a_host():
    # A cookie with no domain of its own is kept to the format's host: with none, it's left out.
    for url in ("https:///x.mp4", "https://[cdn.test/x.mp4"):
        assert input_args(Format(url=url, cookies="a=1")) == [
            *("-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1"),
            *("-i", url),
        ]


def test_input_args():
    headers = "Referer: https://www.site.test/\r\nUser-Agent: ua\r\n"
    base = ["-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1"]
    fm = Format(
        url="https://v.cdn.test/x.mp4?sig=s",
        cookies=FIXTURE_COOKIES,
        headers={"User-Agent": "ua", "Referer": "https://www.site.test/", "Cookie": "stale=1"},
    )
    assert input_args(fm) == [*base, "-headers", headers, "-cookies", FIXTURE_FFMPEG_COOKIES, "-i", fm.url]
    fm = Format(url=fm.url, headers=fm.headers)
    assert input_args(fm) == [*base, "-headers", headers, "-i", fm.url]
    # A cookie yt-dlp gave no domain is kept to the format's own host.
    fm = Format(url="https://V.CDN.test:8443/x.mp4", cookies="a=1")
    assert input_args(fm) == [*base, "-cookies", "a=1; path=/; domain=v.cdn.test;", "-i", fm.url]
    # A header with a line break would add one of its own, and a Cookie line follows redirects.
    fm = Format(
        url="https://v.cdn.test/x.mp4",
        headers={
            "Referer": "r",
            "X-Value": "ok\r\nEvil: 1",
            "X-Key\nEvil": "1",
            "X-Bare-CR": "a\rb",
            "X-Bare-LF\n": "",
            "COOKIE": "a=1",
            "X-Fine-Value": "kept, with: a colon",
        },
    )
    assert input_args(fm) == [*base, "-headers", "Referer: r\r\nX-Fine-Value: kept, with: a colon\r\n", "-i", fm.url]
    fm = Format(url=fm.url, headers={"COOKIE": "a=1", "X-Value": "ok\r\nEvil: 1"})
    assert input_args(fm) == [*base, "-i", fm.url]


def test_ffmpeg_gets_the_cookies_with_each_input(tmp_path):
    # Through a fetch: ffprobe and the remux get the cookies right before each of their inputs.
    limit = 2_000_000

    async def go():
        async with serving(Server({"/prog.mp4": bytes(limit + 1)})) as srv:
            answer = json.loads(info_json(srv.url))
            for f in answer["formats"]:
                f["cookies"] = FIXTURE_COOKIES
            tools = FakeTools(json.dumps(answer), secs="10.0\n", remuxed=b"remuxed")
            await fetcher(tools, tmp_path).fetch("https://instagram.com/reel/x", limit)
            return tools

    tools = run(go())
    for name, inputs in (("ffprobe", 1), ("ffmpeg", 2)):
        [ran] = tools.ran(name)
        assert not any("cookie:" in a.lower() or (a != FIXTURE_FFMPEG_COOKIES and "aB/cD+eF" in a) for a in ran)
        at = [i for i, a in enumerate(ran) if a == "-cookies"]
        assert len(at) == inputs
        assert all(ran[i + 1] == FIXTURE_FFMPEG_COOKIES and ran[i + 2] == "-i" for i in at)


def test_download_sends_cookies(tmp_path):
    async def go():
        async with serving(Server({"/v.mp4": b"v", "/w.mp4": b"w"})) as srv:
            f = fetcher(FakeTools(), tmp_path)
            fm = Format(
                url=srv.url + "/v.mp4",
                cookies=FIXTURE_COOKIES,
                headers={"Referer": "r", "Cookie": "stale=1", "cookie": "stale=2"},
            )
            await f.download(fm, 100)
            # A Cookie among the headers isn't kept to any address: it's never sent.
            await f.download(Format(url=fm.url, headers=fm.headers), 100)
            # A redirect on the same host keeps them.
            await f.download(Format(url=f"{srv.url}/redirect?to=/w.mp4", cookies=FIXTURE_COOKIES), 100)
            return srv

    srv = run(go())
    assert srv.headers[0]["Cookie"] == FIXTURE_COOKIE_HEADER and srv.headers[0]["Referer"] == "r"
    assert "Cookie" not in srv.headers[1]
    assert srv.paths[2:] == ["/redirect", "/w.mp4"]
    assert srv.headers[3]["Cookie"] == FIXTURE_COOKIE_HEADER
    # A redirect to another site takes the other headers, not the cookies.
    assert media._keeps_cookies("cdn.test", "cdn.test") and media._keeps_cookies("cdn.test", "v.cdn.test")
    assert not media._keeps_cookies("cdn.test", "other.test") and not media._keeps_cookies("cdn.test", "xcdn.test")
    assert not media._keeps_cookies("", "")


def test_size_error(tmp_path):
    async def go():
        async with serving(Server({"/v.mp4": bytes(2000)})) as srv:
            f = fetcher(FakeTools(), tmp_path)
            errors = []
            for path in ("/v.mp4", "/v.mp4?chunked=1"):
                with pytest.raises(TooBig) as e:
                    await f.download(Format(url=srv.url + path), 1000)
                errors.append(e.value)
            return errors

    known, unknown = run(go())
    assert known.size == 2000 and str(known) == "the video doesn't fit the upload limit: 2000 bytes"
    assert unknown.size is None and str(unknown) == "the video doesn't fit the upload limit: over 1000 bytes"


# Choosing formats


def test_progressive_skips_watermark_and_other_codecs():
    # TikTok's answer for a video whose HEVC files are the taller ones and yt-dlp's own pick, with
    # "download", the H.264 copy that has the logo burnt in.
    fs = fixture_formats("tiktok_hevc_first")
    assert ids(progressive(fs)) == [
        "h264_540p_1143283-0",
        "h264_540p_1143283-1",
        "h264_540p_600983-0",
        "h264_540p_600983-1",
        "h264_540p_442612-0",
        "h264_540p_442612-1",
    ]
    assert candidates(fs, 20 << 20)[2], "the HEVC files and the watermarked copy were left out"

    def note(n: str) -> Format:
        return Format(id=n, url="https://cdn.test/x", protocol="https", vcodec="h264", acodec="aac", note=n)

    got = progressive([note("watermarked"), note("Watermarked, 540p"), note("no watermark?"), note("540p"), note("")])
    assert ids(got) == ["540p", ""]
    assert not candidates([note("540p")], 20 << 20)[2]


def test_candidates_collapse_mirrors():
    def pairs(cs):
        return [f"{c.format.id} {c.twin.id if c.twin else '-'}" for c in cs]

    # TikTok lists each file twice, on two hosts: three files in six formats.
    got, too_big, _ = candidates(fixture_formats("tiktok_ladder"), 20 << 20)
    assert pairs(got) == [
        "h264_540p_800567-0 h264_540p_800567-1",
        "h264_540p_422061-0 h264_540p_422061-1",
        "h264_540p_293346-0 h264_540p_293346-1",
    ]
    assert too_big == 0

    def f(id_, size, tbr):
        return Format(
            id=id_,
            url="https://cdn.test/" + id_,
            protocol="https",
            vcodec="h264",
            acodec="aac",
            width=720,
            height=1280,
            tbr=tbr,
            filesize=size,
        )

    got, _, _ = candidates(
        [
            f("a-0", 100, 500),
            f("a-1", 100, 500),
            f("a-2", 100, 500),
            f("b", 100, 400),
            f("c-0", 0, 300),
            f("c-1", 0, 300),
        ],
        1000,
    )
    assert pairs(got) == ["a-0 a-1", "b -", "c-0 -"]  # three files at most, a twin never one of them


@pytest.mark.parametrize(
    "limit, want, too_big",
    [
        (20 << 20, ["h264_540p_800567-0", "h264_540p_422061-0", "h264_540p_293346-0"], 0),
        (2 << 20, ["h264_540p_422061-0", "h264_540p_293346-0"], 2748647),
        (1 << 20, ["h264_540p_293346-0"], 1449097),
        (1007170, ["h264_540p_293346-0"], 1449097),  # exactly the limit fits
        (1007169, [], 1007170),
    ],
)
def test_candidates_skip_known_too_big(limit, want, too_big):
    got, big, _ = candidates(fixture_formats("tiktok_ladder"), limit)
    assert [c.format.id for c in got] == want and big == too_big


def test_format_from_json_drops_values_of_other_types():
    assert Format.from_json({}) == Format()
    raw = {
        "format_id": None,
        "url": None,
        "protocol": None,
        "http_headers": ["User-Agent"],
        "vcodec": 1,
        "acodec": False,
        "width": "720",
        "height": None,
        "tbr": True,
        "cookies": 5,
        "format_note": ["watermarked"],
        "filesize": "100",
        "quality": True,
    }
    assert Format.from_json(raw) == Format()


def test_size():
    assert Format(filesize=1e30).size > 100 << 20
    assert Format(filesize=-5).size == 0 and Format().size == 0


def test_dash_skips_other_codecs():
    def rung(id_, codec, tbr):
        return Format(id=id_, url="https://cdn.test/" + id_, protocol="https", vcodec=codec, acodec="none", tbr=tbr)

    fs = [
        rung("av1", "av01.0.08M.08", 900),
        rung("vp9", "vp09.00.31.08", 800),
        rung("hevc", "hev1.1.6.L93.B0", 700),
        rung("h265", "h265", 650),
        rung("avc-lo", "avc1.4d401e", 300),
        rung("avc-hi", "avc1.64001f", 600),
        rung("h264", "h264", 450),
        Format(id="a", url="https://cdn.test/a", protocol="https", vcodec="none", acodec="mp4a.40.2", tbr=128),
    ]
    video, audio, refused = dash(fs)
    assert ids(video) == ["avc-hi", "h264", "avc-lo"]
    assert audio is not None and audio.id == "a" and refused
    assert dash(fs[4:])[2] is False
    picked = pick_rung(video, audio, 10, 10 << 20)
    assert picked is not None and picked.id == "avc-hi"
    # A rendition that names no codec isn't copied: there's no file whose header could say.
    video, _, refused = dash([rung("site", "H.264", 500), rung("empty", "", 900), rung("unknown", "unknown", 800)])
    assert ids(video) == ["site"] and refused


def test_dash_takes_files_only():
    def sound(id_, tbr):
        return Format(id=id_, url="https://cdn.test/" + id_, protocol="https", vcodec="none", acodec="aac", tbr=tbr)

    hls = Format(id="hls", url="https://cdn.test/v.m3u8", protocol="m3u8_native", vcodec="avc1", acodec="none", tbr=900)
    video, audio, refused = dash([hls, sound("a", 128), sound("b", 128), sound("lo", 64)])
    # A stream isn't a rendition to copy; of two audio tracks alike, the first is taken.
    assert video == [] and audio is not None and audio.id == "a" and refused is False


@pytest.mark.parametrize("name", ["facebook_reel", "facebook_no_dash"])
def test_facebook_candidates_hd_first(name):
    # Facebook lists "sd" before "hd" and gives neither a size, a height or a bitrate: yt-dlp's
    # ranking is all that tells them apart.
    files, too_big, refused = candidates(fixture_formats(name), 20 << 20)
    assert [(c.format.id, c.twin) for c in files] == [("hd", None), ("sd", None)]
    assert too_big == 0 and not refused


def ranked(id_, height=0, tbr=0.0, quality=None):
    return Format(id=id_, url="https://cdn.test/" + id_, protocol="https", height=height, tbr=tbr, quality=quality)


@pytest.mark.parametrize(
    "fs, want",
    [
        ([ranked("sd", quality=-3), ranked("hd", quality=-2)], ["hd", "sd"]),
        ([ranked("hd", quality=-2), ranked("sd", quality=-3)], ["hd", "sd"]),
        ([ranked("b", quality=2), ranked("c", quality=1), ranked("a", quality=3.5)], ["a", "b", "c"]),
        ([ranked("x", quality=1), ranked("y", quality=1)], ["x", "y"]),
        ([ranked("0"), ranked("1")], ["0", "1"]),
        ([ranked("0"), ranked("1", quality=9)], ["0", "1"]),
        ([ranked("0", quality=-9), ranked("1")], ["0", "1"]),
        ([ranked("low", 360, quality=9), ranked("tall", 720, quality=1)], ["tall", "low"]),
        ([ranked("thin", 720, 500, 9), ranked("fat", 720, 900, 1)], ["fat", "thin"]),
    ],
    ids=[
        "higher rank first",
        "in order",
        "three",
        "equal ranks",
        "no ranks",
        "one rank",
        "other one",
        "height",
        "bitrate",
    ],
)
def test_progressive_ranking_breaks_ties(fs, want):
    assert ids(progressive(fs)) == want


# Fetching


@pytest.mark.parametrize(
    "name, limit, want",
    [
        ("tiktok_ladder", 1 << 20, "h264_540p_293346-0"),
        ("tiktok_hevc_first", 20 << 20, "h264_540p_600983-0"),  # the 1143k rung is over 20 MiB
        ("tiktok_single_h264", 20 << 20, "h264_720p_1055599-0"),
    ],
    ids=["lowest rung", "H.264 though HEVC is taller", "the one H.264 file"],
)
def test_fetch_tiktok(tmp_path, name, limit, want):
    srv, tools, v = fetch_fixture(tmp_path, name, TIKTOK_VIDEO, limit)
    assert not isinstance(v, Exception), v
    assert v.data == want.encode() and v.how == "progressive" and v.format == want
    assert v.name.startswith("700000000000000000")
    # One request: the files yt-dlp says are too big cost none, nor do the HEVC files, the
    # watermarked copy or the music track.
    assert srv.paths == [f"/{want}.mp4"]
    h = srv.headers[0]
    assert h["Cookie"] == FIXTURE_COOKIE_HEADER
    assert h["Referer"].startswith(FIXTURE_PAGE) and h["User-Agent"] == "Mozilla/5.0 (made up)"
    [yt] = tools.ran("yt-dlp")
    assert yt[yt.index("--use-extractors") + 1] == "TikTok,vm.tiktok"
    no_tools(tools)


def test_fetch_tiktok_long_costs_no_request(tmp_path):
    # Its one H.264 file is 45,773,140 bytes by yt-dlp's word, and it's too long to re-encode.
    srv, tools, err = fetch_fixture(tmp_path, "tiktok_long", TIKTOK_VIDEO, 20 << 20, secs="367.0\n", remuxed=b"remuxed")
    assert isinstance(err, TooBig)
    assert str(err) == "the video doesn't fit the upload limit: 45773140 bytes, and it's too long to re-encode"
    assert srv.paths == []
    no_tools(tools)  # the HEVC renditions are never joined to the music track


FIRST, TWIN, NEXT = "/h264_540p_800567-0.mp4", "/h264_540p_800567-1.mp4", "/h264_540p_422061-0.mp4"


def test_fetch_retries_on_the_twin(tmp_path):
    srv, _, v = fetch_fixture(tmp_path, "tiktok_ladder", TIKTOK_VIDEO, 20 << 20, files={FIRST: None}, ffmpeg=False)
    assert not isinstance(v, Exception), v
    assert v.data == b"h264_540p_800567-1" and v.format == "h264_540p_800567-1"
    assert srv.paths == [FIRST, TWIN]

    # The twin fails too: one retry, and no other version after a failure.
    srv, _, err = fetch_fixture(tmp_path, "tiktok_ladder", TIKTOK_VIDEO, 20 << 20, files={FIRST: None, TWIN: None})
    assert isinstance(err, MediaError) and "404" in str(err)
    assert srv.paths == [FIRST, TWIN]

    # yt-dlp's size (2,748,647) fits 3 MiB, the server's doesn't: the twin is the same file.
    srv, _, v = fetch_fixture(tmp_path, "tiktok_ladder", TIKTOK_VIDEO, 3 << 20, files={FIRST: bytes((3 << 20) + 1)})
    assert not isinstance(v, Exception), v
    assert v.data == b"h264_540p_422061-0"
    assert srv.paths == [FIRST, NEXT]


def test_tiktok_never_joins_audio(tmp_path):
    # Another site's link gets a smaller version from this answer; a TikTok link gets none, since
    # TikTok's audio is the post's music track, not the video's sound.
    limit = 2_000_000

    async def go():
        async with serving(Server({"/prog.mp4": bytes(limit + 1)})) as srv:
            tools = FakeTools(info_json(srv.url), secs="10.0\n", remuxed=b"remuxed")
            with pytest.raises(MediaError) as e:
                await fetcher(tools, tmp_path).fetch(TIKTOK_VIDEO, limit)
            return tools, e.value

    tools, err = run(go())
    assert isinstance(cause_of(err), TooBig)
    no_tools(tools)


def test_fetch_tiktok_slideshow(tmp_path):
    # A photo post opened as a video: yt-dlp answers with the music track alone.
    srv, tools, err = fetch_fixture(tmp_path, "tiktok_slideshow", TIKTOK_VIDEO, 20 << 20)
    assert isinstance(err, NoVideo) and srv.paths == []
    no_tools(tools)


def _live(change):
    def go(answer: str) -> str:
        changed = change(answer)
        assert changed != answer, "the fixture no longer has what this case changes"
        return changed

    return go


@pytest.mark.parametrize(
    "change, live",
    [
        (None, True),
        (_live(lambda a: a.replace('"live_status": "is_live"', '"live_status": null', 1)), True),
        (_live(lambda a: a.replace('"is_live": true', '"is_live": null', 1)), True),
        (lambda a: '{"id": "list", "entries": [' + a + "]}", True),
        (
            _live(
                lambda a: a.replace('"is_live": true', '"is_live": false', 1).replace(
                    '"live_status": "is_live"', '"live_status": "was_live"', 1
                )
            ),
            False,
        ),
    ],
    ids=["is_live and live_status", "is_live alone", "live_status alone", "entry of a list", "ended"],
)
def test_fetch_live_is_not_a_video(tmp_path, change, live):
    # A stream on air comes with direct formats, and they never end.
    async def go():
        async with serving(Server(fixture_files("live_stream"))) as srv:
            answer = fixture("live_stream", srv.url)
            tools = FakeTools(change(answer) if change else answer, secs="10.0\n")
            try:
                return srv, tools, await fetcher(tools, tmp_path).fetch("https://video.example/live/1", 20 << 20)
            except MediaError as e:
                return srv, tools, e

    srv, tools, got = run(go())
    no_tools(tools)
    if live:
        assert isinstance(got, NoVideo) and srv.paths == []
    else:
        assert not isinstance(got, Exception) and got.data == b"flv-hd"


def test_fetch_facebook_share_link(tmp_path):
    # A reel through its share link: one request for where it leads, then the reel like any other.
    # "hd" is the better of the two whole files, though yt-dlp lists it second.
    asked = []

    async def location(link: str) -> str:
        asked.append(link)
        return (
            "https://www.facebook.com/reel/1000000000000001/?rdid=made-up"
            "&share_url=https%3A%2F%2Fwww.facebook.com%2Fshare%2Fr%2FMadeUpCode1%2F"
        )

    async def go():
        files = {"/hd.mp4": file("avc1", "hd"), "/sd.mp4": file("avc1", "sd")}
        async with serving(Server(files)) as srv:
            tools = FakeTools(fixture("facebook_reel", srv.url))
            f = fetcher(tools, tmp_path, location=location)
            return srv, tools, await f.fetch("https://www.facebook.com/share/r/MadeUpCode1/?mibextid=made-up", 20 << 20)

    srv, tools, v = run(go())
    assert (v.data, v.how, v.name) == (file("avc1", "hd"), "progressive", "7000000000000000007.mp4")
    assert asked == ["https://www.facebook.com/share/r/MadeUpCode1/"]
    [yt] = tools.ran("yt-dlp")
    assert yt[-1] == "https://www.facebook.com/reel/1000000000000001/" and FACEBOOK_EXTRACTORS in yt
    assert srv.paths == ["/hd.mp4"]
    h = srv.headers[0]
    assert h["User-Agent"] == "Mozilla/5.0 (made up)" and h["Sec-Fetch-Mode"] == "navigate" and "Cookie" not in h
    no_tools(tools)


LIMIT = 1 << 20


@pytest.mark.parametrize(
    "name, hd",
    [
        ("facebook_reel", bytes(LIMIT + 1)),
        ("facebook_reel", file("vp09", "hd")),
        ("facebook_reel", file("av01", "hd")),
        ("facebook_no_dash", file("vp09", "hd")),
        ("facebook_no_dash", bytes(LIMIT + 1)),
    ],
    ids=["hd too big", "hd VP9", "hd AV1", "hd VP9, no renditions", "hd too big, no renditions"],
)
def test_facebook_falls_to_sd(tmp_path, name, hd):
    files = {"/hd.mp4": hd, "/sd.mp4": file("avc1", "sd")}
    srv, tools, v = fetch_fixture(tmp_path, name, FACEBOOK_REEL, LIMIT, files=files, secs="10.0\n", remuxed=b"remuxed")
    assert not isinstance(v, Exception), v
    assert v.data == file("avc1", "sd") and v.how == "progressive"
    assert srv.paths == ["/hd.mp4", "/sd.mp4"]
    no_tools(tools)


@pytest.mark.parametrize("hd", [bytes(LIMIT + 1), file("vp09", "hd")], ids=["too big", "VP9"])
def test_facebook_nothing_fits(tmp_path, hd):
    # sd doesn't fit either, and none of the renditions is H.264 to join.
    files = {"/hd.mp4": hd, "/sd.mp4": bytes(LIMIT + 2)}
    _, tools, err = fetch_fixture(tmp_path, "facebook_reel", FACEBOOK_REEL, LIMIT, files=files, secs="10.0\n")
    assert isinstance(cause_of(err), TooBig) and str(LIMIT + 2) in str(err)
    no_tools(tools)


@pytest.mark.parametrize("name", ["facebook_no_dash", "facebook_reel"])  # the reel's renditions are AV1
def test_fetch_no_file_is_h264_by_header(tmp_path, name):
    files = {"/hd.mp4": file("vp09", "hd"), "/sd.mp4": file("av01", "sd")}
    srv, tools, err = fetch_fixture(tmp_path, name, FACEBOOK_REEL, 20 << 20, files=files, secs="10.0\n")
    assert isinstance(cause_of(err), NoH264), err
    assert srv.paths == ["/hd.mp4", "/sd.mp4"]
    no_tools(tools)


def test_fetch_drops_non_h264_by_header(tmp_path):
    # Instagram names no codec for its whole files, and they aren't always H.264.
    async def go(ffmpeg: bool):
        async with serving(Server({"/prog.mp4": mp4("hvc1")})) as srv:
            tools = FakeTools(info_json(srv.url), secs="10.0\n", remuxed=b"remuxed")
            try:
                v = await fetcher(tools, tmp_path, ffmpeg=ffmpeg).fetch(
                    "https://www.instagram.com/reel/AbC_1-x/", 20 << 20
                )
            except MediaError as e:
                v = e
            return srv, v

    srv, v = run(go(True))
    assert not isinstance(v, Exception), v
    assert v.data == b"remuxed" and v.how == "dash 720x1280 3000 kbps + audio"
    assert srv.paths == ["/prog.mp4", "/prog.mp4"]
    _, err = run(go(False))
    assert isinstance(err, MediaError) and "no ffmpeg to join them" in str(err) and not isinstance(err, TooBig)


def test_fetch_takes_a_named_codec_at_its_word(tmp_path):
    async def go(vcodec: str, data: bytes):
        async with serving(Server({"/main.mp4": data})) as srv:
            answer = {
                "id": "x",
                "duration": 900,
                "formats": [
                    {
                        "format_id": "hls-1",
                        "url": srv.url + "/1.m3u8",
                        "protocol": "m3u8_native",
                        "vcodec": "avc1.4d401f",
                    },
                    {"format_id": "http-main", "url": srv.url + "/main.mp4", "protocol": "https", "vcodec": vcodec},
                ],
            }
            tools = FakeTools(json.dumps(answer))
            try:
                v = await fetcher(tools, tmp_path).fetch("https://video.example/v/1", 20 << 20)
            except MediaError as e:
                v = e
            return srv, tools, v

    for vcodec in ("H.264", "h.264", "x264", "libx264", " avc1.64001F", "AVC"):
        srv, tools, v = run(go(vcodec, mp4("hvc1")))  # named, so the header doesn't decide
        assert not isinstance(v, Exception) and v.data == mp4("hvc1") and v.format == "http-main", vcodec
        assert srv.paths == ["/main.mp4"]
        no_tools(tools)
    for vcodec in ("", "unknown", "Unknown "):
        _, _, v = run(go(vcodec, mp4("avc1")))
        assert not isinstance(v, Exception) and v.data == mp4("avc1"), vcodec
        srv, tools, err = run(go(vcodec, mp4("hvc1")))
        assert isinstance(err, NoH264) and srv.paths == ["/main.mp4"], vcodec  # 15 minutes: no offer
        no_tools(tools)
    srv, _, err = run(go("H.265", mp4("avc1")))
    assert isinstance(err, NoH264) and srv.paths == []


@pytest.mark.parametrize(
    "data",
    [b"the whole video", mp4("hvc1")[:-40], FTYP + box("moov", track("soun", "mp4a")), mp4("avc1"), mp4("avc3")],
    ids=["not an MP4", "cut in its header", "sound alone", "H.264", "H.264, parameters in the stream"],
)
def test_fetch_keeps_unreadable_header(tmp_path, data):
    # A file whose header doesn't say is posted, as every file was before the header was read.
    async def go():
        async with serving(Server({"/prog.mp4": data})) as srv:
            tools = FakeTools(info_json(srv.url), secs="10.0\n", remuxed=b"remuxed")
            return srv, tools, await fetcher(tools, tmp_path).fetch("https://www.instagram.com/reel/AbC_1-x/", 20 << 20)

    srv, tools, v = run(go())
    assert v.data == data and v.how == "progressive" and len(srv.paths) == 1
    no_tools(tools)


def test_fetch_other_codec_falls_to_renditions(tmp_path):
    # The whole file is HEVC, and H.264 only comes as a rendition with its sound apart.
    def answer(base: str, audio: bool) -> str:
        def entry(id_, vcodec, acodec):
            return {
                "format_id": id_,
                "url": f"{base}/{id_}.mp4",
                "protocol": "https",
                "vcodec": vcodec,
                "acodec": acodec,
                "width": 720,
                "height": 1280,
                "tbr": 800,
            }

        fs = [entry("whole", "hev1.1.6.L93.B0", "mp4a.40.2"), entry("rung", "avc1.64001f", "none")]
        if audio:
            fs.append(entry("sound", "none", "mp4a.40.2"))
        return json.dumps({"id": "x", "duration": 10, "formats": fs})

    async def go(audio: bool, ffmpeg: bool):
        async with serving(Server()) as srv:
            tools = FakeTools(answer(srv.url, audio), remuxed=b"remuxed")
            try:
                v = await fetcher(tools, tmp_path, ffmpeg=ffmpeg).fetch("https://video.example/v/1", 20 << 20)
            except MediaError as e:
                v = e
            return srv, tools, v

    srv, _, v = run(go(True, True))
    assert not isinstance(v, Exception) and v.data == b"remuxed" and v.how == "dash 720x1280 800 kbps + audio"
    assert srv.paths == []
    _, _, err = run(go(True, False))
    assert "no ffmpeg to join them" in str(err) and not isinstance(err, TooBig)
    # The whole file has sound, so a rendition without any isn't the video: no silent copies.
    _, _, err = run(go(False, True))
    assert isinstance(cause_of(err), NoH264) and "no separate audio track" in str(err)


# The tools' output and environment


def write_tail(limit: int, *chunks: str) -> StderrTail:
    t = StderrTail(limit)
    for c in chunks:
        t.write(c.encode())
    return t


def test_stderr_tail():
    assert write_tail(100, "frame=1\n", "boom\n").text() == "frame=1\nboom\n"
    assert write_tail(13, "frame=1\nboom\n").text() == "frame=1\nboom\n"
    # Of more, the end is kept, from the start of a line, however it was written.
    line = "error while decoding MB\n"
    whole = line * 20_000 + "the last line\n"
    for size in (len(whole), 4096, 7):
        t = write_tail(1000, *(whole[i : i + size] for i in range(0, len(whole), size)))
        assert len(t.buf) <= 2 * 1000 + size
        got = t.text()
        assert 1000 - len(line) <= len(got) <= 1000
        assert got.startswith(line) and got.endswith(line + "the last line\n")
        assert last_line(got) == "the last line"
    # A line that lost its start is left out: half an address isn't recognized as one.
    signed = "https://cdn.test/v.mp4?sig=made-up-signature-"
    t = write_tail(64, "x\n", signed + "s" * 30 + ": Server returned 403\n", "Error opening input\n")
    assert t.text() == "Error opening input\n"
    assert write_tail(40, signed + ": Server returned 403 Forbidden\n").text() == ""
    assert write_tail(40, signed + ": Server returned 403 Forbidden").text() == ""

    # When a mention of cookies is gone, what came after it may still be there: none of it is used.
    mention, secret = "set option cookies to value\n", "sid=SECRET;\n"
    for most in range(len(secret), len(mention) + len(secret)):
        assert write_tail(most, mention, secret).text() == ""
        assert write_tail(most, "Set-COOKIE: a\n", "x" * (3 * most) + "\n", secret).text() == ""
    got = write_tail(len(mention) + len(secret), "x\n", mention, secret).text()
    assert got == mention + secret and last_line(got) == "set option"


def test_stderr_tail_edges():
    # Exactly as much as it keeps: nothing is gone, so no line lost its start.
    assert write_tail(5, "ab\ncd").text() == "ab\ncd"
    # What's left starts with a line break: only that goes.
    assert write_tail(6, "xx\nlast\n").text() == "last\n"
    # A mention of cookies that starts right where the output was cut is kept, and still ends it.
    got = write_tail(len("cookies: a\n"), "x\n", "cookies: a\n").text()
    assert got == "cookies: a\n" and last_line(got) == ""
    t = StderrTail(100)
    t.write(b"bad \xff byte\n")
    assert t.text() == "bad \ufffd byte\n"


def test_last_line_is_short():
    assert last_line("frame=1\n" + "x" * 400 + "\n") == "x" * 300


def test_tool_env_drops_the_secrets():
    env = {
        "PATH": "/usr/bin",
        "CIABOT_TOKEN": "made-up-token",
        "discord_token": "made-up-token",
        "CIABOT_SECRET": "s",
        "CIABOT_OPENROUTER_KEY": "k",
        "DISCORD_TOKEN_FILE": "/x",
        "HTTPS_PROXY": "http://proxy.test",
        "EMPTY": "",
    }
    assert tool_env(env) == {
        "PATH": "/usr/bin",
        "DISCORD_TOKEN_FILE": "/x",
        "HTTPS_PROXY": "http://proxy.test",
        "EMPTY": "",
    }


@pytest.mark.skipif(not Path("/bin/sh").exists(), reason="needs a shell")
def test_tools_never_see_the_token(monkeypatch):
    monkeypatch.setenv("CIABOT_TOKEN", "made-up-token")
    monkeypatch.setenv("CIABOT_TEST_MARK", "1")
    out = run(media.run_command("sh", "-c", "env")).decode()
    assert "made-up-token" not in out and "CIABOT_TEST_MARK=1" in out


def test_fixtures_hold_no_real_address():
    # The answers come from real posts: every address is on the made-up CDN or the made-up site.
    for path in FIXTURES.glob("*.json"):
        text = path.read_text()
        for m in re.finditer(r"[a-z][a-z0-9+.-]*://[^\"\s/]*", text, re.IGNORECASE):
            assert m.group(0).lower() in ("https://cdn.test", "https://www.site.test"), (path.name, m.group(0))


def test_a_64_bit_size_is_read_whole():
    # 2**56 more than the box holds: reading only its low seven bytes would make it fit.
    size = (1 << 56) + 24
    data = b"\x00\x00\x00\x01moov" + struct.pack(">Q", size) + bytes(8)
    assert media._next_box(memoryview(data)) is None
    data = b"\x00\x00\x00\x01moov" + struct.pack(">Q", 24) + bytes(8)
    assert media._next_box(memoryview(data))[0] == b"moov"


def test_the_smallest_size_over_the_limit_is_reported():
    def f(id_, height, size):
        return Format(
            id=id_, url="https://cdn.test/" + id_, protocol="https", vcodec="h264", acodec="aac",
            width=height, height=height, tbr=100, filesize=size,
        )  # fmt: skip

    # The better file is the smaller one here, so the smallest isn't the last one seen.
    got, too_big, _ = candidates([f("hd", 720, 2000), f("sd", 480, 3000)], 1000)
    assert got == [] and too_big == 2000
