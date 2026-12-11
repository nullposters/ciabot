"""Embed fixes (spec/SPEC.md section 8): links to sites whose posts barely preview in Discord,
rewritten to an embed-fixer host that previews properly.

Pure functions, so the shared cases in spec/cases/embed.json run against them directly.
"""

from __future__ import annotations

import random
import re
import string
from collections.abc import Iterable, Sequence
from dataclasses import dataclass
from typing import Any

from .matching import URL, code_spans

MAX_LINKS = 5
MAX_RULES = 20
MAX_DOMAIN_LENGTH = 253
TRAILING = set(".,:;!?'\"*_~>")
BRACKETS = {")": "(", "]": "["}

_LABEL = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
_DOMAIN = re.compile(rf"{_LABEL}(?:\.{_LABEL})+")
_SCHEME = re.compile(r"https?://", re.IGNORECASE)


@dataclass(frozen=True)
class Rule:
    """Links to site (or any of its subdomains) are fixed by moving them to host."""

    site: str
    host: str
    # Keep the query string (?...); by default it's swapped for a fake, since it's usually tracking.
    keep_query: bool = False

    def to_json(self) -> dict[str, Any]:
        return {"site": self.site, "host": self.host, "keep_query": self.keep_query}

    @classmethod
    def from_json(cls, raw: dict[str, Any]) -> Rule:
        site = parse_site(str(raw["site"]))
        return cls(site, parse_host(str(raw["host"]), site), bool(raw.get("keep_query", False)))

    @property
    def fixer(self) -> str:
        """The host and what happens to the query, like "kkinstagram.com (fakes the query)"."""
        return f"{self.host} ({'keeps' if self.keep_query else 'fakes'} the query)"

    def __str__(self) -> str:
        return f"{self.site} → {self.fixer}"


# Instagram, Twitter (its links are on twitter.com and x.com), TikTok, Reddit and Bluesky.
DEFAULT_RULES: tuple[Rule, ...] = (
    Rule("instagram.com", "kkinstagram.com"),
    Rule("twitter.com", "fxtwitter.com"),
    Rule("x.com", "fxtwitter.com"),
    Rule("tiktok.com", "tnktok.com"),
    Rule("reddit.com", "rxddit.com"),
    Rule("bsky.app", "bskx.app"),
)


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


def _fix(link: str, rules: Iterable[Rule]) -> tuple[str, str | None] | None:
    """The fixed link for a link that a rule matches (spec 8.2), and the tracking junk it dropped
    (its query, when it has one and the rule doesn't keep it, spec 8.6), else None for that part.
    None when no rule fixes the link."""
    link = trim(link)
    scheme = _SCHEME.match(link)
    if not scheme:
        return None
    rest = link[scheme.end() :]
    parts = re.match(r"([^/?#]*)([^?#]*)(\?[^#]*)?", rest)
    assert parts is not None  # Every group allows an empty match.
    authority, path, query = parts.groups()
    host = authority.lower()
    if "@" in host or ":" in host or path in ("", "/"):
        return None
    matching = [r for r in rules if host == r.site or host.endswith("." + r.site)]
    if not matching:
        return None
    rule = max(matching, key=lambda r: len(r.site))
    kept = (query or "") if rule.keep_query else ""
    junk = query if not rule.keep_query and len(query or "") > 1 else None
    return f"https://{rule.host}{path}{kept}", junk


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


def _posted(fixed: tuple[str, str | None], rng: random.Random | None) -> str:
    """The fixed link as the bot posts it: with a fake query for its tracking junk, given rng."""
    link, junk = fixed
    return link + fake_query(junk, rng) if junk and rng else link


def fix_link(link: str, rules: Iterable[Rule]) -> str | None:
    """The fixed link for a link that a rule matches (spec 8.2), else None."""
    fixed = _fix(link, rules)
    return fixed[0] if fixed else None


def _fixable(text: str) -> Iterable[re.Match]:
    """The links in text that section 8.2 doesn't skip: not in code, after <, or in a spoiler."""
    code = code_spans(text)
    spoilers = spoiler_spans(text, code)
    for m in URL.finditer(text):
        start = m.start()
        if not (_inside(start, code) or (start > 0 and text[start - 1] == "<") or _inside(start, spoilers)):
            yield m


def has_tracking(text: str, rules: Sequence[Rule]) -> bool:
    """Whether a link in text has tracking junk: it's fixed, and its query isn't kept (spec 8.6)."""
    return any((fixed := _fix(m.group(), rules)) and fixed[1] for m in _fixable(text))


def find_fixes(text: str, rules: Sequence[Rule], rng: random.Random | None = None) -> Fixes:
    """The fixed links for a message (at most 5, repeats dropped, in order), and whether its
    previews can be hidden (spec 8.2 and 8.3). Given rng, tracking junk is faked (spec 8.7)
    after repeats are dropped."""
    code = code_spans(text)
    spoilers = spoiler_spans(text, code)
    found: dict[str, tuple[str, str | None]] = {}
    all_fixed = True
    for m in URL.finditer(text):
        start = m.start()
        if _inside(start, code) or (start > 0 and text[start - 1] == "<"):
            continue  # shows no preview
        fixed = None if _inside(start, spoilers) else _fix(m.group(), rules)
        if fixed is None:
            all_fixed = False
        elif fixed[0] not in found:
            if len(found) < MAX_LINKS:
                found[fixed[0]] = fixed
            else:
                all_fixed = False
    return Fixes([_posted(f, rng) for f in found.values()], bool(found) and all_fixed)


def fix_text(text: str, rules: Sequence[Rule], rng: random.Random | None = None) -> str | None:
    """The text with every link that section 8.2 fixes replaced by its fixed link, for replacing
    the message (spec 8.5); None when no link was fixed. Only the trimmed link is replaced, so
    punctuation after it stays; skipped and unfixable links stay as written. No limit of 5.
    Given rng, tracking junk is faked, each link with its own draws (spec 8.7)."""
    parts: list[str] = []
    end = 0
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


def _domain(value: str) -> str:
    """A domain from what a mod typed: a bare domain or a URL (spec 8.4)."""
    domain = value.strip().lower()
    if scheme := _SCHEME.match(domain):
        domain = domain[scheme.end() :]
    domain = domain.split("/", 1)[0]
    if not domain:
        raise ValueError("the site or host can't be empty")
    if len(domain) > MAX_DOMAIN_LENGTH or not _DOMAIN.fullmatch(domain):
        raise ValueError(f"{value.strip()!r} isn't a domain like instagram.com")
    return domain


def parse_site(value: str) -> str:
    """A rule's site as stored: its domain, without a leading www."""
    site = _domain(value).removeprefix("www.")
    if not _DOMAIN.fullmatch(site):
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
