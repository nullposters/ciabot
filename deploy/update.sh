#!/bin/sh
# Pulls the newest published image and restarts the bot only if it changed.
# deploy/setup-server.sh runs this from cron every 10 minutes.
set -eu
cd "$(dirname "$0")/.."
if ! docker compose pull --quiet; then
    echo "$(date -Is) Could not pull the image: not published yet, or the package is private."
    exit 1
fi
docker compose up --detach --remove-orphans
docker image prune --force > /dev/null
