"""How links on some sites are fetched for a video upload (spec/SPEC.md section 8.8): which of
yt-dlp's extractors may read them, where yt-dlp looks for them, and which ones are only a redirect to
the video's page. The same rules as the Go bot's (impl/go/internal/media/sites.go).
"""

from __future__ import annotations

import re
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from urllib.parse import parse_qsl, quote, urljoin, urlsplit

import aiohttp
from aiohttp import hdrs

# How long the one request for a share link's redirect may take.
REDIRECT_TIMEOUT = 10.0
# Caps a header line of the answer to that request. Its body is never read.
MAX_REDIRECT_HEADER = 16 << 10


class LinkError(Exception):
    """A share link that couldn't be followed. The message is fixed text, without the address it
    led to or any other."""


@dataclass(frozen=True)
class Site:
    """How one site's links are fetched."""

    # yt-dlp's --use-extractors value: nothing else may read the link.
    extractors: str
    # The host and path yt-dlp knows the link by; None: they stay as they are.
    rewrite: Callable[[str, str], tuple[str, str]] | None = None
    # The address to ask where a link leads when the link (by its path) is only a redirect to the
    # video's page, "" when it's not; None: the site has no such links.
    redirect: Callable[[str], str] | None = None
    # The site's separate video and audio tracks are never joined into one file.
    no_pairing: bool = False


# Reads a link with whatever yt-dlp has for its site, but never the generic extractor, which
# fetches any address.
DEFAULT_SITE = Site("default,-generic")

_TIKTOK_OLD_PATH = re.compile(r"/v/([0-9]+)\.html")


def tiktok_link(host: str, path: str) -> tuple[str, str]:
    """Puts a video's page where yt-dlp looks for it: on www.tiktok.com (it doesn't know tiktok.com
    or m.tiktok.com), and not at the mobile site's /v/<id>.html. A page opens under any account
    name, so the old path needs none."""
    if host in ("tiktok.com", "m.tiktok.com"):
        host = "www.tiktok.com"
    m = _TIKTOK_OLD_PATH.fullmatch(path)
    if m and host == "www.tiktok.com":
        path = "/@/video/" + m[1]
    return host, path


_FACEBOOK_SHARE_PATH = re.compile(r"/share/(?:([rv])/)?([A-Za-z0-9_-]{1,64})/?")
_FB_WATCH_PATH = re.compile(r"/([A-Za-z0-9_-]{1,64})/?")


def facebook_share(path: str) -> str:
    """Where to ask what a share link leads to: /share/r/<code>/, /share/v/<code>/ and
    /share/<code>/ are what the app's share button makes, and yt-dlp doesn't read them. The address
    is made of the link's kind and code alone, on www whichever host the link named."""
    m = _FACEBOOK_SHARE_PATH.fullmatch(path)
    if not m:
        return ""
    kind = m[1] + "/" if m[1] else ""
    return f"https://www.facebook.com/share/{kind}{m[2]}/"


def fb_watch(path: str) -> str:
    """Where to ask what an fb.watch/<code>/ link leads to, made of its code alone."""
    m = _FB_WATCH_PATH.fullmatch(path)
    return f"https://fb.watch/{m[1]}/" if m else ""


# Only the extractors for a video and a reel. Another of yt-dlp's takes
# facebook.com/flx/warn/?u=<address> and hands <address> to whichever extractor knows it: with the
# others on, a link to Facebook could make the bot fetch from any site, or a local address.
FACEBOOK_EXTRACTORS = "facebook,facebook:reel"

# The sites fetched their own way, by domain.
SITES: tuple[tuple[str, Site], ...] = (
    # Only a video's page and the short links to one: a profile link would upload the account's
    # newest video and a live one never ends, so neither gets an extractor and both fail at once,
    # without a request. And the "audio" format is the post's music track, not the video's sound.
    ("tiktok.com", Site("TikTok,vm.tiktok", rewrite=tiktok_link, no_pairing=True)),
    ("facebook.com", Site(FACEBOOK_EXTRACTORS, redirect=facebook_share)),
    # Facebook's short links: each is a redirect to a video's page there.
    ("fb.watch", Site(FACEBOOK_EXTRACTORS, redirect=fb_watch)),
)


def site_for(host: str) -> Site:
    """How links on host are fetched: the row of its domain, or the default."""
    for domain, site in SITES:
        if host == domain or host.endswith("." + domain):
            return site
    return DEFAULT_SITE


_SCHEME = re.compile(r"https?://", re.IGNORECASE)


@dataclass(frozen=True)
class Link:
    """A link cut as text, the way the embed fixer built it: the authority up to the first "/",
    "?" or "#", the path up to the first "?" or "#", and the rest as tail. host is the authority in
    lower case without userinfo, port or trailing dots."""

    authority: str
    host: str
    path: str
    tail: str


def split_link(link: str) -> Link | None:
    """link cut into its parts, never parsed as a URL: one that a parser refuses and yt-dlp reads
    must still get its site's row. None without http(s)://."""
    m = _SCHEME.match(link)
    if not m:
        return None
    rest = link[m.end() :]
    end = next((i for i, c in enumerate(rest) if c in "/?#"), len(rest))
    authority, rest = rest[:end], rest[end:]
    path, tail = rest, ""
    cut = next((i for i, c in enumerate(rest) if c in "?#"), None)
    if cut is not None:
        path, tail = rest[:cut], rest[cut:]
    host = authority.rpartition("@")[2].partition(":")[0]
    return Link(authority, host.rstrip(".").lower(), path, tail)


async def prepare(link: str, location: Callable[[str], Awaitable[str]]) -> tuple[str, Site]:
    """The address to give yt-dlp for link, and how its site is fetched. The site's extractors
    always apply, whatever the link looks like. Its redirect and its rewrite only run when the
    authority is the bare host, which is all the bot sends: no userinfo, no port. A link that is
    only a redirect costs one request (location, which returns the answer's Location), and the page
    it leads to is the address. LinkError when that page isn't one on Facebook."""
    parts = split_link(link)
    if parts is None:
        return link, DEFAULT_SITE
    site = site_for(parts.host)
    if parts.authority.lower() != parts.host:
        return link, site
    if site.redirect:
        asked = site.redirect(parts.path)
        if asked:
            target = redirect_target(asked, await location(asked))
            if target is None:
                raise LinkError("share link: it leads somewhere that isn't a page on Facebook")
            return target, site
    if site.rewrite:
        host, path = site.rewrite(parts.host, parts.path)
        if (host, path) != (parts.host, parts.path):
            return f"https://{host}{path}{parts.tail}", site
    return link, site


# What the request for a share link's redirect says it is. Facebook answered a browser's
# User-Agent with a 400; this is the one the Go bot sends, and Facebook's redirects answer it.
REDIRECT_USER_AGENT = "Go-http-client/1.1"


async def location(asked: str) -> str:
    """Asks asked, once, where it redirects to, and returns the answer's Location as it came.
    Nothing follows the redirect, no cookie goes with it (the session is its own), and the answer's
    body is never read. asked is an address this module built, never a member's text. LinkError,
    with fixed text, when there's no redirect or the request fails."""
    timeout = aiohttp.ClientTimeout(total=REDIRECT_TIMEOUT)
    try:
        async with (
            aiohttp.ClientSession(
                timeout=timeout,
                trust_env=True,
                max_line_size=MAX_REDIRECT_HEADER,
                max_field_size=MAX_REDIRECT_HEADER,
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
    except (aiohttp.ClientError, ValueError):
        raise LinkError("share link: the request for where it leads failed") from None
    # What a code that's dead or was never there gets: a page, not a redirect.
    raise LinkError("share link: it leads nowhere")


_FACEBOOK_HOST = re.compile(r"(?:[a-z0-9-]+\.)*facebook\.com")
_WATCH_ID = re.compile(r"[0-9]{1,32}")
_BAD_ESCAPE = re.compile(r"%(?![0-9A-Fa-f]{2})")
# What a path may hold as it is; anything else is escaped.
_PATH_SAFE = "/%:@!$&'()*+,;=-._~"


_ANY_SCHEME = re.compile(r"[A-Za-z][A-Za-z0-9+.-]*:")


def redirect_target(asked: str, location: str) -> str | None:
    """The address to give yt-dlp for the Location that asked was answered with: only an https page
    on facebook.com or a host under it, with no userinfo and no port; None otherwise. The host is
    matched whole, not by its ending. The address is built again from the host and the path alone,
    so the tracking parameters Facebook adds go nowhere; only /watch keeps its v, the video's id.
    The target is never asked for its own redirect."""
    if any(c <= " " or c == "\x7f" for c in location) or _BAD_ESCAPE.search(location):
        return None
    try:
        # A location with a scheme stands alone, as in Go: urljoin would read https:reel/1 or
        # https:///reel/1 as relative to the share link.
        u = urlsplit(location if _ANY_SCHEME.match(location) else urljoin(asked, location))
    except ValueError:
        return None
    host = u.hostname  # in lower case
    if u.scheme != "https" or host is None or not _FACEBOOK_HOST.fullmatch(host):
        return None
    if u.netloc.lower() not in (host, host + ":"):
        return None  # anything else around the host: userinfo, a port, brackets
    path = quote(u.path, safe=_PATH_SAFE)
    target = f"https://{host}{path}"
    if u.path in ("/watch", "/watch/"):
        # The first v, even an empty one, as Go's Query().Get reads it.
        v = [value for key, value in parse_qsl(u.query, keep_blank_values=True) if key == "v"]
        if v and _WATCH_ID.fullmatch(v[0]):
            target += "?v=" + v[0]
    return target
