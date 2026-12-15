#!/bin/sh
# Keeps the bot up to date: deploy/updater.py does the work (README: Updates). setup-server.sh has
# systemd run this every hour and whenever the bot asks. Arguments go to the updater: check (the
# default), update, rollback, hold, resume or status.
#
# Until setup-server.sh has made .deploy/venv for the updater, this does what it did before release
# updates: fetches new commits for the branch this checkout follows and, only if impl/python changed,
# rebuilds the image and restarts the bot. On a detached HEAD (a checkout pinned to one commit) it
# does nothing.
#
# With GitHub's signing key installed (deploy/signatures.sh install, which setup-server.sh runs),
# new commits are checked out only if each one on the branch's first-parent history was signed by
# GitHub, which every pull request merged on GitHub is.
set -eu
cd "$(dirname "$0")/.."
if [ -x .deploy/venv/bin/python ]; then
    exec .deploy/venv/bin/python deploy/updater.py "$@"
fi
git symbolic-ref -q HEAD > /dev/null || exit 0
before=$(git rev-parse HEAD)
if ! git fetch --quiet; then
    echo "$(date -Is) git fetch failed."
    exit 1
fi
upstream=$(git rev-parse '@{upstream}')
[ "$upstream" = "$before" ] && exit 0
# Checked before anything is checked out, so this script and the key are the ones already here.
if deploy/signatures.sh installed; then
    deploy/signatures.sh check "$before" "$upstream" || exit 1
fi
if ! git merge --ff-only --quiet "$upstream"; then
    echo "$(date -Is) git merge failed: local changes, or the branch history was rewritten."
    exit 1
fi
git diff --quiet "$before" HEAD -- . && exit 0
echo "$(date -Is) Updating to $(git rev-parse --short HEAD)"
# The commits the bot announces (CIABOT_ANNOUNCE_CHANNEL_ID). Without them it just doesn't announce.
deploy/build-info.sh || rm -f ciabot/build-info.txt
docker compose up --detach --build --remove-orphans
docker image prune --force > /dev/null
