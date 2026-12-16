#!/usr/bin/env bash
# Invoked on the droplet over SSH. Only the developer's machine chooses a release.
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077

fail() {
    echo "$*" >&2
    exit 1
}

# Preflight before the workstation spends time building.
if [[ ${1-} == platform ]]; then
    docker compose config --quiet
    docker version --format '{{.Server.Os}}/{{.Server.Arch}}'
    exit 0
fi

exec 9<.
flock -n 9 || fail "A Swift deployment is already running."
current=ciabot-swift:current
previous=ciabot-swift:previous

case ${1-} in
    load)
        [[ ${2-} =~ ^ciabot-swift:[0-9a-f]{40}(-dirty)?$ && ${3-} =~ ^[0-9a-f]{64}$ ]] ||
            fail "Expected a local release tag and archive checksum."
        candidate=$2
        archive=$(mktemp)
        trap 'rm -f "$archive"' EXIT
        cat > "$archive"
        printf '%s  %s\n' "$3" "$archive" | sha256sum --check --status ||
            fail "Incomplete or corrupt image transfer."
        docker image load --input "$archive"
        ;;
    pull)
        [[ ${2-} =~ ^ghcr\.io/[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._-]*@sha256:[0-9a-f]{64}$ ]] ||
            fail "Expected a GHCR image pinned by digest."
        candidate=$2
        docker image pull "$candidate"
        ;;
    rollback)
        candidate=$previous
        ;;
    *) fail "Use Tools/deploy.sh on the build machine or run $0 rollback here." ;;
esac

docker compose config --quiet
platform=$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}')
image_platform=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$candidate")
[[ $image_platform == "$platform" ]] || fail "Image targets $image_platform but this host runs $platform."

# An existing installation may still be running under its original Compose tag.
new_id=$(docker image inspect --format '{{.Id}}' "$candidate")
running=$(docker compose ps --status running -q ciabot)
if [[ -n $running ]]; then
    old_id=$(docker container inspect --format '{{.Image}}' "$running")
else
    old_id=$(docker image inspect --format '{{.Id}}' "$current" 2>/dev/null || true)
fi

start() {
    docker compose up --no-build --wait --wait-timeout 90
}

# A failed attempt must preserve the previous successful rollback point.
restore() {
    echo "Deployment failed. Restoring $old_id." >&2
    docker image tag "$old_id" "$current"
    start || fail "Rollback failed. Check docker compose logs."
}

if [[ -n $old_id && $old_id != "$new_id" ]]; then
    trap 'restore; exit 1' HUP INT TERM
fi
docker image tag "$new_id" "$current"
if ! start; then
    trap - HUP INT TERM
    if [[ -n $old_id && $old_id != "$new_id" ]]; then
        restore
    elif [[ -z $old_id ]]; then
        docker compose stop ciabot
        # A first attempt that never became healthy cannot be a rollback target.
        docker image rm "$current" >/dev/null
    fi
    fail "Swift deployment failed."
fi
trap - HUP INT TERM
if [[ -n $old_id && $old_id != "$new_id" ]]; then
    docker image tag "$old_id" "$previous"
fi
if [[ $1 == load ]]; then
    docker image rm "$candidate" >/dev/null
fi
echo "Running $new_id."
