# shellcheck shell=bash disable=SC2034 # the arrays are used by the scripts that source this
#
# container-engine.sh: sourced by the scripts that run a toolchain in a
# container (go-in-podman.sh, buf-in-podman.sh, goreleaser-in-podman.sh). It
# picks the container engine and the arguments that make podman and docker
# behave alike. Despite those scripts' names, both engines work.
#
#   HIVED_CONTAINER_ENGINE  podman or docker. Default: podman when it is
#                           installed, otherwise docker.
#   HIVED_PODMAN_NETWORK    overrides the podman network (see below).
#
# It sets:
#
#   ENGINE          the engine's command
#   ENGINE_ARGS     arguments for `run`: user, network, host name
#   GO_CACHE_ARGS   mounts and environment for the Go build and module caches
#
# The toolchain container must reach ports published on this machine's
# loopback interface as host.containers.internal: that is how the integration
# tests find a Postgres or a mindD started next to them.

REPO_ROOT="${REPO_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"

ENGINE="${HIVED_CONTAINER_ENGINE:-}"
if [ -z "${ENGINE}" ]; then
	if command -v podman >/dev/null 2>&1; then
		ENGINE=podman
	elif command -v docker >/dev/null 2>&1; then
		ENGINE=docker
	else
		echo "no container engine: install podman or docker, or set HIVED_CONTAINER_ENGINE" >&2
		exit 1
	fi
fi

case "${ENGINE}" in
podman)
	# Rootless podman runs the container's root as the calling user, so the
	# files it writes into the mounts belong to that user.
	network="${HIVED_PODMAN_NETWORK:-}"
	if [ -z "${network}" ]; then
		major="$(podman version --format '{{.Client.Version}}' 2>/dev/null | cut -d. -f1)"
		if [ "${major:-0}" -ge 6 ] 2>/dev/null; then
			# Podman 6 removed slirp4netns. pasta reaches the host's
			# loopback only when it is mapped, here to the address podman
			# gives host.containers.internal.
			network="pasta:--map-host-loopback,169.254.1.2"
		else
			network="slirp4netns:allow_host_loopback=true"
		fi
	fi
	ENGINE_ARGS=(--network "${network}")
	;;
docker)
	# Docker's daemon runs containers as root, so run as the calling user to
	# keep the build output and caches owned by them. The host network makes
	# the host's loopback reachable, under the name podman would use. Linux
	# only: Docker Desktop's host network is the virtual machine's.
	ENGINE_ARGS=(
		--user "$(id -u):$(id -g)"
		-e HOME=/tmp
		--network host
		--add-host host.containers.internal:127.0.0.1
	)
	;;
*)
	echo "HIVED_CONTAINER_ENGINE must be podman or docker, not ${ENGINE}" >&2
	exit 1
	;;
esac

mkdir -p "${REPO_ROOT}/.gocache" "${REPO_ROOT}/.gomodcache" "${REPO_ROOT}/.gotools"

# Outside GOPATH, so that a non-root user can use them too: a mount inside
# /go/pkg makes docker create /go/pkg as root, and Go keeps its checksum
# database there.
GO_CACHE_ARGS=(
	-v "${REPO_ROOT}/.gocache:/cache/go-build:Z"
	-v "${REPO_ROOT}/.gomodcache:/cache/mod:Z"
	-e GOCACHE=/cache/go-build
	-e GOMODCACHE=/cache/mod
)
