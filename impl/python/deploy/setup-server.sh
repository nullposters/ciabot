#!/bin/sh
# Sets up a Linux server (an Oracle Cloud VM, a Raspberry Pi, any VPS) to run CIABot:
# Docker, the bot's container (the newest release, or built here), network limits for it, and the
# updater that keeps it current (deploy/updater.py).
# Safe to run again. Run it as your normal
# user (it uses sudo where needed) from the cloned repository:
#
#   git clone https://github.com/nullposters/ciabot.git ~/ciabot
#   ~/ciabot/impl/python/deploy/setup-server.sh
#
# The first run creates .env and stops so you can fill it in; run the script again afterwards.
set -eu
cd "$(dirname "$0")/.."
REPO_DIR=$(pwd)
ME=$(id -un)

say() { printf '\n==> %s\n' "$*"; }

# 1. Docker, started at boot so the bot comes back after a reboot.
if ! command -v docker > /dev/null 2>&1; then
    say "Installing Docker"
    curl -fsSL https://get.docker.com | sudo sh
fi
sudo systemctl enable --now docker > /dev/null 2>&1 || true
if ! id -nG "$ME" | grep -qw docker; then
    sudo usermod -aG docker "$ME"
fi
# The docker group applies from the next login; until then, use sudo.
DOCKER=docker
docker info > /dev/null 2>&1 || DOCKER="sudo docker"

# 2. Swap, on machines with under 2 GB of RAM (such as Oracle's 1 GB E2.1.Micro),
#    so building the image there can't run out of memory.
mem_kb=$(awk '/MemTotal/ {print $2}' /proc/meminfo)
if [ "$mem_kb" -lt 2000000 ] && [ -z "$(swapon --show --noheadings)" ]; then
    say "Adding a 1 GB swap file"
    sudo fallocate -l 1G /swapfile
    sudo chmod 600 /swapfile
    sudo mkswap /swapfile > /dev/null
    sudo swapon /swapfile
    grep -q '^/swapfile ' /etc/fstab || echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab > /dev/null
fi

# 3. Settings.
if [ ! -f .env ]; then
    cp .env.template .env
    chmod 600 .env
    say "Created $REPO_DIR/.env. Fill it in (at least CIABOT_TOKEN), then run this script again."
    exit 0
fi
# Settings added to .env.template since this .env was made: appended, empty or at their defaults.
added=$(deploy/env-merge.sh .env.template .env)
if [ -n "$added" ]; then
    say "Added new settings to $REPO_DIR/.env (fill them in if you want them, then run this script again):"
    printf '%s\n' "$added" | sed 's/^/    /'
fi
if ! grep -Eq '^CIABOT_TOKEN=.+' .env; then
    say "CIABOT_TOKEN is empty in $REPO_DIR/.env. Fill it in, then run this script again."
    exit 1
fi

# 4. GitHub's signing key, so updates deploy only commits GitHub signed (see deploy/signatures.sh).
#    Set CIABOT_SKIP_SIGNATURES=1 to leave this out.
if [ "${CIABOT_SKIP_SIGNATURES:-}" != 1 ]; then
    command -v gpg > /dev/null 2>&1 || sudo apt-get install --yes gnupg > /dev/null || true
    if ! deploy/signatures.sh installed; then
        say "Installing GitHub's signing key, to check updates"
        if ! deploy/signatures.sh install; then
            say "WARNING: couldn't install GitHub's signing key, so updates are NOT checked. See the output above."
        fi
    fi
    deploy/signatures.sh status
fi

# 5. The updater (deploy/updater.py): a Python environment with sigstore, to check releases'
#    attestations, and .deploy, the folder it shares with the bot. Then it installs the newest
#    release (or with CIABOT_UPDATES=build, or the topic model or ffmpeg left out, builds this
#    checkout) and starts the bot.
say "Setting up the updater"
mkdir -p .deploy/requests
chmod 755 .deploy
# The bot's container runs as its own user and leaves requests here (the release feed, /cia-deploy).
chmod 777 .deploy/requests
if ! .deploy/venv/bin/python -c 'import sigstore' > /dev/null 2>&1; then
    rm -rf .deploy/venv
    if ! python3 -m venv .deploy/venv > /dev/null 2>&1; then
        rm -rf .deploy/venv
        sudo apt-get install --yes python3-venv > /dev/null
        python3 -m venv .deploy/venv
    fi
fi
.deploy/venv/bin/pip install --quiet --disable-pip-version-check --requirement deploy/updater-requirements.txt

say "Installing the bot"
# Docker's group applies from the next login; until then, sg runs the updater with it.
updated=0
if [ "$DOCKER" = docker ]; then
    deploy/update.sh update || updated=$?
else
    sg docker -c "deploy/update.sh update" || updated=$?
fi
deploy/update.sh status
if [ -f .deploy/compose.yml ]; then
    # docker compose commands typed here then run the installed image too.
    if ! grep -q '^COMPOSE_FILE=' .env; then
        printf '\n# Written by setup-server.sh: run the image the updater installed (.deploy/compose.yml).\nCOMPOSE_FILE=docker-compose.yml:.deploy/compose.yml\n' >> .env
    fi
    [ "$updated" = 0 ] || say "WARNING: the update failed (see above); the bot runs what it ran before."
else
    say "Nothing installed (see above), so building this checkout and starting the bot"
    deploy/build-info.sh || rm -f ciabot/build-info.txt
    $DOCKER compose --file docker-compose.yml up --detach --build --remove-orphans
fi

# 6. Limit where the bot's container can connect (see deploy/egress-rules.sh).
#    Set CIABOT_SKIP_EGRESS=1 to leave this out.
if [ "${CIABOT_SKIP_EGRESS:-0}" != 1 ]; then
    say "Limiting the bot's network access to the public internet"
    sudo install -m 0755 deploy/egress-rules.sh /usr/local/sbin/ciabot-egress
    sudo tee /etc/systemd/system/ciabot-egress.service > /dev/null << 'UNIT'
[Unit]
Description=Limit where CIABot's containers can connect
After=docker.service
Requires=docker.service
PartOf=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/ciabot-egress apply
ExecStop=/usr/local/sbin/ciabot-egress remove

[Install]
WantedBy=multi-user.target docker.service
UNIT
    sudo systemctl daemon-reload
    sudo systemctl enable --now ciabot-egress.service > /dev/null
    sudo systemctl restart ciabot-egress.service

    # From inside the bot's container: Discord must work, the metadata service must not.
    # Any HTTP answer, even an error, means the connection went through. Discord refuses Python's
    # default user agent with a 403, so the check names itself as a bot, as discord.py does.
    check='
import urllib.error
import urllib.request

def failure(url, timeout):
    """None when the connection went through, else why not."""
    agent = {"User-Agent": "DiscordBot (https://github.com/nullposters/ciabot, setup check)"}
    try:
        urllib.request.urlopen(urllib.request.Request(url, headers=agent), timeout=timeout).close()
    except urllib.error.HTTPError:
        return None
    except OSError as e:
        return str(e)
    return None

why = failure("https://discord.com/api/v10/gateway", 15)
if why:
    raise SystemExit(f"Discord is unreachable: {why}")
if failure("http://169.254.169.254/", 5) is None:
    raise SystemExit("The metadata service is reachable")
'
    if $DOCKER compose run --rm --no-deps --entrypoint python ciabot -c "$check"; then
        say "Network check passed: Discord reachable, private networks and the metadata service blocked."
    else
        sudo systemctl disable --now ciabot-egress.service > /dev/null 2>&1 || true
        say "WARNING: the network check failed, so the egress rules are turned OFF again."
        say "The bot still runs. Look at 'sudo /usr/local/sbin/ciabot-egress status' and the output above."
    fi
fi

# 7. If this machine goes out through a Tailscale exit node (deploy/exit-node.sh install), keep the
#    installed copy of the script current.
if [ -f /etc/default/ciabot-exit-node ] && ! cmp -s deploy/exit-node.sh /usr/local/sbin/ciabot-exit-node; then
    say "Updating the exit node service"
    sudo install -m 0755 deploy/exit-node.sh /usr/local/sbin/ciabot-exit-node
    sudo systemctl restart ciabot-exit-node.service
fi

# 8. Updates (README: Updates): systemd runs deploy/update.sh every hour, and as soon as the bot
#    leaves a request in .deploy/requests (the repository's feed posted a release, or its owner used
#    /cia-deploy). One set of units per compose project, so a dev copy has its own.
project=$(sed -n 's/^COMPOSE_PROJECT_NAME=//p' .env | tail -n 1)
unit="ciabot-update-${project:-ciabot}"
sudo tee "/etc/systemd/system/$unit.service" > /dev/null << UNIT
[Unit]
Description=Update CIABot in $REPO_DIR
After=docker.service network-online.target
Wants=network-online.target

[Service]
Type=oneshot
User=$ME
ExecStart=$REPO_DIR/deploy/update.sh
TimeoutStartSec=1h
UNIT
sudo tee "/etc/systemd/system/$unit.timer" > /dev/null << UNIT
[Unit]
Description=Update CIABot in $REPO_DIR every hour

[Timer]
OnBootSec=5min
OnUnitActiveSec=1h
RandomizedDelaySec=5min

[Install]
WantedBy=timers.target
UNIT
sudo tee "/etc/systemd/system/$unit.path" > /dev/null << UNIT
[Unit]
Description=Update CIABot in $REPO_DIR when the bot asks

[Path]
DirectoryNotEmpty=$REPO_DIR/.deploy/requests
Unit=$unit.service

[Install]
WantedBy=paths.target
UNIT
sudo systemctl daemon-reload
sudo systemctl enable --now "$unit.timer" "$unit.path" > /dev/null 2>&1
# The cron job from before release updates.
(crontab -l 2> /dev/null | grep -vF "$REPO_DIR/deploy/update.sh" || true) | crontab -
say "Updates: deploy/update.sh status shows what's installed; journalctl -u $unit has the log."

say "CIABot is running. Logs: cd $REPO_DIR && docker compose logs -f"
