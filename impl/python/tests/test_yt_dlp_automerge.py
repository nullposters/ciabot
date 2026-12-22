"""tools/yt_dlp_automerge.py, which merges Dependabot's yt-dlp updates, against a fake GitHub."""

from __future__ import annotations

import copy
import importlib.util
import io
import urllib.error
from pathlib import Path

import pytest

spec = importlib.util.spec_from_file_location(
    "yt_dlp_automerge", Path(__file__).parent.parent / "tools" / "yt_dlp_automerge.py"
)
assert spec and spec.loader
automerge = importlib.util.module_from_spec(spec)
spec.loader.exec_module(automerge)

REPO = "nullposters/ciabot"
BRANCH = "dependabot/pip/impl/python/yt-dlp-2026.12.20"
SHA = "a" * 40
PATCH = """@@ -1,7 +1,7 @@
 discord.py==2.7.1
 python-dotenv==1.2.4
 tomli-w==1.2.0
-yt-dlp==2026.12.12
+yt-dlp==2026.12.20
 # yt-dlp's TikTok extractor needs it to pass for a browser."""


class FakeGitHub:
    """Answers the calls the script makes, and records them."""

    def __init__(self):
        self.calls: list[tuple] = []
        self.pulls = [
            {
                "number": 240,
                "state": "open",
                "draft": False,
                "user": {"login": "dependabot[bot]"},
                "base": {"ref": "main"},
                "head": {"sha": SHA, "repo": {"full_name": REPO}},
            }
        ]
        self.commits = [
            {"sha": SHA, "author": {"login": "dependabot[bot]"}, "commit": {"verification": {"verified": True}}}
        ]
        self.files = [{"filename": "impl/python/requirements.txt", "status": "modified", "patch": PATCH}]
        self.checks = [
            {"name": "python checks", "status": "completed", "conclusion": "success"},
            {"name": "python mutation tests", "status": "completed", "conclusion": "success"},
            {"name": "check / Elide Python checks", "status": "completed", "conclusion": "success"},
        ]
        self.merge_error: urllib.error.HTTPError | None = None

    def __call__(self, method, path, body=None):
        self.calls.append((method, path, body))
        if method == "PUT":
            if self.merge_error:
                raise self.merge_error
            return {"merged": True}
        if path.startswith(f"/repos/{REPO}/pulls?"):
            return copy.deepcopy(self.pulls)
        if path.endswith("/commits?per_page=100"):
            return copy.deepcopy(self.commits)
        if path.endswith("/files?per_page=100"):
            return copy.deepcopy(self.files)
        if path == f"/repos/{REPO}/commits/{SHA}/check-runs?per_page=100":
            return {"check_runs": copy.deepcopy(self.checks)}
        raise AssertionError(f"unexpected call {method} {path}")


@pytest.fixture
def gh():
    return FakeGitHub()


def run(gh, *, merge=True):
    said: list[str] = []
    code = automerge.run(gh, gh if merge else None, REPO, SHA, BRANCH, out=said.append)
    return code, said


def merges(gh):
    return [call for call in gh.calls if call[0] == "PUT"]


def test_a_passing_yt_dlp_update_is_merged_at_the_checked_head(gh):
    code, said = run(gh)
    assert code == 0
    assert said == ["Merged #240: yt-dlp 2026.12.12 to 2026.12.20."]
    assert merges(gh) == [("PUT", f"/repos/{REPO}/pulls/240/merge", {"sha": SHA, "merge_method": "merge"})]
    branch = BRANCH.replace("/", "%2F")
    assert gh.calls[0] == ("GET", f"/repos/{REPO}/pulls?head=nullposters%3A{branch}&state=open", None)


def test_without_the_merge_token_it_only_says_so(gh):
    code, said = run(gh, merge=False)
    assert code == 0 and merges(gh) == []
    assert said == ["::warning::#240 (yt-dlp 2026.12.12 to 2026.12.20) passed; set CIABOT_AUTOMERGE_TOKEN to merge it."]


def refuse(gh, reason):
    code, said = run(gh)
    assert code == 0 and merges(gh) == []
    assert said == [f"Not merging: #240 {reason}."]


@pytest.mark.parametrize(
    ("change", "reason"),
    [
        (lambda pr: pr.update(state="closed"), "isn't open"),
        (lambda pr: pr.update(draft=True), "isn't open"),
        (lambda pr: pr.update(user={"login": "someone"}), "isn't Dependabot's"),
        (lambda pr: pr.update(base={"ref": "dev"}), "isn't from this repository into main"),
        (lambda pr: pr["head"].update(repo={"full_name": "fork/ciabot"}), "isn't from this repository into main"),
        (lambda pr: pr["head"].update(repo=None), "isn't from this repository into main"),
        (lambda pr: pr["head"].update(sha="b" * 40), "has changed since its checks ran"),
    ],
)
def test_only_dependabots_open_pull_request_at_the_checked_head_is_merged(gh, change, reason):
    change(gh.pulls[0])
    refuse(gh, reason)


@pytest.mark.parametrize(
    "commit",
    [
        {"sha": "c" * 40, "author": {"login": "someone"}, "commit": {"verification": {"verified": True}}},
        {"sha": "c" * 40, "author": None, "commit": {"verification": {"verified": True}}},
        {"sha": "c" * 40, "author": {"login": "dependabot[bot]"}, "commit": {"verification": {"verified": False}}},
    ],
)
def test_a_commit_that_isnt_dependabots_own_stops_it(gh, commit):
    gh.commits.append(commit)
    refuse(gh, f"has a commit that isn't Dependabot's own: {'c' * 12}")


@pytest.mark.parametrize(
    "files",
    [
        [{"filename": "impl/python/requirements-dev.txt", "status": "modified", "patch": PATCH}],
        [{"filename": "impl/python/requirements.txt", "status": "added", "patch": PATCH}],
        [
            {"filename": "impl/python/requirements.txt", "status": "modified", "patch": PATCH},
            {"filename": "impl/python/Dockerfile", "status": "modified", "patch": "-a\n+b"},
        ],
        [],
    ],
)
def test_only_the_requirements_file_may_change(gh, files):
    gh.files = files
    refuse(gh, "changes more than impl/python/requirements.txt")


@pytest.mark.parametrize(
    "patch",
    [
        "-yt-dlp==2026.12.12\n+yt-dlp==2026.12.20\n-curl-cffi==0.17.0\n+curl-cffi==0.17.1",
        "-curl-cffi==0.17.0\n+curl-cffi==0.17.1",
        "-yt-dlp==2026.12.12\n+yt-dlp==2026.12.12",
        "-yt-dlp==2026.12.20\n+yt-dlp==2026.12.12",
        "-yt-dlp==2026.12.12\n+yt-dlp==2026.12.20 --hash=x",
        "-yt-dlp==2026.12.12\n+yt-dlp[default]==2026.12.20",
        "+yt-dlp==2026.12.20",
        "-yt-dlp==2026.12.12",
        "",
    ],
)
def test_only_a_newer_yt_dlp_pin_may_change(gh, patch):
    gh.files[0]["patch"] = patch
    refuse(gh, "changes more than the yt-dlp version")


def test_a_file_without_a_patch_is_refused(gh):
    del gh.files[0]["patch"]
    refuse(gh, "changes more than the yt-dlp version")


def test_versions_compare_as_numbers():
    assert automerge.bump("-yt-dlp==2026.9.30\n+yt-dlp==2026.10.1") == ("2026.9.30", "2026.10.1")
    assert automerge.bump("-yt-dlp==2026.12.12\n+yt-dlp==2026.12.12.1") == ("2026.12.12", "2026.12.12.1")
    assert automerge.bump("--- a/x\n+++ b/x\n-yt-dlp==1.0\n+yt-dlp==1.1") == ("1.0", "1.1")


@pytest.mark.parametrize(
    ("checks", "missing"),
    [
        ([], "python checks, python mutation tests"),
        ([{"name": "python checks", "status": "completed", "conclusion": "success"}], "python mutation tests"),
        (
            [
                {"name": "python checks", "status": "completed", "conclusion": "failure"},
                {"name": "python mutation tests", "status": "in_progress", "conclusion": None},
            ],
            "python checks, python mutation tests",
        ),
    ],
)
def test_both_python_jobs_must_have_passed(gh, checks, missing):
    gh.checks = checks
    refuse(gh, f"hasn't passed {missing}")


@pytest.mark.parametrize("count", [0, 2])
def test_no_single_pull_request_for_the_branch_merges_nothing(gh, count):
    gh.pulls = gh.pulls * count
    code, said = run(gh)
    assert code == 0 and merges(gh) == []
    assert said == [f"No single open pull request for {BRANCH}; nothing to merge."]


def test_a_refused_merge_fails_the_run(gh):
    gh.merge_error = urllib.error.HTTPError("url", 405, "Not Allowed", {}, io.BytesIO(b'{"message": "not mergeable"}'))
    code, said = run(gh)
    assert code == 1
    assert said == ['::error::Couldn\'t merge #240: HTTP 405 {"message": "not mergeable"}']


def test_main_reads_with_one_token_and_merges_with_the_other(gh, monkeypatch):
    made = []

    def github(base, token):
        made.append((base, token))
        return gh

    monkeypatch.setattr(automerge, "github", github)
    env = {"GH_TOKEN": "read", "MERGE_TOKEN": "merge", "REPO": REPO, "HEAD_SHA": SHA, "HEAD_BRANCH": BRANCH}
    for name, value in env.items():
        monkeypatch.setenv(name, value)
    monkeypatch.delenv("GITHUB_API_URL", raising=False)
    assert automerge.main() == 0
    assert made == [("https://api.github.com", "read"), ("https://api.github.com", "merge")]
    assert len(merges(gh)) == 1

    made.clear()
    gh.calls.clear()
    monkeypatch.setenv("MERGE_TOKEN", "")
    monkeypatch.setenv("GITHUB_API_URL", "https://ghe.example/api/v3")
    assert automerge.main() == 0
    assert made == [("https://ghe.example/api/v3", "read")] and merges(gh) == []


def test_the_api_call_sends_the_token_and_decodes_the_answer(monkeypatch):
    sent = []

    class Response(io.BytesIO):
        def __enter__(self):
            return self

        def __exit__(self, *exc):
            return None

    def urlopen(request, timeout):
        sent.append((request, timeout))
        return Response(b'{"merged": true}')

    monkeypatch.setattr(automerge.urllib.request, "urlopen", urlopen)
    api = automerge.github("https://api.github.com", "tok")
    assert api("PUT", "/repos/x/pulls/1/merge", {"sha": SHA}) == {"merged": True}
    ((request, timeout),) = sent
    assert (request.full_url, request.get_method(), timeout) == (
        "https://api.github.com/repos/x/pulls/1/merge",
        "PUT",
        30,
    )
    assert request.data == b'{"sha": "' + SHA.encode() + b'"}'
    assert request.get_header("Authorization") == "Bearer tok"
    assert request.get_header("Accept") == "application/vnd.github+json"
    sent.clear()
    monkeypatch.setattr(automerge.urllib.request, "urlopen", lambda request, timeout: Response(b""))
    assert api("GET", "/x") is None
