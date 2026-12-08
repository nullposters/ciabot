#!/bin/sh
# Pulls the newest published image and restarts the bot only if it changed.
# Run it from cron every few minutes; see the README.
set -eu
cd "$(dirname "$0")/.."
docker compose pull --quiet
docker compose up --detach --remove-orphans
docker image prune --force > /dev/null
