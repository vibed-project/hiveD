#!/usr/bin/env bash
#
# acceptance.sh: run hiveD's M1 acceptance test (test/acceptance) against a
# real stack, and remove the stack again.
#
# It builds the Keeper, Drone and hello-tools images, starts compose with the
# cells.yaml overlay and test/acceptance/compose.yaml, issues an operator
# token, builds the hived CLI and the test binary for this machine, and runs
# the test here, where the engine's command line is. Docker 28 or later only:
# local-docker refuses Podman unless Cells may reach the host.
#
#   HIVED_ACCEPTANCE_COUNT   how often to run each test (default 1)
#   HIVED_ACCEPTANCE_RUN     a -test.run pattern (default: all)
#   HIVED_ACCEPTANCE_GO      Go runner; empty means a host toolchain
#                            (default scripts/go-in-podman.sh)
#   HIVED_ACCEPTANCE_KEEP    set to keep the stack running afterwards
#
# The stack uses the fixed names hived-keeper and hived-mind and port 8080, so
# stop another hiveD compose stack first.
set -euo pipefail

cd "$(dirname "$0")/.."
REPO_ROOT="$PWD"

engine="${HIVED_CONTAINER_ENGINE:-docker}"
if [ "${engine}" != docker ]; then
	echo "the acceptance test needs docker (HIVED_CONTAINER_ENGINE=docker)" >&2
	exit 1
fi
export HIVED_CONTAINER_ENGINE=docker
runner="${HIVED_ACCEPTANCE_GO-./scripts/go-in-podman.sh}"
count="${HIVED_ACCEPTANCE_COUNT:-1}"
pattern="${HIVED_ACCEPTANCE_RUN:-.}"
project=hived-acceptance
# Inside the repository, so that a containerised toolchain can read it.
work=".gocache/acceptance"

run_go() {
	if [ -n "${runner}" ]; then
		"${runner}" "$@"
	else
		"$@"
	fi
}

compose() {
	docker compose -p "${project}" \
		-f deploy/compose/docker-compose.yaml \
		-f deploy/compose/cells.yaml \
		-f test/acceptance/compose.yaml \
		--profile mind "$@"
}

cleanup() {
	status=$?
	if [ -n "${HIVED_ACCEPTANCE_KEEP:-}" ]; then
		echo "keeping the stack (HIVED_ACCEPTANCE_KEEP); token in ${work}/token" >&2
		return
	fi
	if [ "${status}" -ne 0 ]; then
		echo "--- Keeper log" >&2
		docker logs --tail 80 hived-keeper >&2 2>&1 || true
	fi
	# Cells are created by the Keeper, not by compose, and the stack's
	# services are attached to their networks. Containers go by label, since
	# compose refuses to run when the stack's variables were never set.
	for label in hived.hive=acceptance com.docker.compose.project="${project}"; do
		for c in $(docker ps -aq --filter label="${label}"); do
			docker rm -f -v "${c}" >/dev/null 2>&1 || true
		done
	done
	for label in hived.hive=acceptance com.docker.compose.project="${project}"; do
		for n in $(docker network ls -q --filter label="${label}"); do
			docker network rm "${n}" >/dev/null 2>&1 || true
		done
	done
	for v in $(docker volume ls -q --filter label=com.docker.compose.project="${project}"); do
		docker volume rm "${v}" >/dev/null 2>&1 || true
	done
	rm -rf "${work}"
}
trap cleanup EXIT

rm -rf "${work}"
mkdir -p "${work}"

echo "--- keys"
run_go go run ./cmd/keeper key generate --out "${work}/keeper.key" >/dev/null
mind_public="$(run_go go run ./cmd/keeper key generate --out "${work}/mind.key" | tr -d '\r' | sed -n 's/^public key: //p')"
if [ -z "${mind_public}" ]; then
	echo "could not generate the mind key" >&2
	exit 1
fi
# The Keeper reads them as root in its container.
chmod 600 "${work}/keeper.key" "${work}/mind.key"

echo "--- images"
docker build -q -f Dockerfile.drone -t localhost/hived-drone:acceptance . >/dev/null

export HIVED_KEEPER_KEY="${REPO_ROOT}/${work}/keeper.key"
export HIVED_MIND_KEY="${REPO_ROOT}/${work}/mind.key"
export HIVED_MIND_PUBLIC_KEY="${mind_public}"
export HIVED_DRONE_IMAGE=localhost/hived-drone:acceptance

echo "--- stack"
compose up -d --build --quiet-pull
ready=
for _ in $(seq 1 90); do
	if curl -fsS http://127.0.0.1:8080/readyz >/dev/null 2>&1; then
		ready=1
		break
	fi
	sleep 1
done
if [ -z "${ready}" ]; then
	echo "the Keeper did not become ready" >&2
	exit 1
fi
docker exec hived-keeper hived-keeper token issue --subject acceptance --all-colonies >"${work}/token"

echo "--- test binaries"
os="$(uname -s | tr '[:upper:]' '[:lower:]')"
arch="$(uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')"
run_go env CGO_ENABLED=0 GOOS="${os}" GOARCH="${arch}" go build -o bin/hived ./cmd/hived
run_go env CGO_ENABLED=0 GOOS="${os}" GOARCH="${arch}" \
	go test -c -tags=acceptance -o bin/acceptance.test ./test/acceptance

echo "--- acceptance test"
# Run from the package directory, as go test would, for its relative paths.
(
	cd test/acceptance
	HIVED_ACCEPTANCE_TOKEN="$(cat "${REPO_ROOT}/${work}/token")" \
		HIVED_ACCEPTANCE_CLI="${REPO_ROOT}/bin/hived" \
		"${REPO_ROOT}/bin/acceptance.test" -test.v -test.count="${count}" \
		-test.run "${pattern}" -test.timeout=30m
)
