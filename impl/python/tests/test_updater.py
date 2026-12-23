"""deploy/updater.py, the server's updater, against a fake Docker and GitHub."""

from __future__ import annotations

import importlib.util
import json
import re
import subprocess
from pathlib import Path

import pytest

# Named as mutmut names it (README: Mutation testing), so its mutants of the updater are run.
spec = importlib.util.spec_from_file_location("deploy.updater", Path(__file__).parent.parent / "deploy" / "updater.py")
assert spec and spec.loader
updater = importlib.util.module_from_spec(spec)
spec.loader.exec_module(updater)

OLD_COMMIT = "1" * 40
NEW_COMMIT = "2" * 40
OLD_DIGEST = "sha256:" + "a" * 64
NEW_DIGEST = "sha256:" + "b" * 64
OLD_IMAGE_ID = "sha256:" + "0" * 64


class FakeServer:
    """Docker and git, as far as the updater uses them. Each image has a health and a schema version
    it migrates the database to when it runs."""

    def __init__(self, root: Path):
        self.root = root
        self.calls: list[list[str]] = []
        self.container = "cid1"
        self.running = OLD_IMAGE_ID
        self.health: dict[str, str] = {}
        self.migrates: dict[str, int] = {}
        self.schema = 5
        self.tags: dict[str, str] = {OLD_IMAGE_ID: OLD_IMAGE_ID}
        self.restored = 0
        self.backups = 0
        # The schema version each backup file holds.
        self.backup_of: dict[str, int] = {}
        self.backup_fails = False
        self.head = NEW_COMMIT
        self.changed = True
        self.fail: set[str] = set()
        self.status: dict[str, str] = {}
        self.branch = False
        self.upstream: str | None = None
        # Images whose `compose up` fails, with the error, or "timeout".
        self.up_fails: dict[str, str] = {}

    def overlay_image(self) -> str:
        text = (self.root / ".deploy" / "compose.yml").read_text()
        return re.search(r"image: (\S+)", text)[1]

    def __call__(self, args, *, cwd, check=True, timeout=0):
        self.calls.append(args)
        out, code = self.handle(args)
        if " ".join(args[:3]) in self.fail or args[1:2] and args[1] in self.fail:
            out, code = "", 1
        if check and code:
            raise updater.UpdateError(f"{args} failed")
        return subprocess.CompletedProcess(args, code, out, "")

    def handle(self, args):
        if args[:2] == ["docker", "ps"]:
            return (self.container + "\n" if self.container else ""), 0
        if args[:2] == ["docker", "inspect"]:
            fmt = args[3]
            if fmt == "{{.Image}}":
                return self.running + "\n", 0
            if fmt == "{{.State.Running}}":
                return "true\n", 0
            health = self.health.get(self.running, "healthy")
            return f"{self.status.get(self.running, 'running')} {health}\n", 0
        if args[:2] == ["docker", "tag"]:
            self.tags[args[3]] = args[2]
            return "", 0
        if args[:2] in (["docker", "pull"], ["docker", "build"]):
            if args[1] == "build":
                self.tags[args[args.index("--tag") + 1]] = "built"
            return "", 0
        if args[:3] == ["docker", "image", "ls"]:
            return "\n".join(t for t in self.tags if t.startswith("ciabot-python:")), 0
        if args[:2] == ["docker", "image"]:
            if args[2] == "rm":
                self.tags.pop(args[3], None)
            return "", 0
        if args[:2] == ["docker", "compose"]:
            rest = args[6:]
            if rest[0] == "up":
                how = self.up_fails.get(self.overlay_image())
                if how == "timeout":
                    raise subprocess.TimeoutExpired(args, 600)
                if how:
                    # The old container is already gone, and the new one never started.
                    self.running = ""
                    return f"Network created\nContainer created\nError response from daemon: {how}\n", 1
                self.running = self.overlay_image()
                self.schema = max(self.schema, self.migrates.get(self.running, self.schema))
                return "", 0
            if rest[0] in ("exec", "run"):
                script = rest[rest.index("-c") + 1]
                if script == updater.RESTORE_SCRIPT:
                    self.restored += 1
                    self.schema = self.backup_of[rest[-1]]
                    return "restored\n", 0
                if rest[-1] == "keep":
                    self.backup_of[updater.INSTALL_BACKUP] = self.backup_of.pop(updater.ATTEMPT_BACKUP)
                if rest[-1] == "backup":
                    if self.backup_fails:
                        return "", 1
                    self.backups += 1
                    self.backup_of[updater.ATTEMPT_BACKUP] = self.schema
                return f"{self.schema}\n", 0
            if rest[0] == "logs":
                return "Traceback: it broke\n", 0
            return "", 0
        if args[:2] == ["git", "symbolic-ref"]:
            return ("refs/heads/main\n", 0) if self.branch else ("", 1)  # by default a pinned checkout
        if args[:2] == ["git", "fetch"]:
            return "", 0
        if args[:3] == ["git", "rev-parse", "@{upstream}"]:
            return (self.upstream + "\n", 0) if self.upstream else ("", 1)
        if args[:3] == ["git", "rev-parse", "HEAD"]:
            return self.head + "\n", 0
        if args[:2] == ["git", "diff"]:
            return "", 1 if self.changed else 0
        if args[0] == "deploy/build-info.sh":
            return "", 0
        raise AssertionError(f"unexpected command {args}")


class FakeHttp(updater.Http):
    def __init__(self):
        self.releases = []
        self.images: dict[str, dict] = {}
        self.asked: list[tuple[str, str]] = []

    def release(self, number, digest, commit=NEW_COMMIT, image=updater.IMAGE):
        tag = f"py-r{number}"
        url = f"https://example.invalid/{tag}/image.json"
        self.images[url] = {"format": 1, "tag": tag, "image": image, "digest": digest, "commit": commit}
        self.releases.insert(
            0, {"tag_name": tag, "draft": False, "assets": [{"name": "image.json", "browser_download_url": url}]}
        )

    def get(self, url, etag=""):
        self.asked.append((url, etag))
        if "/releases?" in url:
            listed = json.dumps([{"tag_name": "r49", "draft": False, "assets": []}, *self.releases]).encode()
            current = f'"{hash(listed)}"'
            if etag and etag == current:
                return 304, b"", etag
            return 200, listed, current
        return 200, json.dumps(self.images[url]).encode(), ""


class Clock:
    def __init__(self):
        self.t = 1_000_000.0

    def now(self):
        return self.t

    def sleep(self, seconds):
        self.t += seconds


@pytest.fixture
def setup(tmp_path):
    (tmp_path / ".env").write_text("CIABOT_TOKEN=x\n")
    server, http, clock, verified = FakeServer(tmp_path), FakeHttp(), Clock(), []
    logs: list[str] = []

    def verify(digest, http, log):
        verified.append(digest)
        if digest in server.fail:
            raise updater.UpdateError("no attestation")

    u = updater.Updater(
        tmp_path, run=server, http=http, verify=verify, sleep=clock.sleep, now=clock.now, log=logs.append
    )
    return u, server, http, verified, logs


def state(u):
    return json.loads(u.state_path.read_text())


def test_first_run_keeps_the_running_build_and_installs_the_newest_release(setup):
    u, server, http, verified, _ = setup
    http.release(1, OLD_DIGEST, OLD_COMMIT)
    http.release(2, NEW_DIGEST)
    assert u.run({"check"}) == 0
    s = state(u)
    assert verified == [NEW_DIGEST]
    assert s["current"]["label"] == "py-r2" and s["current"]["image"] == "ciabot-python:ciabot-py-r2"
    assert s["current"]["schema"] == 5
    assert s["previous"]["label"] == "before" and server.tags["ciabot-python:ciabot-before"] == OLD_IMAGE_ID
    assert s["last"]["kind"] == "installed"
    assert server.running == "ciabot-python:ciabot-py-r2"
    assert ["docker", "pull", "--quiet", f"{updater.IMAGE}@{NEW_DIGEST}"] in server.calls
    assert server.backups == 1
    overlay = u.overlay.read_text()
    assert "build: !reset null" in overlay and "./.deploy/requests:/deploy/requests" in overlay
    assert oct(u.state_path.stat().st_mode & 0o777) == "0o644"


def test_nothing_new_does_nothing(setup):
    u, server, http, verified, _ = setup
    http.release(2, NEW_DIGEST)
    u.run({"check"})
    server.calls.clear()
    assert u.run({"check"}) == 0
    # GitHub says the list is unchanged: nothing else is asked.
    assert http.asked[-1][1] == state(u)["etag"] != ""
    assert not [c for c in server.calls if c[:2] in (["docker", "pull"], ["docker", "compose"])]
    assert verified == [NEW_DIGEST]


def test_an_unhealthy_release_is_rolled_back_and_skipped(setup):
    u, server, http, verified, logs = setup
    http.release(2, NEW_DIGEST)
    server.health["ciabot-python:ciabot-py-r2"] = "unhealthy"
    assert u.run({"check"}) == 1
    s = state(u)
    assert s["current"]["label"] == "before" and server.running == "ciabot-python:ciabot-before"
    assert s["skipped"] == ["py-r2"]
    assert s["last"]["kind"] == "rolled_back" and s["last"]["rolled_back"] == "py-r2"
    assert "health check failed" in s["last"]["message"]
    assert server.restored == 0  # same schema: the database is kept
    assert any("Traceback: it broke" in line for line in logs)
    # Not tried again until asked.
    server.calls.clear()
    u.run({"check"})
    assert not [c for c in server.calls if c[:2] == ["docker", "pull"]]
    server.health.clear()
    assert u.run({"update"}) == 0
    assert state(u)["current"]["label"] == "py-r2"


@pytest.mark.parametrize(
    ("how", "why"),
    [
        ("bad mount", "docker compose up failed: Error response from daemon: bad mount"),
        ("timeout", "docker compose up didn't finish in 10 minutes"),
    ],
)
def test_a_release_compose_cant_start_is_rolled_back_and_skipped(setup, how, why):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    server.up_fails["ciabot-python:ciabot-py-r2"] = how
    assert u.run({"check"}) == 1
    s = state(u)
    assert s["current"]["label"] == "before" and server.running == "ciabot-python:ciabot-before"
    assert server.overlay_image() == "ciabot-python:ciabot-before"
    assert s["skipped"] == ["py-r2"]
    assert s["last"]["kind"] == "rolled_back" and s["last"]["reason"] == why
    assert s["last"]["message"].startswith("Rolled back from py-r2 (") and why in s["last"]["message"]
    # Not tried again until asked.
    server.calls.clear()
    assert u.run({"check"}) == 0
    assert not [c for c in server.calls if c[:2] == ["docker", "pull"]]


def test_compose_failing_on_the_way_back_too_is_said(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    server.up_fails["ciabot-python:ciabot-py-r2"] = "bad mount"
    server.up_fails["ciabot-python:ciabot-before"] = "no space left on device"
    assert u.run({"check"}) == 1
    s = state(u)
    assert s["current"]["label"] == "before" and s["skipped"] == ["py-r2"]
    assert s["last"]["message"].endswith(
        ". It isn't healthy either: docker compose up failed: Error response from daemon: no space left on device"
    )


def test_compose_failing_without_a_word_gives_its_exit_status(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    real = server.handle

    def handle(args):
        if args[:2] == ["docker", "compose"] and args[6] == "up":
            server.running = ""
            return "", 3
        return real(args)

    server.handle = handle
    assert u.run({"check"}) == 1
    assert state(u)["last"]["reason"] == "docker compose up failed: exit status 3"


def test_a_rollback_after_a_migration_restores_the_database(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    server.health["ciabot-python:ciabot-py-r2"] = "starting"  # never gets healthy
    server.migrates["ciabot-python:ciabot-py-r2"] = 6
    u.run({"check"})
    s = state(u)
    assert server.restored == 1 and server.schema == 5
    assert "not healthy after 3 minutes" in s["last"]["message"]
    assert "database is back to how it was" in s["last"]["message"]


R2_IMAGE, R3_IMAGE = "ciabot-python:ciabot-py-r2", "ciabot-python:ciabot-py-r3"
THIRD_DIGEST = "sha256:" + "c" * 64


def test_a_rollback_after_a_failed_install_puts_back_the_database_from_before_the_current_one(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    server.migrates[R2_IMAGE] = 6
    u.run({"check"})  # schema 5 -> 6
    http.release(3, THIRD_DIGEST)
    server.health[R3_IMAGE] = "unhealthy"
    u.run({"check"})  # py-r3 doesn't come up; py-r2 keeps the database as it is
    assert state(u)["current"]["label"] == "py-r2" and server.restored == 0
    # Going back to what ran before py-r2 needs the database from before py-r2, not before py-r3.
    u.run({"rollback"})
    assert server.restored == 1 and server.schema == 5


def test_without_a_backup_a_failed_install_leaves_the_database_alone(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    u.run({"check"})  # keeps a backup from before py-r2
    http.release(3, THIRD_DIGEST)
    server.health[R3_IMAGE], server.migrates[R3_IMAGE] = "unhealthy", 7
    server.backup_fails = True
    u.run({"check"})
    # The only backup is from before py-r2: putting it back would lose what happened since.
    assert server.restored == 0 and server.schema == 7
    assert state(u)["last"]["message"].endswith(
        ". The database couldn't be backed up before that install, so it's as that install left it"
    )


def test_a_rollback_from_an_install_without_a_backup_leaves_the_database_alone(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    server.migrates[R2_IMAGE] = 6
    server.backup_fails = True
    u.run({"check"})
    assert state(u)["current"]["backup"] is False
    u.run({"rollback"})
    assert server.restored == 0 and server.schema == 6
    assert state(u)["last"]["message"] == (
        "Rolled back from py-r2 (2222222) to the build from before release updates, as asked"
        ". The database couldn't be backed up before that install, so it's as that install left it"
    )


def test_a_failed_check_installs_nothing_and_is_retried_in_full(setup):
    u, server, http, verified, _ = setup
    http.release(2, NEW_DIGEST)
    server.fail.add(NEW_DIGEST)
    assert u.run({"check"}) == 1
    s = state(u)
    assert s["last"]["kind"] == "failed" and "no attestation" in s["last"]["message"]
    assert s["current"]["label"] == "before" and server.running == OLD_IMAGE_ID
    assert not [c for c in server.calls if c[:2] == ["docker", "pull"]]
    server.fail.clear()
    assert u.run({"check"}) == 0
    assert http.asked[-2][1] == ""  # no ETag after a failure
    assert state(u)["current"]["label"] == "py-r2"


def test_an_image_json_for_another_image_is_refused(setup):
    u, server, http, verified, _ = setup
    http.release(2, NEW_DIGEST, image="ghcr.io/someone/else")
    assert u.run({"check"}) == 1
    assert "isn't one this updater reads" in state(u)["last"]["message"]
    assert verified == []


def test_hold_resume_and_requests_from_the_bot(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    u.requests.mkdir(parents=True)
    (u.requests / "hold").touch()
    (u.requests / "nonsense").touch()
    u.run(set())
    assert list(u.requests.iterdir()) == []
    s = state(u)
    assert s["held"] and s["current"] is None
    (u.requests / "resume").touch()
    u.run(set())
    s = state(u)
    assert not s["held"] and s["current"]["label"] == "py-r2"


def test_rollback_goes_back_and_skips_what_ran(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    u.run({"check"})
    assert u.run({"rollback"}) == 0
    s = state(u)
    assert s["current"]["label"] == "before" and s["previous"] is None
    assert s["skipped"] == ["py-r2"] and s["last"]["reason"] == "asked for"
    assert server.running == "ciabot-python:ciabot-before"
    assert u.run({"rollback"}) == 1
    assert "no previous install" in state(u)["last"]["message"]


def test_a_rollback_across_a_migration_restores_the_database(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    server.migrates["ciabot-python:ciabot-py-r2"] = 6
    u.run({"check"})
    assert state(u)["current"]["schema"] == 6 and state(u)["previous"]["schema"] == 5
    u.run({"rollback"})
    assert server.restored == 1 and server.schema == 5


def test_older_installs_are_pruned(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    u.run({"check"})
    http.release(3, "sha256:" + "c" * 64)
    u.run({"check"})
    assert "ciabot-python:ciabot-before" not in server.tags
    assert {"ciabot-python:ciabot-py-r2", "ciabot-python:ciabot-py-r3"} <= set(server.tags)


def test_build_mode_builds_the_checkout_when_it_changed(setup):
    u, server, http, _, _ = setup
    (u.root / ".env").write_text("CIABOT_TOKEN=x\nCIABOT_TOPICS=false\n")
    assert u.run({"check"}) == 0
    s = state(u)
    assert s["mode"] == "build" and s["current"]["label"] == f"b-{NEW_COMMIT[:12]}"
    build = next(c for c in server.calls if c[:2] == ["docker", "build"])
    assert "CIABOT_TOPICS=false" in build and "CIABOT_FFMPEG=true" in build
    assert http.asked == []
    server.calls.clear()
    u.run({"check"})
    assert not [c for c in server.calls if c[:2] == ["docker", "build"]]


def test_off_does_nothing(setup):
    u, server, http, _, _ = setup
    (u.root / ".env").write_text("CIABOT_UPDATES=off\n")
    http.release(2, NEW_DIGEST)
    assert u.run({"check"}) == 0
    assert state(u)["current"] is None and server.calls == []


def test_a_fresh_server_installs_without_a_backup(setup):
    u, server, http, _, _ = setup
    server.container = ""
    http.release(2, NEW_DIGEST)
    server.container = ""

    real = server.handle

    def handle(args):
        # The container appears once compose starts it.
        if args[:2] == ["docker", "compose"] and args[6] == "up":
            server.container = "cid2"
        return real(args)

    server.handle = handle
    assert u.run({"check"}) == 0
    s = state(u)
    assert s["current"]["label"] == "py-r2" and s["previous"] is None and server.backups == 0


def test_status_text(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    u.run({"check"})
    text = updater.status_text(state(u), 1_000_000.0 + 3600 * 3)
    assert "Running: py-r2 (2222222), installed 3 h ago" in text
    assert "Previous: the build from before release updates" in text


def test_read_env(tmp_path):
    path = tmp_path / ".env"
    path.write_text("# comment\nA=1\nB='two words'\n C = \"x\" \nnot a setting\n")
    assert updater.read_env(path) == {"A": "1", "B": "two words", "C": "x"}


def test_a_crashing_release_is_named_as_such(setup):
    u, server, http, _, _ = setup
    http.release(2, NEW_DIGEST)
    server.health["ciabot-python:ciabot-py-r2"] = "unhealthy"
    server.status["ciabot-python:ciabot-py-r2"] = "restarting"
    u.run({"check"})
    assert "it keeps stopping (container restarting)" in state(u)["last"]["message"]


def test_a_branch_that_follows_nothing_still_installs(setup):
    u, server, http, _, logs = setup
    server.branch = True
    http.release(2, NEW_DIGEST)
    assert u.run({"check"}) == 0
    assert "follows nothing" in " ".join(logs) and state(u)["current"]["label"] == "py-r2"


def test_the_checkout_follows_its_branch_when_github_signed_it(setup):
    u, server, http, _, logs = setup
    server.branch, server.upstream = True, "3" * 40
    real = server.handle
    signed = {"value": 0}

    def handle(args):
        if args[0] == "deploy/signatures.sh":
            if args[1] == "installed":
                return "", 0
            return ("Not deploying 3333333: commit 4444444 isn't signed\n" if signed["value"] == 1 else ""), signed[
                "value"
            ]
        if args[:2] == ["git", "merge"]:
            return "", 0
        return real(args)

    server.handle = handle
    u.run({"check"})
    assert ["git", "merge", "--ff-only", "--quiet", "3" * 40] in server.calls
    server.calls.clear()
    signed["value"] = 1
    u.run({"check"})
    assert not [c for c in server.calls if c[:2] == ["git", "merge"]]
    refusals = [line for line in logs if line.startswith("Not updating the checkout")]
    assert refusals == ["Not updating the checkout: Not deploying 3333333: commit 4444444 isn't signed"]
    # signatures.sh says it only once; later runs add nothing to the log.
    signed["value"] = 2
    u.run({"check"})
    assert [line for line in logs if line.startswith("Not updating the checkout")] == refusals
    assert not [c for c in server.calls if c[:2] == ["git", "merge"]]
