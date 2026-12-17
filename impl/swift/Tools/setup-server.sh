#!/bin/sh
# Prepare a runtime-only directory on Ubuntu 24.04.
set -eu
umask 077

# The systemd service runs this mode from a root-owned copy on start and reload.
if [ "${1-}" = --apply-egress ]; then
    # Docker can override the host resolvers. With systemd-resolved the host
    # file may contain only a loopback stub, so also read the upstream list.
    servers=
    if [ -r /etc/docker/daemon.json ]; then
        servers=$(jq -r '.dns[]?' /etc/docker/daemon.json)
    fi
    if [ -z "$servers" ]; then
        set -- /etc/resolv.conf
        if [ -r /run/systemd/resolve/resolv.conf ]; then
            set -- "$@" /run/systemd/resolve/resolv.conf
        fi
        servers=$(awk '$1 == "nameserver" { print $2 }' "$@")
    fi

    # Only literal addresses may enter nft syntax. Unmatched DNS requests
    # return to the usual host and private network restrictions.
    rules=$(printf '%s\n' "$servers" | awk '
        /^127\./ || $0 == "::1" || seen[$0]++ { next }
        /^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/ { print "add rule inet ciabot_swift dns ip daddr", $0, "accept" }
        /:/ && /^[0-9a-fA-F:]+$/ { print "add rule inet ciabot_swift dns ip6 daddr", $0, "accept" }
    ')
    exec /usr/sbin/nft -f - <<EOF
include "/etc/ciabot-swift-egress.nft"
$rules
EOF
fi

cd "$(dirname "$0")/.."

# Docker must not restore either container independently of the firewall or
# its namespace partner. Serialize recovery with image changes in update.sh.
if [ "${1-}" = --supervise ]; then
    exec 9<.
    startup=yes
    while :; do
        flock 9
        systemctl is-active --quiet ciabot-swift-egress.service
        # No current tag before the first deploy or after a failed first start.
        if docker image inspect ciabot-swift:current >/dev/null 2>&1; then
            services=$(docker compose config --services)
            running=$(docker compose ps --status running --services)
            if echo "$services" | grep -qx tailscale && ! echo "$running" | grep -qx tailscale; then
                # The old bot may still be running in the dead sidecar's namespace.
                docker compose stop ciabot
                docker compose up --no-build --detach --force-recreate
            elif [ "$startup" = yes ] || ! echo "$running" | grep -qx ciabot; then
                # On upgrade the previous stack may still have its old configuration.
                docker compose up --no-build --detach
            fi
        fi
        startup=no
        flock -u 9
        sleep 10
    done
fi

case "$PWD" in
    *[!a-zA-Z0-9_./-]*) echo "Use a deployment path with only letters, digits, _, ., / and -." >&2; exit 1 ;;
esac
if [ ! -f .env ]; then
    install -m 600 .env-example .env
    echo "Created $PWD/.env. Fill in DISCORD_TOKEN and run setup again."
    exit 0
fi
chmod 600 .env
if ! grep -Eq "^DISCORD_TOKEN=[[:space:]]*[\"']?[^[:space:]\"'#]" .env; then
    echo "Set DISCORD_TOKEN in $PWD/.env and run setup again." >&2
    exit 1
fi

as_root() {
    if [ "$(id -u)" = 0 ]; then
        "$@"
    else
        sudo "$@"
    fi
}

as_root apt-get update
as_root apt-get install -y ca-certificates curl jq nftables util-linux
if ! command -v docker >/dev/null; then
    as_root apt-get install -y docker.io docker-compose-v2
elif ! docker compose version >/dev/null 2>&1; then
    if dpkg -s docker-ce-cli >/dev/null 2>&1; then
        as_root apt-get install -y docker-compose-plugin
    else
        as_root apt-get install -y docker-compose-v2
    fi
fi
as_root systemctl enable --now docker
docker compose version
docker compose config --quiet
if docker compose config --services | grep -qx tailscale; then
    if [ ! -s tailscale.key ]; then
        echo "Save the Tailscale auth key in $PWD/tailscale.key and run setup again." >&2
        exit 1
    fi
    chmod 600 tailscale.key
fi

user=$(id -un)
if ! docker info >/dev/null 2>&1 && [ "$(id -u)" != 0 ] && ! id -nG | grep -qw docker; then
    as_root usermod -aG docker "$user"
    echo "Log in again for Docker group access."
else
    docker info >/dev/null
fi

# Disable the old restart policies on upgrade, including stopped containers.
containers=$(as_root docker compose ps --all --quiet --orphans=false)
for container in $containers; do
    as_root docker update --restart=no "$container" >/dev/null
done

# The rules only apply to packets arriving from the bot's Docker bridge.
as_root install -D -m 755 Tools/setup-server.sh /usr/local/lib/ciabot-swift/setup-server.sh
as_root install -m 644 Tools/egress.nft /etc/ciabot-swift-egress.nft
as_root install -m 644 Tools/ciabot-swift-egress.service /etc/systemd/system/
as_root tee /etc/systemd/system/ciabot-swift-compose.service >/dev/null <<EOF
[Unit]
Description=Supervise the CIABot Swift Compose project
BindsTo=ciabot-swift-egress.service docker.service
After=ciabot-swift-egress.service docker.service
PartOf=docker.service

[Service]
User=$(id -u)
WorkingDirectory=$PWD
ExecStart=/bin/sh Tools/setup-server.sh --supervise
ExecStopPost=/usr/bin/flock . /usr/bin/docker compose stop
TimeoutStopSec=240
Restart=always
RestartSec=10

[Install]
WantedBy=docker.service
EOF
as_root systemctl daemon-reload
as_root systemctl enable ciabot-swift-egress.service ciabot-swift-compose.service
if ! as_root systemctl reload-or-restart ciabot-swift-egress.service; then
    as_root systemctl stop ciabot-swift-compose.service
    as_root docker compose stop
    exit 1
fi
as_root systemctl restart ciabot-swift-compose.service

# Retire the source-build job installed by earlier versions of this setup script.
job=/etc/cron.d/ciabot-swift
if [ -f "$job" ] && grep -Fq '/Tools/update.sh >> ' "$job" && grep -Fq 'ciabot-swift-update.log' "$job"; then
    as_root rm "$job"
fi
echo "Ready to receive an image. Run Tools/deploy.sh local or cloud from your workstation."
