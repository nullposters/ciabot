#!/bin/sh
# One Docker health check, running only inside the Tailscale container.
set -eu
cd /run/ciabot
probe_uid=$(id -u nobody)

# Check the original destinations in the shared namespace. The host bridge
# only sees encrypted packets to a public relay or the exit node's endpoint.
install_bot_filter() {
    firewall=$1
    shift
    if "$firewall" -w 2 -C OUTPUT -m owner --uid-owner 10001 -j ciabot-egress 2>/dev/null; then
        return
    fi
    {
        echo '*filter'
        echo ':ciabot-egress - [0:0]'
        if [ "$firewall" = iptables-nft ]; then
            # Docker DNATs its DNS listener to a high port before this hook.
            for proto in udp tcp; do
                echo "-A ciabot-egress -p $proto -m conntrack --ctorigdst 127.0.0.11 --ctorigdstport 53 -j RETURN"
            done
        fi
        echo '-A ciabot-egress -m addrtype --dst-type LOCAL -j REJECT'
        for subnet in "$@"; do
            echo "-A ciabot-egress -d $subnet -j REJECT"
        done
        echo '-I OUTPUT 1 -m owner --uid-owner 10001 -j ciabot-egress'
        echo COMMIT
    } | "$firewall-restore" -w 2 --noflush
}

install_bot_filter iptables-nft 0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 \
    169.254.0.0/16 172.16.0.0/12 192.168.0.0/16 224.0.0.0/4 240.0.0.0/4
if [ -e /proc/net/if_inet6 ]; then
    install_bot_filter ip6tables-nft ::/128 ::1/128 fc00::/7 fe80::/10 ff00::/8
fi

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
    # Test the bot's upstream resolvers directly. During fallback Docker's
    # embedded resolver and the bot use eth0, but this UID still uses the exit.
    # The probe shell expands its own positional and environment variables.
    # shellcheck disable=SC2016
    timeout -k 1 10 su -s /bin/sh nobody -c '
        resolves_discord() {
            ip -4 route get "$1" | grep -q "dev tailscale0 " &&
                timeout -k 1 2 nslookup -type=a discord.com. "$1" |
                grep -Eq "^Address:[[:space:]]+([0-9]+[.]){3}[0-9]+$"
        }
        resolves_discord "$CIABOT_DNS_PRIMARY" || resolves_discord "$CIABOT_DNS_SECONDARY" || exit 1
        if ip -4 route get 1.1.1.1 | grep -q "dev tailscale0 " &&
            timeout -k 1 3 wget -Y off -qO- https://1.1.1.1/cdn-cgi/trace | grep -q "^ip="; then
            exit 0
        fi
        ip -4 route get 8.8.8.8 | grep -q "dev tailscale0 " &&
            timeout -k 1 3 wget -Y off -qO- "https://8.8.8.8/resolve?name=example.com" | grep -q "\"Status\":0"
    '
}

mode='exit'
streak=0
if [ -f state ]; then
    read -r mode streak < state
fi
if exit_works; then
    wanted='exit'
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
