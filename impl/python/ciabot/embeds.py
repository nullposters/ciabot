"""Embed fixes (spec/SPEC.md section 8): links to sites whose posts barely preview in Discord,
rewritten to an embed-fixer host that previews properly.

Pure functions, so the shared cases in spec/cases/embed.json run against them directly.
"""

from __future__ import annotations

import re
from collections.abc import Mapping
from dataclasses import dataclass

from .matching import URL, code_spans

MAX_LINKS = 5
MAX_HOST_LENGTH = 253


@dataclass(frozen=True)
class Site:
    # The site's own hosts: a fixer host can't be one of them.
    hosts: frozenset[str]
    # Matched at the start of a link. Groups: kind, ID.
    link: re.Pattern[str]
    # How a kind is written in the fixed link.
    kinds: Mapping[str, str]


SITES: dict[str, Site] = {
    "instagram": Site(
        hosts=frozenset({"instagram.com", "www.instagram.com", "m.instagram.com"}),
        link=re.compile(
            r"(?i:https?://(?:www\.|m\.)?instagram\.com)/"
            r"(?:[A-Za-z0-9._]{1,30}/)?"  # a profile, in links like instagram.com/natgeo/reel/ID
            r"(p|reels?|tv)/([A-Za-z0-9_-]+)"
        ),
        kinds={"p": "p", "reel": "reel", "reels": "reel", "tv": "tv"},
    ),
}
DEFAULT_FIXES: dict[str, str] = {"instagram": "kkinstagram.com"}

_LABEL = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
_HOST = re.compile(rf"{_LABEL}(?:\.{_LABEL})+")


@dataclass(frozen=True)
class Fixes:
    links: list[str]
    # Whether to hide the original's previews: only when every link that can preview was fixed.
    hide_previews: bool


def _inside(pos: int, spans: list[tuple[int, int]]) -> bool:
    return any(start <= pos < end for start, end in spans)


def spoiler_spans(text: str, code: list[tuple[int, int]]) -> list[tuple[int, int]]:
    """||spoilers||, found left to right outside code: a || opens one and the next || closes it."""
    marks = []
    i = 0
    while i < len(text):
        span = next((s for s in code if s[0] == i), None)
        if span:
            i = span[1]
        elif text.startswith("||", i):
            marks.append(i)
            i += 2
        else:
            i += 1
    return [(marks[k], marks[k + 1] + 2) for k in range(0, len(marks) - 1, 2)]


def fix_link(link: str, fixes: Mapping[str, str]) -> str | None:
    """The fixed link for a link to a site that has a fixer host, else None."""
    for name, host in fixes.items():
        site = SITES.get(name)
        m = site and site.link.match(link)
        if m:
            kind, post_id = m.groups()
            return f"https://{host}/{site.kinds[kind]}/{post_id}/"
    return None


def find_fixes(text: str, fixes: Mapping[str, str]) -> Fixes:
    """The fixed links for a message (at most 5, repeats dropped, in order), and whether its
    previews can be hidden (spec 8.1 and 8.2)."""
    code = code_spans(text)
    spoilers = spoiler_spans(text, code)
    links: list[str] = []
    all_fixed = True
    for m in URL.finditer(text):
        start = m.start()
        if _inside(start, code) or (start > 0 and text[start - 1] == "<"):
            continue  # shows no preview
        fixed = None if _inside(start, spoilers) else fix_link(m.group(), fixes)
        if fixed is None:
            all_fixed = False
        elif fixed not in links:
            if len(links) < MAX_LINKS:
                links.append(fixed)
            else:
                all_fixed = False
    return Fixes(links, bool(links) and all_fixed)


def parse_host(site: str, value: str) -> str:
    """A fixer host as stored (spec 8.3). Raises ValueError with a reason when it isn't one."""
    host = value.strip().lower()
    for scheme in ("https://", "http://"):
        if host.startswith(scheme):
            host = host[len(scheme) :]
            break
    host = host.removesuffix("/")
    if not host:
        raise ValueError("the host can't be empty")
    if len(host) > MAX_HOST_LENGTH or not _HOST.fullmatch(host):
        raise ValueError(f"{value.strip()!r} isn't a host name like kkinstagram.com")
    if host in SITES[site].hosts:
        raise ValueError(f"{host} is {site} itself, not a fixer")
    return host
