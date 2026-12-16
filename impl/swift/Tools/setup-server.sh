#!/bin/sh
# Prepare a runtime-only directory on Ubuntu 24.04.
set -eu
cd "$(dirname "$0")/.."
umask 077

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
as_root apt-get install -y ca-certificates curl nftables util-linux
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

# The rules only apply to packets arriving from the bot's Docker bridge.
as_root install -m 644 Tools/egress.nft /etc/ciabot-swift-egress.nft
as_root install -m 644 Tools/ciabot-swift-egress.service /etc/systemd/system/
as_root systemctl daemon-reload
as_root systemctl enable ciabot-swift-egress.service
as_root systemctl reload-or-restart ciabot-swift-egress.service

user=$(id -un)
if ! docker info >/dev/null 2>&1 && [ "$(id -u)" != 0 ] && ! id -nG | grep -qw docker; then
    as_root usermod -aG docker "$user"
    echo "Log in again for Docker group access."
else
    docker info >/dev/null
fi

# Retire the source-build job installed by earlier versions of this setup script.
job=/etc/cron.d/ciabot-swift
if [ -f "$job" ] && grep -Fq '/Tools/update.sh >> ' "$job" && grep -Fq 'ciabot-swift-update.log' "$job"; then
    as_root rm "$job"
fi
echo "Ready to receive an image. Run Tools/deploy.sh local or cloud from your workstation."
