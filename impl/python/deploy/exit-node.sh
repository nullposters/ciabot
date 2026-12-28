#!/bin/sh
# Sends this machine's internet traffic out through a Tailscale exit node, such as a Raspberry Pi
# at home, so sites that turn away datacenter addresses (TikTok, Facebook, Instagram at times) see
# a home one. While the exit node can't get traffic out (the Pi or the home connection is down),
# the machine goes out directly, as it does without this; once the exit node is back, traffic goes
# through it again. The bot only notices a switch as a Discord reconnect.
#
# What always goes out directly, exit node or not, so nothing on the machine itself breaks:
# - replies from the machine's own address: SSH to its public address keeps working;
# - its own subnet and link-local addresses: Oracle's DNS, NTP and metadata (169.254.x).
#
# Needs Tailscale on this machine, logged in (tailscale up --accept-dns=false), and an approved
# exit node in the same tailnet. Run as root:
#
#   exit-node.sh install <exit node>   installs this as the ciabot-exit-node service and turns it
#                                      on; it turns itself off after 2 minutes unless you confirm
#                                      from a session that still works
#   exit-node.sh uninstall             turns it off and removes the service
#   exit-node.sh status                where traffic goes now
#
# The service runs "exit-node.sh watch"; stopping it ("off") goes back to going out directly.
# IPv4 only: Oracle's networks are IPv4 unless you add IPv6 to them.
set -eu

NAME=ciabot-exit-node
CONF=${CIABOT_EXIT_NODE_CONF:-/etc/default/$NAME}
SBIN=/usr/local/sbin/$NAME
UNIT=/etc/systemd/system/$NAME.service
# Ahead of Tailscale's own rules (5210 to 5270), which send everything else to the exit node.
PRIORITY=5200
# Tailscale's routing table: it holds a default route while an exit node is in use.
TABLE=52
# What has to work through the exit node: the bot's own Discord, not just any site. A home
# connection can reach some of the internet and not Discord, and the bot can't do without it. This
# page answers without a token, quickly, with little to download.
CHECK_URL=${CIABOT_EXIT_CHECK_URL:-https://discord.com/api/v10/gateway}
# Seconds between checks. Failing checks in a row before going out directly (about a minute).
INTERVAL=${CIABOT_EXIT_INTERVAL:-20}
FAILS=3
# Seconds to wait before trying the exit node again after it didn't work, doubling to at most 30
# minutes while it keeps not working.
FIRST_WAIT=60
MOST_WAIT=1800
# For tests: the number of checks "watch" makes before it returns; 0 is forever.
ROUNDS=${CIABOT_EXIT_ROUNDS:-0}

log() { echo "$*"; }
fail() {
    echo "$*" >&2
    exit 1
}

# The interface, address and subnet of the main table's default route: how the machine goes out
# directly. Prints nothing when there's no such route (the network isn't up yet).
direct() {
    dev=$(ip -4 route show table main default | awk '{ for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit } }')
    [ -n "$dev" ] || return 0
    addr=$(ip -4 -o addr show dev "$dev" scope global | awk '{ split($4, a, "/"); print a[1]; exit }')
    subnet=$(ip -4 route show table main dev "$dev" scope link proto kernel | awk '{ print $1; exit }')
    [ -n "$addr" ] && echo "$dev $addr $subnet"
}

rules_off() {
    while ip -4 rule del priority "$PRIORITY" 2> /dev/null; do :; done
}

# addr: the machine's own address. subnet: its network, if known.
rules_on() {
    rules_off
    ip -4 rule add priority "$PRIORITY" from "$1" lookup main
    ip -4 rule add priority "$PRIORITY" to 169.254.0.0/16 lookup main
    if [ -n "${2:-}" ]; then
        ip -4 rule add priority "$PRIORITY" to "$2" lookup main
    fi
}

using_exit_node() {
    ip -4 route show table "$TABLE" 2> /dev/null | grep -q '^default'
}

# Whether the internet answers: through the exit node while one is in use, or, given the machine's
# own address, directly (the rule for its address sends that past the exit node).
online() {
    if [ -n "${1:-}" ]; then
        curl -fsS -o /dev/null --max-time 8 --interface "$1" "$CHECK_URL" 2> /dev/null
    else
        curl -fsS -o /dev/null --max-time 8 "$CHECK_URL" 2> /dev/null
    fi
}

exit_node_answers() {
    tailscale ping -c 1 --timeout 5s --until-direct=false "$EXIT_NODE" > /dev/null 2>&1
}

exit_node_on() {
    tailscale set --exit-node="$EXIT_NODE" --exit-node-allow-lan-access=true
}

exit_node_off() {
    tailscale set --exit-node= || true
}

load_conf() {
    if [ -z "${EXIT_NODE:-}" ] && [ -r "$CONF" ]; then
        # shellcheck disable=SC1090
        . "$CONF"
    fi
    [ -n "${EXIT_NODE:-}" ] || fail "No exit node: run '$0 install <exit node>' first."
}

watch() {
    load_conf
    while :; do
        lan=$(direct)
        [ -n "$lan" ] && break
        log "No default route yet; waiting for the network"
        sleep "$INTERVAL"
    done
    # shellcheck disable=SC2086
    set -- $lan
    addr=$2 subnet=${3:-}
    rules_on "$addr" "$subnet"
    log "Replies from $addr, link-local addresses${subnet:+ and $subnet} go out directly"

    fails=0 wait=$FIRST_WAIT retry_at=0 round=0
    while :; do
        now=$(date +%s)
        if using_exit_node; then
            if online; then
                fails=0
            else
                fails=$((fails + 1))
                if [ "$fails" -ge "$FAILS" ]; then
                    if online "$addr"; then
                        exit_node_off
                        log "The exit node $EXIT_NODE isn't getting traffic out: going out directly"
                        fails=0 wait=$FIRST_WAIT retry_at=$((now + FIRST_WAIT))
                    elif [ "$fails" -eq "$FAILS" ]; then
                        log "No internet through the exit node or directly: staying on the exit node"
                    fi
                fi
            fi
        elif [ "$now" -ge "$retry_at" ] && exit_node_answers; then
            if exit_node_on && sleep 3 && { online || { sleep 5 && online; }; }; then
                log "Going out through the exit node $EXIT_NODE"
                fails=0 wait=$FIRST_WAIT
            else
                exit_node_off
                log "The exit node $EXIT_NODE answers but isn't getting traffic out: going out directly, trying again in $wait s"
                retry_at=$((now + wait))
                wait=$((wait * 2))
                [ "$wait" -le "$MOST_WAIT" ] || wait=$MOST_WAIT
            fi
        fi
        round=$((round + 1))
        [ "$ROUNDS" -eq 0 ] || [ "$round" -lt "$ROUNDS" ] || return 0
        sleep "$INTERVAL"
    done
}

off() {
    exit_node_off
    rules_off
    log "Going out directly"
}

status() {
    if systemctl is-active --quiet "$NAME.service" 2> /dev/null; then
        echo "Service: running"
    else
        echo "Service: not running"
    fi
    if using_exit_node; then
        echo "Traffic: through the exit node"
    else
        echo "Traffic: direct"
    fi
    echo "Rules:"
    ip -4 rule show priority "$PRIORITY" | sed 's/^/  /'
    # What a site sees: Cloudflare's trace page echoes the address it was asked from.
    seen=$(curl -fsS --max-time 8 https://www.cloudflare.com/cdn-cgi/trace 2> /dev/null | sed -n 's/^ip=//p') || true
    echo "Sites see: ${seen:-(no answer)}"
}

install_service() {
    [ $# -eq 1 ] && [ -n "$1" ] || fail "usage: $0 install <exit node>"
    EXIT_NODE=$1
    [ "$(id -u)" -eq 0 ] || fail "Run this as root (sudo)."
    command -v tailscale > /dev/null || fail "Tailscale isn't installed: curl -fsSL https://tailscale.com/install.sh | sh"
    tailscale status > /dev/null 2>&1 || fail "Tailscale isn't up: sudo tailscale up --accept-dns=false"
    case $EXIT_NODE in *[!A-Za-z0-9.:_-]*) fail "That doesn't look like a Tailscale name or address: $EXIT_NODE" ;; esac
    exit_node_answers || fail "$EXIT_NODE doesn't answer tailscale ping."
    [ -n "$(direct)" ] || fail "This machine has no default route of its own."

    echo "EXIT_NODE=$EXIT_NODE" > "$CONF"
    if [ "$(readlink -f "$0")" != "$SBIN" ]; then
        install -m 0755 "$0" "$SBIN"
    fi
    cat > "$UNIT" << UNIT
[Unit]
Description=Send this machine's traffic through a Tailscale exit node while it works
After=network-online.target tailscaled.service
Wants=network-online.target
Requires=tailscaled.service

[Service]
ExecStart=$SBIN watch
ExecStopPost=$SBIN off
Restart=on-failure
RestartSec=10

[Install]
WantedBy=multi-user.target
UNIT
    systemctl daemon-reload
    # The way back if switching cuts this session off: in 2 minutes, the service is turned off for
    # good (until the next install) unless it's confirmed below.
    systemctl stop "$NAME-revert.timer" 2> /dev/null || true
    systemd-run --quiet --unit="$NAME-revert" --on-active=120 \
        /bin/systemctl disable --now "$NAME.service"
    systemctl enable --now "$NAME.service"

    echo "Switching to $EXIT_NODE..."
    i=0
    while ! using_exit_node && [ "$i" -lt 30 ]; do
        sleep 1
        i=$((i + 1))
    done
    status
    if ! using_exit_node; then
        systemctl stop "$NAME-revert.timer" 2> /dev/null || true
        echo "It didn't switch: see journalctl -u $NAME. It will keep trying, and go out directly meanwhile."
        return 0
    fi
    echo
    echo "If you can read this, this session still works. Press Enter to keep it."
    echo "(Without that, it goes back to going out directly in 2 minutes.)"
    read -r _
    systemctl stop "$NAME-revert.timer"
    echo "Kept. 'sudo $SBIN status' shows where traffic goes."
}

uninstall_service() {
    systemctl disable --now "$NAME.service" 2> /dev/null || true
    rm -f "$UNIT" "$CONF" "$SBIN"
    systemctl daemon-reload
    exit_node_off
    rules_off
    echo "Removed. Traffic goes out directly."
}

case "${1:-}" in
    watch) watch ;;
    off) off ;;
    status) status ;;
    install)
        shift
        install_service "$@"
        ;;
    uninstall) uninstall_service ;;
    *)
        echo "usage: $0 install <exit node> | uninstall | status | watch | off" >&2
        exit 2
        ;;
esac
