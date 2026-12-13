# hiveD

Read [docs/PROJECT.md](docs/PROJECT.md) first — it is the full design brief and the
source of truth for architecture questions this file doesn't answer. Read
[docs/adr/](docs/adr/) for decisions that go deeper than PROJECT.md on a
specific topic (identity/tokens, the vibeD executor contract, mindD usage).

## What this repo is

hiveD is a standalone control plane that defines, schedules, governs and
observes AI agents, running them in isolated sandboxes (vibeD by default)
and giving them durable memory (mindD by default). Vocabulary is normative —
use these words exactly, in code, docs, and UI, not synonyms:

| Term | Meaning |
|---|---|
| Hive | A hiveD installation (control plane instance). Multi-tenant. |
| Colony | Tenant / isolation boundary. |
| Agent | A versioned, immutable definition of an agent. |
| Run ("Worker" in prose) | One running instance of an Agent. |
| Cell | The isolated sandbox a Run executes in. |
| Session | Optional grouping of Runs sharing context and episodic memory. |
| Tool | A registered capability a Run may call. |
| Policy | Rules attached to a Colony or Agent. |
| Keeper | The control plane process. Binary `hived-keeper`. |
| Drone | The per-Cell runtime binary. Binary `hived-drone`. |

## Current milestone: M1 (first colony)

M0 (foundations) shipped in v0.1.0, and v0.2.0 carries the first M1 work
packages. M1 makes a Run actually
execute, one work package at a time; each lands as its own PR and leaves
`main` green and demoable.

**In scope:** the Scheduler; the Executor interface with a `local-docker`
implementation (raw Engine API over a unix socket, works on podman and
docker); the `hived-drone` binary with the default agent loop,
checkpoint/resume and the Drone ↔ Keeper contract (`DroneService`); the
Model Gateway (OpenAI-compatible in, OpenAI-compatible out, plus a `fake`
provider for tests); the Tool Broker with one MCP server, the built-in
`spawn_run` and `wait_run`, and `AGENT` Tools; real PASETO v4.public issuance and verification (ADR-0002);
mindD kv + episodic via vendored proto and a hand-written connect client
(ADR-0004); the `Tool` resource; `hived logs --follow`; `examples/hello-agent`.
**Definition of done:** kill the Cell mid-run and the Run resumes from its
last checkpoint in a new Cell.

**Out of scope — do not build these until told the milestone has moved:**
the vibeD executor and lane hints, the Policy engine and approval flow
(`hived approve` stays a stub; `Tool.spec.risk_class` is stored, not
enforced), Sessions as a resource, the Keeper's MCP surface, the Python
SDK, the Helm chart, streaming responses in the Model Gateway, a bidi
Drone control stream (Heartbeat polling is the M1 contract), Postgres
LISTEN/NOTIFY for Watch (the poller is sufficient for the Scheduler),
OTel export, and the run inspector UI. If a task seems to require one of
these, stop and flag it rather than reaching past M1 — check with the user
before adding scope, and update this section when the milestone advances.

## Invariants

- Never make policy decisions in the Drone.
- Never execute agent logic in the Keeper.
- AgentVersion specs are immutable after creation; re-applying an identical
  spec is a no-op success, applying a *different* spec to an existing
  version is rejected.
- Events are append-only — no update, no delete.
- This module stays self-contained: no imports of sibling
  `github.com/vibed-project/*` modules, which now includes mindD. Enforced by
  `scripts/check-import-boundary.sh` in CI (`make boundary`). Cross-repo
  integration goes through an interface + generated client, never a direct
  module import.

## Build and test

**There is no host Go toolchain in this environment.** Every build/test
target runs inside a `golang:1.27` container via `scripts/go-in-podman.sh`,
on podman or docker (`HIVED_CONTAINER_ENGINE`, see
`scripts/container-engine.sh`). Use `make build` / `make test` / `make lint` — do not suggest bare
`go build`/`go test` unless the user has confirmed they have a working host
toolchain. If you must run `go` directly, set `GOWORK=off` first (this repo
is deliberately not part of the sibling `go.work` at the workspace root —
see ADR-0004).

## Layout map

```
cmd/keeper/       hived-keeper binary: serve | migrate | version
cmd/hived/         hived CLI (Cobra)
cmd/drone/         hived-drone binary, the runtime inside a Cell
internal/store/    Postgres resource store: apply/get/list/watch, migrations
internal/api/      Keeper API handlers (connect-go), one file per resource kind
internal/identity/ PASETO issuance and verification (ADR-0002)
internal/broker/   Tool Broker: allowlist, call records, MCP client (ADR-0007)
internal/drone/    the Drone: agent loop, checkpoint and resume (ADR-0008)
internal/config/   env-driven Keeper config
internal/executor/ Executor interface, contract tests, fake and local-docker
internal/runs/     Run status reads and version-conditional writes
internal/events/   constructors for the Keeper-emitted Events (ADR-0005)
internal/scheduler/ drives Runs: Cells, attempts, cancel, timeouts
internal/memory/   mindD client, and a Run's memory layout and token grant
internal/gateway/  Model Gateway: request checks, budget, providers (ADR-0006)
internal/obs/      slog + Prometheus + OTel wiring
internal/version/  ldflags-injected version info
proto/hived/v1alpha1/  resource + service definitions — source of truth
gen/               generated Go code from proto/ — never hand-edit
third_party/mindd/ mindD's kv and episodic protos, vendored unmodified
scripts/           check-import-boundary.sh, go-in-podman.sh,
                   buf-in-podman.sh, goreleaser-in-podman.sh
deploy/compose/    local dev docker-compose stack
examples/          hello-agent: manifests, a fake script, an MCP server
test/acceptance/   M1 acceptance test (tag acceptance), run by
                   scripts/acceptance.sh / make test-acceptance (Docker)
```

## Codegen

`proto/` is the source of truth; `gen/` is generated by `make proto` (buf +
connect-go) and checked into git. Never hand-edit anything under `gen/`.
CI fails on drift (`buf generate && git diff --exit-code gen/`), so always
run `make proto` after touching a `.proto` file and commit the result.

## Conventions

- Logging: `slog`, structured fields, no `fmt.Println` in library code.
- Errors: wrap with `%w` and enough context to debug without a stack trace;
  don't swallow errors silently.
- Every behavior change comes with a test. Prefer table-driven tests.
- No third-party agent frameworks in the core (they're user code inside a
  Cell, not a hiveD dependency).
- Write in plain prose; no em dashes in docs or comments.

## Docs

Every PR that adds or changes user-visible behaviour (a `feat`, or a `fix`
that changes how something is used, configured, deployed or what it outputs)
updates the website docs in `website/docs/` (and `website/sidebars.ts` for a
new page) in the same PR. If no docs change is needed, say why in the PR
description. Say whether a change is in a release or only on `main`, and keep
`website/docs/roadmap.md` in step with it.

Architecture decisions that establish a cross-cutting contract — identity
and token shape, the vibeD executor contract, mindD usage, the event
schema, the policy language, API style — belong in `docs/adr/` as a new or
updated ADR, not just a code comment. See `docs/adr/README.md` for the
convention and the current index.
