#!/usr/bin/env python3
"""Keeps a server's bot up to date: deploy/update.sh runs this, and setup-server.sh has systemd run
update.sh every hour and whenever the bot asks (a file in .deploy/requests).

  updater.py [check]   installs the newest release, or with CIABOT_UPDATES=build, the checkout's code
  updater.py update    the same, and installs a release even if it was rolled back before
  updater.py rollback  goes back to the previous install
  updater.py hold      stops installing anything until `resume`
  updater.py resume
  updater.py status    prints what's installed and what happened last

Releases come from .github/workflows/python-release.yml: an image on GHCR, for which GitHub keeps a
build provenance attestation. One is installed only if that attestation was signed for this
repository's release workflow running on main, so only what was merged there can run here.

Each install backs up the database, starts the new image and waits for its health check (the bot is
connected to Discord). If it doesn't pass, the previous image comes back, with the database from
before if the new one changed its schema, and the release is skipped from then on. The bot reads
.deploy/state.json to say so in its announce channel.

Runs on the server's own Python (3.10 or newer), with sigstore installed for the attestation check:
setup-server.sh makes .deploy/venv for it.
"""

from __future__ import annotations

import argparse
import contextlib
import fcntl
import json
import os
import re
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
import uuid
from collections.abc import Callable, Iterator
from pathlib import Path
from typing import Any

REPO = "nullposters/ciabot"
IMAGE = "ghcr.io/nullposters/ciabot-python"
WORKFLOW = ".github/workflows/python-release.yml"
IDENTITY = f"https://github.com/{REPO}/{WORKFLOW}@refs/heads/main"
ISSUER = "https://token.actions.githubusercontent.com"
API = "https://api.github.com"
# Every install gets a local tag, ciabot-python:<compose project>-<label>, so the previous one stays
# on disk for a rollback and the pruning never touches another project's images.
LOCAL = "ciabot-python"
SERVICE = "ciabot"
TAG = re.compile(r"py-r([1-9][0-9]{0,9})")
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
COMMIT = re.compile(r"[0-9a-f]{40}")
PROJECT = re.compile(r"[a-z0-9][a-z0-9_-]*")
ACTIONS = ("check", "update", "hold", "resume", "rollback")
# How long a new install has to become healthy, and how long an image without a health check (one
# from before they had it) has to keep running to count as up.
HEALTH_TIMEOUT = 180
STEADY = 60
POLL = 5
# Releases rolled back, remembered so they aren't installed again.
MAX_SKIPPED = 20
MAX_DOWNLOAD = 10 * 1024 * 1024
USER_AGENT = f"ciabot-updater (+https://github.com/{REPO})"

# The database's backups, next to it: from before the install being tried, and from before the
# current install, which a rollback puts back. An install that fails never replaces the second.
ATTEMPT_BACKUP = "before-attempt.db"
INSTALL_BACKUP = "before-update.db"
# Run in the bot's container: prints the database's schema version (-1 when there's no database
# yet). With "backup", first copies it to ATTEMPT_BACKUP (SQLite's backup is safe while the bot
# writes); with "keep", first makes that copy INSTALL_BACKUP.
DB_SCRIPT = rf"""
import os, sqlite3, sys
db = os.environ.get("CIABOT_DB") or "/data/ciabot.db"
attempt = os.path.join(os.path.dirname(db), "{ATTEMPT_BACKUP}")
if sys.argv[1:] == ["keep"]:
    os.replace(attempt, os.path.join(os.path.dirname(db), "{INSTALL_BACKUP}"))
if not os.path.exists(db):
    print(-1)
    raise SystemExit
src = sqlite3.connect(db)
version = src.execute("PRAGMA user_version").fetchone()[0]
if sys.argv[1:] == ["backup"]:
    dst = sqlite3.connect(attempt)
    src.backup(dst)
    dst.close()
print(version)
"""
# Run with the bot stopped: puts the backup named on its command line back.
RESTORE_SCRIPT = r"""
import os, sqlite3, sys
db = os.environ.get("CIABOT_DB") or "/data/ciabot.db"
backup = os.path.join(os.path.dirname(db), sys.argv[1])
if not os.path.exists(backup):
    raise SystemExit("no backup to restore")
for suffix in ("-wal", "-shm"):
    if os.path.exists(db + suffix):
        os.remove(db + suffix)
src = sqlite3.connect(backup)
dst = sqlite3.connect(db)
src.backup(dst)
dst.close()
print("restored")
"""

OVERLAY = """\
# Written by deploy/updater.py: the image this server runs, changed on every update. Don't edit it;
# setup-server.sh adds it to COMPOSE_FILE in .env.
services:
  ciabot:
    image: {image}
    build: !reset null
    pull_policy: never
    volumes:
      - ./.deploy:/deploy:ro
      - ./.deploy/requests:/deploy/requests
"""


# Added to a rollback's message when its database couldn't be backed up before the install.
NO_BACKUP = ". The database couldn't be backed up before that install, so it's as that install left it"


class UpdateError(Exception):
    """An update that can't go ahead; what was running keeps running."""


Entry = dict[str, Any]
State = dict[str, Any]
Runner = Callable[..., subprocess.CompletedProcess]


def run_command(
    args: list[str], *, cwd: Path, check: bool = True, timeout: float = 1800
) -> subprocess.CompletedProcess:
    result = subprocess.run(args, cwd=cwd, capture_output=True, text=True, timeout=timeout)
    if check and result.returncode != 0:
        detail = (result.stderr or result.stdout).strip().splitlines()
        raise UpdateError(f"`{' '.join(args[:3])}` failed: {detail[-1] if detail else result.returncode}")
    return result


class Http:
    """GET over HTTPS. GitHub's API answers anyone for a public repository, so no token is needed."""

    def get(self, url: str, etag: str = "") -> tuple[int, bytes, str]:
        """The status, body and ETag; status 304 when etag still matches."""
        # Header names are case-insensitive (urllib recapitalizes them anyway): how they're cased can't matter.
        headers = {"User-Agent": USER_AGENT, "Accept": "application/vnd.github+json"}  # pragma: no mutate
        if etag:
            headers["If-None-Match"] = etag  # pragma: no mutate
        request = urllib.request.Request(url, headers=headers)
        try:
            with urllib.request.urlopen(request, timeout=30) as response:
                body = response.read(MAX_DOWNLOAD + 1)
                if len(body) > MAX_DOWNLOAD:
                    raise UpdateError(f"{url} is too big")
                # response.headers looks names up case-insensitively.
                return response.status, body, response.headers.get("ETag", "")  # pragma: no mutate
        except urllib.error.HTTPError as e:
            if e.code == 304:
                return 304, b"", etag
            raise UpdateError(f"{url} answered {e.code}") from e
        except (urllib.error.URLError, OSError) as e:
            raise UpdateError(f"couldn't reach {url}: {e}") from e

    def get_json(self, url: str) -> Any:
        _, body, _ = self.get(url)
        try:
            return json.loads(body)
        except ValueError as e:
            raise UpdateError(f"{url} isn't JSON") from e


def verify_attestation(digest: str, http: Http, log: Callable[[str], None]) -> None:
    """Returns if GitHub has a build provenance attestation for the image, signed for this repository's
    release workflow on main, and raises UpdateError otherwise."""
    try:
        from sigstore.models import Bundle
        from sigstore.verify import Verifier, policy
    except ImportError as e:
        raise UpdateError("sigstore isn't installed: run deploy/setup-server.sh again") from e
    try:
        data = http.get_json(f"{API}/repos/{REPO}/attestations/{digest}")
    except UpdateError as e:
        raise UpdateError(f"no attestation for {digest}: {e}") from e
    try:
        verifier = Verifier.production()
    except Exception as e:
        # The trust root that came with sigstore still verifies; it just isn't refreshed.
        log(f"Couldn't refresh Sigstore's trust root, so using the one installed: {e}")
        verifier = Verifier.production(offline=True)
    wanted = policy.Identity(identity=IDENTITY, issuer=ISSUER)
    reasons = []
    for attestation in data.get("attestations") or []:
        try:
            bundle = Bundle.from_json(json.dumps(attestation["bundle"]))
            kind, payload = verifier.verify_dsse(bundle, wanted)
            statement = json.loads(payload)
        except Exception as e:
            reasons.append(str(e).splitlines()[0][:200])
            continue
        if kind != "application/vnd.in-toto+json":
            continue
        if not str(statement.get("predicateType")).startswith("https://slsa.dev/provenance/"):
            continue
        for subject in statement.get("subject") or []:
            if subject.get("name") == IMAGE and subject.get("digest", {}).get("sha256") == digest[len("sha256:") :]:
                return
    detail = f": {'; '.join(reasons)}" if reasons else ""
    raise UpdateError(f"no attestation of {digest} from {WORKFLOW} on main{detail}")


def read_env(path: Path) -> dict[str, str]:
    """The settings in .env, as docker compose reads the simple ones."""
    env: dict[str, str] = {}
    try:
        lines = path.read_bytes().decode().splitlines()
    except FileNotFoundError:
        return env
    for line in lines:
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in "'\"":
            value = value[1:-1]
        env[key.strip()] = value
    return env


def describe(entry: Entry | None) -> str:
    if not entry:
        return "nothing"
    label = entry.get("label", "?")
    if label == "before":
        return "the build from before release updates"
    commit = entry.get("commit") or ""
    return f"{label} ({commit[:7]})" if commit else label


class Updater:
    def __init__(
        self,
        root: Path,
        *,
        run: Runner = run_command,
        http: Http | None = None,
        verify: Callable[[str, Http, Callable[[str], None]], None] = verify_attestation,
        sleep: Callable[[float], None] = time.sleep,
        now: Callable[[], float] = time.time,
        log: Callable[[str], None] | None = None,
    ):
        self.root = root
        self.dir = root / ".deploy"
        self.state_path = self.dir / "state.json"
        self.overlay = self.dir / "compose.yml"
        self.requests = self.dir / "requests"
        self._run = run
        self.http = http or Http()
        self._verify = verify
        self.sleep = sleep
        self.now = now
        self.log = log or (lambda text: print(f"{time.strftime('%Y-%m-%dT%H:%M:%S%z')} {text}", flush=True))

    # Commands.

    def cmd(self, *args: str, check: bool = True, timeout: float = 1800) -> subprocess.CompletedProcess:
        return self._run(list(args), cwd=self.root, check=check, timeout=timeout)

    def compose(self, *args: str, check: bool = True, timeout: float = 600) -> subprocess.CompletedProcess:
        files = ["-f", "docker-compose.yml", "-f", str(self.overlay.relative_to(self.root))]
        return self.cmd("docker", "compose", *files, *args, check=check, timeout=timeout)

    def container(self, project: str) -> str:
        """The bot's container, running or not, or ""."""
        out = self.cmd(
            "docker",
            "ps",
            "--all",
            "--quiet",
            "--filter",
            f"label=com.docker.compose.project={project}",
            "--filter",
            f"label=com.docker.compose.service={SERVICE}",
        ).stdout.split()
        return out[0] if out else ""

    # State.

    def load(self) -> State:
        try:
            # JSON from bytes is UTF-8, whatever the locale.
            state = json.loads(self.state_path.read_bytes())
        except FileNotFoundError:
            state = {}
        except (OSError, ValueError) as e:
            self.log(f"Can't read {self.state_path}, starting over: {e}")
            state = {}
        defaults = {"format": 1, "held": False, "current": None, "previous": None, "skipped": [], "last": None}
        return {**defaults, **state}

    def save(self, state: State) -> None:
        """In one step, readable by the bot's container (it shows it in /cia-deploy status)."""
        self.dir.mkdir(exist_ok=True)
        fd, tmp = tempfile.mkstemp(dir=self.dir, prefix=".state-")
        try:
            # json.dump writes ASCII, so the encoding doesn't matter.
            with os.fdopen(fd, "w") as f:
                json.dump(state, f, indent=2, sort_keys=True)
                f.write("\n")
            os.chmod(tmp, 0o644)
            os.replace(tmp, self.state_path)
        except BaseException:
            Path(tmp).unlink(missing_ok=True)
            raise

    def event(self, state: State, kind: str, message: str, **fields: Any) -> None:
        state["last"] = {"id": uuid.uuid4().hex, "kind": kind, "at": int(self.now()), "message": message, **fields}
        self.log(message)

    @contextlib.contextmanager
    def locked(self) -> Iterator[None]:
        self.dir.mkdir(exist_ok=True)
        with open(self.dir / "lock", "w") as f:
            fcntl.flock(f, fcntl.LOCK_EX)
            yield

    def take_requests(self) -> set[str]:
        """The bot's requests: files named after an action. Each is acted on once."""
        actions = set()
        if not self.requests.is_dir():
            return actions
        for path in self.requests.iterdir():
            with contextlib.suppress(OSError):
                path.unlink()
            if path.name in ACTIONS:
                actions.add(path.name)
        return actions

    # Settings.

    def settings(self) -> tuple[str, str]:
        """The update mode and the compose project."""
        env = read_env(self.root / ".env")
        mode = (os.environ.get("CIABOT_UPDATES") or env.get("CIABOT_UPDATES") or "").strip().lower()
        if mode not in ("release", "build", "off"):
            if mode:
                self.log(f"CIABOT_UPDATES={mode} isn't release, build or off, so using the default")
            # The released image has the topic model and ffmpeg; without either, build here.
            slim = any(env[name].lower() == "false" for name in ("CIABOT_TOPICS", "CIABOT_FFMPEG") if name in env)
            mode = "build" if slim else "release"
        project = (os.environ.get("COMPOSE_PROJECT_NAME") or env.get("COMPOSE_PROJECT_NAME") or "ciabot").strip()
        if not PROJECT.fullmatch(project):
            raise UpdateError(f"COMPOSE_PROJECT_NAME={project} isn't a docker compose project name")
        return mode, project

    # The run.

    def run(self, actions: set[str]) -> int:
        """Does what actions ask, plus any requests from the bot. 1 when something failed."""
        with self.locked():
            state = self.load()
            actions = actions | self.take_requests()
            ok = True
            try:
                mode, project = self.settings()
                state["mode"] = mode
                if "hold" in actions and not state["held"]:
                    state["held"] = True
                    self.log("Updates held until `resume`")
                if "resume" in actions and state["held"]:
                    state["held"] = False
                    self.log("Updates resumed")
                if "rollback" in actions:
                    self.rollback(state, project)
                elif state["held"]:
                    if actions & {"check", "update"}:
                        self.log("Updates are held, so not checking")
                elif mode != "off":
                    self.sync_checkout()
                    self.adopt(state, project)
                    force = "update" in actions
                    if mode == "release":
                        target = self.newest_release(state, force=force)
                    else:
                        target = self.new_build(state, force=force)
                    if target:
                        ok = self.install(state, project, target)
            except UpdateError as e:
                self.event(state, "failed", f"Update failed: {e}")
                return 1
            finally:
                state["checked_at"] = int(self.now())
                self.save(state)
            return 0 if ok else 1

    def sync_checkout(self) -> None:
        """Fast-forwards the checkout (deploy scripts, the compose file, and in build mode the code), as
        update.sh did before releases: only commits GitHub signed, when its key is installed."""
        if self.cmd("git", "symbolic-ref", "-q", "HEAD", check=False).returncode != 0:
            return
        before = self.cmd("git", "rev-parse", "HEAD").stdout.strip()
        if self.cmd("git", "fetch", "--quiet", check=False, timeout=300).returncode != 0:
            self.log("git fetch failed; going on with the checkout as it is")
            return
        found = self.cmd("git", "rev-parse", "@{upstream}", check=False)
        if found.returncode != 0:
            self.log("The checkout's branch follows nothing, so it isn't updated")
            return
        upstream = found.stdout.strip()
        if upstream == before:
            return
        if self.cmd("deploy/signatures.sh", "installed", check=False).returncode == 0:
            check = self.cmd("deploy/signatures.sh", "check", before, upstream, check=False)
            if check.returncode != 0:
                # signatures.sh says why once per refused commit, and nothing on later runs.
                if reason := (check.stdout + check.stderr).strip():
                    self.log(f"Not updating the checkout: {reason}")
                return
        if self.cmd("git", "merge", "--ff-only", "--quiet", upstream, check=False).returncode != 0:
            self.log("git merge failed: local changes, or the branch history was rewritten")
            return
        self.log(f"Checkout updated to {upstream[:7]}")

    def adopt(self, state: State, project: str) -> None:
        """On the first run, the image already running (built here before release updates) becomes
        the current install, so there's something to roll back to."""
        if state["current"]:
            return
        cid = self.container(project)
        if not cid:
            return
        image = self.cmd("docker", "inspect", "--format", "{{.Image}}", cid).stdout.strip()
        tag = f"{LOCAL}:{project}-before"
        self.cmd("docker", "tag", image, tag)
        state["current"] = {
            "label": "before",
            "image": tag,
            "commit": "",
            "digest": "",
            "installed_at": int(self.now()),
        }
        self.log(f"The running image is kept as {tag}")

    def newest_release(self, state: State, *, force: bool) -> Entry | None:
        """The newest py-r<N> release when it isn't the one installed, or None."""
        current = state["current"] or {}
        # GitHub answers 304 while the list is unchanged; after a failure, ask again in full to retry.
        failed = (state.get("last") or {}).get("kind") == "failed"
        etag = "" if force or failed or not current else state.get("etag", "")
        releases: list[dict]
        for page in (1, 2, 3):
            url = f"{API}/repos/{REPO}/releases?per_page=30&page={page}"
            status, body, new_etag = self.http.get(url, etag if page == 1 else "")
            if status == 304:
                return None
            if page == 1:
                state["etag"] = new_etag
            try:
                listed = json.loads(body)
            except ValueError as e:
                raise UpdateError("GitHub's release list isn't JSON") from e
            releases = [r for r in listed if not r.get("draft") and TAG.fullmatch(str(r.get("tag_name")))]
            if releases or len(listed) < 30:
                break
        if not releases:
            return None
        release = max(releases, key=lambda r: int(TAG.fullmatch(r["tag_name"])[1]))
        label = release["tag_name"]
        if label == current.get("label"):
            return None
        if label in state["skipped"] and not force:
            return None
        asset = next((a for a in release.get("assets") or [] if a.get("name") == "image.json"), None)
        if asset is None:
            raise UpdateError(f"{label} has no image.json")
        info = self.http.get_json(asset["browser_download_url"])
        if not (
            isinstance(info, dict)
            and info.get("format") == 1
            and info.get("tag") == label
            and info.get("image") == IMAGE
            and DIGEST.fullmatch(str(info.get("digest")))
            and COMMIT.fullmatch(str(info.get("commit")))
        ):
            raise UpdateError(f"{label}'s image.json isn't one this updater reads")
        if info["digest"] == current.get("digest"):
            return None
        return {"label": label, "digest": info["digest"], "commit": info["commit"]}

    def new_build(self, state: State, *, force: bool) -> Entry | None:
        """In build mode: the checkout's code, when it changed since the current install."""
        commit = self.cmd("git", "rev-parse", "HEAD").stdout.strip()
        label = f"b-{commit[:12]}"
        current = state["current"] or {}
        if current.get("commit"):
            if current["commit"] == commit:
                return None
            if self.cmd("git", "diff", "--quiet", current["commit"], "HEAD", "--", ".", check=False).returncode == 0:
                return None
        if label in state["skipped"] and not force:
            return None
        return {"label": label, "digest": "", "commit": commit}

    def install(self, state: State, project: str, target: Entry) -> bool:
        """Gets target's image, switches to it and keeps it if it comes up healthy. False when it was
        rolled back."""
        tag = f"{LOCAL}:{project}-{target['label']}"
        if target["digest"]:
            self.log(f"Installing {describe(target)}: checking its attestation")
            self._verify(target["digest"], self.http, self.log)
            self.cmd("docker", "pull", "--quiet", f"{IMAGE}@{target['digest']}")
            self.cmd("docker", "tag", f"{IMAGE}@{target['digest']}", tag)
        else:
            self.log(f"Building {describe(target)}")
            if self.cmd("deploy/build-info.sh", check=False).returncode != 0:
                (self.root / "ciabot" / "build-info.txt").unlink(missing_ok=True)
            env = read_env(self.root / ".env")
            self.cmd(
                "docker",
                "build",
                "--quiet",
                "--tag",
                tag,
                "--build-arg",
                f"CIABOT_TOPICS={env.get('CIABOT_TOPICS') or 'true'}",
                "--build-arg",
                f"CIABOT_FFMPEG={env.get('CIABOT_FFMPEG') or 'true'}",
                ".",
                timeout=3600,
            )
        entry = {**target, "image": tag, "installed_at": int(self.now())}
        old = state["current"]
        if old and not self.overlay.exists():
            self.write_overlay(old["image"])
        # None when there's nothing to go back to, or the backup failed.
        schema_before = self.database(project, step="backup") if old else None
        if old and old.get("schema") is None and schema_before is not None:
            old["schema"] = schema_before
        self.write_overlay(tag)
        failed = self.up()
        healthy, why = (False, failed) if failed else self.wait_healthy(project)
        if healthy:
            entry["schema"] = self.database(project, step="keep" if schema_before is not None else None)
            # Whether a rollback from it has the database from before it to put back.
            entry["backup"] = schema_before is not None and entry["schema"] is not None
            state["previous"] = old
            state["current"] = entry
            self.event(state, "installed", f"Installed {describe(entry)}", label=entry["label"], previous=describe(old))
            self.prune(project, keep={entry["image"], old["image"]} if old else {entry["image"]})
            return True
        logs = self.compose("logs", "--no-color", "--tail", "15", SERVICE, check=False).stdout.strip()
        if logs:
            self.log(f"{target['label']}'s last log lines:\n{logs}")
        self.skip(state, target["label"])
        if not old:
            self.event(state, "failed", f"{describe(entry)} didn't come up: {why}. There's nothing to go back to.")
            return False
        schema_after = self.database(project)
        if schema_before is None:
            restored = self.switch_back(project, old, backup=None) + NO_BACKUP
        else:
            changed = schema_after is None or schema_after != schema_before
            restored = self.switch_back(project, old, backup=ATTEMPT_BACKUP if changed else None)
        self.event(
            state,
            "rolled_back",
            f"Rolled back from {describe(entry)} to {describe(old)}: {why}{restored}",
            label=old.get("label", ""),
            rolled_back=entry["label"],
            commit=entry.get("commit", ""),
            reason=why,
        )
        return False

    def rollback(self, state: State, project: str) -> None:
        """Goes back to the previous install, asked for by the bot's owner or on the command line."""
        current, previous = state["current"], state["previous"]
        if not current or not previous:
            raise UpdateError("there's no previous install to roll back to")
        if not self.overlay.exists():
            self.write_overlay(current["image"])
        schema = self.database(project)
        known = previous.get("schema") is not None and schema is not None
        # Installs from before backups were recorded have one.
        if not current.get("backup", True):
            same = known and schema == previous["schema"]
            restored = self.switch_back(project, previous, backup=None) + ("" if same else NO_BACKUP)
        else:
            # The backup is from just before the current install: it's what the previous image ran with.
            restore = known and schema != previous["schema"]
            restored = self.switch_back(project, previous, backup=INSTALL_BACKUP if restore else None)
        self.skip(state, current["label"])
        state["current"], state["previous"] = previous, None
        self.event(
            state,
            "rolled_back",
            f"Rolled back from {describe(current)} to {describe(previous)}, as asked{restored}",
            label=previous.get("label", ""),
            rolled_back=current["label"],
            commit=current.get("commit", ""),
            reason="asked for",
        )

    def switch_back(self, project: str, entry: Entry, *, backup: str | None) -> str:
        """Runs entry's image again, with the database put back from backup when given. Returns what
        to add to the message about it."""
        self.write_overlay(entry["image"])
        note = ""
        if backup:
            self.compose("stop", SERVICE, check=False)
            done = self.compose(
                "run",
                "--rm",
                "--no-deps",
                "-T",
                "--entrypoint",
                "python",
                SERVICE,
                "-c",
                RESTORE_SCRIPT,
                backup,
                check=False,
            )
            if done.returncode == 0:
                note = ". The database is back to how it was before that install"
            else:
                note = f". Couldn't put the database back: {(done.stderr or done.stdout).strip()[-200:]}"
        failed = self.up()
        healthy, why = (False, failed) if failed else self.wait_healthy(project)
        if not healthy:
            note += f". It isn't healthy either: {why}"
        return note

    def up(self) -> str:
        """Starts the bot on the overlay's image. "" when compose did, otherwise why it didn't: then
        the old container may already be gone, so the caller goes back as from an unhealthy image."""
        try:
            done = self.compose("up", "--detach", "--remove-orphans", check=False)
        except subprocess.TimeoutExpired:
            return "docker compose up didn't finish in 10 minutes"
        if done.returncode == 0:
            return ""
        detail = (done.stderr or done.stdout).strip().splitlines()
        return f"docker compose up failed: {detail[-1] if detail else f'exit status {done.returncode}'}"

    def skip(self, state: State, label: str) -> None:
        skipped = [s for s in state["skipped"] if s != label] + [label]
        state["skipped"] = skipped[-MAX_SKIPPED:]

    def write_overlay(self, image: str) -> None:
        self.dir.mkdir(exist_ok=True)
        self.overlay.write_bytes(OVERLAY.format(image=image).encode())

    def database(self, project: str, *, step: str | None = None) -> int | None:
        """The database's schema version, from the bot's container, or None when it can't be read.
        step is DB_SCRIPT's "backup" or "keep", done first."""
        args = ["python", "-c", DB_SCRIPT] + ([step] if step else [])
        done = None
        if self.container_running(project):
            done = self.compose("exec", "-T", SERVICE, *args, check=False)
        if done is None or done.returncode != 0:
            # Not running, or restarting: a container of its own reads the same volume.
            done = self.compose(
                "run", "--rm", "--no-deps", "-T", "--entrypoint", args[0], SERVICE, *args[1:], check=False
            )
        lines = done.stdout.strip().splitlines()
        if done.returncode != 0 or not lines or not re.fullmatch(r"-?\d+", lines[-1]):
            self.log(f"Couldn't read the database's version: {(done.stderr or done.stdout).strip()[-200:]}")
            return None
        return int(lines[-1])

    def container_running(self, project: str) -> bool:
        cid = self.container(project)
        if not cid:
            return False
        state = self.cmd("docker", "inspect", "--format", "{{.State.Running}}", cid, check=False).stdout.strip()
        return state == "true"

    def wait_healthy(self, project: str) -> tuple[bool, str]:
        """Waits for the bot's container to pass its health check. (False, why) when it doesn't."""
        start = self.now()
        steady_since = None
        status = "missing"
        while self.now() - start < HEALTH_TIMEOUT:
            cid = self.container(project)
            if cid:
                out = self.cmd(
                    "docker",
                    "inspect",
                    "--format",
                    "{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}",
                    cid,
                    check=False,
                ).stdout.split()
                # "?" when docker can't say (the container just went away); a missing health matches nothing.
                status, health = (out + ["?", None])[:2]
                if health == "healthy":
                    return True, ""
                if health == "unhealthy":
                    if status == "running":
                        return False, "its health check failed (it isn't connected to Discord)"
                    return False, f"it keeps stopping (container {status})"
                if health == "none" and status == "running":
                    steady_since = steady_since if steady_since is not None else self.now()
                    if self.now() - steady_since >= STEADY:
                        return True, ""
                else:
                    steady_since = None
            self.sleep(POLL)
        return False, f"not healthy after {HEALTH_TIMEOUT // 60} minutes (container {status})"

    def prune(self, project: str, keep: set[str]) -> None:
        """Deletes this project's older installs, keeping the current and previous ones."""
        listed = self.cmd("docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}", LOCAL, check=False).stdout
        for ref in listed.split():
            if ref.startswith(f"{LOCAL}:{project}-") and ref not in keep:
                self.cmd("docker", "image", "rm", ref, check=False)
        self.cmd("docker", "image", "prune", "--force", check=False)


def status_text(state: State, now: float) -> str:
    def ago(at: Any) -> str:
        if not isinstance(at, (int, float)):
            return "never"
        minutes = max(0, int(now - at) // 60)
        if minutes < 60:
            return f"{minutes} min ago"
        if minutes < 48 * 60:
            return f"{minutes // 60} h ago"
        return f"{minutes // (24 * 60)} days ago"

    lines = [
        f"Mode: {state.get('mode', '?')}{', held' if state.get('held') else ''}",
        f"Running: {describe(state.get('current'))}, installed {ago((state.get('current') or {}).get('installed_at'))}",
        f"Previous: {describe(state.get('previous'))}",
        f"Last check: {ago(state.get('checked_at'))}",
    ]
    last = state.get("last")
    if last:
        lines.append(f"Last: {last.get('message', '')} ({ago(last.get('at'))})")
    if state.get("skipped"):
        lines.append(f"Skipped: {', '.join(state['skipped'])}")
    return "\n".join(lines)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("action", nargs="?", default="check", choices=(*ACTIONS, "status"))
    args = parser.parse_args(argv)
    updater = Updater(Path(__file__).resolve().parent.parent)
    if args.action == "status":
        print(status_text(updater.load(), time.time()))
        return 0
    return updater.run({args.action})


if __name__ == "__main__":
    sys.exit(main())
