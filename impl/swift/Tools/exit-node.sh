#!/bin/sh
# One Docker health check, running only inside the Tailscale container.
set -eu
cd /run/ciabot
probe_uid=$(id -u nobody)

# Keep the probe on Tailscale during fallback. All other lookups in this
# namespace (including the bot's DNS requests) skip to Linux's main table.
direct_rule() {
    ip "$1" rule "$2" pref 100 not uidrange "$probe_uid-$probe_uid" goto 32766
}

select_route() {
    for family in -4 -6; do
        if [ "$family" = -6 ] && [ ! -e /proc/net/if_inet6 ]; then
            continue
        fi
        rule=$(ip "$family" rule show pref 100)
        if [ "$1" = direct ] && [ -z "$rule" ]; then
            direct_rule "$family" add
        elif [ "$1" = exit ] && [ -n "$rule" ]; then
            direct_rule "$family" del
        fi
    done
}

exit_works() {
    # Configure after login so an unavailable exit node cannot block containerboot.
    if [ ! -f configured ]; then
        timeout -k 1 2 tailscale status --json | grep -q '"BackendState": "Running"' || return 1
        timeout -k 1 3 tailscale set --exit-node="$CIABOT_EXIT_NODE" || return 1
        touch configured
    fi
    # A live peer can have a broken uplink. Numeric addresses also let recovery
    # work during a DNS outage. Never count a successful direct request as recovery.
    su -s /bin/sh nobody -c '
        if ip -4 route get 1.1.1.1 | grep -q "dev tailscale0 " &&
            timeout -k 1 3 wget -Y off -qO- https://1.1.1.1/cdn-cgi/trace | grep -q "^ip="; then
            exit 0
        fi
        ip -4 route get 8.8.8.8 | grep -q "dev tailscale0 " &&
            timeout -k 1 3 wget -Y off -qO- "https://8.8.8.8/resolve?name=example.com" | grep -q "\"Status\":0"
    '
}

mode=exit
streak=0
if [ -f state ]; then
    read -r mode streak < state
fi
if exit_works; then
    wanted=exit
    threshold=2
else
    wanted=direct
    threshold=3
fi

if [ "$mode" = "$wanted" ]; then
    streak=0
else
    streak=$((streak + 1))
    if [ "$streak" -ge "$threshold" ]; then
        mode=$wanted
        streak=0
    fi
fi

select_route "$mode"
printf '%s %s\n' "$mode" "$streak" > state.new
mv state.new state
echo "route=$mode alternate_checks=$streak"
if [ "$mode" = direct ]; then
    ip -4 route get 1.1.1.1 | grep -q 'dev eth0 '
else
    [ "$wanted" = exit ]
fi
