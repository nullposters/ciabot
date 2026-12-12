#!/bin/sh
# Checks that commits were made by GitHub: every pull request merged on GitHub (on the website or
# through its API) becomes a commit GitHub signs with its own key, and a commit pushed straight to
# the branch from anywhere else isn't signed by it. update.sh runs `check` on the commits it's about
# to deploy, before they are checked out, and deploys nothing unless each one on the branch's
# first-parent history is signed by GitHub.
#
#   signatures.sh install              fetches GitHub's key and keeps it if it's the one pinned here
#                                      (setup-server.sh runs this)
#   signatures.sh installed            exits 0 when the key is installed
#   signatures.sh check <from> <to>    every first-parent commit after <from> up to <to> is signed
#   signatures.sh verify <commit>      one commit is signed
#   signatures.sh status               the key, and whether the checked-out commit is signed
#   signatures.sh fingerprint          the pinned key's fingerprint
#
# The key is kept in ~/.config/ciabot/github-gnupg, outside the checkout, so no commit can change it.
# Without it, update.sh deploys unchecked, as it did before.
set -eu

# GitHub's commit signing key since January 2024, from https://github.com/web-flow.gpg. If GitHub
# changes it, updates stop and say so: check the new key against GitHub's announcement, then put its
# fingerprint here and run `signatures.sh install` again.
FINGERPRINT=${CIABOT_SIGNING_KEY:-968479A1AFF927E37D1A566BB5690EEEBB952194}
KEY_URL=${CIABOT_SIGNING_KEY_URL:-https://github.com/web-flow.gpg}
GNUPGHOME=${CIABOT_SIGNING_HOME:-$HOME/.config/ciabot/github-gnupg}
export GNUPGHOME
# A full fingerprint, or gpg would take it as a search and match any key whose name holds it. Public
# keys need no gpg-agent, so none is started (--no-autostart).
case $FINGERPRINT in
    *[!0-9A-F]*) echo "The pinned key must be a fingerprint: 40 of 0-9 and A-F." >&2; exit 2 ;;
esac
[ ${#FINGERPRINT} -eq 40 ] || { echo "The pinned key must be a fingerprint: 40 of 0-9 and A-F." >&2; exit 2; }
# The last commit refused, so a refusal is logged once rather than every 10 minutes.
REFUSED=$GNUPGHOME.refused

usage() {
    echo "usage: $0 install | installed | check <from> <to> | verify <commit> | status | fingerprint" >&2
    exit 2
}

short() { git rev-parse --short "$1"; }

installed() {
    [ -d "$GNUPGHOME" ] && gpg --batch --no-autostart --list-keys "$FINGERPRINT" > /dev/null 2>&1
}

# Signed by the pinned key: git checks that the signature is good, and the status lines name the key.
signed() {
    out=$(git verify-commit --raw "$1" 2>&1 > /dev/null) || return 1
    printf '%s\n' "$out" | grep '^\[GNUPG:\] VALIDSIG ' | grep -q " $FINGERPRINT\( \|$\)"
}

install() {
    command -v gpg > /dev/null 2>&1 || { echo "gpg isn't installed (sudo apt-get install gnupg)." >&2; exit 1; }
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    curl -fsSL --max-time 30 "$KEY_URL" -o "$tmp/key"
    mkdir -m 700 "$tmp/all"
    GNUPGHOME=$tmp/all gpg --batch --no-autostart --quiet --import "$tmp/key" 2> /dev/null
    GNUPGHOME=$tmp/all gpg --batch --no-autostart --export "$FINGERPRINT" > "$tmp/pinned"
    if [ ! -s "$tmp/pinned" ]; then
        echo "$KEY_URL doesn't hold the pinned key $FINGERPRINT. It holds:" >&2
        GNUPGHOME=$tmp/all gpg --batch --no-autostart --with-colons --list-keys 2> /dev/null | awk -F: '$1 == "fpr" {print "  " $10}' >&2
        echo "If GitHub has changed its key, check the new one and put its fingerprint in $0." >&2
        exit 1
    fi
    mkdir -p "$(dirname "$GNUPGHOME")"
    rm -rf "$GNUPGHOME.new"
    mkdir -m 700 "$GNUPGHOME.new"
    GNUPGHOME=$GNUPGHOME.new gpg --batch --no-autostart --quiet --import "$tmp/pinned" 2> /dev/null
    rm -rf "$GNUPGHOME"
    mv "$GNUPGHOME.new" "$GNUPGHOME"
    echo "Installed GitHub's signing key $FINGERPRINT in $GNUPGHOME."
}

check() {
    for commit in $(git rev-list --first-parent "$1..$2"); do
        signed "$commit" && continue
        if [ "$(cat "$REFUSED" 2> /dev/null)" != "$2" ]; then
            echo "$(date -Is) Not deploying $(short "$2"): commit $(short "$commit") on the branch isn't signed by GitHub" \
                "(key $FINGERPRINT). It wasn't merged on GitHub. Look at it with: git show $(short "$commit")"
            echo "$2" > "$REFUSED"
        fi
        return 1
    done
    rm -f "$REFUSED"
}

status() {
    if ! installed; then
        echo "GitHub's signing key isn't installed: updates aren't checked. Install it with: $0 install"
        return 0
    fi
    echo "Updates are checked against GitHub's signing key $FINGERPRINT."
    if signed HEAD; then
        echo "The checked-out commit $(short HEAD) is signed by GitHub."
    else
        echo "The checked-out commit $(short HEAD) is NOT signed by GitHub."
    fi
}

cd "$(dirname "$0")/.."
case "${1-}" in
    install) [ $# -eq 1 ] || usage; install ;;
    installed) [ $# -eq 1 ] || usage; installed ;;
    check) [ $# -eq 3 ] || usage; installed || { echo "GitHub's signing key isn't installed." >&2; exit 1; }; check "$2" "$3" ;;
    verify) [ $# -eq 2 ] || usage; installed && signed "$2" ;;
    status) [ $# -eq 1 ] || usage; status ;;
    fingerprint) [ $# -eq 1 ] || usage; echo "$FINGERPRINT" ;;
    *) usage ;;
esac
