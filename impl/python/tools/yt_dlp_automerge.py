"""Merges a Dependabot update of the Python bot's yt-dlp pin once its checks pass.

.github/workflows/yt-dlp-automerge.yml runs this from main when CI python finishes on a Dependabot
pull request. It merges only a pull request that:

- Dependabot opened, from a branch of this repository, against main, and still has the head the
  checks ran on;
- has only Dependabot's own signed commits;
- changes nothing but the `yt-dlp==` line of impl/python/requirements.txt, to a newer version;
- passed every required check (REQUIRED below).

Anything else is left for a person, without failing. The merge uses MERGE_TOKEN, the token of the
repository's automerge GitHub App: main needs a code owner's review, which only that app may
bypass, and a merge made with the workflow's own token wouldn't start the release
(python-release.yml).

Environment: GH_TOKEN (reads), MERGE_TOKEN (merges; empty: only says what it would do), REPO
(owner/name), HEAD_SHA and HEAD_BRANCH (the run's), and GITHUB_API_URL.
"""

from __future__ import annotations

import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Callable
from typing import Any

DEPENDABOT = "dependabot[bot]"
FILE = "impl/python/requirements.txt"
VERSION = re.compile(r"\d+(?:\.\d+)+")
PIN = re.compile(rf"yt-dlp==({VERSION.pattern})")
# The checks that must have passed on the head: CI python's jobs.
REQUIRED = ("python checks", "python mutation tests")

Api = Callable[..., Any]


def github(base: str, token: str) -> Api:
    """A GitHub REST call: api(method, path, body=None) -> the decoded JSON."""

    def call(method: str, path: str, body: dict | None = None) -> Any:
        data = json.dumps(body).encode() if body is not None else None
        request = urllib.request.Request(
            base + path,
            data=data,
            method=method,
            headers={
                "Accept": "application/vnd.github+json",
                "Authorization": f"Bearer {token}",
                "User-Agent": "ciabot-yt-dlp-automerge",
                "X-GitHub-Api-Version": "2022-11-28",
            },
        )
        with urllib.request.urlopen(request, timeout=30) as response:
            return json.loads(response.read() or b"null")

    return call


def version(text: str) -> tuple[int, ...]:
    return tuple(int(part) for part in text.split("."))


def bump(patch: str) -> tuple[str, str] | None:
    """The old and new yt-dlp versions, when the patch changes that pin and nothing else."""
    changed = [line for line in patch.splitlines() if line[:1] in "+-" and not line.startswith(("+++", "---"))]
    removed = [line[1:] for line in changed if line[0] == "-"]
    added = [line[1:] for line in changed if line[0] == "+"]
    if len(removed) != 1 or len(added) != 1:
        return None
    old, new = PIN.fullmatch(removed[0]), PIN.fullmatch(added[0])
    if old is None or new is None or version(new[1]) <= version(old[1]):
        return None
    return old[1], new[1]


class Refused(Exception):
    """Why a pull request mustn't be merged."""


def check(api: Api, repo: str, pr: dict, head_sha: str) -> tuple[str, str]:
    """The old and new yt-dlp versions, when the pull request may be merged; Refused otherwise."""
    number = pr["number"]
    if pr["state"] != "open" or pr.get("draft"):
        raise Refused(f"#{number} isn't open")
    if pr["user"]["login"] != DEPENDABOT:
        raise Refused(f"#{number} isn't Dependabot's")
    if pr["base"]["ref"] != "main" or (pr["head"]["repo"] or {}).get("full_name") != repo:
        raise Refused(f"#{number} isn't from this repository into main")
    if pr["head"]["sha"] != head_sha:
        raise Refused(f"#{number} has changed since its checks ran")
    for commit in api("GET", f"/repos/{repo}/pulls/{number}/commits?per_page=100"):
        author = (commit.get("author") or {}).get("login")
        if author != DEPENDABOT or not commit["commit"]["verification"]["verified"]:
            raise Refused(f"#{number} has a commit that isn't Dependabot's own: {commit['sha'][:12]}")
    files = api("GET", f"/repos/{repo}/pulls/{number}/files?per_page=100")
    if [(f["filename"], f["status"]) for f in files] != [(FILE, "modified")]:
        raise Refused(f"#{number} changes more than {FILE}")
    versions = bump(files[0].get("patch", ""))
    if versions is None:
        raise Refused(f"#{number} changes more than the yt-dlp version")
    runs = api("GET", f"/repos/{repo}/commits/{head_sha}/check-runs?per_page=100")["check_runs"]
    passed = {r["name"] for r in runs if r["status"] == "completed" and r["conclusion"] == "success"}
    if missing := [name for name in REQUIRED if name not in passed]:
        raise Refused(f"#{number} hasn't passed {', '.join(missing)}")
    return versions


def run(read: Api, merge: Api | None, repo: str, head_sha: str, head_branch: str, out=print) -> int:
    owner = repo.split("/")[0]
    query = urllib.parse.urlencode({"head": f"{owner}:{head_branch}", "state": "open"})
    pulls = read("GET", f"/repos/{repo}/pulls?{query}")
    if len(pulls) != 1:
        out(f"No single open pull request for {head_branch}; nothing to merge.")
        return 0
    number = pulls[0]["number"]
    try:
        old, new = check(read, repo, pulls[0], head_sha)
    except Refused as e:
        out(f"Not merging: {e}.")
        return 0
    if merge is None:
        out(f"::warning::#{number} (yt-dlp {old} to {new}) passed; set up the automerge app to merge it.")
        return 0
    try:
        merge("PUT", f"/repos/{repo}/pulls/{number}/merge", {"sha": head_sha, "merge_method": "merge"})
    except urllib.error.HTTPError as e:
        out(f"::error::Couldn't merge #{number}: HTTP {e.code} {e.read().decode(errors='replace')[:300]}")
        return 1
    out(f"Merged #{number}: yt-dlp {old} to {new}.")
    return 0


def main() -> int:
    env = os.environ
    base = env.get("GITHUB_API_URL", "https://api.github.com")
    merge_token = env.get("MERGE_TOKEN", "")
    return run(
        github(base, env["GH_TOKEN"]),
        github(base, merge_token) if merge_token else None,
        env["REPO"],
        env["HEAD_SHA"],
        env["HEAD_BRANCH"],
    )


if __name__ == "__main__":
    sys.exit(main())
