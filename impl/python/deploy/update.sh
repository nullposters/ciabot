#!/bin/sh
# Pulls new commits for the branch this checkout follows and, only if impl/python changed,
# rebuilds the image and restarts the bot. deploy/setup-server.sh runs this from cron every
# 10 minutes. On a detached HEAD (a checkout pinned to one commit) it does nothing.
set -eu
cd "$(dirname "$0")/.."
git symbolic-ref -q HEAD > /dev/null || exit 0
before=$(git rev-parse HEAD)
if ! git pull --ff-only --quiet; then
    echo "$(date -Is) git pull failed: local changes, or the branch history was rewritten."
    exit 1
fi
git diff --quiet "$before" HEAD -- . && exit 0
echo "$(date -Is) Updating to $(git rev-parse --short HEAD)"
# The commits the bot announces (CIABOT_ANNOUNCE_CHANNEL_ID). Without them it just doesn't announce.
deploy/build-info.sh || rm -f ciabot/build-info.txt
docker compose up --detach --build --remove-orphans
docker image prune --force > /dev/null
