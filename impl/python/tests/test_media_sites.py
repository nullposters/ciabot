"""Which of yt-dlp's extractors read a link, where yt-dlp is sent, and how share links are followed
(media_sites.py), as the Go bot's sites_test.go checks them."""

from __future__ import annotations

import asyncio

import pytest
from aiohttp import web

from ciabot import media_sites
from ciabot.media import Fetcher, MediaError, TooBig, Tools
from ciabot.media_sites import DEFAULT_SITE, FACEBOOK_EXTRACTORS, LinkError, redirect_target, site_for, split_link
from tests.conftest import run
from tests.test_media import FakeTools, Server, serving

TIKTOK = "TikTok,vm.tiktok"


class FakeRedirects:
    """Answers the request for a share link's redirect with location, and records what was asked."""

    def __init__(self, location: str = "", error: LinkError | None = None):
        self.answer, self.error = location, error
        self.asked: list[str] = []

    async def __call__(self, asked: str) -> str:
        self.asked.append(asked)
        if self.error:
            raise self.error
        if self.answer is None:
            raise AssertionError("no request was expected")
        return self.answer


def asked(link: str, redirects: FakeRedirects | None = None) -> tuple[str, str]:
    """Fetches link with a yt-dlp that fails, and returns what yt-dlp was asked: the extractors it
    may use and the address."""

    async def fail_redirect(_asked: str) -> str:
        raise AssertionError("no request for a redirect was expected")

    class Failing(FakeTools):
        async def run(self, name, *args):
            self.commands.append([name, *args])
            raise MediaError("yt-dlp: exit status 1: ERROR: no")

    tools = Failing()
    f = Fetcher(Tools("yt-dlp", "ffmpeg", "ffprobe"), run=tools.run, location=redirects or fail_redirect)
    with pytest.raises(MediaError):
        run(f.fetch(link, 20 << 20))
    [yt] = tools.ran("yt-dlp")
    assert yt[-2] == "--"
    return yt[yt.index("--use-extractors") + 1], yt[-1]


PAGE = "https://www.tiktok.com/@someone/video/7000000000000000001"


@pytest.mark.parametrize(
    "link, want",
    [
        (PAGE, PAGE),
        ("https://tiktok.com/@someone/video/7000000000000000001", PAGE),
        ("https://m.tiktok.com/@someone/video/7000000000000000001", PAGE),
        ("https://m.tiktok.com/v/7000000000000000001.html", "https://www.tiktok.com/@/video/7000000000000000001"),
        ("https://tiktok.com/v/7000000000000000001.html", "https://www.tiktok.com/@/video/7000000000000000001"),
        ("https://vm.tiktok.com/ZSmadeUp1/", "https://vm.tiktok.com/ZSmadeUp1/"),
        ("https://vt.tiktok.com/ZSmadeUp1/", "https://vt.tiktok.com/ZSmadeUp1/"),
        ("https://www.tiktok.com/t/ZSmadeUp1/", "https://www.tiktok.com/t/ZSmadeUp1/"),
        ("https://tiktok.com/t/ZSmadeUp1/", "https://www.tiktok.com/t/ZSmadeUp1/"),
        (
            "https://m.tiktok.com/v/7000000000000000001.html?lang=en#top",
            "https://www.tiktok.com/@/video/7000000000000000001?lang=en#top",
        ),
        ("HTTP://TikTok.com/@someone/video/7000000000000000001", PAGE),
        ("https://m.tiktok.com/v/abc.html", "https://www.tiktok.com/v/abc.html"),
    ],
)
def test_tiktok_link_shapes(link, want):
    # yt-dlp reads a video's page on www.tiktok.com only, and short links at vm., vt. and www's /t/.
    assert asked(link) == (TIKTOK, want)


@pytest.mark.parametrize(
    "link, want",
    [
        ("https://www.tiktok.com/@someone", None),
        ("https://www.tiktok.com/@someone/live", None),
        ("https://www.tiktok.com/@someone/photo/7000000000000000001", None),
        ("https://tiktok.com/@someone", "https://www.tiktok.com/@someone"),
        ("http://m.tiktok.com/@someone/live", "https://www.tiktok.com/@someone/live"),
        ("https://www.tiktok.com/@u/live%zz", None),
        ("https://WWW.TIKTOK.COM/@someone/live", None),
        # Not links the bot builds: left as they are.
        ("https://tiktok.com:443/@someone/live", None),
        ("https://user:pw@tiktok.com/@someone/live", None),
        ("https://tiktok.com./@someone/live", None),
        ("https://live.tiktok.com/x", None),
    ],
)
def test_tiktok_only_video_extractors_run(link, want):
    # A profile link would upload the account's newest video, and a live link would hold the upload
    # slot until it timed out. Their extractors never run, however the link is written.
    assert asked(link) == (TIKTOK, want or link)


@pytest.mark.parametrize(
    "link",
    [
        "https://www.instagram.com/reel/AbC_1-x/",
        "https://nottiktok.com/@someone/live",
        "https://tiktok.com.site.example/@someone/live",
        "https://site.example/https://www.tiktok.com/@someone/live",
        "www.tiktok.com/@someone/live",  # no scheme: not a link the bot builds
    ],
)
def test_other_sites_keep_their_links(link):
    assert asked(link) == ("default,-generic", link)


@pytest.mark.parametrize(
    "link, parts",
    [
        ("https://www.tiktok.com/@someone/video/1", ("www.tiktok.com", "www.tiktok.com", "/@someone/video/1", "")),
        ("https://vm.tiktok.com/ZSmadeUp1/?k=v#f", ("vm.tiktok.com", "vm.tiktok.com", "/ZSmadeUp1/", "?k=v#f")),
        ("HTTP://WWW.TikTok.COM/x", ("WWW.TikTok.COM", "www.tiktok.com", "/x", "")),
        ("https://tiktok.com", ("tiktok.com", "tiktok.com", "", "")),
        ("https://tiktok.com?k=v", ("tiktok.com", "tiktok.com", "", "?k=v")),
        ("https://tiktok.com#f?x", ("tiktok.com", "tiktok.com", "", "#f?x")),
        ("https://tiktok.com/a#f?x", ("tiktok.com", "tiktok.com", "/a", "#f?x")),
        ("https://tiktok.com:443/a", ("tiktok.com:443", "tiktok.com", "/a", "")),
        ("https://user:pw@tiktok.com/a", ("user:pw@tiktok.com", "tiktok.com", "/a", "")),
        ("https://a@b@tiktok.com:1:2/a", ("a@b@tiktok.com:1:2", "tiktok.com", "/a", "")),
        ("https://tiktok.com../a", ("tiktok.com..", "tiktok.com", "/a", "")),
        ("https://www.tiktok.com/@u/live%zz", ("www.tiktok.com", "www.tiktok.com", "/@u/live%zz", "")),
        ("https:///a", ("", "", "/a", "")),
        ("https://XTikTok.comX./aXb?X#X", ("XTikTok.comX.", "xtiktok.comx", "/aXb", "?X#X")),
    ],
)
def test_split_link(link, parts):
    got = split_link(link)
    assert got is not None and (got.authority, got.host, got.path, got.tail) == parts


@pytest.mark.parametrize(
    "link", ["", "tiktok.com/a", "//tiktok.com/a", "ftp://tiktok.com/a", " https://tiktok.com/a", "https:/tiktok.com/a"]
)
def test_split_link_needs_a_scheme(link):
    assert split_link(link) is None


def test_site_for():
    for host in ("tiktok.com", "www.tiktok.com", "m.tiktok.com", "vm.tiktok.com", "vt.tiktok.com", "a.b.tiktok.com"):
        s = site_for(host)
        assert s.extractors == TIKTOK and s.no_pairing and s.rewrite
    for host in ("facebook.com", "www.facebook.com", "m.facebook.com", "fb.watch", "www.fb.watch"):
        s = site_for(host)
        assert s.extractors == FACEBOOK_EXTRACTORS and s.redirect and not s.rewrite and not s.no_pairing
    for host in (
        "",
        "instagram.com",
        "nottiktok.com",
        "tiktok.com.site.example",
        "tiktok.co",
        "com",
        "notfacebook.com",
        "facebook.com.site.example",
        "xfb.watch",
        "fb.watch.site.example",
        "watch",
    ):
        assert site_for(host) == DEFAULT_SITE


REEL = "https://www.facebook.com/reel/1000000000000001/"
VIDEO = "https://www.facebook.com/somepage/videos/1000000000000002/"
WATCH = "https://www.facebook.com/watch/?v=1000000000000003"
SHARE = "https://www.facebook.com/share/r/MadeUpCode1/"


@pytest.mark.parametrize(
    "link",
    [
        REEL,
        "https://www.facebook.com/reel/1000000000000001",
        VIDEO,
        WATCH,
        "https://m.facebook.com/reel/1000000000000001/",
        "https://facebook.com/somepage/videos/1000000000000002/",
        "https://www.facebook.com/watch/?v=1000000000000003&mibextid=made-up",
        "https://www.facebook.com/somepage",
        "https://www.facebook.com/share/p/MadeUpCode1/",  # a shared post
        "https://www.facebook.com/share/r/MadeUpCode1/x/",  # more path than a share link has
        "https://www.facebook.com/share/",
        "https://www.facebook.com/share/r/Made%2FUp/",
        "https://www.facebook.com/share/r/Made.Up/",
        "https://www.facebook.com/share/r/" + "a" * 65 + "/",
        "https://www.facebook.com/SHARE/r/MadeUpCode1/",
        "https://www.facebook.com:443/share/r/MadeUpCode1/",  # not a link the bot builds
        "https://user@www.facebook.com/share/r/MadeUpCode1/",  # nor this
        "https://fb.watch/",
        "https://fb.watch/MadeUpCode1/more/",
        "https://fb.watch/Made.Up/",
        "https://fb.watch:443/MadeUpCode1/",
        "https://www.facebook.com/flx/warn/?u=https%3A%2F%2Fsite.example%2Fx",
        "https://m.facebook.com/flx/warn/?u=http%3A%2F%2F127.0.0.1%2Fx",
    ],
)
def test_facebook_links_fetched_as_they_are(link):
    # Only the extractors for a video and a reel: the one for /flx/warn/ would fetch any address.
    r = FakeRedirects(REEL)
    assert asked(link, r) == (FACEBOOK_EXTRACTORS, link)
    assert r.asked == []


@pytest.mark.parametrize(
    "link, asks, location, want",
    [
        (
            SHARE,
            SHARE,
            REEL + "?rdid=made-up&share_url=https%3A%2F%2Fwww.facebook.com%2Fshare%2Fr%2FMadeUpCode1%2F",
            REEL,
        ),
        (
            "https://www.facebook.com/share/v/MadeUp-_2/",
            "https://www.facebook.com/share/v/MadeUp-_2/",
            VIDEO + "?rdid=made-up",
            VIDEO,
        ),
        (
            "https://www.facebook.com/share/MadeUpCode3/",
            "https://www.facebook.com/share/MadeUpCode3/",
            VIDEO + "?rdid=made-up#",
            VIDEO,
        ),
        ("https://www.facebook.com/share/r/MadeUpCode1", SHARE, REEL, REEL),
        (SHARE + "?mibextid=made-up&u=https%3A%2F%2Fsite.example#top", SHARE, REEL, REEL),
        ("https://m.facebook.com/share/r/MadeUpCode1/", SHARE, REEL, REEL),
        ("https://facebook.com/share/r/MadeUpCode1/", SHARE, REEL, REEL),
        ("HTTP://WWW.Facebook.com/share/r/MadeUpCode1/", SHARE, REEL, REEL),
        ("https://www.facebook.com/share/v/", "https://www.facebook.com/share/v/", REEL, REEL),
        (SHARE, SHARE, "/reel/1000000000000001/?rdid=made-up", REEL),
        (
            SHARE,
            SHARE,
            "https://m.facebook.com/reel/1000000000000001/?rdid=made-up",
            "https://m.facebook.com/reel/1000000000000001/",
        ),
        ("https://fb.watch/MadeUpCode4/", "https://fb.watch/MadeUpCode4/", WATCH + "&ref=sharing&extid=made-up", WATCH),
        ("https://fb.watch/MadeUpCode4", "https://fb.watch/MadeUpCode4/", VIDEO + "?extid=made-up", VIDEO),
        ("https://www.fb.watch/MadeUpCode4/?x=1", "https://fb.watch/MadeUpCode4/", VIDEO, VIDEO),
    ],
)
def test_facebook_share_links(link, asks, location, want):
    r = FakeRedirects(location)
    assert asked(link, r) == (FACEBOOK_EXTRACTORS, want)
    assert r.asked == [asks]


@pytest.mark.parametrize(
    "location",
    [
        "http://www.facebook.com/reel/1000000000000001/",
        "https://evil.example/reel/1000000000000001/",
        "https://facebook.com.evil.example/reel/1",
        "https://evilfacebook.com/reel/1",
        "https://user:pw@www.facebook.com/reel/1",
        "https://www.facebook.com@evil.example/reel/1",
        "https://www.facebook.com:8443/reel/1",
        "https://www.facebook.com:443/reel/1",
        "//evil.example/x",
        "https://evil.example;.facebook.com/x",
        "https://evil.example,.facebook.com/x",
        "https://evil.example<x>.facebook.com/x",
        "https://evil.example。.facebook.com/x",
        "https://evil.example%E3%80%82.facebook.com/x",
        "https://www.facebook.com./reel/1",
        "https://127.0.0.1/reel/1",
        "https:///reel/1",
        "https:reel/1",
        "ftp://www.facebook.com/reel/1",
        "javascript:alert(1)",
        "https://www.facebook.com /reel/1",
        "https://www.facebook.com/reel/%zz",
        "https://[::1]/reel/1",
        "https://www.facebook.com:x/reel/1",
        "https://www.facebook.com/reel/ 1",
        "https://www.facebook.com/reel/1\t2",
        "https://www.facebook.com/reel/1\x7f",
    ],
)
def test_redirect_target_refused(location):
    assert redirect_target(SHARE, location) is None
    tools = FakeTools('{"id": "x"}')
    r = FakeRedirects(location)
    f = Fetcher(Tools("yt-dlp", "ffmpeg", "ffprobe"), run=tools.run, location=r)
    with pytest.raises(MediaError) as e:
        run(f.fetch(SHARE, 20 << 20))
    assert str(e.value) == "share link: it leads somewhere that isn't a page on Facebook"
    assert not isinstance(e.value, TooBig)
    assert r.asked == [SHARE] and tools.commands == []


def test_redirect_target_edges():
    # A redirect within fb.watch leads nowhere on Facebook.
    assert redirect_target("https://fb.watch/MadeUpCode4/", "/reel/1000000000000001/") is None
    # An empty port is no port.
    assert redirect_target(SHARE, "https://www.facebook.com:/reel/1") == "https://www.facebook.com/reel/1"


@pytest.mark.parametrize(
    "location, want",
    [
        (
            "https://www.facebook.com/reel/1000000000000001/?rdid=made-up&share_url=https%3A%2F%2Fwww.facebook.com",
            REEL,
        ),
        ("https://www.facebook.com/somepage/videos/1000000000000002/?rdid=made-up#top", VIDEO),
        ("https://www.facebook.com/watch/?v=1000000000000003&ref=sharing&extid=made-up", WATCH),
        (
            "https://www.facebook.com/watch?ref=sharing&v=1000000000000003&extid=made-up",
            "https://www.facebook.com/watch?v=1000000000000003",
        ),
        ("https://www.facebook.com/watch/?v=1000000000000003%26u%3Dx&ref=sharing", "https://www.facebook.com/watch/"),
        ("https://www.facebook.com/watch/?v=" + "1" * 33, "https://www.facebook.com/watch/"),
        ("https://www.facebook.com/watch/?ref=sharing", "https://www.facebook.com/watch/"),
        # Only the first v counts, even when it's empty.
        ("https://www.facebook.com/watch/?v=&v=1000000000000003", "https://www.facebook.com/watch/"),
        ("https://www.facebook.com/reel/1000000000000001/?v=1000000000000003", REEL),
        ("https://www.facebook.com/watch/live/?v=1000000000000003", "https://www.facebook.com/watch/live/"),
        ("/reel/1000000000000001/?rdid=made-up", REEL),
        ("?rdid=made-up", SHARE),
        ("/share/../reel/1000000000000001/?rdid=made-up", REEL),
        ("https://m.facebook.com/reel/1000000000000001/?rdid=made-up", "https://m.facebook.com/reel/1000000000000001/"),
        ("https://facebook.com/reel/1000000000000001/?rdid=made-up", "https://facebook.com/reel/1000000000000001/"),
        ("HTTPS://WWW.FACEBOOK.COM/reel/1000000000000001/?rdid=made-up", REEL),
        (
            "https://www.facebook.com/reel/1000000000000001%3Frdid=made-up%23x",
            "https://www.facebook.com/reel/1000000000000001%3Frdid=made-up%23x",
        ),
        (
            "https://www.facebook.com/some%20page/videos/1000000000000002/",
            "https://www.facebook.com/some%20page/videos/1000000000000002/",
        ),
        (
            "https://www.facebook.com/login/?next=https%3A%2F%2Fwww.facebook.com%2Fshare",
            "https://www.facebook.com/login/",
        ),
    ],
)
def test_redirect_target_drops_tracking(location, want):
    assert redirect_target(SHARE, location) == want


class RedirectServer(Server):
    """Answers /a with a redirect, /half and /big with one under a big header and status line, /slow
    once release is set, /page with a page."""

    def __init__(self):
        super().__init__()
        self.hosts: list[str] = []
        self.release = asyncio.Event()

    async def handle(self, request: web.Request) -> web.StreamResponse:
        self.headers.append(dict(request.headers))
        self.hosts.append(request.host)
        if request.path == "/a":
            return web.Response(status=302, headers={"Location": "/b?rdid=made-up"}, text="a page")
        if request.path in ("/half", "/big"):
            filler = "x" * (
                media_sites.MAX_REDIRECT_HEADER // 2 if request.path == "/half" else 2 * media_sites.MAX_REDIRECT_HEADER
            )
            return web.Response(status=302, reason=filler, headers={"Location": "/b", "X-Filler": filler})
        if request.path == "/slow":
            await self.release.wait()
        if request.path.startswith("/status/"):
            status = int(request.path.rsplit("/", 1)[1])
            loc = request.query.get("to")
            return web.Response(status=status, headers={"Location": loc} if loc else {})
        return web.Response(text="a page")


def test_location_asks_once_and_never_follows():
    async def go():
        srv = RedirectServer()
        async with serving(srv):
            loc = await media_sites.location(srv.url + "/a")
            half = await media_sites.location(srv.url + "/half")
            with pytest.raises(LinkError, match="failed"):
                await media_sites.location(srv.url + "/big")
            got = {}
            for status in (301, 302, 303, 307, 308, 200, 201, 300, 304, 404):
                try:
                    got[status] = await media_sites.location(f"{srv.url}/status/{status}?to=/x")
                except LinkError as e:
                    got[status] = str(e)
            with pytest.raises(LinkError, match="leads nowhere"):
                await media_sites.location(f"{srv.url}/status/302")
            return srv, loc, half, got

    srv, loc, half, got = run(go())
    assert loc == "/b?rdid=made-up" and half == "/b"
    # Only the one request for /a reached the server: the redirect isn't followed.
    first = srv.headers[0]
    assert "Cookie" not in first and first["User-Agent"] == media_sites.REDIRECT_USER_AGENT
    assert len(srv.headers) == 3 + 10 + 1
    assert {s: v for s, v in got.items() if v == "/x"}.keys() == {301, 302, 303, 307, 308}
    assert all(got[s] == "share link: it leads nowhere" for s in (200, 201, 300, 304, 404))


def test_location_gives_up_after_its_timeout(monkeypatch):
    monkeypatch.setattr(media_sites, "REDIRECT_TIMEOUT", 0.05)

    async def go():
        srv = RedirectServer()
        async with serving(srv):
            try:
                with pytest.raises(LinkError) as e:
                    await asyncio.wait_for(media_sites.location(srv.url + "/slow"), 2)
            finally:
                srv.release.set()
        return str(e.value)

    assert run(go()) == "share link: timed out"


def test_location_goes_through_the_proxy_the_environment_names(monkeypatch):
    for name in ("NO_PROXY", "no_proxy", "http_proxy"):
        monkeypatch.delenv(name, raising=False)

    async def go():
        srv = RedirectServer()
        async with serving(srv):
            monkeypatch.setenv("HTTP_PROXY", srv.url)
            loc = await media_sites.location("http://share.example/a")
        return srv, loc

    srv, loc = run(go())
    assert loc == "/b?rdid=made-up" and srv.hosts == ["share.example"]


def test_location_errors_hold_no_address():
    async def go():
        async with serving(Server()) as srv:
            url = srv.url
        await media_sites.location(url + "/share/r/secret-code/")  # the server is gone

    with pytest.raises(LinkError) as e:
        run(go())
    assert str(e.value) == "share link: the request for where it leads failed"
