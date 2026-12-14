#!/bin/sh
# Writes ciabot/build-info.txt, which goes into the image with the code: the last 300 commits on
# this checkout's first-parent history that changed impl/python, newest first. The newest is the
# build the bot announces (CIABOT_ANNOUNCE_CHANNEL_ID); the rest name the pull requests merged since
# the last one it announced, and who signed it. update.sh and setup-server.sh run this
# before building. Without the file the bot runs as usual and doesn't announce.
set -eu
cd "$(dirname "$0")/.."
out=ciabot/build-info.txt
if ! git rev-parse -q --verify HEAD > /dev/null 2>&1; then
    rm -f "$out"
    exit 0
fi
tmp=$(mktemp "$out.XXXXXX")
trap 'rm -f "$tmp"' EXIT
newest=$(git rev-list --first-parent --max-count=1 HEAD -- .)
{
    echo "ciabot-build 1"
    # Whether GitHub, or a maintainer key the server trusts, signed the build, when GitHub's key is
    # installed (deploy/signatures.sh).
    if [ -n "$newest" ] && deploy/signatures.sh installed; then
        if ! key=$(deploy/signatures.sh signer "$newest"); then
            echo "unsigned"
        elif [ "$key" = "$(deploy/signatures.sh fingerprint)" ]; then
            echo "signed $key"
        else
            echo "maintainer $key"
        fi
    fi
    # One commit a line: hash, subject and message body, tab-separated, with the body's line breaks
    # turned into \037 (a GitHub merge commit's body holds the pull request's title).
    git log --first-parent --max-count=300 -z --format='%H%x09%s%x09%b' -- . | tr '\n\000' '\037\n'
    echo
} > "$tmp"
# Readable by the image's unprivileged user.
chmod 644 "$tmp"
mv "$tmp" "$out"
trap - EXIT
