#!/usr/bin/env bash
#
# vibed-cluster.sh: run the vibeD Executor's tests against a real vibeD on a
# Kind cluster, then remove the cluster.
#
# It creates the cluster, installs agent-sandbox, builds vibeD's images from a
# vibeD checkout, installs vibeD's chart with test/vibed/values.yaml (jobs, an
# egress allowlist, an API key), starts a Service the test Cells may reach,
# and runs internal/executor/vibed with the vibedcluster tag. Needs docker,
# kind, kubectl and helm.
#
#   VIBED_SRC              vibeD checkout (default ../vibeD). Use the commit
#                          third_party/vibed/README.md names.
#   HIVED_VIBED_CLUSTER    Kind cluster name (default hived-vibed)
#   HIVED_VIBED_KEEP       set to keep the cluster afterwards
#   HIVED_VIBED_RUN        a -test.run pattern (default: all)
#   HIVED_VIBED_GO         Go runner; empty means a host toolchain
#                          (default scripts/go-in-podman.sh)
set -euo pipefail

cd "$(dirname "$0")/.."
src="$(cd "${VIBED_SRC:-../vibeD}" && pwd)"
cluster="${HIVED_VIBED_CLUSTER:-hived-vibed}"
pattern="${HIVED_VIBED_RUN:-.}"
runner="${HIVED_VIBED_GO-./scripts/go-in-podman.sh}"
agent_sandbox="${AGENT_SANDBOX_VERSION:-v0.5.2}"
port=18090
export HIVED_CONTAINER_ENGINE=docker

for tool in docker kind kubectl helm; do
	command -v "${tool}" >/dev/null || { echo "vibed-cluster.sh needs ${tool}" >&2; exit 1; }
done
# shellcheck disable=SC2016 # the backticks are literal
want="$(sed -n 's/.*(commit `\([0-9a-f]*\)`).*/\1/p' third_party/vibed/README.md)"
have="$(git -C "${src}" rev-parse HEAD 2>/dev/null || true)"
if [ -n "${want}" ] && [ "${have}" != "${want}" ]; then
	echo "warning: ${src} is at ${have:-an unknown commit}, third_party/vibed is from ${want}" >&2
fi

pf=""
cleanup() {
	status=$?
	[ -n "${pf}" ] && kill "${pf}" 2>/dev/null || true
	if [ "${status}" -ne 0 ]; then
		kubectl get pods -A || true
		kubectl get vibedjobs -A -o wide || true
		kubectl logs -n vibed-system deploy/vibed-controller --tail=80 || true
		kubectl logs -n vibed-system deploy/vibed --tail=80 || true
	fi
	if [ -n "${HIVED_VIBED_KEEP:-}" ]; then
		echo "keeping cluster ${cluster} (HIVED_VIBED_KEEP)" >&2
	else
		kind delete cluster --name "${cluster}" >/dev/null 2>&1 || true
	fi
	exit "${status}"
}
trap cleanup EXIT

kind create cluster --name "${cluster}" --wait 120s
kubectl config use-context "kind-${cluster}" >/dev/null

base="https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${agent_sandbox}"
kubectl apply --server-side -f "${base}/sandbox.yaml" >/dev/null
kubectl apply --server-side -f "${base}/extensions.yaml" >/dev/null
kubectl wait --for=condition=Established --timeout=90s \
	crd/sandboxes.agents.x-k8s.io crd/sandboxclaims.extensions.agents.x-k8s.io >/dev/null

images=(
	"vibed:Dockerfile"
	"vibed-controller:cmd/vibed-controller/Dockerfile"
	"vibed-egress-authz:cmd/vibed-egress-authz/Dockerfile"
	"vibed-egress-proxy:deploy/egress-proxy/Dockerfile"
)
for b in "${images[@]}"; do
	name="${b%%:*}"
	docker build -q -t "localhost/${name}:dev" -f "${src}/${b#*:}" "${src}" >/dev/null
	kind load docker-image "localhost/${name}:dev" --name "${cluster}" >/dev/null
done
docker build -q -t localhost/hived-vibed-test:dev test/vibed >/dev/null
kind load docker-image localhost/hived-vibed-test:dev --name "${cluster}" >/dev/null

kubectl apply -f test/vibed/echo.yaml >/dev/null
token="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
kubectl create namespace vibed-system >/dev/null
kubectl create secret generic vibed-hived-it -n vibed-system --from-literal=api-key="${token}" >/dev/null
kubectl apply --server-side -f "${src}/deploy/helm/vibed/crds/" >/dev/null
helm install vibed "${src}/deploy/helm/vibed" -n vibed-system \
	-f "${src}/deploy/helm/vibed/values-kind.yaml" -f test/vibed/values.yaml \
	--wait --timeout 5m
kubectl wait -n hived-it --for=condition=Ready pod/echo --timeout=120s >/dev/null

kubectl port-forward -n vibed-system svc/vibed "${port}:8080" >/dev/null 2>&1 &
pf=$!
for _ in $(seq 1 30); do
	curl -sf "http://localhost:${port}/healthz" >/dev/null && break
	sleep 1
done

${runner:+"${runner}"} env \
	HIVED_TEST_VIBED_URL="http://localhost:${port}" \
	HIVED_TEST_VIBED_TOKEN="${token}" \
	HIVED_TEST_VIBED_IMAGE=localhost/hived-vibed-test:dev \
	HIVED_TEST_VIBED_SERVICE=hived-it/echo:8080 \
	HIVED_TEST_VIBED_REQUIRE=1 \
	go test -tags vibedcluster -count=1 -v -timeout 10m -run "${pattern}" ./internal/executor/vibed/
