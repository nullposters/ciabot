"""deploy/signatures.sh and deploy/update.sh on real repositories, with test keys standing in for
GitHub's and docker stubbed out."""

import os
import shutil
import subprocess
import tempfile
from pathlib import Path

import pytest

pytestmark = pytest.mark.skipif(
    shutil.which("git") is None or shutil.which("gpg") is None or shutil.which("gpgconf") is None,
    reason="needs git and gpg",
)

DEPLOY = Path(__file__).parent.parent / "deploy"
SCRIPTS = ("signatures.sh", "update.sh", "build-info.sh")
GIT_ENV = {
    "GIT_AUTHOR_NAME": "a",
    "GIT_AUTHOR_EMAIL": "a@example.com",
    "GIT_COMMITTER_NAME": "a",
    "GIT_COMMITTER_EMAIL": "a@example.com",
    "GIT_CONFIG_NOSYSTEM": "1",
}


class Keys:
    """Signing keys in a short GNUPGHOME (gpg-agent's socket path has a length limit)."""

    def __init__(self):
        self.home = tempfile.mkdtemp(prefix="g", dir="/tmp")
        self.env = {"PATH": os.environ["PATH"], "GNUPGHOME": self.home}

    def make(self, name: str) -> str:
        subprocess.run(
            ["gpg", "--batch", "--pinentry-mode", "loopback", "--passphrase", "", "--quick-gen-key", name]
            + ["ed25519", "sign", "never"],
            check=True,
            capture_output=True,
            env=self.env,
        )
        listing = subprocess.run(
            ["gpg", "--batch", "--with-colons", "--list-keys", name],
            check=True,
            capture_output=True,
            text=True,
            env=self.env,
        ).stdout
        return next(line.split(":")[9] for line in listing.splitlines() if line.startswith("fpr:"))

    def export(self, path: Path, *fingerprints: str) -> None:
        with path.open("wb") as f:
            subprocess.run(["gpg", "--batch", "--export", *fingerprints], check=True, stdout=f, env=self.env)

    def close(self):
        subprocess.run(["gpgconf", "--kill", "all"], env=self.env, capture_output=True)
        shutil.rmtree(self.home, ignore_errors=True)


@pytest.fixture(scope="module")
def keys():
    k = Keys()
    k.github = k.make("GitHub <noreply@github.com>")
    k.other = k.make("Someone Else <other@example.com>")
    yield k
    k.close()


class Setup:
    def __init__(self, tmp: Path, keys: Keys):
        self.tmp, self.keys = tmp, keys
        self.home = tmp / "home"
        self.home.mkdir()
        # Where the server keeps GitHub's key: short, like ~/.config/ciabot/github-gnupg on a server,
        # because gpg talks to its agent through a socket in it and pytest's paths are too long.
        self.signing_dir = Path(tempfile.mkdtemp(prefix="s", dir="/tmp"))
        self.signing_home = self.signing_dir / "gnupg"
        self.key_file = tmp / "web-flow.gpg"
        keys.export(self.key_file, keys.github, keys.other)
        bin_dir = tmp / "bin"
        bin_dir.mkdir()
        self.docker_log = tmp / "docker.log"
        stub = bin_dir / "docker"
        stub.write_text(f'#!/bin/sh\necho "$*" >> {self.docker_log}\n')
        stub.chmod(0o755)
        self.env = {
            **GIT_ENV,
            "PATH": f"{bin_dir}:{os.environ['PATH']}",
            "HOME": str(self.home),
            "CIABOT_SIGNING_KEY": keys.github,
            "CIABOT_SIGNING_KEY_URL": self.key_file.as_uri(),
            "CIABOT_SIGNING_HOME": str(self.signing_home),
        }
        # "GitHub": where commits are made, signed or not, then pushed to origin.
        self.origin = tmp / "origin.git"
        self.git(tmp, "init", "-q", "--bare", "-b", "main", str(self.origin))
        self.upstream = tmp / "github"
        self.git(tmp, "clone", "-q", str(self.origin), str(self.upstream))
        deploy = self.upstream / "impl" / "python" / "deploy"
        deploy.mkdir(parents=True)
        (self.upstream / "impl" / "python" / "ciabot").mkdir()
        (self.upstream / "impl" / "python" / "ciabot" / "code.py").write_text("0")
        for name in SCRIPTS:
            shutil.copy(DEPLOY / name, deploy / name)
        self.commit("Initial", key=keys.github)
        self.git(self.upstream, "push", "-q", "origin", "main")
        # The server's checkout.
        self.server = tmp / "server"
        self.git(tmp, "clone", "-q", str(self.origin), str(self.server))
        self.py = self.server / "impl" / "python"

    def git(self, cwd: Path, *args: str, key: str | None = None) -> str:
        env = {**self.env, "GNUPGHOME": self.keys.home}
        sign = ["-c", f"user.signingkey={key}", "-c", "commit.gpgsign=true"] if key else ["-c", "commit.gpgsign=false"]
        out = subprocess.run(["git", *sign, *args], cwd=cwd, check=True, capture_output=True, text=True, env=env)
        return out.stdout.strip()

    def commit(self, message: str, key: str | None, path: str = "impl/python/ciabot/code.py") -> str:
        """A commit on main, as GitHub (signed) or pushed from elsewhere (key None)."""
        file = self.upstream / path
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text(message)
        self.git(self.upstream, "add", "-A")
        self.git(self.upstream, "commit", "-q", "-m", message, key=key)
        return self.git(self.upstream, "rev-parse", "HEAD")

    def merge(self, number: int, title: str, key: str | None) -> str:
        """A pull request merged with a merge commit."""
        self.git(self.upstream, "checkout", "-q", "-b", f"pr{number}")
        self.commit(f"work for {number}", key=None)
        self.git(self.upstream, "checkout", "-q", "main")
        merge = ["merge", "-q", "--no-ff", f"pr{number}", "-m", f"Merge pull request #{number} from me/pr{number}"]
        self.git(self.upstream, *merge, "-m", title, key=key)
        return self.git(self.upstream, "rev-parse", "HEAD")

    def push(self):
        self.git(self.upstream, "push", "-q", "origin", "main")

    def run(self, script: str, *args: str) -> subprocess.CompletedProcess:
        return subprocess.run([str(self.py / "deploy" / script), *args], capture_output=True, text=True, env=self.env)

    def head(self) -> str:
        return self.git(self.server, "rev-parse", "HEAD")

    def docker_calls(self) -> list[str]:
        return self.docker_log.read_text().splitlines() if self.docker_log.exists() else []


@pytest.fixture
def setup(tmp_path, keys):
    s = Setup(tmp_path, keys)
    yield s
    subprocess.run(["gpgconf", "--kill", "all"], env={**s.env, "GNUPGHOME": str(s.signing_home)}, capture_output=True)
    shutil.rmtree(s.signing_dir, ignore_errors=True)


def test_install_keeps_only_the_pinned_key(setup, keys):
    assert setup.run("signatures.sh", "installed").returncode == 1
    result = setup.run("signatures.sh", "install")
    assert result.returncode == 0, result.stderr
    home = setup.signing_home
    assert oct(home.stat().st_mode & 0o777) == "0o700"
    assert setup.run("signatures.sh", "installed").returncode == 0
    env = {**setup.env, "GNUPGHOME": str(home)}
    gpg = ["gpg", "--batch", "--with-colons", "--list-keys"]
    listing = subprocess.run(gpg, capture_output=True, text=True, env=env).stdout
    assert keys.github in listing and keys.other not in listing
    assert "Updates are checked" in setup.run("signatures.sh", "status").stdout
    assert setup.run("signatures.sh", "fingerprint").stdout.strip() == keys.github


def test_install_refuses_a_file_without_the_pinned_key(setup, keys):
    setup.keys.export(setup.key_file, keys.other)
    result = setup.run("signatures.sh", "install")
    assert result.returncode == 1
    assert "doesn't hold the pinned key" in result.stderr and keys.other in result.stderr
    assert setup.run("signatures.sh", "installed").returncode == 1
    assert "aren't checked" in setup.run("signatures.sh", "status").stdout


def test_update_deploys_signed_merges(setup, keys):
    assert setup.run("signatures.sh", "install").returncode == 0
    merge = setup.merge(5, "A signed change", key=keys.github)
    setup.push()
    result = setup.run("update.sh")
    assert result.returncode == 0, result.stdout + result.stderr
    assert setup.head() == merge
    assert setup.docker_calls()[0] == "compose up --detach --build --remove-orphans"
    info = (setup.py / "ciabot" / "build-info.txt").read_text().splitlines()
    assert info[:2] == ["ciabot-build 1", f"signed {keys.github}"]
    assert info[2].startswith(f"{merge}\tMerge pull request #5")
    assert "signed by GitHub" in setup.run("signatures.sh", "status").stdout


@pytest.mark.parametrize("signer", ["none", "other"])
def test_update_refuses_a_commit_github_didnt_sign(setup, keys, signer):
    assert setup.run("signatures.sh", "install").returncode == 0
    before = setup.head()
    bad = setup.commit("pushed straight to main", key=None if signer == "none" else keys.other)
    setup.merge(6, "A signed merge on top", key=keys.github)
    setup.push()
    first = setup.run("update.sh")
    assert first.returncode == 1
    assert f"commit {bad[:7]} on the branch isn't signed by GitHub" in first.stdout
    assert setup.head() == before and setup.docker_calls() == []
    # Said once, not every 10 minutes.
    again = setup.run("update.sh")
    assert again.returncode == 1 and again.stdout == ""
    assert setup.head() == before


def test_update_without_the_key_deploys_unchecked(setup, keys):
    merge = setup.commit("not signed", key=None)
    setup.push()
    result = setup.run("update.sh")
    assert result.returncode == 0, result.stdout + result.stderr
    assert setup.head() == merge and len(setup.docker_calls()) == 2
    info = (setup.py / "ciabot" / "build-info.txt").read_text().splitlines()
    assert info[1].startswith(merge)


def test_update_skips_rebuilds_outside_impl_python(setup, keys):
    assert setup.run("signatures.sh", "install").returncode == 0
    commit = setup.commit("Go only", key=keys.github, path="impl/go/main.go")
    setup.push()
    assert setup.run("update.sh").returncode == 0
    assert setup.head() == commit and setup.docker_calls() == []
    # Nothing new: nothing happens.
    assert setup.run("update.sh").returncode == 0


def test_build_info_marks_an_unsigned_build(setup, keys):
    assert setup.run("signatures.sh", "install").returncode == 0
    setup.git(setup.server, "commit", "-q", "--allow-empty", "-m", "local")
    (setup.py / "ciabot" / "code.py").write_text("local change")
    setup.git(setup.server, "commit", "-q", "-am", "local, unsigned")
    assert setup.run("build-info.sh").returncode == 0
    assert (setup.py / "ciabot" / "build-info.txt").read_text().splitlines()[1] == "unsigned"


@pytest.mark.parametrize("pinned", ["GitHub", "B5690EEEBB952194", "968479a1aff927e37d1a566bb5690eeebb952194"])
def test_the_pinned_key_must_be_a_full_fingerprint(setup, pinned):
    # gpg would take anything else as a search, matching any key whose name holds it.
    setup.env["CIABOT_SIGNING_KEY"] = pinned
    result = setup.run("signatures.sh", "install")
    assert result.returncode == 2 and "must be a fingerprint" in result.stderr
    assert not setup.signing_home.exists()


def test_the_pinned_key_is_githubs():
    # GitHub's key since January 2024: its id, B5690EEEBB952194, is what signs the merges on main.
    text = (DEPLOY / "signatures.sh").read_text()
    assert "FINGERPRINT=${CIABOT_SIGNING_KEY:-968479A1AFF927E37D1A566BB5690EEEBB952194}" in text
