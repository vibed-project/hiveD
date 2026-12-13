#!/usr/bin/env bash
#
# buf-in-podman.sh — run buf (plus the protoc-gen-go / protoc-gen-connect-go
# plugins it shells out to) inside a pinned golang container, since this
# development environment has no host Go toolchain and no local buf install.
# Works with podman or docker: see scripts/container-engine.sh.
#
# Usage: scripts/buf-in-podman.sh generate
#        scripts/buf-in-podman.sh lint
#        scripts/buf-in-podman.sh format --diff --exit-code
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
GO_IMAGE="${HIVED_GO_IMAGE:-docker.io/library/golang:1.27}"

BUF_VERSION="${HIVED_BUF_VERSION:-v1.47.2}"
# Keep these in sync with the google.golang.org/protobuf and
# connectrpc.com/connect versions pinned in go.mod.
PROTOC_GEN_GO_VERSION="${HIVED_PROTOC_GEN_GO_VERSION:-v1.36.12}"
PROTOC_GEN_CONNECT_GO_VERSION="${HIVED_PROTOC_GEN_CONNECT_GO_VERSION:-v1.21.1}"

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
		go install github.com/bufbuild/buf/cmd/buf@${BUF_VERSION} &&
		go install google.golang.org/protobuf/cmd/protoc-gen-go@${PROTOC_GEN_GO_VERSION} &&
		go install connectrpc.com/connect/cmd/protoc-gen-connect-go@${PROTOC_GEN_CONNECT_GO_VERSION} &&
		buf $*
	"
