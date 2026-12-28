"""deploy/exit-node.sh: when the machine goes out through the Tailscale exit node and when directly.
ip, tailscale, curl, sleep and date are stand-ins that keep their state in files, so the network
and the clock are whatever a test says."""

from __future__ import annotations

import os
import shutil
import subprocess
from pathlib import Path

import pytest

SCRIPT = Path(__file__).parent.parent / "deploy" / "exit-node.sh"

pytestmark = pytest.mark.skipif(shutil.which("sh") is None or os.name != "posix", reason="needs a POSIX shell")

STUBS = {
    # The machine: 10.0.0.5/24 on ens3. Tailscale's table holds a default route while the exit node
    # is on. Rules are kept one to a line.
    "ip": r"""#!/bin/sh
s=$STATE
case "$*" in
    "-4 route show table main default") echo "default via 10.0.0.1 dev ens3 proto dhcp src 10.0.0.5 metric 100" ;;
    "-4 -o addr show dev ens3 scope global")
        echo "2: ens3    inet 10.0.0.5/24 metric 100 brd 10.0.0.255 scope global dynamic ens3" ;;
    "-4 route show table main dev ens3 scope link proto kernel")
        echo "10.0.0.0/24 proto kernel scope link src 10.0.0.5" ;;
    "-4 route show table 52") [ -f "$s/exit" ] && echo "default dev tailscale0" ; true ;;
    "-4 rule add priority 5200 "*) shift 5; echo "$*" >> "$s/rules" ;;
    "-4 rule del priority 5200")
        [ -s "$s/rules" ] || exit 2
        sed -i 1d "$s/rules" ;;
    "-4 rule show priority 5200") cat "$s/rules" 2> /dev/null ;;
    *) echo "ip $*: unexpected" >&2; exit 9 ;;
esac
""",
    "tailscale": r"""#!/bin/sh
s=$STATE
echo "tailscale $*" >> "$s/calls"
case "$1" in
    set)
        case "$2" in
            --exit-node=) rm -f "$s/exit" ;;
            --exit-node=*) [ -f "$s/refuse" ] && exit 1; echo "${2#--exit-node=}" > "$s/exit" ;;
        esac ;;
    ping) [ -f "$s/pi_up" ] ;;
    status) true ;;
    *) exit 9 ;;
esac
""",
    # Through the exit node, the internet answers while the Pi's connection works (from the time in
    # pi_net_at, if that's there); directly, while the machine's own does.
    "curl": r"""#!/bin/sh
s=$STATE
echo "curl $*" >> "$s/calls"
pi_net() {
    [ -f "$s/pi_net" ] || { [ -f "$s/pi_net_at" ] && [ "$(cat "$s/clock")" -ge "$(cat "$s/pi_net_at")" ]; }
}
case "$*" in
    *--interface\ 10.0.0.5*) [ -f "$s/direct_up" ] ;;
    *) if [ -f "$s/exit" ]; then pi_net; else [ -f "$s/direct_up" ]; fi ;;
esac
""",
    "sleep": r"""#!/bin/sh
now=$(cat "$STATE/clock")
echo $((now + $1)) > "$STATE/clock"
""",
    "date": r"""#!/bin/sh
cat "$STATE/clock"
""",
}


class Machine:
    def __init__(self, tmp_path: Path):
        self.state = tmp_path / "state"
        self.state.mkdir()
        bin_ = tmp_path / "bin"
        bin_.mkdir()
        for name, body in STUBS.items():
            (bin_ / name).write_text(body)
            (bin_ / name).chmod(0o755)
        (self.state / "clock").write_text("1000\n")
        self.env = {
            "PATH": f"{bin_}:/usr/bin:/bin",
            "STATE": str(self.state),
            "EXIT_NODE": "100.64.0.7",
            "CIABOT_EXIT_INTERVAL": "20",
        }

    def set(self, **flags: bool) -> None:
        for name, on in flags.items():
            path = self.state / name
            if on:
                path.write_text("")
            else:
                path.unlink(missing_ok=True)

    def run(self, *args: str, rounds: int = 1) -> str:
        env = {**self.env, "CIABOT_EXIT_ROUNDS": str(rounds)}
        done = subprocess.run(["sh", str(SCRIPT), *args], env=env, capture_output=True, text=True, timeout=30)
        assert done.returncode == 0, done.stderr
        return done.stdout

    @property
    def exit_node(self) -> str | None:
        path = self.state / "exit"
        return path.read_text().strip() if path.exists() else None

    @property
    def rules(self) -> list[str]:
        path = self.state / "rules"
        return path.read_text().splitlines() if path.exists() else []

    @property
    def calls(self) -> list[str]:
        path = self.state / "calls"
        return path.read_text().splitlines() if path.exists() else []


@pytest.fixture
def machine(tmp_path):
    return Machine(tmp_path)


RULES = ["from 10.0.0.5 lookup main", "to 169.254.0.0/16 lookup main", "to 10.0.0.0/24 lookup main"]


def test_goes_out_through_the_exit_node_when_it_works(machine):
    machine.set(pi_up=True, pi_net=True, direct_up=True)
    out = machine.run("watch")
    assert machine.exit_node == "100.64.0.7"
    assert "tailscale set --exit-node=100.64.0.7 --exit-node-allow-lan-access=true" in machine.calls
    # SSH replies, Oracle's link-local services and the subnet never go through it.
    assert machine.rules == RULES
    assert "Going out through the exit node 100.64.0.7" in out


def test_rules_are_set_once_however_often_it_starts(machine):
    machine.set(direct_up=True)
    machine.run("watch")
    machine.run("watch")
    assert machine.rules == RULES


def test_falls_back_after_three_failed_checks(machine):
    machine.set(pi_up=True, pi_net=True, direct_up=True)
    machine.run("watch")
    machine.set(pi_up=False, pi_net=False)
    out = machine.run("watch", rounds=2)
    assert machine.exit_node == "100.64.0.7"  # two failures: not yet
    out = machine.run("watch", rounds=3)
    assert machine.exit_node is None
    assert "isn't getting traffic out: going out directly" in out
    assert machine.rules == RULES  # still there: they do no harm without an exit node


def test_stays_on_the_exit_node_when_nothing_works(machine):
    # The machine's own network is down too: switching wouldn't help.
    machine.set(pi_up=True, pi_net=True)
    machine.run("watch")
    machine.set(pi_net=False)
    out = machine.run("watch", rounds=6)
    assert machine.exit_node == "100.64.0.7"
    assert out.count("No internet through the exit node or directly") == 1


def test_waits_for_the_exit_node_to_answer(machine):
    machine.set(direct_up=True)
    machine.run("watch", rounds=5)
    assert machine.exit_node is None
    assert not any(c.startswith("tailscale set") for c in machine.calls)


def test_comes_back_once_the_exit_node_works_again(machine):
    machine.set(pi_up=True, pi_net=True, direct_up=True)
    machine.run("watch")
    # The Pi's connection drops at 1000 s and comes back at 1200 s.
    machine.set(pi_net=False)
    (machine.state / "pi_net_at").write_text("1200\n")
    out = machine.run("watch", rounds=30)
    lines = out.splitlines()
    assert "The exit node 100.64.0.7 isn't getting traffic out: going out directly" in lines
    # Tried again a minute later, then two minutes after that: back on the third try.
    assert sum("answers but isn't getting traffic out" in line for line in lines) == 2
    assert lines[-1] == "Going out through the exit node 100.64.0.7"
    assert machine.exit_node == "100.64.0.7"


def test_backs_off_while_the_exit_node_answers_but_gets_nothing_out(machine):
    # The Pi is on the tailnet but its home connection can't reach the internet.
    machine.set(pi_up=True, direct_up=True)
    out = machine.run("watch", rounds=20)  # 20 checks 20 s apart, plus the time each try takes
    assert machine.exit_node is None
    tries = [c for c in machine.calls if c.startswith("tailscale set --exit-node=100")]
    # Tried at once, then after 60 s, then after 120 s: the waits double.
    assert len(tries) == 3
    assert "trying again in 60 s" in out and "trying again in 120 s" in out and "trying again in 240 s" in out


def test_exit_node_refused(machine):
    # Tailscale won't use it (not approved as an exit node, say): direct, and tried again later.
    machine.set(pi_up=True, pi_net=True, direct_up=True, refuse=True)
    out = machine.run("watch", rounds=2)
    assert machine.exit_node is None
    assert "going out directly, trying again in 60 s" in out


def test_off_goes_back_to_direct(machine):
    machine.set(pi_up=True, pi_net=True, direct_up=True)
    machine.run("watch")
    out = machine.run("off")
    assert machine.exit_node is None and machine.rules == []
    assert out.strip() == "Going out directly"


def test_watch_needs_an_exit_node(machine):
    env = {k: v for k, v in machine.env.items() if k != "EXIT_NODE"}
    env["CIABOT_EXIT_NODE_CONF"] = str(machine.state / "missing")
    done = subprocess.run(["sh", str(SCRIPT), "watch"], env=env, capture_output=True, text=True, timeout=30)
    assert done.returncode == 1 and "No exit node" in done.stderr


def test_reads_the_exit_node_from_its_settings(machine):
    conf = machine.state / "conf"
    conf.write_text("EXIT_NODE=raspberrypi\n")
    machine.env.pop("EXIT_NODE")
    machine.env["CIABOT_EXIT_NODE_CONF"] = str(conf)
    machine.set(pi_up=True, pi_net=True, direct_up=True)
    machine.run("watch")
    assert machine.exit_node == "raspberrypi"


def test_shellcheck():
    shellcheck = shutil.which("shellcheck")
    if shellcheck is None:
        pytest.skip("shellcheck isn't installed")
    done = subprocess.run([shellcheck, str(SCRIPT)], capture_output=True, text=True)
    assert done.returncode == 0, done.stdout


def test_the_check_is_that_discord_answers(machine):
    # A home connection can reach some sites and not Discord: Discord is what the bot needs.
    machine.set(pi_up=True, pi_net=True, direct_up=True)
    machine.run("watch")
    checks = [c for c in machine.calls if c.startswith("curl ")]
    assert checks and all(c.endswith(" https://discord.com/api/v10/gateway") for c in checks)
    machine.env["CIABOT_EXIT_CHECK_URL"] = "https://check.example/up"
    machine.run("watch")
    assert machine.calls[-1].startswith("curl ") and machine.calls[-1].endswith(" https://check.example/up")
