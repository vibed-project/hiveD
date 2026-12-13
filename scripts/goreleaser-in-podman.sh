#!/usr/bin/env bash
#
# goreleaser-in-podman.sh — run goreleaser inside a pinned golang container,
# since this development environment has no host Go toolchain.
# Works with podman or docker: see scripts/container-engine.sh.
#
# Usage: scripts/goreleaser-in-podman.sh check
#        scripts/goreleaser-in-podman.sh build --snapshot --clean
#
# Keep GORELEASER_VERSION in sync with the goreleaser-action version pinned
# in .github/workflows/ci.yaml.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
GO_IMAGE="${HIVED_GO_IMAGE:-docker.io/library/golang:1.27}"
GORELEASER_VERSION="${HIVED_GORELEASER_VERSION:-v2.12.7}"

# shellcheck source=scripts/container-engine.sh
. "${REPO_ROOT}/scripts/container-engine.sh"

exec "${ENGINE}" run --rm -t \
	"${ENGINE_ARGS[@]}" \
	-v "${REPO_ROOT}:/src:Z" \
	"${GO_CACHE_ARGS[@]}" \
	-v "${REPO_ROOT}/.gotools:/go/bin:Z" \
	-w /src \
	-e GOWORK=off \
	"${GO_IMAGE}" \
	sh -c "
		go install github.com/goreleaser/goreleaser/v2@${GORELEASER_VERSION} &&
		goreleaser $*
	"
