#!/bin/sh
# Limits where the bot's containers can connect: the public internet and the host's DNS
# servers, but not private networks, this machine's other services, or the cloud provider's
# metadata service (169.254.169.254), which can hand out instance details and credentials.
# If bad code ever reaches the bot, the worst it can do is misuse the Discord token.
#
# Applies to containers on Docker bridges named br-ciabot* (see docker-compose.yml).
# Run as root:  egress-rules.sh apply | remove | status
# deploy/setup-server.sh installs it as the ciabot-egress systemd service.
set -eu

CHAIN=CIABOT-EGRESS
BRIDGES=br-ciabot+
BLOCKED="10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 169.254.0.0/16 100.64.0.0/10 127.0.0.0/8 224.0.0.0/4"

nameservers() {
    # Docker forwards DNS to the host's upstream servers; with systemd-resolved, those are here.
    for f in /run/systemd/resolve/resolv.conf /etc/resolv.conf; do
        if [ -r "$f" ]; then
            awk '/^nameserver/ && $2 !~ /:/ && $2 !~ /^127\./ {print $2}' "$f"
        fi
    done | sort -u
}

remove() {
    while iptables -D DOCKER-USER -i "$BRIDGES" -j "$CHAIN" 2> /dev/null; do :; done
    iptables -F "$CHAIN" 2> /dev/null || true
    iptables -X "$CHAIN" 2> /dev/null || true
}

apply() {
    if ! iptables -n -L DOCKER-USER > /dev/null 2>&1; then
        echo "The DOCKER-USER chain doesn't exist yet. Is Docker running?" >&2
        exit 1
    fi
    iptables -N "$CHAIN" 2> /dev/null || iptables -F "$CHAIN"
    iptables -A "$CHAIN" -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
    for ns in $(nameservers); do
        iptables -A "$CHAIN" -d "$ns" -p udp --dport 53 -j RETURN
        iptables -A "$CHAIN" -d "$ns" -p tcp --dport 53 -j RETURN
    done
    for net in $BLOCKED; do
        iptables -A "$CHAIN" -d "$net" -j REJECT
    done
    iptables -C DOCKER-USER -i "$BRIDGES" -j "$CHAIN" 2> /dev/null ||
        iptables -I DOCKER-USER -i "$BRIDGES" -j "$CHAIN"
    echo "Egress rules applied (DNS allowed to: $(nameservers | tr '\n' ' '))"
}

case "${1:-}" in
    apply) apply ;;
    remove) remove ;;
    status) iptables -n -v -L "$CHAIN" ;;
    *)
        echo "usage: $0 apply|remove|status" >&2
        exit 2
        ;;
esac
