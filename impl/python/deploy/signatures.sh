#!/bin/sh
# Checks that commits were made by GitHub: every pull request merged on GitHub (on the website or
# through its API) becomes a commit GitHub signs with its own key, and a commit pushed straight to
# the branch from anywhere else isn't signed by it. update.sh runs `check` on the commits it's about
# to deploy, before they are checked out, and deploys nothing unless each one on the branch's
# first-parent history is signed by GitHub, or by a maintainer's key this server was told to trust.
#
#   signatures.sh install              fetches GitHub's key and keeps it if it's the one pinned here
#                                      (setup-server.sh runs this)
#   signatures.sh installed            exits 0 when the key is installed
#   signatures.sh check <from> <to>    every first-parent commit after <from> up to <to> is signed
#   signatures.sh verify <commit>      one commit is signed
#   signatures.sh signer <commit>      prints the fingerprint of the trusted key that signed it
#   signatures.sh trust <fingerprint> <url or file>
#                                      also deploys commits signed by this maintainer's key, taken
#                                      from the URL (like https://github.com/<user>.gpg) or file
#   signatures.sh untrust <fingerprint>
#                                      stops trusting a maintainer's key
#   signatures.sh status               the keys, and whether the checked-out commit is signed
#   signatures.sh fingerprint          the pinned key's fingerprint
#
# The keys are kept in ~/.config/ciabot/github-gnupg and the maintainers' fingerprints in
# ~/.config/ciabot/github-gnupg.trusted, outside the checkout, so no commit can change them.
# Without GitHub's key, update.sh deploys unchecked, as it did before.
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
is_fingerprint() {
    case $1 in *[!0-9A-F]*) return 1 ;; esac
    [ ${#1} -eq 40 ]
}
is_fingerprint "$FINGERPRINT" || { echo "The pinned key must be a fingerprint: 40 of 0-9 and A-F." >&2; exit 2; }
# The last commit refused, so a refusal is logged once rather than every 10 minutes.
REFUSED=$GNUPGHOME.refused
# Maintainers' keys trusted besides GitHub's, one fingerprint a line.
TRUSTED=$GNUPGHOME.trusted

usage() {
    echo "usage: $0 install | installed | check <from> <to> | verify <commit> | signer <commit>" \
        "| trust <fingerprint> <url or file> | untrust <fingerprint> | status | fingerprint" >&2
    exit 2
}

short() { git rev-parse --short "$1"; }

installed() {
    [ -d "$GNUPGHOME" ] && gpg --batch --no-autostart --list-keys "$FINGERPRINT" > /dev/null 2>&1
}

maintainers() {
    [ -f "$TRUSTED" ] || return 0
    while read -r fpr; do
        is_fingerprint "$fpr" && echo "$fpr"
    done < "$TRUSTED"
}

# The trusted key that signed a commit: git checks that the signature is good, and its VALIDSIG
# status line names the key that signed (field 3) and that key's primary key (the last field). Either
# can be on the list, so a maintainer can be trusted by the fingerprint a commit shows.
signer() {
    out=$(git verify-commit --raw "$1" 2>&1 > /dev/null) || return 1
    keys=$(printf '%s\n' "$out" | awk '$1 == "[GNUPG:]" && $2 == "VALIDSIG" { print $3; if (NF >= 12) print $12; exit }')
    for key in $keys; do
        if [ "$key" = "$FINGERPRINT" ] || maintainers | grep -qx "$key"; then
            echo "$key"
            return 0
        fi
    done
    return 1
}

signed() { signer "$1" > /dev/null; }

# Fetches a key file from a URL, or copies a local one.
fetch() {
    case $1 in
        *://*) curl -fsSL --max-time 30 "$1" -o "$2" ;;
        *) cp -- "$1" "$2" ;;
    esac
}

install() {
    command -v gpg > /dev/null 2>&1 || { echo "gpg isn't installed (sudo apt-get install gnupg)." >&2; exit 1; }
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    fetch "$KEY_URL" "$tmp/key"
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
    # The maintainers' keys stay trusted.
    if [ -d "$GNUPGHOME" ] && [ -n "$(maintainers)" ]; then
        # shellcheck disable=SC2046 # one argument per fingerprint
        gpg --batch --no-autostart --export $(maintainers) > "$tmp/maintainers" 2> /dev/null || true
        GNUPGHOME=$GNUPGHOME.new gpg --batch --no-autostart --quiet --import "$tmp/maintainers" 2> /dev/null || true
    fi
    rm -rf "$GNUPGHOME"
    mv "$GNUPGHOME.new" "$GNUPGHOME"
    echo "Installed GitHub's signing key $FINGERPRINT in $GNUPGHOME."
}

trust() {
    is_fingerprint "$1" || { echo "Give the key's full fingerprint: 40 of 0-9 and A-F." >&2; exit 2; }
    installed || { echo "Install GitHub's key first: $0 install" >&2; exit 1; }
    if [ "$1" = "$FINGERPRINT" ]; then
        echo "That's GitHub's key, which is always trusted." >&2
        exit 2
    fi
    command -v gpg > /dev/null 2>&1 || { echo "gpg isn't installed (sudo apt-get install gnupg)." >&2; exit 1; }
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    fetch "$2" "$tmp/key"
    mkdir -m 700 "$tmp/all"
    GNUPGHOME=$tmp/all gpg --batch --no-autostart --quiet --import "$tmp/key" 2> /dev/null || true
    GNUPGHOME=$tmp/all gpg --batch --no-autostart --export "$1" > "$tmp/one" 2> /dev/null || true
    if [ ! -s "$tmp/one" ]; then
        echo "$2 doesn't hold the key $1. It holds:" >&2
        GNUPGHOME=$tmp/all gpg --batch --no-autostart --with-colons --list-keys 2> /dev/null | awk -F: '$1 == "fpr" {print "  " $10}' >&2
        exit 1
    fi
    gpg --batch --no-autostart --quiet --import "$tmp/one" 2> /dev/null
    maintainers | grep -qx "$1" || echo "$1" >> "$TRUSTED"
    echo "Trusting $1: commits it signs deploy like the merges GitHub signs."
    GNUPGHOME=$tmp/all gpg --batch --no-autostart --list-keys "$1" 2> /dev/null | grep '^uid' || true
}

untrust() {
    is_fingerprint "$1" || { echo "Give the key's full fingerprint: 40 of 0-9 and A-F." >&2; exit 2; }
    maintainers | grep -qx "$1" || { echo "$1 isn't a trusted maintainer key." >&2; exit 1; }
    maintainers | grep -vx "$1" > "$TRUSTED.new" || true
    mv "$TRUSTED.new" "$TRUSTED"
    # The key stays in the keyring, where it does nothing: only the list counts (see signer).
    echo "No longer trusting $1."
}

check() {
    for commit in $(git rev-list --first-parent "$1..$2"); do
        signed "$commit" && continue
        if [ "$(cat "$REFUSED" 2> /dev/null)" != "$2" ]; then
            echo "$(date -Is) Not deploying $(short "$2"): commit $(short "$commit") on the branch isn't signed by GitHub" \
                "(key $FINGERPRINT) or a maintainer key this server trusts. It wasn't merged on GitHub." \
                "Look at it with: git show $(short "$commit")"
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
    for fpr in $(maintainers); do
        echo "Also trusted: the maintainer key $fpr."
    done
    if key=$(signer HEAD); then
        if [ "$key" = "$FINGERPRINT" ]; then
            echo "The checked-out commit $(short HEAD) is signed by GitHub."
        else
            echo "The checked-out commit $(short HEAD) is signed by the maintainer key $key."
        fi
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
    signer) [ $# -eq 2 ] || usage; installed && signer "$2" ;;
    trust) [ $# -eq 3 ] || usage; trust "$2" "$3" ;;
    untrust) [ $# -eq 2 ] || usage; untrust "$2" ;;
    status) [ $# -eq 1 ] || usage; status ;;
    fingerprint) [ $# -eq 1 ] || usage; echo "$FINGERPRINT" ;;
    *) usage ;;
esac
