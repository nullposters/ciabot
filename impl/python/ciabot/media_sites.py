"""Which links the bot fetches a video from for an upload (spec/SPEC.md section 8.8), and how: yt-dlp
never gets a member's link, only an address built here from the ids in it, with the extractors of
that one site. Any other link is never asked for. The same rules as the Go bot's
(impl/go/internal/media/sites.go).
"""

from __future__ import annotations

import re
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass
from urllib.parse import parse_qsl, quote, urljoin, urlsplit

import aiohttp
from aiohttp import hdrs

from .media_net import Net, NotHTTPS

# How long the one request for a share link's redirect may take.
REDIRECT_TIMEOUT = 10.0
# Caps a header line of the answer to that request. Its body is never read.
MAX_REDIRECT_HEADER = 16 << 10

# A link's query, by name: the first value of each.
Query = Mapping[str, str]


class LinkError(Exception):
    """A link the bot doesn't fetch a video from, or a share link that couldn't be followed. The
    message is fixed text, without the link or any address."""


@dataclass(frozen=True)
class Site:
    """How one site's links are fetched."""

    # yt-dlp's --use-extractors value: nothing else may read the page, nor anything the page leads
    # to. Each is a full name, and never one that reads other sites' pages.
    extractors: str
    # The address of the video's page for a link's path and query, "" when the link isn't to a
    # video; None: the domain has only short links.
    page: Callable[[str, Query], str] | None = None
    # The address to ask where a link leads when the link is only a redirect to the video's page,
    # for the link's host and path, "" when it's not; None: the site has no such links.
    short: Callable[[str, str], str] | None = None
    # The page to try after yt-dlp failed with an error on a page, for the page and the error's
    # text, "" for none; None: the site has none.
    next: Callable[[str, str], str] | None = None
    # More of yt-dlp's options.
    options: tuple[str, ...] = ()
    # The site's separate video and audio tracks are never joined into one file.
    no_pairing: bool = False


_INSTAGRAM_PATH = re.compile(r"(?:/([A-Za-z0-9_.]+))?/(p|tv|reel)s?/([A-Za-z0-9_-]{1,64})(?:/.*)?")


def instagram_page(path: str, _query: Query) -> str:
    m = _INSTAGRAM_PATH.fullmatch(path)
    if not m or m[1] == "share" or m[3] == "audio":  # a code that's no post's id; a sound's page
        return ""
    return f"https://www.instagram.com/{m[2]}/{m[3]}/"


_TIKTOK_PATH = re.compile(r"/(?:@([A-Za-z0-9_.-]*)/video|embed(?:/v2)?|share/video|v)/([0-9]{1,32})(?:\.html|/.*)?")
_TIKTOK_SHARE = re.compile(r"(/t)?/([A-Za-z0-9_]{1,64})/?")


def tiktok_page(path: str, _query: Query) -> str:
    """A video's page. It opens under any account name, so a link without one needs none."""
    m = _TIKTOK_PATH.fullmatch(path)
    return f"https://www.tiktok.com/@{m[1] or ''}/video/{m[2]}" if m else ""


def tiktok_short(host: str, path: str) -> str:
    """Where to ask what a short link leads to: vm.tiktok.com/<code>, vt.tiktok.com/<code> and
    tiktok.com/t/<code>."""
    m = _TIKTOK_SHARE.fullmatch(path)
    short = host in ("vm.tiktok.com", "vt.tiktok.com")
    if not m or short != (m[1] is None):
        return ""
    if not short:
        host = "www.tiktok.com"
    return f"https://{host}{m[1] or ''}/{m[2]}/"


_FACEBOOK_PATH = re.compile(
    r"/(?:(reel)|([A-Za-z0-9_.%-]+)/(videos|posts)(?:/[^/]+)?|groups/(?P<group>[A-Za-z0-9_.-]+)/(permalink|posts)"
    r"(?:/[0-9a-f]+)?)/(pfbid[A-Za-z0-9]{1,128}|[0-9]{1,32})/?"
)
_FACEBOOK_WATCH = re.compile(r"/(?:watch(?:/live)?/?|video\.php|photo\.php|video/video\.php)")
_FACEBOOK_STORY = re.compile(r"/(?:story|permalink)\.php")
_FACEBOOK_POST = re.compile(r"pfbid[A-Za-z0-9]{1,128}|[0-9]{1,32}")
_FACEBOOK_SHARE = re.compile(r"/share/(?:([rv])/)?([A-Za-z0-9_-]{1,64})/?")
_FB_WATCH = re.compile(r"/([A-Za-z0-9_-]{1,64})/?")
_VIDEO_ID = re.compile(r"[0-9]{1,32}")


def _param(query: Query, name: str, pattern: re.Pattern[str]) -> str:
    """The query's value for name when pattern matches all of it, "" otherwise."""
    value = query.get(name)
    return value if value is not None and pattern.fullmatch(value) else ""


def facebook_page(path: str, query: Query) -> str:
    www = "https://www.facebook.com/"
    if _FACEBOOK_WATCH.fullmatch(path):
        v = _param(query, "v", _VIDEO_ID)
        return f"{www}watch/?v={v}" if v else ""
    if _FACEBOOK_STORY.fullmatch(path):
        post, by = _param(query, "story_fbid", _FACEBOOK_POST), _param(query, "id", _VIDEO_ID)
        return f"{www}permalink.php?story_fbid={post}&id={by}" if post and by else ""
    m = _FACEBOOK_PATH.fullmatch(path)
    if not m:
        return ""
    if m[1]:
        return f"{www}reel/{m[6]}/"
    if m["group"]:
        return f"{www}groups/{m['group']}/{m[5]}/{m[6]}/"
    return f"{www}{m[2]}/{m[3]}/{m[6]}/"


def facebook_share(_host: str, path: str) -> str:
    """Where to ask what a share link leads to: /share/r/<code>/, /share/v/<code>/ and
    /share/<code>/ are what the app's share button makes, and yt-dlp doesn't read them. The address
    is made of the link's kind and code alone, on www whichever host the link named."""
    m = _FACEBOOK_SHARE.fullmatch(path)
    if not m:
        return ""
    kind = m[1] + "/" if m[1] else ""
    return f"https://www.facebook.com/share/{kind}{m[2]}/"


def fb_watch(_host: str, path: str) -> str:
    """Where to ask what an fb.watch/<code>/ link leads to, made of its code alone."""
    m = _FB_WATCH.fullmatch(path)
    return f"https://fb.watch/{m[1]}/" if m else ""


_REDDIT_PATH = re.compile(r"(/(?:r|user)/[A-Za-z0-9_-]{1,64})?/comments/([a-z0-9]{1,16})(?:/.*)?")


def reddit_page(path: str, _query: Query) -> str:
    m = _REDDIT_PATH.fullmatch(path)
    return f"https://www.reddit.com{m[1] or ''}/comments/{m[2]}/" if m else ""


_TWITTER_PATH = re.compile(
    r"/(?:(?:i/web|[A-Za-z0-9_]{1,64})/status|statuses)/([0-9]{1,32})(?:/(?:video|photo)/([1-9]))?(?:/.*)?"
)


def twitter_page(path: str, _query: Query) -> str:
    """The page of one of a post's videos: the one the link names, or the first."""
    m = _TWITTER_PATH.fullmatch(path)
    return f"https://x.com/i/status/{m[1]}/video/{m[2] or '1'}" if m else ""


def twitter_next(page: str, error: str) -> str:
    """The page of a post's next attachment when yt-dlp says that page's isn't a video: a post has
    up to four, photos and videos mixed."""
    head, number = page[:-1], page[-1]
    if number >= "4" or f"Media #{number} is not a video" not in error:
        return ""
    return head + str(int(number) + 1)


FACEBOOK_EXTRACTORS = "facebook,facebook:reel"

# A post's page names the video in it, and with --no-playlist that's all that is read, not the
# cards and links the post has besides.
TWITTER = Site("twitter", page=twitter_page, next=twitter_next, options=("--no-playlist",))

# The sites videos are fetched from, by domain. A link to any other isn't fetched. Before adding
# one, read its extractors in yt-dlp's source: every address they ask for has to be the site's own.
# Bluesky's also asks other servers, so it isn't here.
SITES: tuple[tuple[str, Site], ...] = (
    ("instagram.com", Site("Instagram", page=instagram_page)),
    # The "audio" format is the post's music track, not the video's sound.
    ("tiktok.com", Site("TikTok", page=tiktok_page, short=tiktok_short, no_pairing=True)),
    ("facebook.com", Site(FACEBOOK_EXTRACTORS, page=facebook_page, short=facebook_share)),
    # Facebook's short links: each is a redirect to a video's page there.
    ("fb.watch", Site(FACEBOOK_EXTRACTORS, short=fb_watch)),
    ("reddit.com", Site("Reddit", page=reddit_page)),
    ("twitter.com", TWITTER),
    ("x.com", TWITTER),
)


def site_for(host: str) -> Site | None:
    """How links on host are fetched; None for a site that isn't covered. host is a link's whole
    authority in lower case: a name to sign in with, or a port, makes it no site's."""
    if "@" in host:
        return None
    for domain, site in SITES:
        if host == domain or host.endswith("." + domain):
            return site
    return None


_SCHEME = re.compile(r"https?://", re.IGNORECASE)


def _first_values(raw: str) -> dict[str, str]:
    """A query's values by name, the first of each."""
    out: dict[str, str] = {}
    for key, value in parse_qsl(raw, keep_blank_values=True):
        out.setdefault(key, value)
    return out


@dataclass(frozen=True)
class Link:
    """A link cut as text, the way the embed fixer built it: the host up to the first "/", "?" or
    "#", in lower case, the path up to the first "?" or "#", and the query's first values."""

    host: str
    path: str
    query: Query


def split_link(link: str) -> Link | None:
    """link cut into its parts, never parsed as a URL. None without http(s)://."""
    m = _SCHEME.match(link)
    if not m:
        return None
    rest = link[m.end() :].partition("#")[0]
    rest, _, raw = rest.partition("?")
    host, slash, path = rest.partition("/")
    return Link(host.lower(), slash + path, _first_values(raw))


def read_link(link: str) -> tuple[Site | None, str, str]:
    """How link is fetched: its site, its video's page, and the address to ask where it leads. Both
    addresses are "" when it isn't a link to a video on one of the sites."""
    parts = split_link(link)
    site = site_for(parts.host) if parts else None
    if parts is None or site is None:
        return None, "", ""
    page = site.page(parts.path, parts.query) if site.page else ""
    short = site.short(parts.host, parts.path) if not page and site.short else ""
    return site, page, short


def covers(link: str) -> bool:
    """link looks like a video's on a site the bot fetches from. Any other never gets as far as a
    request."""
    _site, page, short = read_link(link)
    return bool(page or short)


async def prepare(link: str, location: Callable[[str], Awaitable[str]]) -> tuple[str, Site]:
    """The address to give yt-dlp for link, and how its site is fetched. A link that is only a
    redirect costs one request (location, which returns the answer's Location), and has to lead to
    a video's page on the same site; that page is never asked for a redirect of its own. LinkError,
    with fixed text, for anything else."""
    site, page, short = read_link(link)
    if site is None or not (page or short):
        raise LinkError("not a link to a video on a site uploads cover")
    if page:
        return page, site
    page = redirect_target(short, await location(short), site)
    if page is None:
        raise LinkError("share link: it leads somewhere that isn't a video's page on its site")
    return page, site


# What the request for a share link's redirect says it is. Facebook answered a browser's
# User-Agent with a 400; this is the one the Go bot sends, and Facebook's redirects answer it.
REDIRECT_USER_AGENT = "Go-http-client/1.1"


async def location(asked: str, net: Net) -> str:
    """Asks asked, once, where it redirects to, and returns the answer's Location as it came.
    Nothing follows the redirect, no cookie goes with it (the session is its own), and the answer's
    body is never read. asked is an address this module built, never a member's text; it goes where
    net allows. LinkError, with fixed text, when there's no redirect or the request fails."""
    timeout = aiohttp.ClientTimeout(total=REDIRECT_TIMEOUT)
    try:
        net.check(asked)
        async with (
            net.session(
                timeout=timeout, max_line_size=MAX_REDIRECT_HEADER, max_field_size=MAX_REDIRECT_HEADER
            ) as session,
            session.get(
                asked,
                # None would read as False too.
                allow_redirects=False,  # pragma: no mutate
                headers={hdrs.USER_AGENT: REDIRECT_USER_AGENT},
            ) as resp,
        ):
            loc = resp.headers.get(hdrs.LOCATION)
            if resp.status in (301, 302, 303, 307, 308) and loc:
                return loc
    except TimeoutError:
        raise LinkError("share link: timed out") from None
    except (aiohttp.ClientError, NotHTTPS, ValueError):
        raise LinkError("share link: the request for where it leads failed") from None
    # What a code that's dead or was never there gets: a page, not a redirect.
    raise LinkError("share link: it leads nowhere")


_BAD_ESCAPE = re.compile(r"%(?![0-9A-Fa-f]{2})")
# A host name as a redirect may give one, in lower case; anything else in it refuses the redirect.
_HOST = re.compile(r"[a-z0-9-]+(?:\.[a-z0-9-]+)*")
# What a path may hold as it is; anything else is escaped.
_PATH_SAFE = "/%:@!$&'()*+,;=-._~"
_ANY_SCHEME = re.compile(r"[A-Za-z][A-Za-z0-9+.-]*:")


def _without_dots(path: str) -> str:
    """path with its "." and ".." segments resolved, as a redirect's address is read."""
    segments = path.split("/")[1:]
    out: list[str] = []
    for i, segment in enumerate(segments):
        last = i == len(segments) - 1
        if segment in (".", ".."):
            if segment == ".." and out:
                out.pop()
            if last:
                out.append("")
        else:
            out.append(segment)
    return "/" + "/".join(out)


def redirect_target(asked: str, location: str, site: Site) -> str | None:
    """The address to give yt-dlp for the Location that asked was answered with: only for an https
    address of a video's page on the site that site's extractors read, with no userinfo and no port;
    None otherwise. Like any page's address, it's built from the ids alone, so the tracking
    parameters in the Location go nowhere."""
    if any(c <= " " or c == "\x7f" for c in location) or _BAD_ESCAPE.search(location):
        return None
    try:
        # A location with a scheme stands alone, as in Go: urljoin would read https:reel/1 or
        # https:///reel/1 as relative to the share link.
        u = urlsplit(location if _ANY_SCHEME.match(location) else urljoin(asked, location))
    except ValueError:
        return None
    host = u.hostname  # in lower case
    if u.scheme != "https" or host is None or not _HOST.fullmatch(host) or u.netloc.lower() not in (host, host + ":"):
        return None  # anything else around the host: userinfo, a port, brackets
    to = site_for(host)
    if to is None or to.page is None or to.extractors != site.extractors:
        return None
    return to.page(_without_dots(quote(u.path, safe=_PATH_SAFE)), _first_values(u.query)) or None
