# podman or docker. The scripts read the same variable, see
# scripts/container-engine.sh.
HIVED_CONTAINER_ENGINE ?= $(shell command -v podman >/dev/null 2>&1 && echo podman || echo docker)
export HIVED_CONTAINER_ENGINE

GO      := ./scripts/go-in-podman.sh go
COMPOSE := $(HIVED_CONTAINER_ENGINE) compose -f deploy/compose/docker-compose.yaml

# buf and goreleaser run from the host when installed, otherwise through the
# pinned golang container (this environment has no host Go toolchain).
BUF        := $(shell command -v buf 2>/dev/null || echo ./scripts/buf-in-podman.sh)
GORELEASER := ./scripts/goreleaser-in-podman.sh

# Postgres for `make test-integration`; override to point elsewhere.
HIVED_TEST_PG_DSN ?= postgres://hived:hived@host.containers.internal:5432/hived?sslmode=disable

# Build metadata injected into internal/version. A plain `make build` should
# report something traceable, not the bare "dev" default.
MODULE     := github.com/vibed-project/hiveD
VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT     ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS    := -s -w \
	-X $(MODULE)/internal/version.Version=$(VERSION) \
	-X $(MODULE)/internal/version.Commit=$(COMMIT) \
	-X $(MODULE)/internal/version.BuildDate=$(BUILD_DATE)

.PHONY: build build-cli build-all
build:
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/hived-keeper ./cmd/keeper

build-cli:
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/hived ./cmd/hived

build-all: build build-cli

.PHONY: test test-race test-integration
test:
	$(GO) test ./... -short -count=1

test-race:
	CGO_ENABLED=1 $(GO) test -race -short -count=1 ./...

# Requires a reachable Postgres (`make compose-up`). HIVED_REQUIRE_PG makes an
# unreachable one fail instead of skipping, so this target cannot report a
# false green. host.containers.internal is how the toolchain container reaches
# a Postgres published on the host.
test-integration:
	HIVED_TEST_PG_DSN="$(HIVED_TEST_PG_DSN)" HIVED_REQUIRE_PG=1 \
		$(GO) test -tags=integration -count=1 ./internal/store/... ./internal/api/...

# Runs the local-docker executor against a real engine (Docker 28+ or Podman).
# The test binary is built in the toolchain container for this machine and run
# here, where the engine socket is. For Podman, point the socket variable at
# `podman machine inspect --format '{{.ConnectionInfo.PodmanSocket.Path}}'`.
HIVED_TEST_ENGINE_SOCKET ?= /var/run/docker.sock
HOST_OS   = $(shell uname -s | tr '[:upper:]' '[:lower:]')
HOST_ARCH = $(shell uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')

.PHONY: test-executor
test-executor:
	./scripts/go-in-podman.sh env CGO_ENABLED=0 GOOS=$(HOST_OS) GOARCH=$(HOST_ARCH) \
		go test -c -tags=engine -o bin/executor.test ./internal/executor/localdocker
	HIVED_TEST_ENGINE_SOCKET="$(HIVED_TEST_ENGINE_SOCKET)" HIVED_REQUIRE_ENGINE=1 \
		./bin/executor.test -test.v -test.timeout=9m

# Runs the memory client against a real mindD (the image pinned in the compose
# file), which the script starts and removes. See scripts/test-mind.sh.
.PHONY: test-mind
test-mind:
	./scripts/test-mind.sh

# The M1 acceptance test against a real stack, which the script starts and
# removes (Docker only). See scripts/acceptance.sh.
.PHONY: test-acceptance test-vibed
test-acceptance:
	HIVED_CONTAINER_ENGINE=docker ./scripts/acceptance.sh

# The vibeD Executor against a real vibeD on Kind. VIBED_SRC names a vibeD
# checkout (default ../vibeD).
test-vibed:
	./scripts/vibed-cluster.sh

.PHONY: lint boundary
lint: boundary
	$(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...

boundary:
	./scripts/check-import-boundary.sh

.PHONY: proto proto-lint proto-check
proto:
	$(BUF) generate

proto-lint:
	$(BUF) lint
	$(BUF) format --diff --exit-code

proto-check: proto
	git diff --exit-code gen/

# The vibeD client, generated from the vendored OpenAPI definition. Keep the
# version in sync with go.mod's github.com/oapi-codegen/runtime.
OAPI_CODEGEN := github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.9.0

.PHONY: vibed-client vibed-client-check
vibed-client:
	$(GO) run $(OAPI_CODEGEN) -config internal/executor/vibed/vibedapi/oapi-codegen.yaml third_party/vibed/api/openapi.yaml

vibed-client-check: vibed-client
	git diff --exit-code internal/executor/vibed/vibedapi/

.PHONY: tidy
tidy:
	$(GO) mod tidy

.PHONY: image
image:
	$(HIVED_CONTAINER_ENGINE) build -t localhost/hived:dev .

.PHONY: release-check release-snapshot
# Validate .goreleaser.yaml without publishing anything.
release-check:
	$(GORELEASER) check

# Build every release artifact locally, exactly as a tag build would, but
# without touching GitHub. Output lands in ./dist.
release-snapshot:
	$(GORELEASER) build --snapshot --clean

.PHONY: compose-up compose-down compose-logs
compose-up:
	$(COMPOSE) up -d --build

compose-down:
	$(COMPOSE) down -v

compose-logs:
	$(COMPOSE) logs -f

.PHONY: migrate-up migrate-status
migrate-up:
	./bin/hived-keeper migrate up

migrate-status:
	./bin/hived-keeper migrate status

.PHONY: clean
clean:
	rm -rf bin/
