"""Embed fixes (spec/SPEC.md section 8): links to sites whose posts barely preview in Discord,
rewritten to an embed-fixer host that previews properly.

Pure functions, so the shared cases in spec/cases/embed.json run against them directly.
"""

from __future__ import annotations

import random
import re
import string
from collections.abc import Iterable, Sequence
from dataclasses import dataclass, field
from typing import Any

from .matching import URL, code_spans

MAX_LINKS = 5
MAX_RULES = 20
MAX_DOMAIN_LENGTH = 253
TRAILING = set(".,:;!?'\"*_~>")
BRACKETS = {")": "(", "]": "["}

_LABEL = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
# A domain name in lower case. Its last part starts with a letter, as every top-level domain does:
# one that starts with a digit is an IP address, in one of its spellings.
_DOMAIN = re.compile(rf"(?:{_LABEL}\.)+[a-z](?:[a-z0-9-]{{0,61}}[a-z0-9])?")
_SCHEME = re.compile(r"https?://", re.IGNORECASE)


@dataclass(frozen=True)
class Rule:
    """Links to site (or any of its subdomains) are fixed by moving them to host."""

    site: str
    host: str
    # Keep the query string (?...); by default it's swapped for a fake, since it's usually tracking.
    keep_query: bool = False
    # Post the linked post's video itself, with the fixed link as the fallback (spec 8.8).
    upload: bool = False

    def to_json(self) -> dict[str, Any]:
        return {"site": self.site, "host": self.host, "keep_query": self.keep_query, "upload": self.upload}

    @classmethod
    def from_json(cls, raw: dict[str, Any]) -> Rule:
        """A stored rule. One stored before upload existed gets its site's default (spec 8.1)."""
        site = parse_site(str(raw["site"]))
        upload = raw["upload"] if "upload" in raw else default_upload(site)
        return cls(site, parse_host(str(raw["host"]), site), bool(raw.get("keep_query")), bool(upload))

    @property
    def fixer(self) -> str:
        """The host, what happens to the query and whether videos are uploaded, like
        "kkinstagram.com (fakes the query, uploads videos)"."""
        uploads = ", uploads videos" if self.upload else ""
        return f"{self.host} ({'keeps' if self.keep_query else 'fakes'} the query{uploads})"

    def __str__(self) -> str:
        return f"{self.site} → {self.fixer}"


# Instagram, Twitter (its links are on twitter.com and x.com), TikTok, Reddit and Bluesky.
DEFAULT_RULES: tuple[Rule, ...] = (
    Rule("instagram.com", "kkinstagram.com", upload=True),
    Rule("twitter.com", "fxtwitter.com"),
    Rule("x.com", "fxtwitter.com"),
    Rule("tiktok.com", "tnktok.com"),
    Rule("reddit.com", "rxddit.com"),
    Rule("bsky.app", "bskx.app"),
)


def default_upload(site: str) -> bool:
    """Whether a site uploads videos in the default rules (spec 8.1): only instagram.com."""
    return any(r.site == site and r.upload for r in DEFAULT_RULES)


@dataclass(frozen=True)
class Upload:
    """A fixed link whose video the bot tries to post itself (spec 8.8)."""

    # The link's index in Fixes.links: the fallback when the upload doesn't work.
    index: int
    # Where the video is fetched from: the post on its own site, with the query only if the rule
    # keeps it, so a tracking query is never sent.
    source: str


@dataclass(frozen=True)
class Fixes:
    links: list[str]
    # Whether to hide the original's previews: only when every link that can preview was fixed.
    hide_previews: bool
    # The links whose rule uploads the video, in the order of links.
    uploads: list[Upload] = field(default_factory=list)


@dataclass(frozen=True)
class _Fixed:
    link: str
    # The query the rule doesn't keep, when it has anything after the ? (spec 8.6), else None.
    junk: str | None
    rule: Rule
    # The post on its own site (spec 8.8, step 2).
    source: str


def _inside(pos: int, spans: list[tuple[int, int]]) -> bool:
    # A link never starts on the ` or || that opens a span, so start < pos would do as well.
    return any(start <= pos < end for start, end in spans)  # pragma: no mutate


def spoiler_spans(text: str, code: list[tuple[int, int]]) -> list[tuple[int, int]]:
    """||spoilers||, found left to right outside code: a || opens one and the next || closes it."""
    spans = []
    opening = None
    for m in re.finditer(r"\|\|", text):
        if _inside(m.start(), code):
            continue
        if opening is None:
            opening = m.start()
        else:
            spans.append((opening, m.end()))
            opening = None
    return spans


def trim(link: str) -> str:
    """Drops trailing punctuation that ends the sentence rather than the link, like Discord does:
    "(see https://x.test/a)." links to https://x.test/a."""
    while link:
        last = link[-1]
        opening = BRACKETS.get(last)
        if last in TRAILING or (opening and link.count(last) > link.count(opening)):
            link = link[:-1]
        else:
            break
    return link


def _fix(link: str, rules: Iterable[Rule]) -> _Fixed | None:
    """The fixed link for a link that a rule matches (spec 8.2), the tracking junk it dropped (its
    query, when it has one and the rule doesn't keep it, spec 8.6), the rule and the post on its
    own site. None when no rule fixes the link."""
    link = trim(link)
    scheme = _SCHEME.match(link)
    if not scheme:
        return None
    rest = link[scheme.end() :]
    parts = re.match(r"([^/?#]*)([^?#]*)(\?[^#]*)?", rest)
    assert parts is not None  # Every group allows an empty match.
    authority, path, query = parts.groups("")
    host = authority.lower()
    if not is_domain(host) or path in ("", "/"):
        return None
    matching = [r for r in rules if host == r.site or host.endswith("." + r.site)]
    if not matching:
        return None
    rule = max(matching, key=lambda r: len(r.site))
    kept = query if rule.keep_query else ""
    junk = query if not rule.keep_query and len(query) > 1 else None
    return _Fixed(f"https://{rule.host}{path}{kept}", junk, rule, f"https://{host}{path}{kept}")


_KINDS = (string.ascii_lowercase, string.ascii_uppercase, string.digits)


def fake_query(query: str, rng: random.Random) -> str:
    """The query with every ASCII letter and digit of every value swapped for a random one of the
    same kind (spec 8.7). Keys, parameters without =, percent escapes and everything else stay."""
    params = []
    for param in query[1:].split("&"):
        key, eq, value = param.partition("=")
        out = []
        i = 0
        while i < len(value):
            if value[i] == "%":
                out.append(value[i : i + 3])
                i += 3
                continue
            kind = next((k for k in _KINDS if value[i] in k), None)
            out.append(rng.choice(kind) if kind else value[i])
            i += 1
        params.append(key + eq + "".join(out))
    return query[0] + "&".join(params)


def _posted(fixed: _Fixed, rng: random.Random | None) -> str:
    """The fixed link as the bot posts it: with a fake query for its tracking junk, given rng."""
    return fixed.link + fake_query(fixed.junk, rng) if fixed.junk and rng else fixed.link


def _fixable(text: str) -> Iterable[re.Match]:
    """The links in text that section 8.2 doesn't skip: not in code, after <, or in a spoiler."""
    code = code_spans(text)
    spoilers = spoiler_spans(text, code)
    for m in URL.finditer(text):
        start = m.start()
        if not (_inside(start, code) or text[start - 1 : start] == "<" or _inside(start, spoilers)):
            yield m


def has_tracking(text: str, rules: Sequence[Rule]) -> bool:
    """Whether a link in text has tracking junk: it's fixed, and its query isn't kept (spec 8.6)."""
    return any((fixed := _fix(m.group(), rules)) and fixed.junk for m in _fixable(text))


def find_fixes(text: str, rules: Sequence[Rule], rng: random.Random | None = None) -> Fixes:
    """The fixed links for a message (at most 5, repeats dropped, in order), whether its previews
    can be hidden, and the ones whose video to upload (spec 8.2, 8.3 and 8.8). Given rng, tracking
    junk is faked (spec 8.7) after repeats are dropped."""
    code = code_spans(text)
    spoilers = spoiler_spans(text, code)
    found: dict[str, _Fixed] = {}
    all_fixed = True
    for m in URL.finditer(text):
        start = m.start()
        if _inside(start, code) or text[start - 1 : start] == "<":
            continue  # shows no preview
        fixed = None if _inside(start, spoilers) else _fix(m.group(), rules)
        if fixed is None:
            all_fixed = False
        elif fixed.link not in found:
            if len(found) < MAX_LINKS:
                found[fixed.link] = fixed
            else:
                all_fixed = False
    fixes = list(found.values())
    return Fixes(
        [_posted(f, rng) for f in fixes],
        bool(fixes) and all_fixed,
        [Upload(i, f.source) for i, f in enumerate(fixes) if f.rule.upload],
    )


def fix_text(text: str, rules: Sequence[Rule], rng: random.Random | None = None) -> str | None:
    """The text with every link that section 8.2 fixes replaced by its fixed link, for replacing
    the message (spec 8.5); None when no link was fixed. Only the trimmed link is replaced, so
    punctuation after it stays; skipped and unfixable links stay as written. No limit of 5.
    Given rng, tracking junk is faked, each link with its own draws (spec 8.7)."""
    parts: list[str] = []
    end = 0  # pragma: no mutate (text[None:start] slices the same)
    for m in _fixable(text):
        start = m.start()
        fixed = _fix(m.group(), rules)
        if fixed is None:
            continue
        parts += [text[end:start], _posted(fixed, rng)]
        end = start + len(trim(m.group()))
    if not parts:
        return None
    return "".join(parts) + text[end:]


def is_domain(s: str) -> bool:
    return len(s) <= MAX_DOMAIN_LENGTH and bool(_DOMAIN.fullmatch(s))


def _domain(value: str) -> str:
    """A domain from what a mod typed: a bare domain or a URL (spec 8.4)."""
    domain = value.strip().lower()
    if scheme := _SCHEME.match(domain):
        domain = domain[scheme.end() :]
    domain = domain.partition("/")[0]
    if not domain:
        raise ValueError("the site or host can't be empty")
    if not is_domain(domain):
        raise ValueError(f"{value.strip()!r} isn't a domain like instagram.com")
    return domain


def parse_site(value: str) -> str:
    """A rule's site as stored: its domain, without a leading www."""
    site = _domain(value).removeprefix("www.")
    if not is_domain(site):
        raise ValueError(f"{value.strip()!r} isn't a domain like instagram.com")
    return site


def parse_host(value: str, site: str) -> str:
    """A rule's fixer host as stored. It can't be the site or under it."""
    host = _domain(value)
    if host == site or host.endswith("." + site):
        raise ValueError(f"{host} is part of {site} itself, not a fixer")
    return host


def rule_problems(rules: Sequence[Rule]) -> list[str]:
    """What's wrong with a server's list of rules (spec 2.2 and 8.4)."""
    problems = []
    if len(rules) > MAX_RULES:
        problems.append(f"there can be at most {MAX_RULES} embed-fix sites")
    sites = [r.site for r in rules]
    if len(set(sites)) != len(sites):
        problems.append("an embed-fix site is listed twice")
    for r in rules:
        try:
            if parse_site(r.site) != r.site or parse_host(r.host, r.site) != r.host:
                problems.append(f"the embed fix for {r.site} must be written like instagram.com → kkinstagram.com")
        except ValueError as e:
            problems.append(str(e))
    return problems
