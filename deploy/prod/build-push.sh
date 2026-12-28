#!/usr/bin/env bash
# Build the prod linux/amd64 image and push it to Azure Container Registry.
#
# Usage:
#   export ACR_LOGIN_SERVER=myregistry.azurecr.io
#   ./deploy/prod/build-push.sh
#
# Optional:
#   IMAGE_REPO=sov TAG=latest PLATFORM=linux/amd64 CONTAINER_CLI=podman
#   SKIP_LOGIN=1   reuse an existing `podman/docker login` session
set -euo pipefail

: "${ACR_LOGIN_SERVER:?Set ACR_LOGIN_SERVER, e.g. export ACR_LOGIN_SERVER=myregistry.azurecr.io}"

IMAGE_REPO="${IMAGE_REPO:-sov}"
TAG="${TAG:-latest}"
PLATFORM="${PLATFORM:-linux/amd64}"
CLI="${CONTAINER_CLI:-}"
if [ -z "$CLI" ]; then
    if command -v podman >/dev/null 2>&1; then
        CLI=podman
    elif command -v docker >/dev/null 2>&1; then
        CLI=docker
    else
        echo "error: neither podman nor docker found; set CONTAINER_CLI" >&2
        exit 1
    fi
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO_ROOT"

VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
IMAGE="${ACR_LOGIN_SERVER}/${IMAGE_REPO}:${TAG}"

echo "Using ${CLI}; building ${IMAGE} (${PLATFORM}, version ${VERSION})"
if [ "${SKIP_LOGIN:-0}" = "1" ]; then
    echo "Skipping registry login (SKIP_LOGIN=1)"
elif [ "$CLI" = "podman" ] && "$CLI" login --get-login "$ACR_LOGIN_SERVER" >/dev/null 2>&1; then
    echo "Already logged in to ${ACR_LOGIN_SERVER}"
else
    "$CLI" login "$ACR_LOGIN_SERVER"
fi

BUILD_FORMAT_ARGS=()
if [ "$(basename "$CLI")" = "podman" ]; then
    # Podman's default OCI format drops Dockerfile HEALTHCHECK; use docker format.
    BUILD_FORMAT_ARGS=(--format docker)
fi

"$CLI" build \
    "${BUILD_FORMAT_ARGS[@]}" \
    --platform "$PLATFORM" \
    --build-arg "VERSION=${VERSION}" \
    -t "$IMAGE" \
    "$REPO_ROOT"
"$CLI" push "$IMAGE"
echo "Pushed ${IMAGE}"
