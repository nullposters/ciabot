#!/usr/bin/env bash
# Run on the developer machine. Build settings come from the shell, never the bot's .env.
set -euo pipefail
cd "$(dirname "$0")/.."

fail() {
    echo "$*" >&2
    exit 1
}

usage() {
    fail "Usage: $0 local|cloud [--build-only]  (set CIABOT_HOST for deployment)"
}

mode=${1-}
[[ $mode == local || $mode == cloud ]] || usage
[[ $# == 1 || ( $# == 2 && $2 == --build-only ) ]] || usage
host=${CIABOT_HOST:-}
directory=${CIABOT_DEPLOY_DIR:-ciabot-swift}
docker_cli=(docker)

case $mode in
    local)
        builder=$(docker context show)
        endpoint=$(docker context inspect "$builder" --format '{{.Endpoints.docker.Host}}')
        [[ $endpoint == unix://* ]] || fail "Select a local Docker context for a local build."
        docker_cli+=(--context "$builder")
        ;;
    cloud)
        builder=${CIABOT_CLOUD_BUILDER:?Set CIABOT_CLOUD_BUILDER to your registered Docker Build Cloud builder}
        [[ $(docker buildx inspect "$builder" | awk '/^Driver:/ {print $2}') == cloud ]] ||
            fail "Select a Docker Build Cloud builder. Check docker buildx ls."
        ;;
esac

if [[ ${2-} == --build-only ]]; then
    platform=${CIABOT_PLATFORM:-linux/amd64}
else
    [[ -n $host && $host != -* ]] || fail "Set CIABOT_HOST to the droplet's SSH destination."
    [[ $directory =~ ^[a-zA-Z0-9_./-]+$ && $directory != -* ]] || fail "Invalid deployment directory."
    if [[ $mode == cloud ]]; then
        repository=${CIABOT_IMAGE_REPO:?Set CIABOT_IMAGE_REPO to ghcr.io/owner/image}
        [[ $repository =~ ^ghcr\.io/[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._-]*$ ]] ||
            fail "Expected a lowercase ghcr.io/owner/image without a tag."
        command -v jq >/dev/null || fail "Install jq to read the pushed image digest."
    fi
    platform=$(ssh -T "$host" "cd '$directory' && ./Tools/update.sh platform")
fi
[[ $platform == linux/amd64 || $platform == linux/arm64 ]] || fail "Unsupported platform: $platform"

revision=$(git rev-parse HEAD)
changes=$(git status --porcelain -- .)
if [[ -n $changes ]]; then
    revision="$revision-dirty"
fi
build=("${docker_cli[@]}" buildx build --builder "$builder" --platform "$platform"
       --build-arg "SWIFT_JOBS=${SWIFT_JOBS:-2}")
echo "Building $revision for $platform with $builder"

if [[ ${2-} == --build-only ]]; then
    "${build[@]}" --load --tag "ciabot-swift:$revision" .
    exit 0
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
case $mode in
    local)
        tag="ciabot-swift:$revision"
        # The default local builder supports --load with the classic image store.
        "${build[@]}" --tag "$tag" --load .
        "${docker_cli[@]}" image save --output "$work/image.tar" "$tag"
        checksum=$(shasum -a 256 "$work/image.tar" | awk '{print $1}')
        ssh -T "$host" "cd '$directory' && ./Tools/update.sh load '$tag' '$checksum'" < "$work/image.tar"
        ;;
    cloud)
        "${build[@]}" --tag "$repository:$revision" --metadata-file "$work/result.json" --push .
        digest=$(jq -er '."containerimage.digest"' "$work/result.json")
        [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || fail "Buildx returned an invalid manifest digest."
        ssh -T "$host" "cd '$directory' && ./Tools/update.sh pull '$repository@$digest'"
        ;;
esac
