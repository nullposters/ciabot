#!/usr/bin/env bash
# Invoked on the droplet over SSH. Only the developer's machine chooses a release.
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077

fail() {
    echo "$*" >&2
    exit 1
}

require_supervisor() {
    if ! systemctl is-active --quiet ciabot-swift-egress.service ||
        ! systemctl is-active --quiet ciabot-swift-compose.service; then
        fail "The Swift firewall and supervisor must be active. Check Tools/setup-server.sh."
    fi
}

require_supervisor
# Preflight before the workstation spends time building.
if [[ ${1-} == platform ]]; then
    docker compose config --quiet
    docker version --format '{{.Server.Os}}/{{.Server.Arch}}'
    exit 0
fi

exec 9<.
# Allow an in-progress supervisor check to release the directory lock.
flock -w 5 9 || fail "A Swift deployment or recovery is already running."
current=ciabot-swift:current
previous=ciabot-swift:previous
archive=
transfer_ref=

release_ref() {
    # Let Docker retain images used by other tags or containers.
    docker image rm --no-prune "$1" >/dev/null || echo "Retained image reference $1." >&2
}

cleanup() {
    if [[ -n $archive ]]; then
        rm -f "$archive"
    fi
    if [[ -n $transfer_ref ]] && docker image inspect "$transfer_ref" >/dev/null 2>&1; then
        if [[ $transfer_ref == *@* ]]; then
            # On containerd, removing a digest also removes tags in its own repository.
            local tags
            tags=$(docker image inspect --format '{{join .RepoTags " "}}' "$transfer_ref") || return 0
            [[ " $tags" != *" ${transfer_ref%@*}:"* ]] || return 0
        fi
        release_ref "$transfer_ref"
    fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

case ${1-} in
    load)
        [[ ${2-} =~ ^ciabot-swift:[0-9a-f]{40}(-dirty)?$ && ${3-} =~ ^[0-9a-f]{64}$ ]] ||
            fail "Expected a local release tag and archive checksum."
        candidate=$2
        archive=$(mktemp)
        cat > "$archive"
        printf '%s  %s\n' "$3" "$archive" | sha256sum --check --status ||
            fail "Incomplete or corrupt image transfer."
        # This revision tag belongs to the transfer. Even a failed load can create it.
        transfer_ref=$candidate
        docker image load --input "$archive"
        ;;
    pull)
        [[ ${2-} =~ ^ghcr\.io/[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._-]*@sha256:[0-9a-f]{64}$ ]] ||
            fail "Expected a GHCR image pinned by digest."
        candidate=$2
        # Leave a digest that was already present on this host alone.
        if ! docker image inspect "$candidate" >/dev/null 2>&1; then
            transfer_ref=$candidate
        fi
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
    docker compose up --no-build --wait --wait-timeout 180
}

# A failed attempt must preserve the previous successful rollback point.
restore() {
    trap - HUP INT TERM
    if [[ -z $old_id ]]; then
        # Remove the failed container so it cannot pin the first, unhealthy image.
        docker compose rm --stop --force ciabot
        docker image rm --no-prune "$current" >/dev/null
    elif [[ $old_id != "$new_id" ]]; then
        echo "Deployment failed. Restoring $old_id." >&2
        docker image tag "$old_id" "$current"
        start || fail "Rollback failed. Check docker compose logs."
    fi
}

# The operator might have stopped the stack during a long transfer.
require_supervisor
trap 'restore; exit 1' HUP INT TERM
docker image tag "$new_id" "$current"
if ! start; then
    restore
    fail "Swift deployment failed."
fi
trap - HUP INT TERM
if [[ -n $old_id && $old_id != "$new_id" ]]; then
    retired_id=$(docker image inspect --format '{{.Id}}' "$previous" 2>/dev/null || true)
    docker image tag "$old_id" "$previous"
    if [[ -n $retired_id && $retired_id != "$old_id" && $retired_id != "$new_id" ]]; then
        # Only this displaced image is eligible. Docker also protects containers
        # using it because removal is never forced.
        refs=$(docker image inspect --format '{{len .RepoTags}} {{len .RepoDigests}}' "$retired_id" 2>/dev/null || true)
        if [[ $refs == '0 0' ]]; then
            release_ref "$retired_id"
        fi
    fi
fi
echo "Running $new_id."
