"""deploy/updater.py's commands, settings, GitHub client, attestation check and the run around an install."""

from __future__ import annotations

import http.client
import json
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path
from types import ModuleType, SimpleNamespace

import pytest

from .test_updater import NEW_COMMIT, NEW_DIGEST, OLD_COMMIT, OLD_DIGEST, Clock, FakeHttp, FakeServer, updater

UPSTREAM = "3" * 40
RELEASES = f"{updater.API}/repos/{updater.REPO}/releases?per_page=30&page="
ATTESTATIONS = f"{updater.API}/repos/{updater.REPO}/attestations/"
FAILED = f"no attestation of {NEW_DIGEST} from .github/workflows/python-release.yml on main"


# Running commands.


@pytest.fixture
def subprocess_run(monkeypatch):
    """subprocess.run, answering with .result and keeping what it was asked."""
    fake = SimpleNamespace(calls=[], result=(0, "", ""))

    def run(args, **kwargs):
        fake.calls.append((args, kwargs))
        code, out, err = fake.result
        return subprocess.CompletedProcess(args, code, out, err)

    monkeypatch.setattr(updater.subprocess, "run", run)
    return fake


def test_a_command_runs_in_the_checkout_capturing_text(subprocess_run, tmp_path):
    subprocess_run.result = (0, "ok\n", "")
    done = updater.run_command(["git", "status"], cwd=tmp_path)
    assert (done.returncode, done.stdout) == (0, "ok\n")
    assert subprocess_run.calls == [
        (["git", "status"], {"cwd": tmp_path, "capture_output": True, "text": True, "timeout": 1800})
    ]
    updater.run_command(["git", "fetch"], cwd=tmp_path, timeout=300)
    assert subprocess_run.calls[-1][1]["timeout"] == 300


@pytest.mark.parametrize(
    ("out", "err", "code", "why"),
    [
        ("progress\n", "hint: one\nhint: two\nfatal: not a git repository\n", 128, "fatal: not a git repository"),
        ("pulling\nError: manifest unknown\n", "", 1, "Error: manifest unknown"),
        ("", "  \n", 3, "3"),
    ],
)
def test_a_failing_command_says_which_and_its_last_error_line(subprocess_run, tmp_path, out, err, code, why):
    subprocess_run.result = (code, out, err)
    with pytest.raises(updater.UpdateError) as e:
        updater.run_command(["docker", "compose", "-f", "x.yml", "up"], cwd=tmp_path)
    assert str(e.value) == f"`docker compose -f` failed: {why}"


def test_a_command_run_unchecked_may_fail(subprocess_run, tmp_path):
    subprocess_run.result = (1, "", "fatal: no upstream\n")
    assert updater.run_command(["git", "rev-parse", "@{upstream}"], cwd=tmp_path, check=False).returncode == 1


def test_commands_run_in_the_checkout_and_compose_names_both_files(tmp_path):
    calls = []

    def run(args, *, cwd, check, timeout):
        calls.append((args, cwd, check, timeout))
        return subprocess.CompletedProcess(args, 0, "out", "")

    u = updater.Updater(tmp_path, run=run, log=print)
    assert u.cmd("git", "status").stdout == "out"
    u.cmd("git", "fetch", check=False, timeout=300)
    u.compose("up", "--detach")
    u.compose("logs", check=False, timeout=60)
    files = ["docker", "compose", "-f", "docker-compose.yml", "-f", ".deploy/compose.yml"]
    assert calls == [
        (["git", "status"], tmp_path, True, 1800),
        (["git", "fetch"], tmp_path, False, 300),
        ([*files, "up", "--detach"], tmp_path, True, 600),
        ([*files, "logs"], tmp_path, False, 60),
    ]


def test_without_a_log_it_prints_timestamped_lines_at_once(tmp_path, monkeypatch):
    class Stdout:
        def __init__(self):
            self.text, self.flushed = "", 0

        def write(self, text):
            self.text += text

        def flush(self):
            self.flushed += 1

    out = Stdout()
    monkeypatch.setattr(sys, "stdout", out)
    updater.Updater(tmp_path).log("Checkout updated to 3333333")
    assert re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d[+-]\d{4} Checkout updated to 3333333\n", out.text)
    assert out.flushed  # systemd's journal gets each line as it happens


# GitHub.


class Response:
    def __init__(self, body, etag=None):
        self.body, self.status, self.reads = body, 200, []
        self.headers = http.client.HTTPMessage()
        if etag:
            self.headers["ETag"] = etag

    def read(self, size):
        self.reads.append(size)
        return self.body[:size]

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


@pytest.fixture
def urlopen(monkeypatch):
    """urllib's urlopen, answering with .answer (a Response, or an exception to raise)."""
    fake = SimpleNamespace(opened=[], answer=Response(b"{}"))

    def urlopen(request, timeout=None):
        fake.opened.append((request, timeout))
        if isinstance(fake.answer, Exception):
            raise fake.answer
        return fake.answer

    monkeypatch.setattr(urllib.request, "urlopen", urlopen)
    return fake


def test_github_is_asked_with_its_media_type_and_a_user_agent(urlopen):
    urlopen.answer = Response(b'[{"tag_name": "py-r1"}]', etag='"v1"')
    url = RELEASES + "1"
    assert updater.Http().get(url) == (200, b'[{"tag_name": "py-r1"}]', '"v1"')
    ((request, timeout),) = urlopen.opened
    assert request.full_url == url and timeout == 30
    assert dict(request.header_items()) == {"User-agent": updater.USER_AGENT, "Accept": "application/vnd.github+json"}
    assert urlopen.answer.reads == [updater.MAX_DOWNLOAD + 1]


def test_an_etag_asks_only_for_changes(urlopen):
    url = RELEASES + "1"
    urlopen.answer = Response(b"[]")
    assert updater.Http().get(url, '"v1"') == (200, b"[]", "")
    assert urlopen.opened[0][0].get_header("If-none-match") == '"v1"'
    urlopen.answer = urllib.error.HTTPError(url, 304, "Not Modified", http.client.HTTPMessage(), None)
    assert updater.Http().get(url, '"v1"') == (304, b"", '"v1"')


def test_a_download_is_capped(urlopen):
    url = "https://example.invalid/image.json"
    urlopen.answer = Response(b"x" * updater.MAX_DOWNLOAD)
    assert len(updater.Http().get(url)[1]) == updater.MAX_DOWNLOAD
    urlopen.answer = Response(b"x" * (updater.MAX_DOWNLOAD + 1))
    with pytest.raises(updater.UpdateError, match=r"^https://example\.invalid/image\.json is too big$"):
        updater.Http().get(url)


@pytest.mark.parametrize(
    ("error", "message"),
    [
        (urllib.error.HTTPError(RELEASES + "1", 404, "Not Found", http.client.HTTPMessage(), None), "answered 404"),
        (urllib.error.URLError("Connection refused"), "couldn't reach {url}: <urlopen error Connection refused>"),
        (TimeoutError("timed out"), "couldn't reach {url}: timed out"),
    ],
)
def test_github_not_answering_fails_the_update(urlopen, error, message):
    url = RELEASES + "1"
    urlopen.answer = error
    with pytest.raises(updater.UpdateError) as e:
        updater.Http().get(url)
    assert str(e.value) == (message.format(url=url) if "{url}" in message else f"{url} {message}")


def test_json_from_github(urlopen):
    url = "https://example.invalid/image.json"
    urlopen.answer = Response(b'{"format": 1}')
    assert updater.Http().get_json(url) == {"format": 1}
    urlopen.answer = Response(b"<html>")
    with pytest.raises(updater.UpdateError) as e:
        updater.Http().get_json(url)
    assert str(e.value) == f"{url} isn't JSON"


# The attestation check.


@pytest.fixture
def sigstore(monkeypatch):
    """The parts of sigstore the check uses. A bundle here says who signed it and what it carries;
    verify_dsse refuses it unless that matches the policy, as sigstore does with real signatures."""
    fake = SimpleNamespace(trust_root_refreshes=True, production=[])

    class Bundle:
        @classmethod
        def from_json(cls, text):
            bundle = cls()
            bundle.data = json.loads(text)
            if not isinstance(bundle.data, dict):
                raise ValueError("not a bundle")
            return bundle

    class Identity:
        def __init__(self, *, identity, issuer=None):
            self.identity, self.issuer = identity, issuer

    class Verifier:
        @classmethod
        def production(cls, *, offline=False):
            fake.production.append(offline)
            if not offline and not fake.trust_root_refreshes:
                raise OSError("can't reach tuf-repo-cdn.sigstore.dev")
            return cls()

        def verify_dsse(self, bundle, policy):
            data = bundle.data
            if "error" in data:
                raise ValueError(data["error"])
            if data["identity"] != policy.identity or policy.issuer not in (None, data["issuer"]):
                raise ValueError("Certificate's SANs do not match the policy")
            return data["kind"], json.dumps(data["statement"]).encode()

    models, verify = ModuleType("sigstore.models"), ModuleType("sigstore.verify")
    models.Bundle = Bundle
    verify.Verifier, verify.policy = Verifier, SimpleNamespace(Identity=Identity)
    monkeypatch.setitem(sys.modules, "sigstore", ModuleType("sigstore"))
    monkeypatch.setitem(sys.modules, "sigstore.models", models)
    monkeypatch.setitem(sys.modules, "sigstore.verify", verify)
    return fake


def attestation(
    digest=NEW_DIGEST,
    *,
    image=updater.IMAGE,
    identity=updater.IDENTITY,
    issuer=updater.ISSUER,
    kind="application/vnd.in-toto+json",
    predicate="https://slsa.dev/provenance/v1",
    subjects=None,
):
    if subjects is None:
        subjects = [{"name": image, "digest": {"sha256": digest.removeprefix("sha256:")}}]
    statement = {"_type": "https://in-toto.io/Statement/v1", "subject": subjects}
    if predicate is not None:
        statement["predicateType"] = predicate
    return {"bundle": {"identity": identity, "issuer": issuer, "kind": kind, "statement": statement}}


class AttestationHttp:
    def __init__(self, answers):
        self.answers, self.asked = answers, []

    def get_json(self, url):
        self.asked.append(url)
        if url not in self.answers:
            raise updater.UpdateError(f"{url} answered 404")
        return self.answers[url]


def check(answer, digest=NEW_DIGEST):
    """Runs the check of digest with GitHub answering answer; returns what it logged."""
    http = AttestationHttp({ATTESTATIONS + digest: answer})
    logs: list[str] = []
    updater.verify_attestation(digest, http, logs.append)
    assert http.asked == [ATTESTATIONS + digest]
    return logs


def test_a_release_built_by_the_release_workflow_on_main_passes(sigstore):
    assert check({"attestations": [attestation()]}) == []
    assert sigstore.production == [False]


def test_the_installed_trust_root_is_used_when_it_cant_be_refreshed(sigstore):
    sigstore.trust_root_refreshes = False
    assert check({"attestations": [attestation()]}) == [
        "Couldn't refresh Sigstore's trust root, so using the one installed: can't reach tuf-repo-cdn.sigstore.dev"
    ]
    assert sigstore.production == [False, True]


def test_a_good_attestation_counts_after_ones_that_dont(sigstore):
    attestations = [
        {"bundle": {"error": "invalid signature"}},
        attestation(kind="application/json"),
        attestation(predicate="https://spdx.dev/Document"),
        attestation(image="ghcr.io/nullposters/other"),
        attestation(),
    ]
    assert check({"attestations": attestations}) == []


FORK = "https://github.com/someone/ciabot/.github/workflows/python-release.yml@refs/heads/main"
SIGNED_ELSEWHERE = ": Certificate's SANs do not match the policy"


@pytest.mark.parametrize(
    ("answer", "detail"),
    [
        ({}, ""),
        ({"attestations": []}, ""),
        ({"attestations": [attestation(identity=FORK)]}, SIGNED_ELSEWHERE),
        ({"attestations": [attestation(identity=updater.IDENTITY.replace("main", "dev"))]}, SIGNED_ELSEWHERE),
        ({"attestations": [attestation(issuer="https://issuer.example")]}, SIGNED_ELSEWHERE),
        ({"attestations": [attestation(kind="application/json")]}, ""),
        ({"attestations": [attestation(predicate="https://spdx.dev/Document")]}, ""),
        ({"attestations": [attestation(predicate=None)]}, ""),
        ({"attestations": [attestation(image="ghcr.io/nullposters/other")]}, ""),
        ({"attestations": [attestation(OLD_DIGEST)]}, ""),
        ({"attestations": [attestation(subjects=[{"name": updater.IMAGE}])]}, ""),
        ({"attestations": [attestation(subjects=[])]}, ""),
        ({"attestations": [{"bundle": None}]}, ": not a bundle"),
        ({"attestations": [{}]}, ": 'bundle'"),
    ],
    ids=[
        "no list",
        "none",
        "a fork",
        "another branch",
        "another issuer",
        "not in-toto",
        "not provenance",
        "no predicate",
        "another image",
        "another digest",
        "no digest",
        "no subject",
        "no bundle",
        "bundle missing",
    ],
)
def test_anything_else_is_refused(sigstore, answer, detail):
    with pytest.raises(updater.UpdateError) as e:
        check(answer)
    assert str(e.value) == FAILED + detail


def test_the_reasons_attestations_were_refused_are_given_in_short(sigstore):
    attestations = [{"bundle": {"error": "bad signature\nat line 1"}}, {"bundle": {"error": "x" * 250}}]
    with pytest.raises(updater.UpdateError) as e:
        check({"attestations": attestations})
    assert str(e.value) == f"{FAILED}: bad signature; {'x' * 200}"


def test_no_attestation_on_github_is_refused(sigstore):
    http = AttestationHttp({})
    with pytest.raises(updater.UpdateError) as e:
        updater.verify_attestation(NEW_DIGEST, http, print)
    assert str(e.value) == f"no attestation for {NEW_DIGEST}: {ATTESTATIONS}{NEW_DIGEST} answered 404"


def test_without_sigstore_nothing_is_installed(monkeypatch):
    for name in ("sigstore", "sigstore.models", "sigstore.verify"):
        monkeypatch.setitem(sys.modules, name, None)
    with pytest.raises(updater.UpdateError) as e:
        updater.verify_attestation(NEW_DIGEST, AttestationHttp({}), print)
    assert str(e.value) == "sigstore isn't installed: run deploy/setup-server.sh again"


# Settings.


def test_read_env(tmp_path):
    path = tmp_path / ".env"
    assert updater.read_env(path) == {}
    path.write_bytes(
        '# A=commented out\r\nURL=https://example.com/?a=b\r\nE=""\nQ=\'unclosed\nEMPTY=\nX=XmasX\nNAME=café\n'.encode()
    )
    assert updater.read_env(path) == {
        "URL": "https://example.com/?a=b",
        "E": "",
        "Q": "'unclosed",
        "EMPTY": "",
        "X": "XmasX",
        "NAME": "café",
    }


@pytest.fixture
def no_environment(monkeypatch):
    monkeypatch.delenv("CIABOT_UPDATES", raising=False)
    monkeypatch.delenv("COMPOSE_PROJECT_NAME", raising=False)
    return monkeypatch


@pytest.mark.parametrize(
    ("environ", "dotenv", "settings", "logged"),
    [
        ({}, "", ("release", "ciabot"), []),
        ({}, "CIABOT_UPDATES=build\n", ("build", "ciabot"), []),
        ({}, "CIABOT_UPDATES= Build \n", ("build", "ciabot"), []),
        ({}, "CIABOT_UPDATES=release\nCIABOT_TOPICS=false\n", ("release", "ciabot"), []),
        ({}, "CIABOT_UPDATES=off\n", ("off", "ciabot"), []),
        ({"CIABOT_UPDATES": "off"}, "CIABOT_UPDATES=build\n", ("off", "ciabot"), []),
        ({}, "CIABOT_TOPICS=false\n", ("build", "ciabot"), []),
        ({}, "CIABOT_FFMPEG=False\n", ("build", "ciabot"), []),
        ({}, "CIABOT_TOPICS=true\nCIABOT_FFMPEG=true\n", ("release", "ciabot"), []),
        (
            {},
            "CIABOT_UPDATES=Sometimes\n",
            ("release", "ciabot"),
            ["CIABOT_UPDATES=sometimes isn't release, build or off, so using the default"],
        ),
        ({}, "COMPOSE_PROJECT_NAME= nsa \n", ("release", "nsa"), []),
        ({"COMPOSE_PROJECT_NAME": "cia2"}, "COMPOSE_PROJECT_NAME=nsa\n", ("release", "cia2"), []),
    ],
)
def test_settings_come_from_the_environment_then_dotenv(no_environment, tmp_path, environ, dotenv, settings, logged):
    for name, value in environ.items():
        no_environment.setenv(name, value)
    (tmp_path / ".env").write_text(dotenv)
    logs: list[str] = []
    assert updater.Updater(tmp_path, log=logs.append).settings() == settings
    assert logs == logged


def test_a_bad_compose_project_name_fails(no_environment, tmp_path):
    (tmp_path / ".env").write_text("COMPOSE_PROJECT_NAME=My Bot\n")
    with pytest.raises(updater.UpdateError) as e:
        updater.Updater(tmp_path, log=print).settings()
    assert str(e.value) == "COMPOSE_PROJECT_NAME=My Bot isn't a docker compose project name"


# The run.


class GitServer(FakeServer):
    """FakeServer with a branch that has new commits, deploy/signatures.sh and git merge."""

    def __init__(self, root):
        super().__init__(root)
        # Or "unsigned"; "refused" when it was already, and said so; "missing" when GitHub's key isn't installed.
        self.signatures = "signed"

    def handle(self, args):
        if args[0] == "deploy/signatures.sh":
            if args[1] == "installed":
                return "", 1 if self.signatures == "missing" else 0
            if self.signatures == "refused":
                return "", 1
            return ("3333333 isn't signed by GitHub\n", 1) if self.signatures == "unsigned" else ("", 0)
        if args[:2] == ["git", "merge"]:
            return "", 0
        return super().handle(args)


@pytest.fixture
def bot(tmp_path, no_environment):
    (tmp_path / ".env").write_text("CIABOT_TOKEN=x\n")
    server, http, clock = GitServer(tmp_path), FakeHttp(), Clock()
    calls: list[tuple[list[str], bool, float]] = []
    logs: list[str] = []

    def run(args, *, cwd, check, timeout):
        assert cwd == tmp_path
        calls.append((args, check, timeout))
        return server(args, cwd=cwd, check=check, timeout=timeout)

    u = updater.Updater(
        tmp_path, run=run, http=http, verify=lambda *_: None, sleep=clock.sleep, now=clock.now, log=logs.append
    )
    return SimpleNamespace(u=u, server=server, http=http, clock=clock, calls=calls, logs=logs)


def saved(root: Path) -> dict:
    return json.loads((root / ".deploy" / "state.json").read_text())


def test_hold_and_resume(bot):
    u, logs = bot.u, bot.logs
    bot.http.release(2, NEW_DIGEST)
    assert u.run({"hold"}) == 0
    assert logs == ["Updates held until `resume`"]
    assert saved(u.root)["held"] is True and saved(u.root)["current"] is None
    for actions, logged in [
        ({"check"}, ["Updates are held, so not checking"]),
        ({"update"}, ["Updates are held, so not checking"]),
        ({"hold"}, []),
        (set(), []),
    ]:
        logs.clear()
        assert u.run(actions) == 0
        assert logs == logged
    logs.clear()
    assert u.run({"resume"}) == 0
    assert logs[0] == "Updates resumed"
    assert saved(u.root)["held"] is False and saved(u.root)["current"]["label"] == "py-r2"


def test_the_bot_asks_through_files_and_the_run_is_saved(bot):
    requests = bot.u.root / ".deploy" / "requests"
    requests.mkdir(parents=True)
    (requests / "hold").touch()
    (requests / "stray").mkdir()  # can't be removed: left alone
    assert bot.u.run(set()) == 0
    assert sorted(p.name for p in requests.iterdir()) == ["stray"]
    s = saved(bot.u.root)
    assert s["held"] is True and s["checked_at"] == 1_000_000


def test_a_rollback_is_of_this_compose_project(bot):
    (bot.u.root / ".env").write_text("COMPOSE_PROJECT_NAME=nsa\n")
    bot.http.release(2, NEW_DIGEST)
    assert bot.u.run({"check"}) == 0
    bot.calls.clear()
    assert bot.u.run({"rollback"}) == 0
    asked = [args for args, _, _ in bot.calls if args[:2] == ["docker", "ps"]]
    assert asked and all("label=com.docker.compose.project=nsa" in args for args in asked)
    assert saved(bot.u.root)["current"]["image"] == "ciabot-python:nsa-before"


def test_update_builds_a_skipped_commit_again(bot):
    u = bot.u
    (u.root / ".env").write_text("CIABOT_UPDATES=build\n")
    u.save({**u.load(), "skipped": [f"b-{NEW_COMMIT[:12]}"]})
    assert u.run({"check"}) == 0
    assert not [args for args, _, _ in bot.calls if args[:2] == ["docker", "build"]]
    assert u.run({"update"}) == 0
    assert [args for args, _, _ in bot.calls if args[:2] == ["docker", "build"]]
    assert saved(u.root)["current"]["label"] == f"b-{NEW_COMMIT[:12]}"


# The checkout.

SYMBOLIC_REF = (["git", "symbolic-ref", "-q", "HEAD"], False, 1800)
HEAD = (["git", "rev-parse", "HEAD"], True, 1800)
FETCH = (["git", "fetch", "--quiet"], False, 300)
UPSTREAM_REF = (["git", "rev-parse", "@{upstream}"], False, 1800)
INSTALLED = (["deploy/signatures.sh", "installed"], False, 1800)
SIGNED = (["deploy/signatures.sh", "check", NEW_COMMIT, UPSTREAM], False, 1800)
MERGE = (["git", "merge", "--ff-only", "--quiet", UPSTREAM], False, 1800)


@pytest.mark.parametrize(
    ("branch", "upstream", "signatures", "fails", "calls", "logged"),
    [
        (False, UPSTREAM, "signed", "", [SYMBOLIC_REF], []),
        (True, None, "signed", "", [SYMBOLIC_REF, HEAD, FETCH, UPSTREAM_REF], []),
        (True, NEW_COMMIT, "signed", "", [SYMBOLIC_REF, HEAD, FETCH, UPSTREAM_REF], []),
        (
            True,
            UPSTREAM,
            "signed",
            "fetch",
            [SYMBOLIC_REF, HEAD, FETCH],
            ["git fetch failed; going on with the checkout as it is"],
        ),
        (
            True,
            UPSTREAM,
            "signed",
            "",
            [SYMBOLIC_REF, HEAD, FETCH, UPSTREAM_REF, INSTALLED, SIGNED, MERGE],
            ["Checkout updated to 3333333"],
        ),
        (
            True,
            UPSTREAM,
            "missing",
            "",
            [SYMBOLIC_REF, HEAD, FETCH, UPSTREAM_REF, INSTALLED, MERGE],
            ["Checkout updated to 3333333"],
        ),
        (
            True,
            UPSTREAM,
            "unsigned",
            "",
            [SYMBOLIC_REF, HEAD, FETCH, UPSTREAM_REF, INSTALLED, SIGNED],
            ["Not updating the checkout: 3333333 isn't signed by GitHub"],
        ),
        (True, UPSTREAM, "refused", "", [SYMBOLIC_REF, HEAD, FETCH, UPSTREAM_REF, INSTALLED, SIGNED], []),
        (
            True,
            UPSTREAM,
            "signed",
            "merge",
            [SYMBOLIC_REF, HEAD, FETCH, UPSTREAM_REF, INSTALLED, SIGNED, MERGE],
            ["git merge failed: local changes, or the branch history was rewritten"],
        ),
    ],
    ids=[
        "pinned",
        "no upstream",
        "up to date",
        "fetch fails",
        "signed",
        "no key",
        "unsigned",
        "refused before",
        "merge fails",
    ],
)
def test_the_checkout_follows_its_branch(bot, branch, upstream, signatures, fails, calls, logged):
    bot.server.branch, bot.server.upstream, bot.server.signatures = branch, upstream, signatures
    if fails:
        bot.server.fail.add(fails)
    bot.u.sync_checkout()
    assert bot.calls == calls
    if upstream is None:
        logged = ["The checkout's branch follows nothing, so it isn't updated"]
    assert bot.logs == logged


# What to install.


def build_state(commit=None, skipped=()):
    current = {"label": "b-x", "image": "i", "commit": commit, "digest": ""} if commit is not None else None
    return {"current": current, "skipped": list(skipped), "last": None}


DIFF = (["git", "diff", "--quiet", OLD_COMMIT, "HEAD", "--", "."], False, 1800)
NEW_BUILD = {"label": f"b-{NEW_COMMIT[:12]}", "digest": "", "commit": NEW_COMMIT}


@pytest.mark.parametrize(
    ("state", "changed", "force", "target", "calls"),
    [
        (build_state(), True, False, NEW_BUILD, [HEAD]),
        (build_state(""), True, False, NEW_BUILD, [HEAD]),
        (build_state(NEW_COMMIT), True, False, None, [HEAD]),
        (build_state(OLD_COMMIT), True, False, NEW_BUILD, [HEAD, DIFF]),
        (build_state(OLD_COMMIT), False, False, None, [HEAD, DIFF]),
        (build_state(OLD_COMMIT, [NEW_BUILD["label"]]), True, False, None, [HEAD, DIFF]),
        (build_state(OLD_COMMIT, [NEW_BUILD["label"]]), True, True, NEW_BUILD, [HEAD, DIFF]),
    ],
    ids=["first", "adopted", "same commit", "changed", "other files changed", "skipped", "skipped but asked"],
)
def test_a_build_is_of_a_commit_that_changed_the_code(bot, state, changed, force, target, calls):
    bot.server.changed = changed
    assert bot.u.new_build(state, force=force) == target
    assert bot.calls == calls


class ReleasesHttp(updater.Http):
    """GitHub's release list in pages, with an ETag, and the image.json files."""

    def __init__(self, pages, etag='"v2"'):
        self.pages, self.etag, self.asked = pages, etag, []
        self.images: dict[str, dict] = {}

    def get(self, url, etag=""):
        self.asked.append((url, etag))
        if url.startswith(RELEASES):
            if etag and etag == self.etag:
                return 304, b"", etag
            page = int(url.removeprefix(RELEASES))
            listed = self.pages[page - 1] if page <= len(self.pages) else []
            return 200, json.dumps(listed).encode(), self.etag
        return 200, json.dumps(self.images[url]).encode(), ""

    def release(self, number, digest=NEW_DIGEST, *, draft=False, **info):
        tag = f"py-r{number}"
        url = f"https://example.invalid/{tag}/image.json"
        self.images[url] = {"format": 1, "tag": tag, "image": updater.IMAGE, "digest": digest, "commit": NEW_COMMIT}
        self.images[url].update(info)
        return {"tag_name": tag, "draft": draft, "assets": [{"name": "image.json", "browser_download_url": url}]}


def other_releases(count):
    """Releases of the bot's other implementations, and one without a tag."""
    return [{"tag_name": f"rs-r{n}", "draft": False} for n in range(count - 1)] + [{"draft": False}]


def release_state(current=None, etag=None, skipped=()):
    state = {"current": current, "skipped": list(skipped), "last": None}
    if etag is not None:
        state["etag"] = etag
    return state


INSTALLED_R2 = {"label": "py-r2", "digest": OLD_DIGEST, "commit": OLD_COMMIT, "image": "ciabot-python:ciabot-py-r2"}


def pages_asked(http):
    return [(int(url.removeprefix(RELEASES)), etag) for url, etag in http.asked if url.startswith(RELEASES)]


def test_the_newest_release_is_looked_for_on_up_to_three_pages(bot):
    http = ReleasesHttp([other_releases(30), other_releases(30)])
    http.pages.append([http.release(7), http.release(6)])
    bot.u.http = http
    target = bot.u.newest_release(release_state(INSTALLED_R2, '"v1"'), force=False)
    assert target == {"label": "py-r7", "digest": NEW_DIGEST, "commit": NEW_COMMIT}
    # Only the first page can be unchanged since the last check.
    assert pages_asked(http) == [(1, '"v1"'), (2, ""), (3, "")]

    http = ReleasesHttp([other_releases(30)] * 4)
    bot.u.http = http
    assert bot.u.newest_release(release_state(INSTALLED_R2), force=False) is None
    assert pages_asked(http) == [(1, ""), (2, ""), (3, "")]


def test_a_full_page_with_releases_is_the_only_one_asked_for(bot):
    http = ReleasesHttp([])
    http.pages = [[http.release(5), *other_releases(29)], [http.release(9)]]
    bot.u.http = http
    assert bot.u.newest_release(release_state(INSTALLED_R2), force=False)["label"] == "py-r5"
    assert pages_asked(http) == [(1, "")]


def test_a_full_page_without_releases_goes_on_to_the_next(bot):
    http = ReleasesHttp([])
    http.pages = [other_releases(30), [http.release(4), *other_releases(1)]]
    bot.u.http = http
    assert bot.u.newest_release(release_state(INSTALLED_R2), force=False)["label"] == "py-r4"
    assert pages_asked(http) == [(1, ""), (2, "")]


def test_the_release_lists_etag_is_kept_until_it_changes(bot):
    http = ReleasesHttp([])
    http.pages = [[http.release(3)]]
    bot.u.http = http
    state = release_state(INSTALLED_R2, '"v1"')
    assert bot.u.newest_release(state, force=False)["label"] == "py-r3"
    assert state["etag"] == '"v2"'
    assert bot.u.newest_release(state, force=False) is None
    assert pages_asked(http) == [(1, '"v1"'), (1, '"v2"')]
    assert state["etag"] == '"v2"'


def test_drafts_and_what_is_installed_are_passed_over(bot):
    http = ReleasesHttp([])
    http.pages = [[http.release(3, draft=True), http.release(2, NEW_DIGEST)]]
    bot.u.http = http
    # py-r2 is installed, with an image GitHub no longer lists for it: not looked at again.
    assert bot.u.newest_release(release_state(INSTALLED_R2), force=False) is None
    assert [url for url, _ in http.asked if not url.startswith(RELEASES)] == []
    # A new release of the image already running isn't installed again.
    http.pages = [[http.release(4, OLD_DIGEST)]]
    assert bot.u.newest_release(release_state(INSTALLED_R2), force=False) is None


@pytest.mark.parametrize(
    ("listed", "message"),
    [
        ([{"tag_name": "py-r3", "draft": False}], "py-r3 has no image.json"),
        ([{"tag_name": "py-r3", "assets": [{"name": "image.txt"}]}], "py-r3 has no image.json"),
        ("bad image.json", "py-r3's image.json isn't one this updater reads"),
    ],
)
def test_a_release_without_a_usable_image_json_fails(bot, listed, message):
    http = ReleasesHttp([])
    http.pages = [[http.release(3, digest="sha256:short")] if listed == "bad image.json" else listed]
    bot.u.http = http
    with pytest.raises(updater.UpdateError) as e:
        bot.u.newest_release(release_state(INSTALLED_R2), force=False)
    assert str(e.value) == message


def test_a_release_list_that_isnt_json_fails(bot):
    class Garbled(ReleasesHttp):
        def get(self, url, etag=""):
            return 200, b"<html>", ""

    bot.u.http = Garbled([])
    with pytest.raises(updater.UpdateError) as e:
        bot.u.newest_release(release_state(INSTALLED_R2), force=False)
    assert str(e.value) == "GitHub's release list isn't JSON"


def test_the_overlay_names_the_image(tmp_path):
    u = updater.Updater(tmp_path, log=print)
    u.write_overlay("ciabot-python:ciabot-py-r2")
    u.write_overlay("ciabot-python:ciabot-py-r3")
    assert (tmp_path / ".deploy" / "compose.yml").read_text() == updater.OVERLAY.format(
        image="ciabot-python:ciabot-py-r3"
    )


# What's shown.


@pytest.mark.parametrize(
    ("entry", "text"),
    [
        (None, "nothing"),
        ({}, "nothing"),
        ({"label": "before", "commit": NEW_COMMIT}, "the build from before release updates"),
        ({"label": "py-r2", "commit": NEW_COMMIT}, "py-r2 (2222222)"),
        ({"label": "py-r2", "commit": ""}, "py-r2"),
        ({"label": "py-r2", "commit": None}, "py-r2"),
        ({"commit": NEW_COMMIT}, "? (2222222)"),
        ({"digest": NEW_DIGEST}, "?"),
    ],
)
def test_describe(entry, text):
    assert updater.describe(entry) == text


NOW = 1_000_000


def test_status_text_in_full():
    state = {
        "mode": "release",
        "held": True,
        "current": {"label": "py-r3", "commit": NEW_COMMIT, "installed_at": NOW - 7200},
        "previous": {"label": "before", "commit": ""},
        "checked_at": NOW - 300,
        "last": {"message": "Installed py-r3 (2222222)", "at": NOW - 180},
        "skipped": ["py-r1", "py-r2"],
    }
    assert updater.status_text(state, NOW) == (
        "Mode: release, held\n"
        "Running: py-r3 (2222222), installed 2 h ago\n"
        "Previous: the build from before release updates\n"
        "Last check: 5 min ago\n"
        "Last: Installed py-r3 (2222222) (3 min ago)\n"
        "Skipped: py-r1, py-r2"
    )


@pytest.mark.parametrize(
    ("state", "text"),
    [
        ({}, "Mode: ?\nRunning: nothing, installed never\nPrevious: nothing\nLast check: never"),
        (
            {"mode": "build", "held": False, "last": {"kind": "failed"}, "skipped": []},
            "Mode: build\nRunning: nothing, installed never\nPrevious: nothing\nLast check: never\nLast:  (never)",
        ),
    ],
)
def test_status_text_of_a_new_server(state, text):
    assert updater.status_text(state, NOW) == text


@pytest.mark.parametrize(
    ("seconds", "ago"),
    [
        (0, "0 min ago"),
        (-120, "0 min ago"),
        (59 * 60 + 59, "59 min ago"),
        (60 * 60, "1 h ago"),
        (47 * 3600 + 59 * 60, "47 h ago"),
        (48 * 3600, "2 days ago"),
        (10 * 86400 + 3600, "10 days ago"),
        ("yesterday", "never"),
    ],
)
def test_status_text_says_how_long_ago(seconds, ago):
    at = NOW - seconds if isinstance(seconds, int) else seconds
    assert updater.status_text({"checked_at": at}, NOW).splitlines()[3] == f"Last check: {ago}"


# The command line.


@pytest.fixture
def fake_updater(monkeypatch):
    """main's Updater, which keeps what it was asked; sys.argv says something else, so main must use
    the arguments it's given."""
    made = []

    class Updater:
        def __init__(self, root):
            self.root, self.actions = root, None
            made.append(self)

        def load(self):
            return {"mode": "release", "checked_at": time.time() - 600}

        def run(self, actions):
            self.actions = actions
            return 7

    monkeypatch.setattr(updater, "Updater", Updater)
    monkeypatch.setattr(sys, "argv", ["updater.py", "hold"])
    return made


@pytest.mark.parametrize(("argv", "action"), [([], "check"), *(([a], a) for a in updater.ACTIONS)])
def test_main_runs_the_action_in_this_checkout(fake_updater, argv, action):
    assert updater.main(argv) == 7
    (u,) = fake_updater
    assert u.root == Path(updater.__file__).resolve().parent.parent
    assert u.actions == {action}


def test_main_status_prints_the_state(fake_updater, capsys):
    assert updater.main(["status"]) == 0
    assert (
        capsys.readouterr().out
        == "Mode: release\nRunning: nothing, installed never\nPrevious: nothing\nLast check: 10 min ago\n"
    )
    assert fake_updater[0].actions is None


def test_main_refuses_other_actions(fake_updater, capsys):
    with pytest.raises(SystemExit) as e:
        updater.main(["bogus"])
    assert e.value.code == 2 and fake_updater == []


def test_main_help_is_the_docstring_as_written(fake_updater, capsys):
    with pytest.raises(SystemExit) as e:
        updater.main(["--help"])
    assert e.value.code == 0
    assert "\n  updater.py rollback  goes back to the previous install\n" in capsys.readouterr().out
