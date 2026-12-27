#!/usr/bin/env bash
#
# test-mind.sh: run hiveD's tests against a real mindD.
#
# Starts Postgres and the mindD image pinned in the compose file, or
# HIVED_MIND_IMAGE, with the compose file's mindD configuration and a
# throwaway signing key, runs the tests tagged "mind", and removes everything
# again.
#
# Defaults suit a machine with no host Go toolchain: the engine of
# HIVED_CONTAINER_ENGINE (podman when installed, otherwise docker), and Go in a
# container (scripts/go-in-podman.sh). With a host toolchain:
#
#   HIVED_MIND_GO= HIVED_MIND_HOST=127.0.0.1 scripts/test-mind.sh
set -euo pipefail

cd "$(dirname "$0")/.."

default_engine="${HIVED_CONTAINER_ENGINE:-}"
if [ -z "${default_engine}" ]; then
	default_engine="$(command -v podman >/dev/null 2>&1 && echo podman || echo docker)"
fi
engine="${HIVED_MIND_ENGINE:-${default_engine}}"
# Empty means: run go directly.
runner="${HIVED_MIND_GO-./scripts/go-in-podman.sh}"
# The name under which the tests reach a port published on this machine.
host="${HIVED_MIND_HOST:-host.containers.internal}"
port="${HIVED_MIND_PORT:-57777}"

# "|| true": with pipefail, a grep that matches nothing would otherwise end the
# script here, before it could say why.
# HIVED_MIND_IMAGE runs another mindD, such as one built from mindD's main.
image="${HIVED_MIND_IMAGE:-$(grep -E '^[[:space:]]+image: ghcr\.io/vibed-project/mindd' deploy/compose/docker-compose.yaml | awk '{print $2}' || true)}"
if [ -z "${image}" ]; then
	echo "no mindD image found in the compose file" >&2
	exit 1
fi

name="hived-mindtest-$$"
# Inside the repository, so that a containerised toolchain can read it.
work=".gocache/${name}"
mkdir -p "${work}"

cleanup() {
	status=$?
	if [ "${status}" -ne 0 ]; then
		echo "--- mindD log" >&2
		"${engine}" logs --tail 30 "${name}" >&2 || true
	fi
	"${engine}" rm -f -v "${name}" "${name}-pg" >/dev/null 2>&1 || true
	"${engine}" network rm "${name}" >/dev/null 2>&1 || true
	rm -rf "${work}"
}
trap cleanup EXIT

run_go() {
	if [ -n "${runner}" ]; then
		"${runner}" "$@"
	else
		"$@"
	fi
}

public_key="$(run_go go run ./cmd/keeper key generate --out "${work}/mind.key" | tr -d '\r' | sed -n 's/^public key: //p')"
if [ -z "${public_key}" ]; then
	echo "could not generate a signing key" >&2
	exit 1
fi

"${engine}" network create "${name}" >/dev/null
"${engine}" run -d --name "${name}-pg" --network "${name}" --network-alias mind-postgres \
	-e POSTGRES_USER=mindd -e POSTGRES_PASSWORD=mindd -e POSTGRES_DB=mindd \
	docker.io/library/postgres:16-alpine >/dev/null
ready=
for _ in $(seq 1 90); do
	# Over TCP: the temporary server of the first start listens only locally.
	if "${engine}" exec "${name}-pg" pg_isready -h 127.0.0.1 -U mindd -d mindd >/dev/null 2>&1; then
		ready=1
		break
	fi
	sleep 1
done
if [ -z "${ready}" ]; then
	echo "postgres did not become ready" >&2
	exit 1
fi

"${engine}" run -d --name "${name}" --network "${name}" -p "127.0.0.1:${port}:7777" \
	-v "${PWD}/deploy/compose/mind.yaml:/etc/mindd/config.yaml:ro,z" \
	-e "MINDD_PG_DSN=postgres://mindd:mindd@mind-postgres:5432/mindd?sslmode=disable" \
	-e "MINDD_AUTH__PASETO__PUBLIC_KEY_HEX=${public_key}" \
	"${image}" >/dev/null

# go test runs in the package directory, so the key path is made relative to it.
# mindD enforces key_prefixes after v0.3.0. Tell the tests so for any image
# but a release up to v0.3.0; HIVED_MIND_KEY_PREFIXES (1 or empty) overrides.
if [ -n "${HIVED_MIND_KEY_PREFIXES+set}" ]; then
	key_prefixes="${HIVED_MIND_KEY_PREFIXES}"
else
	case "${image}" in
	*/mindd:v0.1.* | */mindd:v0.2.* | */mindd:v0.3.0*) key_prefixes= ;;
	*) key_prefixes=1 ;;
	esac
fi

run_go env HIVED_REQUIRE_MIND=1 "HIVED_TEST_MIND_ENDPOINT=http://${host}:${port}" \
	"HIVED_TEST_MIND_KEY_PREFIXES=${key_prefixes}" \
	"HIVED_TEST_MIND_KEY_FILE=../../${work}/mind.key" \
	go test -tags=mind -count=1 -v ./internal/memory/
