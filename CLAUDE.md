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

## Current milestone: none chosen (M2, vibeD and policy, is done)

M0 (foundations) shipped in v0.1.0. M1 (first colony) shipped in v0.3.0: a
Run executes end to end in a Cell and survives losing it, proven by
`make test-acceptance` in CI. M2's first part, the Policy engine and approval
gates, shipped in v0.4.0 and is checked by the same acceptance test. The rest
of M2's scope shipped in v0.5.0: the vibeD Executor
(`internal/executor/vibed`, needs vibeD v0.9.0 or later, checked against a
real vibeD on Kind by `make test-vibed`), egress granted by Policy, and
hiveD's part of the identity design. M2 is done. The next milestone is not
chosen yet: until the user names it, build only fixes and maintenance of what
M0 to M2 shipped. Each change lands as its own PR and leaves `main` green and
demoable.

**M2's scope (shipped):** the vibeD Executor and lane hints (ADR-0003); egress granted by
Policy and enforced by the vibeD Executor (ADR-0009 "Update: egress"); the
Policy engine and approval flow (`hived approve`, `Tool.spec.risk_class` enforced, and the
policy and approval Events ADR-0005 reserves for M2); hiveD's part of the
stack-wide identity design (vibeD ADR-0003): token audiences, `onBehalfOf`,
Run-confined mindD tokens, per-Tool credentials, operator sign-in with OIDC,
and, off by default, SPIFFE and a central PDP (issues #63, #66, #72 to #76;
the token contract is `website/docs/authentication.md`). Decisions stay in the
Keeper: the Drone still makes none.

**Out of scope — do not build these until told the milestone has moved:**
Sessions as a resource, the Keeper's MCP surface, the Python SDK, the Helm
chart, streaming responses in the Model Gateway, a bidi Drone control stream
(Heartbeat polling stays the contract), Postgres LISTEN/NOTIFY for Watch,
OTel export, the run inspector UI, and sibling-Run group messages. If a task
seems to require one of these, stop and flag it rather than reaching past M2.
Check with the user before adding scope, and update this section when the
milestone advances.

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
internal/executor/ Executor interface, contract tests, fake, local-docker, vibed
internal/runs/     Run status reads and version-conditional writes
internal/events/   constructors for the Keeper-emitted Events (ADR-0005)
internal/scheduler/ drives Runs: Cells, attempts, cancel, timeouts
internal/memory/   mindD client, and a Run's memory layout and token grant
internal/gateway/  Model Gateway: request checks, budget, providers (ADR-0006)
internal/policy/   resolves and evaluates Policies for a Run (ADR-0009)
internal/approval/ decides and expires Approvals, keeps the Run's phase in step
internal/obs/      slog + Prometheus + OTel wiring
internal/version/  ldflags-injected version info
proto/hived/v1alpha1/  resource + service definitions — source of truth
gen/               generated Go code from proto/ — never hand-edit
third_party/mindd/ mindD's kv and episodic protos, vendored unmodified
third_party/vibed/ vibeD's OpenAPI definition, vendored unmodified
scripts/           check-import-boundary.sh, go-in-podman.sh,
                   buf-in-podman.sh, goreleaser-in-podman.sh
deploy/compose/    local dev docker-compose stack
examples/          hello-agent: manifests, a fake script, an MCP server
test/acceptance/   acceptance test of M1 and M2 Policy (tag acceptance), run by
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
