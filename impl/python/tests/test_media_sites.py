"""Which links the fetcher reads, what yt-dlp is given for them, and how short links are followed
(media_sites.py), as the Go bot's sites_test.go checks them."""

from __future__ import annotations

import asyncio
import json

import pytest
from aiohttp import web

from ciabot import media_sites
from ciabot.media import Fetcher, MediaError, Tools
from ciabot.media_sites import FACEBOOK_EXTRACTORS, SITES, LinkError, covers, redirect_target, site_for, split_link
from tests.conftest import run
from tests.media_fakes import FakeTools, Server, local_net, mp4, serving


class FakeRedirects:
    """Answers the request for a short link's redirect with location, and records what was asked."""

    def __init__(self, location: str = "", error: LinkError | None = None):
        self.answer, self.error = location, error
        self.asked: list[str] = []

    async def __call__(self, asked: str) -> str:
        self.asked.append(asked)
        if self.error:
            raise self.error
        return self.answer


async def no_redirect(asked: str) -> str:
    raise AssertionError(f"asked where {asked} leads")


class Failing(FakeTools):
    """A yt-dlp that fails, as for a post that isn't there."""

    async def run(self, tool, *args):
        self.commands.append([tool.path, *args])
        raise MediaError("yt-dlp: exit status 1: ERROR: no")


def asked(link: str, redirects=no_redirect) -> tuple[str, str]:
    """Fetches link with a yt-dlp that fails, and returns what yt-dlp was asked: the extractors it
    may use and the address, last, after --."""
    tools = Failing()
    f = Fetcher(Tools("yt-dlp", "ffmpeg", "ffprobe"), run=tools.run, location=redirects)
    with pytest.raises(MediaError, match="ERROR: no"):
        run(f.fetch(link, 20 << 20))
    [yt] = tools.ran("yt-dlp")
    assert yt[-2] == "--"
    return yt[yt.index("--use-extractors") + 1], yt[-1]


def refused(link: str, redirects=no_redirect) -> str:
    """Fetches link, which has to fail before yt-dlp runs, and returns why."""
    tools = FakeTools('{"id": "x"}')
    f = Fetcher(Tools("yt-dlp", "ffmpeg", "ffprobe"), run=tools.run, location=redirects)
    with pytest.raises(MediaError) as e:
        run(f.fetch(link, 20 << 20))
    assert tools.commands == [], link
    return str(e.value)


REEL = "https://www.instagram.com/reel/AbC_1-x/"
TIKTOK = "https://www.tiktok.com/@someone/video/7000000000000000001"
UNNAMED = "https://www.tiktok.com/@/video/7000000000000000001"
FB_REEL = "https://www.facebook.com/reel/1000000000000001/"
FB_VIDEO = "https://www.facebook.com/somepage/videos/1000000000000002/"
WATCH = "https://www.facebook.com/watch/?v=1000000000000003"
REDDIT = "https://www.reddit.com/r/some_sub/comments/1abc2d/"
POST = "https://x.com/i/status/1000000000000000005/video/"
SHARE = "https://www.facebook.com/share/r/MadeUpCode1/"


@pytest.mark.parametrize(
    "link, extractors, want",
    [
        (REEL, "Instagram", REEL),
        ("https://instagram.com/reels/AbC_1-x", "Instagram", REEL),
        ("https://www.instagram.com/some.one/reel/AbC_1-x/", "Instagram", REEL),
        ("https://m.instagram.com/p/AbC_1-x/?img_index=2", "Instagram", "https://www.instagram.com/p/AbC_1-x/"),
        ("https://www.instagram.com/tv/AbC_1-x/", "Instagram", "https://www.instagram.com/tv/AbC_1-x/"),
        (REEL + "c/1000000000000009/", "Instagram", REEL),
        ("https://www.instagram.com/p/AbC_1-x/embed/captioned/", "Instagram", "https://www.instagram.com/p/AbC_1-x/"),
        (TIKTOK, "TikTok", TIKTOK),
        ("HTTP://TikTok.com/@someone/video/7000000000000000001", "TikTok", TIKTOK),
        ("https://m.tiktok.com/@someone/video/7000000000000000001/?lang=en#top", "TikTok", TIKTOK),
        ("https://m.tiktok.com/v/7000000000000000001.html?lang=en", "TikTok", UNNAMED),
        ("https://www.tiktok.com/embed/v2/7000000000000000001", "TikTok", UNNAMED),
        ("https://www.tiktok.com/share/video/7000000000000000001/", "TikTok", UNNAMED),
        (FB_REEL, FACEBOOK_EXTRACTORS, FB_REEL),
        ("https://m.facebook.com/reel/1000000000000001", FACEBOOK_EXTRACTORS, FB_REEL),
        (FB_VIDEO, FACEBOOK_EXTRACTORS, FB_VIDEO),
        ("https://facebook.com/somepage/videos/a-title/1000000000000002/", FACEBOOK_EXTRACTORS, FB_VIDEO),
        (
            "https://www.facebook.com/caf%C3%A9/videos/1000000000000002/",
            FACEBOOK_EXTRACTORS,
            "https://www.facebook.com/caf%C3%A9/videos/1000000000000002/",
        ),
        (
            "https://www.facebook.com/somepage/posts/pfbid0MadeUp",
            FACEBOOK_EXTRACTORS,
            "https://www.facebook.com/somepage/posts/pfbid0MadeUp/",
        ),
        (
            "https://www.facebook.com/groups/some.group/permalink/1000000000000004/",
            FACEBOOK_EXTRACTORS,
            "https://www.facebook.com/groups/some.group/permalink/1000000000000004/",
        ),
        (
            "https://www.facebook.com/groups/12/posts/d41d8cd9/1000000000000004/",
            FACEBOOK_EXTRACTORS,
            "https://www.facebook.com/groups/12/posts/1000000000000004/",
        ),
        (WATCH + "&mibextid=made-up", FACEBOOK_EXTRACTORS, WATCH),
        ("https://www.facebook.com/watch?ref=x&v=1000000000000003", FACEBOOK_EXTRACTORS, WATCH),
        (
            "https://m.facebook.com/story.php?story_fbid=pfbid0MadeUp&id=12&x=1",
            FACEBOOK_EXTRACTORS,
            "https://www.facebook.com/permalink.php?story_fbid=pfbid0MadeUp&id=12",
        ),
        ("https://www.facebook.com/watch/live/?v=1000000000000003", FACEBOOK_EXTRACTORS, WATCH),
        ("https://www.facebook.com/video.php?v=1000000000000003", FACEBOOK_EXTRACTORS, WATCH),
        ("https://www.reddit.com/r/some_sub/comments/1abc2d/a_title/", "Reddit", REDDIT),
        ("https://old.reddit.com/r/some_sub/comments/1abc2d", "Reddit", REDDIT),
        ("https://reddit.com/comments/1abc2d/", "Reddit", "https://www.reddit.com/comments/1abc2d/"),
        ("https://twitter.com/someone/status/1000000000000000005", "twitter", POST + "1"),
        ("https://x.com/i/web/status/1000000000000000005?s=20", "twitter", POST + "1"),
        ("https://mobile.x.com/someone/status/1000000000000000005/video/2", "twitter", POST + "2"),
        ("https://x.com/someone/status/1000000000000000005/photo/3", "twitter", POST + "3"),
        ("https://x.com/statuses/1000000000000000005", "twitter", POST + "1"),
        ("https://x.com/someone/status/1000000000000000005/video/0", "twitter", POST + "1"),
    ],
)
def test_page_addresses(link, extractors, want):
    # yt-dlp gets an address made of the ids in a link, with the one site's extractors.
    assert asked(link) == (extractors, want)
    assert covers(link)


@pytest.mark.parametrize(
    "link",
    [
        *("", "https://", "https:///reel/x", "www.instagram.com/reel/x/", "ftp://www.instagram.com/reel/x/"),
        "https://www.instagram.com/someone/",
        "https://www.instagram.com/stories/someone/1/",
        "https://www.instagram.com/reels/audio/1/",
        "https://www.instagram.com/reel/a%2Fb/",
        "https://www.instagram.com/share/reel/x/",
        "https://www.instagram.com/share/p/x/",
        "https://www.instagram.com/reel/" + "a" * 65,
        "https://www.instagram.com:443/reel/x/",
        "https://user@www.instagram.com/reel/x/",
        "https://www.instagram.com./reel/x/",
        # Not a video: a profile link would upload the newest one, and a live one never ends.
        "https://www.tiktok.com/@someone",
        "https://www.tiktok.com/@someone/live",
        "https://www.tiktok.com/@someone/photo/7000000000000000001",
        "https://live.tiktok.com/x",
        "https://www.tiktok.com/x",
        "https://m.tiktok.com/v/abc.html",
        "https://vm.tiktok.com/t/ZSmadeUp1/",
        "https://vm.tiktok.com/a/b/",
        "https://www.facebook.com/somepage",
        "https://www.facebook.com/share/p/MadeUpCode1/",
        "https://www.facebook.com/share/r/MadeUpCode1/x/",
        "https://www.facebook.com/share/",
        "https://www.facebook.com/share/r/Made%2FUp/",
        "https://www.facebook.com/share/r/" + "a" * 65 + "/",
        "https://www.facebook.com/permalink.php?story_fbid=1",
        "https://www.facebook.com/permalink.php?id=1",
        "https://www.facebook.com/story.php?story_fbid=&id=1",
        "https://www.facebook.com/story.php?story_fbid=1%26u%3Dx&id=2",
        "https://www.facebook.com/watch/",
        "https://www.facebook.com/watch/?v=1%26u%3Dx",
        "https://www.facebook.com/watch/?v=" + "1" * 33,
        "https://www.facebook.com/flx/warn/?u=https%3A%2F%2Fsite.example%2Freel%2F1",
        "https://www.facebook.com/plugins/video.php?href=https%3A%2F%2Fsite.example",
        "https://www.facebook.com:443/share/r/MadeUpCode1/",
        "https://user@www.facebook.com/share/r/MadeUpCode1/",
        "https://fb.watch/",
        "https://fb.watch/MadeUpCode1/more/",
        "https://fb.watch/reel/1/",
        "https://www.reddit.com/r/some_sub/",
        "https://www.reddit.com/r/a%2Fb/comments/1abc2d/",
        "https://www.reddit.com/r/some_sub/s/MadeUp/",
        "https://x.com/someone",
        "https://x.com/i/broadcasts/1abc",
        "https://x.com/i/events/1",
        "https://twitter.com/i/cards/tfw/v1/1",
        "https://x.com/i/spaces/1AbCdEfGhIjKl",
        # Sites that aren't covered.
        "https://bsky.app/profile/someone.example/post/3abc",
        "https://site.example/reel/x/",
        "https://video.site.example/v/1",
        "https://notinstagram.com/reel/x/",
        "https://instagram.com.site.example/reel/x/",
        "https://site.example/https://www.instagram.com/reel/x/",
        "https://xfb.watch/MadeUpCode1/",
        "https://127.0.0.1/reel/x/",
    ],
)
def test_links_that_arent_videos(link):
    # These cost nothing: no request, and no yt-dlp.
    assert refused(link) == "not a link to a video on a site uploads cover"
    assert not covers(link)


def test_sites_name_their_extractors():
    # The full name of each extractor a site may use. Before one is added, its source has to be
    # read: see media_sites.SITES.
    known = {"Instagram", "TikTok", "facebook", "facebook:reel", "Reddit", "twitter"}
    for domain, site in SITES:
        assert set(site.extractors.split(",")) <= known, domain
        assert site.page or site.short, domain
    # A post on X can hold more than its video: only the video is read.
    tools = Failing()
    f = Fetcher(Tools("yt-dlp"), run=tools.run, location=no_redirect)
    with pytest.raises(MediaError):
        run(f.fetch("https://x.com/someone/status/1", 20 << 20))
    [yt] = tools.ran("yt-dlp")
    assert yt[yt.index("--use-extractors") - 1] == "--no-playlist"


def test_site_for():
    for host in ("tiktok.com", "www.tiktok.com", "m.tiktok.com", "vm.tiktok.com", "a.b.tiktok.com"):
        s = site_for(host)
        assert s and s.extractors == "TikTok" and s.no_pairing
    for host in ("facebook.com", "www.facebook.com", "fb.watch", "www.fb.watch"):
        s = site_for(host)
        assert s and s.extractors == FACEBOOK_EXTRACTORS and not s.no_pairing
    for host in (
        *("", "nottiktok.com", "tiktok.com.site.example", "tiktok.co", "com", "notfacebook.com"),
        *("xfb.watch", "fb.watch.site.example", "watch", "user@www.tiktok.com", "www.tiktok.com:443"),
    ):
        assert site_for(host) is None, host


@pytest.mark.parametrize(
    "link, host, path, query",
    [
        ("https://www.instagram.com/reel/x/", "www.instagram.com", "/reel/x/", {}),
        ("HTTP://WWW.Insta.COM", "www.insta.com", "", {}),
        ("https://a.test?v=1&v=2&w#f?x", "a.test", "", {"v": "1", "w": ""}),
        ("https://a.test/p/a%2Fb/?x=%26#/frag", "a.test", "/p/a%2Fb/", {"x": "&"}),
        ("https://u@a.test:8/p", "u@a.test:8", "/p", {}),
    ],
)
def test_split_link(link, host, path, query):
    parts = split_link(link)
    assert parts and (parts.host, parts.path, dict(parts.query)) == (host, path, query)


def test_split_link_needs_a_scheme():
    for link in ("", "www.a.test/x", "ftp://a.test/x", "https:/a.test"):
        assert split_link(link) is None


@pytest.mark.parametrize(
    "link, asks, location, want",
    [
        (
            SHARE,
            SHARE,
            FB_REEL + "?rdid=made-up&share_url=https%3A%2F%2Fwww.facebook.com%2Fshare%2Fr%2FMadeUpCode1%2F",
            FB_REEL,
        ),
        (
            "https://www.facebook.com/share/v/MadeUp-_2/",
            "https://www.facebook.com/share/v/MadeUp-_2/",
            FB_VIDEO + "?rdid=made-up",
            FB_VIDEO,
        ),
        (
            "https://www.facebook.com/share/MadeUpCode3/",
            "https://www.facebook.com/share/MadeUpCode3/",
            FB_VIDEO + "?rdid=made-up#",
            FB_VIDEO,
        ),
        ("https://www.facebook.com/share/r/MadeUpCode1", SHARE, FB_REEL, FB_REEL),
        (SHARE + "?mibextid=made-up&u=https%3A%2F%2Fsite.example#top", SHARE, FB_REEL, FB_REEL),
        ("https://m.facebook.com/share/r/MadeUpCode1/", SHARE, FB_REEL, FB_REEL),
        ("HTTP://WWW.Facebook.com/share/r/MadeUpCode1/", SHARE, FB_REEL, FB_REEL),
        ("https://www.facebook.com/share/v/", "https://www.facebook.com/share/v/", FB_REEL, FB_REEL),
        (SHARE, SHARE, "/reel/1000000000000001/?rdid=made-up", FB_REEL),
        (SHARE, SHARE, "/share/../reel/1000000000000001/?rdid=made-up", FB_REEL),
        (SHARE, SHARE, "https://www.facebook.com/share/./../reel/./1000000000000001/.", FB_REEL),
        (SHARE, SHARE, "https://m.facebook.com/reel/1000000000000001/?rdid=made-up", FB_REEL),
        (
            "https://fb.watch/MadeUpCode4/",
            "https://fb.watch/MadeUpCode4/",
            "https://www.facebook.com/watch?ref=sharing&v=1000000000000003&extid=made-up",
            WATCH,
        ),
        (
            "https://www.fb.watch/MadeUpCode4?x=1",
            "https://fb.watch/MadeUpCode4/",
            FB_VIDEO + "?extid=made-up",
            FB_VIDEO,
        ),
        ("https://vm.tiktok.com/ZSmadeUp1", "https://vm.tiktok.com/ZSmadeUp1/", TIKTOK + "?_r=1", TIKTOK),
        (
            "https://vt.tiktok.com/ZSmadeUp1/",
            "https://vt.tiktok.com/ZSmadeUp1/",
            "https://m.tiktok.com/v/7000000000000000001.html?_r=1",
            UNNAMED,
        ),
        ("https://tiktok.com/t/ZSmadeUp1/", "https://www.tiktok.com/t/ZSmadeUp1/", TIKTOK, TIKTOK),
    ],
)
def test_short_links(link, asks, location, want):
    # A short link is a redirect to the video's page. It's asked for once, at an address made of its
    # kind and code alone, and yt-dlp gets the page without what the site adds to follow people.
    r = FakeRedirects(location)
    assert asked(link, r)[1] == want
    assert r.asked == [asks] and covers(link)


def test_short_link_to_no_video():
    # A dead code leads to the site's front page; a share link to another share link goes no further.
    for link, location in [
        ("https://vm.tiktok.com/ZSmadeUp1/", "https://www.tiktok.com/?_r=1"),
        (SHARE, "https://www.facebook.com/share/v/MadeUpCode2/?rdid=made-up"),
    ]:
        r = FakeRedirects(location)
        assert refused(link, r) == "share link: it leads somewhere that isn't a video's page on its site"
        assert len(r.asked) == 1


FACEBOOK = site_for("facebook.com")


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
        "https://evil.example;.facebook.com/reel/1",
        "https://evil.example,.facebook.com/reel/1",
        "https://evil.example<x>.facebook.com/reel/1",
        "https://evil.example\u3002.facebook.com/reel/1",
        "https://evil.example%E3%80%82.facebook.com/reel/1",
        "https://www.facebook.com./reel/1",
        "https://127.0.0.1/reel/1",
        "https://[::1]/reel/1",
        "https:///reel/1",
        "https:reel/1",
        "https:/reel/1",
        "ftp://www.facebook.com/reel/1",
        "javascript:alert(1)",
        "https://www.facebook.com /reel/1",
        "https://www.facebook.com/reel/%zz",
        "https://www.facebook.com/reel/1\x7f",
        # In the query too, which the page drops.
        "https://www.facebook.com/reel/1/?a=b c",
        "https://www.facebook.com/reel/1/?a=\x7f",
        "https://www.facebook.com/reel/1/?a=\x01",
        "https://www.facebook.com:x/reel/1",
        "https://www.instagram.com/reel/MadeUp/",  # another site that's covered
        "https://www.facebook.com/watch/",  # the site's front page
        "https://www.facebook.com/login/?next=https%3A%2F%2Fwww.facebook.com%2Freel%2F1%2F",
        "https://www.facebook.com/flx/warn/?u=https%3A%2F%2Fsite.example%2Freel%2F1",
        "",
    ],
)
def test_redirect_target_refused(location):
    assert FACEBOOK and redirect_target(SHARE, location, FACEBOOK) is None
    # Through fetch: an error, and yt-dlp never hears of it.
    r = FakeRedirects(location)
    assert refused(SHARE, r).startswith("share link: ") and r.asked == [SHARE]


def test_redirect_target_edges():
    assert FACEBOOK
    # A relative Location stays on the host that was asked, and fb.watch has no pages of its own.
    assert redirect_target("https://fb.watch/MadeUpCode4/", "/reel/1000000000000001/", FACEBOOK) is None
    # An empty port is no port.
    assert redirect_target(SHARE, "https://www.facebook.com:/reel/1", FACEBOOK) == "https://www.facebook.com/reel/1/"
    # Only the first v counts, even when it's empty.
    assert redirect_target(SHARE, "https://www.facebook.com/watch/?v=&v=1000000000000003", FACEBOOK) is None


@pytest.mark.parametrize(
    "path, want",
    [
        ("/a/b", "/a/b"),
        ("/a/./b", "/a/b"),
        ("/a/../b", "/b"),
        ("/../a", "/a"),
        ("/a/b/..", "/a/"),
        ("/a/b/.", "/a/b/"),
        ("/a/..", "/"),
        ("/a/.././", "/"),
        ("/a/b/../", "/a/"),
        ("/", "/"),
    ],
)
def test_without_dots(path, want):
    assert media_sites._without_dots(path) == want


def test_short_link_failures_are_fixed_text():
    for error in ("share link: timed out", "share link: it leads nowhere"):
        assert refused(SHARE, FakeRedirects(error=LinkError(error))) == error


def test_twitter_video_after_photos(tmp_path):
    # A post has up to four attachments, photos and videos mixed: the first video is posted,
    # counting from the one the link names.
    page = POST
    for link, kinds, want, ok in [
        ("https://x.com/a/status/1000000000000000005", "vv", "1", True),
        ("https://x.com/a/status/1000000000000000005", "ppv", "123", True),
        ("https://x.com/a/status/1000000000000000005", "pppv", "1234", True),
        ("https://x.com/a/status/1000000000000000005/photo/2", "vppv", "234", True),
        ("https://x.com/a/status/1000000000000000005", "pp", "123", False),
        ("https://x.com/a/status/1000000000000000005", "pppp", "1234", False),
    ]:
        numbers = []

        async def go(link=link, kinds=kinds, numbers=numbers):
            async with serving(Server({"/v.mp4": mp4()})) as srv:
                answer = json.dumps(
                    {"id": "x", "formats": [{"format_id": "v", "url": srv.url + "/v.mp4", "protocol": "https"}]}
                )

                class Post(FakeTools):
                    async def run(self, tool, *args):
                        assert args[-1].startswith(page) and "--no-playlist" in args
                        n = int(args[-1][len(page) :])
                        numbers.append(str(n))
                        if n > len(kinds):
                            raise MediaError(f"yt-dlp: exit status 1: ERROR: [twitter] 1: Video #{n} is unavailable")
                        if kinds[n - 1] == "p":
                            raise MediaError(f"yt-dlp: exit status 1: ERROR: [twitter] 1: Media #{n} is not a video")
                        return answer.encode()

                f = Fetcher(Tools("yt-dlp"), run=Post().run, net=local_net(), temp_dir=str(tmp_path))
                try:
                    return await f.fetch(link, 20 << 20)
                except MediaError as e:
                    return e

        got = run(go())
        assert "".join(numbers) == want and (not isinstance(got, MediaError)) == ok, (link, kinds, got)


# The request for where a short link leads


class RedirectServer(Server):
    """Answers /a with a redirect, /half and /big with one under a big header and status line, /slow
    once release is set, /status/<code> with that status and the Location ?to= names."""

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


def location(asked: str):
    return media_sites.location(asked, local_net())


def test_location_asks_once_and_never_follows():
    async def go():
        srv = RedirectServer()
        async with serving(srv):
            loc = await location(srv.url + "/a")
            half = await location(srv.url + "/half")
            with pytest.raises(LinkError, match="failed"):
                await location(srv.url + "/big")
            got = {}
            for status in (301, 302, 303, 307, 308, 200, 201, 300, 304, 404):
                try:
                    got[status] = await location(f"{srv.url}/status/{status}?to=/x")
                except LinkError as e:
                    got[status] = str(e)
            with pytest.raises(LinkError, match="leads nowhere"):
                await location(f"{srv.url}/status/302")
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
                    await asyncio.wait_for(location(srv.url + "/slow"), 2)
            finally:
                srv.release.set()
        return str(e.value)

    assert run(go()) == "share link: timed out"


def test_location_takes_no_proxy_and_only_https(monkeypatch):
    for name in ("NO_PROXY", "no_proxy"):
        monkeypatch.delenv(name, raising=False)

    async def go():
        srv = RedirectServer()
        async with serving(srv):
            for name in ("HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"):
                monkeypatch.setenv(name, srv.url.replace("https:", "http:"))
            errors = []
            for asked in ("https://share.invalid/a", "http://127.0.0.1/a", srv.url.replace("https:", "http:") + "/a"):
                with pytest.raises(LinkError) as e:
                    await location(asked)
                errors.append(str(e.value))
        return srv, errors

    srv, errors = run(go())
    assert srv.hosts == [] and errors == ["share link: the request for where it leads failed"] * 3


def test_location_only_at_public_addresses():
    # The bot's own network refuses the test's server: it's on this machine.
    async def go():
        srv = RedirectServer()
        async with serving(srv):
            with pytest.raises(LinkError) as e:
                await media_sites.location(srv.url + "/a", media_sites.Net())
        return srv, str(e.value)

    srv, error = run(go())
    assert srv.hosts == [] and error == "share link: the request for where it leads failed"


def test_location_errors_hold_no_address():
    async def go():
        async with serving(Server()) as srv:
            url = srv.url
        await location(url + "/share/r/secret-code/")  # the server is gone

    with pytest.raises(LinkError) as e:
        run(go())
    assert str(e.value) == "share link: the request for where it leads failed"
