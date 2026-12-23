"""deploy/updater.py's installs, rollbacks, database and health checks, command by command."""

from __future__ import annotations

import json
import os
import re
import subprocess
from pathlib import Path
from types import SimpleNamespace

import pytest

from .test_updater import (
    NEW_COMMIT,
    NEW_DIGEST,
    OLD_COMMIT,
    OLD_DIGEST,
    OLD_IMAGE_ID,
    Clock,
    FakeHttp,
    FakeServer,
    updater,
)

T0 = 1_000_000
COMPOSE = ["docker", "compose", "-f", "docker-compose.yml", "-f", ".deploy/compose.yml"]
RUNNING = "{{.State.Running}}"
HEALTH = "{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}"
HEALTH_FAILED = "its health check failed (it isn't connected to Discord)"


def compose(*args):
    return [*COMPOSE, *args]


def ps(project="blue"):
    return [
        "docker",
        "ps",
        "--all",
        "--quiet",
        "--filter",
        f"label=com.docker.compose.project={project}",
        "--filter",
        "label=com.docker.compose.service=ciabot",
    ]


def inspect(fmt, cid="cid1"):
    return ["docker", "inspect", "--format", fmt, cid]


def db_exec(*extra):
    return compose("exec", "-T", "ciabot", "python", "-c", updater.DB_SCRIPT, *extra)


def db_run(*extra):
    return compose(
        "run", "--rm", "--no-deps", "-T", "--entrypoint", "python", "ciabot", "-c", updater.DB_SCRIPT, *extra
    )


def restore(backup):
    return compose(
        "run", "--rm", "--no-deps", "-T", "--entrypoint", "python", "ciabot", "-c", updater.RESTORE_SCRIPT, backup
    )


RESTORE = restore(updater.INSTALL_BACKUP)
UP = compose("up", "--detach", "--remove-orphans")
STOP = compose("stop", "ciabot")
LOGS = compose("logs", "--no-color", "--tail", "15", "ciabot")

# Each command as (args, check, timeout): what Updater.cmd passes to the runner.
RUNNING_CHECK = [(ps(), True, 1800), (inspect(RUNNING), False, 1800)]
HEALTH_POLL = [(ps(), True, 1800), (inspect(HEALTH), False, 1800)]
PRUNE_LIST = (["docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}", "ciabot-python"], False, 1800)
PRUNE = (["docker", "image", "prune", "--force"], False, 1800)


class Server(FakeServer):
    """FakeServer that also records each command's check and timeout, and the image compose.yml named
    when each compose command ran, and gives the answers a test set for exact commands."""

    def __init__(self, root: Path):
        super().__init__(root)
        self.runs: list[tuple[list[str], bool, float]] = []
        self.overlays: list[str | None] = []
        self.answers: dict[tuple, object] = {}

    def answer(self, args, out="", code=0, err=""):
        self.answers[tuple(args)] = (out, code, err)

    def __call__(self, args, *, cwd, check=True, timeout=0):
        self.runs.append((list(args), check, timeout))
        if args[:2] == ["docker", "compose"]:
            self.overlays.append(self.overlay_image() if (self.root / ".deploy" / "compose.yml").exists() else None)
        answer = self.answers.get(tuple(args))
        if answer is None:
            return super().__call__(args, cwd=cwd, check=check, timeout=timeout)
        out, code, err = answer() if callable(answer) else answer
        self.calls.append(args)
        if check and code:
            raise updater.UpdateError(f"{args} failed")
        return subprocess.CompletedProcess(args, code, out, err)


@pytest.fixture
def env(tmp_path):
    (tmp_path / ".env").write_text("CIABOT_TOKEN=x\n")
    server, http, clock = Server(tmp_path), FakeHttp(), Clock()
    logs: list[str] = []
    verified: list[tuple] = []

    def verify(digest, http, log):
        verified.append((digest, http, log))

    u = updater.Updater(
        tmp_path, run=server, http=http, verify=verify, sleep=clock.sleep, now=clock.now, log=logs.append
    )
    return SimpleNamespace(u=u, server=server, http=http, clock=clock, logs=logs, verified=verified)


def entry(label, commit, digest="", schema=None):
    e = {"label": label, "image": f"ciabot-python:blue-{label}", "commit": commit, "digest": digest, "installed_at": 5}
    if schema is not None:
        e["schema"] = schema
    return e


R1 = "ciabot-python:blue-py-r1"
R2 = "ciabot-python:blue-py-r2"
RELEASE = {"label": "py-r2", "digest": NEW_DIGEST, "commit": NEW_COMMIT}


def last(state):
    """state["last"] without its random id, which is checked to be one."""
    event = dict(state["last"])
    assert re.fullmatch(r"[0-9a-f]{32}", event.pop("id"))
    return event


# State.


def test_a_missing_state_file_loads_as_a_fresh_start(env):
    assert env.u.load() == {
        "format": 1,
        "held": False,
        "current": None,
        "previous": None,
        "skipped": [],
        "last": None,
    }
    assert env.logs == []


def test_a_stored_state_keeps_its_values_and_gets_the_missing_ones(env):
    env.u.dir.mkdir()
    env.u.state_path.write_text(json.dumps({"held": True, "skipped": ["py-r1"], "etag": "x", "previous": {"a": 1}}))
    assert env.u.load() == {
        "format": 1,
        "held": True,
        "current": None,
        "previous": {"a": 1},
        "skipped": ["py-r1"],
        "last": None,
        "etag": "x",
    }


def test_an_unreadable_state_file_starts_over_and_says_so(env):
    env.u.dir.mkdir()
    env.u.state_path.write_text("{not json")
    try:
        json.loads("{not json")
    except ValueError as e:
        error = str(e)
    assert env.u.load()["current"] is None
    assert env.logs == [f"Can't read {env.u.state_path}, starting over: {error}"]
    env.u.state_path.unlink()
    env.u.state_path.mkdir()
    assert env.u.load()["held"] is False
    assert env.logs[-1].startswith(f"Can't read {env.u.state_path}, starting over: ")


def test_the_state_file_is_sorted_indented_and_ascii(env):
    env.u.save({"message": "café", "b": ["x"], "a": 1})
    text = env.u.state_path.read_text(encoding="ascii")
    assert text == '{\n  "a": 1,\n  "b": [\n    "x"\n  ],\n  "message": "caf\\u00e9"\n}\n'
    assert env.u.load()["message"] == "café"
    assert sorted(p.name for p in env.u.dir.iterdir()) == ["state.json"]


def test_a_state_file_that_cant_be_replaced_is_left_as_it_was(env, monkeypatch):
    env.u.save({"a": 1})
    tried = []

    def replace(src, dst):
        tried.append(Path(src))
        raise OSError("disk full")

    monkeypatch.setattr(updater.os, "replace", replace)
    with pytest.raises(OSError, match="disk full"):
        env.u.save({"a": 2})
    # The new state was written next to the old one, and is gone again.
    assert tried[0].parent == env.u.dir and tried[0].name.startswith(".state-")
    assert sorted(p.name for p in env.u.dir.iterdir()) == ["state.json"]
    assert json.loads(env.u.state_path.read_text()) == {"a": 1}


def test_an_interruption_just_after_saving_is_not_hidden(env, monkeypatch):
    class Interrupted(BaseException):
        pass

    real = os.replace

    def replace(src, dst):
        real(src, dst)
        raise Interrupted

    monkeypatch.setattr(updater.os, "replace", replace)
    with pytest.raises(Interrupted):
        env.u.save({"a": 2})
    assert json.loads(env.u.state_path.read_text()) == {"a": 2}


def test_an_event_becomes_the_last_one_and_is_logged(env):
    state = {}
    env.u.event(state, "installed", "Installed py-r2", label="py-r2")
    first = state["last"]["id"]
    assert last(state) == {"kind": "installed", "at": T0, "message": "Installed py-r2", "label": "py-r2"}
    env.u.event(state, "failed", "Update failed")
    assert last(state) == {"kind": "failed", "at": T0, "message": "Update failed"}
    assert state["last"]["id"] != first
    assert env.logs == ["Installed py-r2", "Update failed"]


def test_skipping_keeps_the_others_and_the_newest_last(env):
    state = {"skipped": ["py-r1", "py-r2", "py-r3"]}
    env.u.skip(state, "py-r2")
    assert state["skipped"] == ["py-r1", "py-r3", "py-r2"]
    state["skipped"] = [f"py-r{n}" for n in range(1, 21)]
    env.u.skip(state, "py-r21")
    assert state["skipped"] == [f"py-r{n}" for n in range(2, 22)]


# Docker.


def test_the_container_is_found_by_its_compose_labels(env):
    assert env.u.container("blue") == "cid1"
    assert env.server.runs == [(ps("blue"), True, 1800)]
    env.server.answer(ps("green"), "cid9\ncid8\n")
    assert env.u.container("green") == "cid9"
    env.server.container = ""
    assert env.u.container("blue") == ""


@pytest.mark.parametrize(
    ("container", "inspected", "running", "runs"),
    [
        ("cid1", ("true\n", 0), True, RUNNING_CHECK),
        ("cid1", ("false\n", 0), False, RUNNING_CHECK),
        ("cid1", ("", 1), False, RUNNING_CHECK),  # gone since
        ("", None, False, [(ps(), True, 1800)]),
    ],
)
def test_whether_the_container_is_running(env, container, inspected, running, runs):
    env.server.container = container
    if inspected:
        env.server.answer(inspect(RUNNING), *inspected)
    assert env.u.container_running("blue") is running
    assert env.server.runs == runs


def test_older_installs_of_this_project_are_pruned(env):
    env.server.tags = {
        tag: tag
        for tag in (R1, R2, "ciabot-python:blue-before", "ciabot-python:green-py-r1", "ciabot-python:bluer-py-r1")
    }
    env.u.prune("blue", keep={R2, "ciabot-python:blue-before"})
    assert env.server.runs == [PRUNE_LIST, (["docker", "image", "rm", R1], False, 1800), PRUNE]
    assert set(env.server.tags) == {
        R2,
        "ciabot-python:blue-before",
        "ciabot-python:green-py-r1",
        "ciabot-python:bluer-py-r1",
    }


# The database.


def test_the_schema_is_read_in_the_running_container(env):
    assert env.u.database("blue") == 5
    assert env.server.runs == [*RUNNING_CHECK, (db_exec(), False, 600)]
    env.server.runs.clear()
    assert env.u.database("blue", step="backup") == 5
    assert env.server.runs == [*RUNNING_CHECK, (db_exec("backup"), False, 600)]
    assert env.server.backups == 1
    env.server.runs.clear()
    assert env.u.database("blue", step="keep") == 5
    assert env.server.runs == [*RUNNING_CHECK, (db_exec("keep"), False, 600)]
    assert env.server.backup_of == {updater.INSTALL_BACKUP: 5}


@pytest.mark.parametrize("backup", [False, True])
@pytest.mark.parametrize(
    "how", ["stopped", "no container", "exec fails", "inspect fails"], ids=lambda how: how.replace(" ", "-")
)
def test_the_schema_is_read_in_a_container_of_its_own_when_exec_cant(env, how, backup):
    extra = ["backup"] if backup else []
    if how == "stopped":
        env.server.answer(inspect(RUNNING), "false\n")
        before = RUNNING_CHECK
    elif how == "no container":
        env.server.container = ""
        before = [(ps(), True, 1800)]
    elif how == "exec fails":
        env.server.answer(db_exec(*extra), "", 1)
        before = [*RUNNING_CHECK, (db_exec(*extra), False, 600)]
    else:
        env.server.answer(inspect(RUNNING), "", 1)
        before = RUNNING_CHECK
    assert env.u.database("blue", step="backup" if backup else None) == 5
    assert env.server.runs == [*before, (db_run(*extra), False, 600)]
    assert env.server.backups == (1 if backup else 0)


@pytest.mark.parametrize(
    ("out", "code", "err", "version"),
    [
        ("5\n", 0, "", 5),
        ("-1\n", 0, "", -1),
        ("Migrating\n7\n", 0, "", 7),
        ("", 0, "", None),
        ("Traceback\n", 0, "", None),
        ("12a\n", 0, "", None),
        ("5\n", 1, "", None),
        ("", 1, "no such volume", None),
        ("", 1, "x" + "y" * 200, None),
    ],
)
def test_the_schema_version_is_the_last_line_when_it_is_a_number(env, out, code, err, version):
    env.server.container = ""
    env.server.answer(db_run(), out, code, err)
    assert env.u.database("blue") == version
    if version is None:
        assert env.logs == [f"Couldn't read the database's version: {(err or out).strip()[-200:]}"]
    else:
        assert env.logs == []


# Health.


def poll_health(env, answer):
    """Has docker inspect answer answer(seconds since the start) and waits for health."""
    env.server.answers[tuple(inspect(HEALTH))] = lambda: (answer(env.clock.t - T0), 0, "")
    return env.u.wait_healthy("blue")


def test_a_healthy_container_is_up_at_once(env):
    assert poll_health(env, lambda t: "running healthy\n") == (True, "")
    assert env.server.runs == HEALTH_POLL and env.clock.t == T0


@pytest.mark.parametrize(
    ("status", "why"),
    [("running", HEALTH_FAILED), ("restarting", "it keeps stopping (container restarting)")],
)
def test_a_failed_health_check_is_down_at_once(env, status, why):
    assert poll_health(env, lambda t: f"{status} unhealthy\n") == (False, why)
    assert env.server.runs == HEALTH_POLL


def test_without_a_health_check_a_minute_of_running_counts_as_up(env):
    assert poll_health(env, lambda t: "running none\n") == (True, "")
    assert env.clock.t == T0 + 60
    assert env.server.runs == HEALTH_POLL * 13


def test_without_a_health_check_a_restart_starts_the_minute_again(env):
    assert poll_health(env, lambda t: "restarting none\n" if t == 15 else "running none\n") == (True, "")
    assert env.clock.t == T0 + 20 + 60


@pytest.mark.parametrize(
    ("answer", "status"),
    [("running starting\n", "running"), ("", "?"), ("exited\n", "exited"), ("exited none\n", "exited")],
)
def test_a_container_that_never_gets_healthy_times_out(env, answer, status):
    assert poll_health(env, lambda t: answer) == (False, f"not healthy after 3 minutes (container {status})")
    assert env.clock.t == T0 + 180
    assert env.server.runs == HEALTH_POLL * 36


def test_a_container_that_never_appears_times_out(env):
    env.server.container = ""
    assert env.u.wait_healthy("blue") == (False, "not healthy after 3 minutes (container missing)")
    assert env.server.runs == [(ps(), True, 1800)] * 36


def test_a_container_healthy_only_after_the_timeout_is_too_late(env):
    assert poll_health(env, lambda t: "running healthy\n" if t >= 180 else "running starting\n")[0] is False


# Adopting what was running before release updates.


def test_the_running_image_is_adopted_on_the_first_run(env):
    state = env.u.load()
    env.u.adopt(state, "blue")
    assert env.server.runs == [
        (ps(), True, 1800),
        (inspect("{{.Image}}"), True, 1800),
        (["docker", "tag", OLD_IMAGE_ID, "ciabot-python:blue-before"], True, 1800),
    ]
    assert state["current"] == {
        "label": "before",
        "image": "ciabot-python:blue-before",
        "commit": "",
        "digest": "",
        "installed_at": T0,
    }
    assert env.logs == ["The running image is kept as ciabot-python:blue-before"]
    # Only once, and only with something running.
    env.server.runs.clear()
    env.u.adopt(state, "blue")
    assert env.server.runs == []
    state["current"] = None
    env.server.container = ""
    env.u.adopt(state, "blue")
    assert state["current"] is None and env.server.runs == [(ps(), True, 1800)]


# Installing.


def test_a_release_is_verified_pulled_backed_up_started_and_kept(env):
    u, server = env.u, env.server
    server.tags.update({R1: R1, "ciabot-python:green-py-r1": "x"})
    state = u.load()
    u.adopt(state, "blue")
    server.runs.clear()
    assert not u.overlay.exists()
    assert u.install(state, "blue", dict(RELEASE)) is True
    assert [(d, h) for d, h, _ in env.verified] == [(NEW_DIGEST, env.http)]
    env.verified[0][2]("logged")  # the attestation check logs through the updater
    assert env.logs[-1] == "logged"
    assert server.runs == [
        (["docker", "pull", "--quiet", f"{updater.IMAGE}@{NEW_DIGEST}"], True, 1800),
        (["docker", "tag", f"{updater.IMAGE}@{NEW_DIGEST}", R2], True, 1800),
        *RUNNING_CHECK,
        (db_exec("backup"), False, 600),
        (UP, False, 600),
        *HEALTH_POLL,
        *RUNNING_CHECK,
        (db_exec("keep"), False, 600),
        PRUNE_LIST,
        (["docker", "image", "rm", R1], False, 1800),
        PRUNE,
    ]
    # The backup ran with the image that was running, written down for compose first.
    assert server.overlays == ["ciabot-python:blue-before", R2, R2]
    assert server.backups == 1
    assert state["current"] == {**RELEASE, "image": R2, "installed_at": T0, "schema": 5, "backup": True}
    assert server.backup_of == {updater.INSTALL_BACKUP: 5}
    assert state["previous"] == {
        "label": "before",
        "image": "ciabot-python:blue-before",
        "commit": "",
        "digest": "",
        "installed_at": T0,
        "schema": 5,
    }
    assert last(state) == {
        "kind": "installed",
        "at": T0,
        "message": "Installed py-r2 (2222222)",
        "label": "py-r2",
        "previous": "the build from before release updates",
    }
    assert env.logs == [
        "The running image is kept as ciabot-python:blue-before",
        "Installing py-r2 (2222222): checking its attestation",
        "Installed py-r2 (2222222)",
        "logged",
    ]
    assert set(server.tags) >= {"ciabot-python:blue-before", R2, "ciabot-python:green-py-r1"} and R1 not in server.tags


def test_a_first_install_keeps_only_itself(env):
    env.server.tags.update({R1: R1})
    state = env.u.load()
    assert env.u.install(state, "blue", dict(RELEASE)) is True
    assert state["previous"] is None and env.server.backups == 0
    assert state["current"]["backup"] is False
    assert last(state)["previous"] == "nothing"
    assert R1 not in env.server.tags and R2 in env.server.tags


def test_the_schema_recorded_for_an_install_is_kept(env):
    state = env.u.load()
    state["current"] = entry("py-r1", OLD_COMMIT, OLD_DIGEST, schema=4)
    env.server.running = R1
    env.u.install(state, "blue", dict(RELEASE))
    assert state["previous"]["schema"] == 4 and state["current"]["schema"] == 5


@pytest.mark.parametrize(("code", "existed", "kept"), [(0, True, True), (1, True, False), (1, False, False)])
def test_a_build_installs_the_checkout_with_its_settings(env, code, existed, kept):
    u, server = env.u, env.server
    (u.root / ".env").write_text("CIABOT_UPDATES=build\nCIABOT_FFMPEG=false\n")
    info = u.root / "ciabot" / "build-info.txt"
    if existed:
        info.parent.mkdir()
        info.write_text("old")
    server.answer(["deploy/build-info.sh"], code=code)
    label = f"b-{NEW_COMMIT[:12]}"
    tag = f"ciabot-python:blue-{label}"
    state = u.load()
    assert u.install(state, "blue", {"label": label, "digest": "", "commit": NEW_COMMIT}) is True
    build = [
        "docker",
        "build",
        "--quiet",
        "--tag",
        tag,
        "--build-arg",
        "CIABOT_TOPICS=true",
        "--build-arg",
        "CIABOT_FFMPEG=false",
        ".",
    ]
    assert server.runs[:2] == [(["deploy/build-info.sh"], False, 1800), (build, True, 3600)]
    assert info.exists() is kept
    assert env.verified == []
    assert env.logs == [f"Building {label} (2222222)", f"Installed {label} (2222222)"]
    assert state["current"]["image"] == tag


def test_a_first_install_that_doesnt_come_up_has_nothing_to_go_back_to(env):
    server = env.server
    server.health[R2] = "unhealthy"
    state = env.u.load()
    assert env.u.install(state, "blue", dict(RELEASE)) is False
    assert server.runs[-3:] == [*HEALTH_POLL, (LOGS, False, 600)]
    assert state["current"] is None and state["skipped"] == ["py-r2"]
    message = f"py-r2 (2222222) didn't come up: {HEALTH_FAILED}. There's nothing to go back to."
    assert last(state) == {"kind": "failed", "at": T0, "message": message}
    assert env.logs == [
        "Installing py-r2 (2222222): checking its attestation",
        "py-r2's last log lines:\nTraceback: it broke",
        message,
    ]


def test_a_release_that_doesnt_come_up_is_rolled_back_with_its_database(env):
    u, server = env.u, env.server
    server.running, server.migrates[R2], server.health[R2] = R1, 6, "unhealthy"
    state = u.load()
    state["current"] = entry("py-r1", OLD_COMMIT, OLD_DIGEST, schema=5)
    assert u.install(state, "blue", dict(RELEASE)) is False
    assert server.runs[2:] == [
        *RUNNING_CHECK,
        (db_exec("backup"), False, 600),
        (UP, False, 600),
        *HEALTH_POLL,
        (LOGS, False, 600),
        *RUNNING_CHECK,
        (db_exec(), False, 600),
        (STOP, False, 600),
        (restore(updater.ATTEMPT_BACKUP), False, 600),
        (UP, False, 600),
        *HEALTH_POLL,
    ]
    assert server.overlays == [R1, R2, R2, R2, R1, R1, R1]
    assert server.restored == 1 and server.schema == 5 and server.running == R1
    assert state["current"]["label"] == "py-r1" and state["previous"] is None and state["skipped"] == ["py-r2"]
    message = (
        f"Rolled back from py-r2 (2222222) to py-r1 (1111111): {HEALTH_FAILED}"
        ". The database is back to how it was before that install"
    )
    assert last(state) == {
        "kind": "rolled_back",
        "at": T0,
        "message": message,
        "label": "py-r1",
        "rolled_back": "py-r2",
        "commit": NEW_COMMIT,
        "reason": HEALTH_FAILED,
    }
    assert env.logs == [
        "Installing py-r2 (2222222): checking its attestation",
        "py-r2's last log lines:\nTraceback: it broke",
        message,
    ]


def test_a_failed_install_without_logs_logs_none(env):
    env.server.health[R2] = "unhealthy"
    env.server.answer(LOGS, "", 1)
    env.u.install(env.u.load(), "blue", dict(RELEASE))
    assert not [line for line in env.logs if "last log lines" in line]


def test_entries_missing_a_label_or_commit_still_roll_back(env):
    # A hand-edited state.json, or a target without a commit.
    env.server.running, env.server.health[R2] = R1, "unhealthy"
    state = env.u.load()
    state["current"] = {"image": R1}
    env.u.install(state, "blue", {"label": "py-r2", "digest": NEW_DIGEST})
    assert last(state)["label"] == "" and last(state)["commit"] == ""
    assert last(state)["message"].startswith("Rolled back from py-r2 to ?: ")

    state["current"], state["previous"] = {"label": "py-r3", "image": R2}, {"image": R1}
    env.u.rollback(state, "blue")
    assert last(state)["label"] == "" and last(state)["commit"] == ""


# Rolling back when asked.


def installed_state(env, current_schema=6, previous_schema=5):
    state = env.u.load()
    state["current"] = entry("py-r2", NEW_COMMIT, NEW_DIGEST, schema=current_schema)
    state["previous"] = entry("py-r1", OLD_COMMIT, OLD_DIGEST, schema=previous_schema)
    env.server.running, env.server.schema = R2, 6
    env.server.backup_of[updater.INSTALL_BACKUP] = 5
    return state


def test_a_rollback_goes_back_to_the_previous_install(env):
    u, server = env.u, env.server
    state = installed_state(env)
    state["skipped"] = ["py-r0"]
    # compose.yml went missing: it's written for the running install before compose runs.
    assert not u.overlay.exists()
    u.rollback(state, "blue")
    assert server.runs == [
        *RUNNING_CHECK,
        (db_exec(), False, 600),
        (STOP, False, 600),
        (RESTORE, False, 600),
        (UP, False, 600),
        *HEALTH_POLL,
    ]
    assert server.overlays == [R2, R1, R1, R1]
    assert server.restored == 1 and server.running == R1
    assert state["current"]["label"] == "py-r1" and state["previous"] is None
    assert state["skipped"] == ["py-r0", "py-r2"]
    message = (
        "Rolled back from py-r2 (2222222) to py-r1 (1111111), as asked"
        ". The database is back to how it was before that install"
    )
    assert last(state) == {
        "kind": "rolled_back",
        "at": T0,
        "message": message,
        "label": "py-r1",
        "rolled_back": "py-r2",
        "commit": NEW_COMMIT,
        "reason": "asked for",
    }
    assert env.logs == [message]


@pytest.mark.parametrize(
    ("previous_schema", "database", "restored"),
    [(5, 6, True), (5, 5, False), (None, 6, False), (5, None, False)],
)
def test_a_rollback_restores_the_database_only_when_its_schema_changed(env, previous_schema, database, restored):
    state = installed_state(env, previous_schema=previous_schema)
    env.server.schema = 6 if database is None else database
    if database is None:
        env.server.answer(db_exec(), "", 1)
        env.server.answer(db_run(), "", 1)
    env.u.rollback(state, "blue")
    assert env.server.restored == int(restored)
    assert ((RESTORE, False, 600) in env.server.runs) is restored
    assert ("The database is back" in state["last"]["message"]) is restored


NO_BACKUP = ". The database couldn't be backed up before that install, so it's as that install left it"


def test_a_failed_install_without_a_backup_goes_back_without_touching_the_database(env):
    u, server = env.u, env.server
    server.running, server.health[R2] = R1, "unhealthy"
    server.answer(db_exec("backup"), "", 1)
    server.answer(db_run("backup"), "", 1)
    state = u.load()
    state["current"] = entry("py-r1", OLD_COMMIT, OLD_DIGEST, schema=5)
    assert u.install(state, "blue", dict(RELEASE)) is False
    assert not [run for run in server.runs if "-c" in run[0] and updater.RESTORE_SCRIPT in run[0]]
    assert server.runs[-3:] == [(UP, False, 600), *HEALTH_POLL]
    assert last(state)["message"] == f"Rolled back from py-r2 (2222222) to py-r1 (1111111): {HEALTH_FAILED}{NO_BACKUP}"


@pytest.mark.parametrize(
    ("previous_schema", "database", "note"),
    [(5, 5, ""), (5, 6, NO_BACKUP), (None, 5, NO_BACKUP), (5, None, NO_BACKUP)],
)
def test_a_rollback_from_an_install_without_a_backup_puts_nothing_back(env, previous_schema, database, note):
    state = installed_state(env, previous_schema=previous_schema)
    state["current"]["backup"] = False
    env.server.schema = 6 if database is None else database
    if database is None:
        env.server.answer(db_exec(), "", 1)
        env.server.answer(db_run(), "", 1)
    env.u.rollback(state, "blue")
    assert env.server.restored == 0 and (STOP, False, 600) not in env.server.runs
    assert env.server.runs[-3:] == [(UP, False, 600), *HEALTH_POLL]
    assert last(state)["message"] == f"Rolled back from py-r2 (2222222) to py-r1 (1111111), as asked{note}"


def test_a_rollback_says_when_the_database_couldnt_be_put_back_or_it_isnt_healthy(env):
    state = installed_state(env)
    env.server.answer(RESTORE, "", 1, "x" * 100 + "y" * 200 + "\n")
    env.server.health[R1] = "unhealthy"
    env.u.rollback(state, "blue")
    assert state["last"]["message"] == (
        "Rolled back from py-r2 (2222222) to py-r1 (1111111), as asked"
        f". Couldn't put the database back: {'y' * 200}. It isn't healthy either: {HEALTH_FAILED}"
    )
    assert env.server.runs[-3:] == [(UP, False, 600), *HEALTH_POLL]


def test_a_rollback_without_a_restore_says_only_whether_it_is_healthy(env):
    state = installed_state(env, previous_schema=6)
    env.u.rollback(state, "blue")
    assert state["last"]["message"] == "Rolled back from py-r2 (2222222) to py-r1 (1111111), as asked"
    assert (STOP, False, 600) not in env.server.runs
    state = installed_state(env, previous_schema=6)
    env.server.health[R1] = "unhealthy"
    env.u.rollback(state, "blue")
    assert state["last"]["message"] == (
        f"Rolled back from py-r2 (2222222) to py-r1 (1111111), as asked. It isn't healthy either: {HEALTH_FAILED}"
    )


@pytest.mark.parametrize("missing", ["current", "previous"])
def test_a_rollback_needs_a_previous_install(env, missing):
    state = installed_state(env)
    env.u.save({**state, missing: None})
    assert env.u.run({"rollback"}) == 1
    assert env.u.load()["last"]["message"] == "Update failed: there's no previous install to roll back to"
    assert env.server.runs == []
