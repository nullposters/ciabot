"""The new-build announcement. With CIABOT_ANNOUNCE_CHANNEL_ID set, the bot posts once to that channel
the first time it's ready on a build it hasn't announced: the commit, the one announced before it,
the pull requests merged into the Python bot in between (with a link to the whole comparison
when they don't all fit), and who signed it. Restarts on the same build post
nothing. Like the Go version's (impl/go/internal/bot/announce.go), it isn't in the spec.

A build is the newest commit that changed impl/python. deploy/build-info.sh writes its history into
ciabot/build-info.txt before the image is built; without that file the bot doesn't announce."""

from __future__ import annotations

import logging
import os
import re
import sys
import tempfile
import time
from dataclasses import dataclass
from pathlib import Path

from discord.utils import escape_markdown

logger = logging.getLogger("ciabot.announce")

BUILD_INFO = Path(__file__).with_name("build-info.txt")
# The last build announced. It sits next to the database rather than in it, as in the Go version.
ANNOUNCED_FILE = "announced-version"
REPO_URL = "https://github.com/nullposters/ciabot"
HEADER = "ciabot-build 1"
# Discord's limit is 2000 characters; the list stops short of it.
MAX_MESSAGE = 1900
MAX_TITLE = 90

_COMMIT = re.compile(r"[0-9a-f]{40}")
_FINGERPRINT = re.compile(r"[0-9A-F]{40}")
_MERGE = re.compile(r"Merge pull request #(\d+) from (\S+)")
_SQUASH = re.compile(r"(.*\S)\s*\(#(\d+)\)")


@dataclass(frozen=True)
class Change:
    """One commit in the history: a pull request's merge, or a commit pushed straight to the branch."""

    commit: str
    pr: int | None
    title: str


@dataclass(frozen=True)
class Build:
    """The commits that changed impl/python, newest first; the first is this build."""

    history: tuple[Change, ...]
    # Whether this build is signed by GitHub, or by a maintainer key the server trusts
    # (deploy/signatures.sh): True or False when the server checked, None when it doesn't; key is
    # the fingerprint of the key that signed it.
    signed: bool | None = None
    key: str = ""
    maintainer: bool = False

    @property
    def version(self) -> str:
        return self.history[0].commit

    def changes_since(self, previous: str) -> list[Change] | None:
        """What was merged after previous, newest first; None when previous isn't in the history (a
        rollback, or further back than the history goes)."""
        for i, change in enumerate(self.history):
            if change.commit == previous:
                return list(self.history[:i])
        return None


def change_of(commit: str, subject: str, body: str) -> Change:
    """Reads a pull request out of a commit: GitHub's merge commit (the title is the body's first
    line), a squash merge ("Title (#12)"), or else a plain commit."""
    if m := _MERGE.fullmatch(subject):
        title = next((line.strip() for line in body.split("\x1f") if line.strip()), m[2])
        return Change(commit, int(m[1]), title)
    if m := _SQUASH.fullmatch(subject):
        return Change(commit, int(m[2]), m[1])
    return Change(commit, None, subject.strip())


def parse_build_info(text: str) -> Build:
    lines = text.splitlines()
    if not lines or lines[0].strip() != HEADER:
        raise ValueError(f"doesn't start with {HEADER!r}")
    history = []
    signed: bool | None = None
    key = ""
    maintainer = False
    for n, line in enumerate(lines[1:], start=2):
        if not line.strip():
            continue
        if line.strip() == "unsigned" and not history:
            signed = False
            continue
        if line.startswith(("signed ", "maintainer ")) and not history:
            word, _, key = line.partition(" ")
            key = key.strip()
            if not _FINGERPRINT.fullmatch(key):
                raise ValueError(f"line {n}: not a key fingerprint")
            signed, maintainer = True, word == "maintainer"
            continue
        commit, _, rest = line.partition("\t")
        subject, _, body = rest.partition("\t")
        if not _COMMIT.fullmatch(commit):
            raise ValueError(f"line {n} doesn't start with a commit hash")
        history.append(change_of(commit, subject, body))
    if not history:
        raise ValueError("names no commit")
    return Build(tuple(history), signed, key, maintainer)


def read_build_info(path: Path = BUILD_INFO) -> Build | None:
    """The build from deploy/build-info.sh's file; None when there's none or it can't be read."""
    try:
        # bytes.decode reads UTF-8 whatever the locale.
        return parse_build_info(path.read_bytes().decode(errors="replace"))
    except FileNotFoundError:
        return None
    except (OSError, ValueError) as e:
        logger.warning("Can't read the build info in %s: %s", path, e)
        return None


def read_announced(path: Path) -> str:
    """The last build announced, or "" for none."""
    try:
        return path.read_bytes().decode().strip()
    except FileNotFoundError:
        return ""
    except (OSError, UnicodeDecodeError) as e:
        logger.warning("Can't read the last announced build in %s, so announcing this one: %s", path, e)
        return ""


def write_announced(path: Path, version: str) -> None:
    """Replaces the file in one step, so a crash never leaves half a version."""
    fd, tmp = tempfile.mkstemp(dir=path.parent, prefix=f".{path.name}.tmp-")
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(f"{version}\n".encode())
        os.replace(tmp, path)
    except BaseException:
        # tmp is already gone if an interrupt lands just after os.replace.
        Path(tmp).unlink(missing_ok=True)  # pragma: no mutate
        raise


def commit_link(commit: str) -> str:
    return f"commit [`{commit[:7]}`](<{REPO_URL}/commit/{commit}>)"


def change_line(change: Change) -> str:
    title = change.title if len(change.title) <= MAX_TITLE else change.title[: MAX_TITLE - 1].rstrip() + "…"
    title = escape_markdown(title)
    if change.pr is not None:
        return f"- [#{change.pr}](<{REPO_URL}/pull/{change.pr}>) {title}"
    return f"- [`{change.commit[:7]}`](<{REPO_URL}/commit/{change.commit}>) {title}"


def signature_line(build: Build) -> str:
    if build.signed and build.maintainer:
        return f"Signed by a maintainer's key the server trusts, `{build.key[-16:]}`, not by GitHub"
    if build.signed:
        return f"Signed by GitHub, checked against key `{build.key[-16:]}`"
    if build.signed is False:
        return "**Not signed by GitHub** or a trusted maintainer: it wasn't merged on GitHub"
    return "GitHub's signature not checked"


def announcement(build: Build, previous: str, started: float) -> str:
    """The message for build; previous is the last build announced ("" for none), started when the
    bot started (a Unix time)."""
    head = [f"**CIABot (Python) is up on a new build:** {commit_link(build.version)}"]
    changes: list[Change] | None = None
    if previous:
        changes = build.changes_since(previous)
        if _COMMIT.fullmatch(previous):
            gone = "" if changes is not None else " (not in this build's history: a rollback, or long ago)"
            head.append(f"Previous: {commit_link(previous)}{gone}")
        else:
            shown = previous[:40].replace("`", "'")
            head.append(f"Previous: `{shown}`")
    unix = int(started)
    tail = f"{signature_line(build)}\nUp since <t:{unix}:f> (<t:{unix}:R>)"
    if changes is None:
        return "\n".join([*head, tail])
    if not changes:
        return "\n".join([*head, "Nothing merged in between", tail])
    lines = [f"Merged since then ({len(changes)}):"]
    used = sum(len(s) + 1 for s in [*head, lines[0], tail])
    # What doesn't fit links to the whole comparison on GitHub, as in the Go version.
    compare = f"{REPO_URL}/compare/{previous[:12]}...{build.version[:12]}"

    def more(count: int) -> str:
        return f"- …and [{count} more](<{compare}>)"

    for i, change in enumerate(changes):
        line = change_line(change)
        rest = len(changes) - i
        # Room for this line, and for the "and N more" line after it unless it's the last.
        if used + len(line) + 1 + (len(more(rest - 1)) + 1 if rest > 1 else 0) > MAX_MESSAGE:
            lines.append(more(rest))
            break
        lines.append(line)
        used += len(line) + 1
    return "\n".join([*head, *lines, tail])


def build_command(db_path: Path, info: Path = BUILD_INFO) -> int:
    """python -m ciabot build: prints the build and the announcement the bot would post for it."""
    build = read_build_info(info)
    if build is None:
        print(f"No build info in {info}: deploy/build-info.sh writes it before the image is built.", file=sys.stderr)
        return 1
    print(f"Build: {build.version}")
    previous = read_announced(db_path.parent / ANNOUNCED_FILE)
    if previous == build.version:
        print("Already announced; a restart posts nothing.")
        return 0
    print("Not announced yet. With CIABOT_ANNOUNCE_CHANNEL_ID set, the bot posts:\n")
    print(announcement(build, previous, time.time()))
    return 0
