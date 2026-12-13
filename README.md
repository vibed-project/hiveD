# hiveD

**Status: pre-alpha. v0.2.0 released; M1 complete on `main`, M2 next.** hiveD is a
standalone, open-source control plane that defines, schedules, governs, and
observes AI agents, running them inside isolated sandboxes (vibeD by default)
and giving them durable memory (mindD by default).

The resource API and the `hived` CLI work. A Keeper with an executor
configured also schedules Runs into Cells, can give them access to mindD,
and can serve them models and MCP tools. The Drone, the program
that does an agent's work inside a Cell, is on `main` but not in a release
yet, so with v0.2.0 no agent runs end to end.

> vibeD builds the cells, mindD keeps the memory, hiveD runs the colony.

**Documentation: https://vibed-project.github.io/hiveD/**

See [docs/PROJECT.md](docs/PROJECT.md) for the full design brief and
[docs/adr/](docs/adr/) for the architecture decisions behind it.

## Vocabulary

| Term | Meaning |
|---|---|
| Hive | A hiveD installation (control plane instance). Multi-tenant. |
| Colony | Tenant / isolation boundary. Owns agents, policies, quotas, tool registrations, memory scope root. |
| Agent | A versioned, immutable definition of an agent: instructions, model requirements, tools, memory scopes, policies, resource hints. |
| Worker | One running instance of an Agent, i.e. a Run. "Worker" in prose, `Run` in the API. |
| Cell | The isolated sandbox a Worker runs in. Provisioned by an Executor. |
| Session | Optional grouping of Runs that share conversational context and an episodic memory scope. |
| Tool | A registered capability a Worker may call: an MCP server, a built-in, or a child-agent spawn. |
| Policy | Rules attached to a Colony or Agent: allowlists, budgets, egress, approval gates, data classes. |
| Keeper | The hiveD control plane process itself (API server + controllers). Binary `hived-keeper`. |
| Drone | The runtime binary injected into every Cell that executes the agent loop and talks to the Keeper. Binary `hived-drone`. On `main`, not released yet. |

## What's in v0.2.0

v0.2.0 is the second tagged release and carries the first M1 work packages
on top of the v0.1.0 foundations (resource proto and API, Postgres-backed
store, `hived` CLI, docker-compose dev loop):

- **Authentication and authorization.** The Keeper verifies PASETO tokens
  (ADR-0002), is default deny, and does not start without a signing key
  unless `HIVED_INSECURE_DEV_AUTH=true` is set, as the compose dev stack does
  (see the [Quickstart](website/docs/quickstart.md#authentication)). Operator
  tokens last at most 7 days, and request bodies are size-limited.
- **Colony scoping.** Colony-scoped commands need `--colony`, writes check
  that the referenced Colony, Agent or Run exists, and names must be DNS-1123
  subdomains.
- **Scheduler and `local-docker` Executor.** With `HIVED_EXECUTOR=local-docker`
  the Keeper runs each Run as a hardened container (a Cell), retries lost
  Cells, and enforces cancel and `limits.timeout`.
- **Model Gateway, Tool Broker and mindD access** for Drones (ADR-0006,
  ADR-0007, ADR-0004).

The Drone is not in v0.2.0, so no agent runs end to end with it. `main` has
the Drone, child Runs, `hived logs` and `examples/hello-agent` (see the
Unreleased section of [CHANGELOG.md](CHANGELOG.md)). Upgrading from
v0.1.0 needs configuration changes: see [CHANGELOG.md](CHANGELOG.md). See
[CLAUDE.md](CLAUDE.md) for the full scope/out-of-scope list and
[docs/PROJECT.md](docs/PROJECT.md) for the design brief behind it.

## Architecture

```
                 +-------------------+          +------------------+
   CLI / UI /    |                   |  gRPC    |   Executors      |
   MCP / SDK --->|   hiveD Keeper    |--------->|  vibeD (default) |
                 |  (control plane)  |          |  local-docker    |
                 |                   |          |  (k8s job later) |
                 +----+---------+----+          +--------+---------+
                      |         |                        |
             issues   |         | events/control         | provisions Cell
     capability tokens|         | stream                 v
                      |    +----+--------------------------------+
                      |    |  Cell (sandbox)                     |
                      |    |  hived-drone + agent code           |
                      |    |    |-> model calls  -> hiveD Model Gateway
                      |    |    |-> tool calls   -> hiveD Tool Broker -> MCP servers
                      |    |    |-> memory ops   -> mindD (kv/episodic/semantic/artifact/lease)
                      v    |    |-------------------------------------+
                  mindD <--+
```

The Keeper never executes agent logic. The Drone never makes policy
decisions. Only the Keeper (control plane) and its Postgres-backed
resource API exist in M0 — the Cell, Drone, Executors, and Model Gateway
are M1, and the vibeD Executor is M2. Since v0.2.0 the Keeper can run Cells with `local-docker` and serve
them the Model Gateway and Tool Broker; the Drone is on `main` after v0.2.0.

## Repository layout

```
cmd/keeper/        hived-keeper binary (control plane API server)
cmd/hived/          hived CLI
internal/store/     Postgres-backed resource store
internal/api/       Keeper API handlers (connect-go)
internal/identity/  PASETO issuance and verification
proto/hived/v1alpha1/  resource + service definitions (source of truth)
gen/                generated Go code from proto/ — do not hand-edit
deploy/compose/     local dev docker-compose stack
examples/           runnable examples, starting with hello-agent
test/acceptance/    the M1 acceptance test against a real stack
docs/adr/           architecture decision records
```

## Install

Pre-built binaries for linux, macOS and Windows (amd64 and arm64) are attached
to each [release](https://github.com/vibed-project/hiveD/releases), with
`checksums.txt`. With a Go toolchain:

```bash
go install github.com/vibed-project/hiveD/cmd/hived@latest
```

The Keeper also ships as a container image:

```bash
docker pull ghcr.io/vibed-project/hived-keeper:v0.2.0
```

## Quickstart

```bash
make compose-up      # Keeper + Postgres
make build-cli       # bin/hived
```

Manifests follow a Kubernetes-style envelope (`apiVersion`/`kind`/`metadata`/`spec`):

```bash
cat > colony.yaml <<'EOF'
apiVersion: hived/v1alpha1
kind: Colony
metadata:
  name: acme
spec:
  displayName: Acme Corp
EOF

./bin/hived apply -f colony.yaml
./bin/hived get colonies
```

```bash
cat > agent.yaml <<'EOF'
apiVersion: hived/v1alpha1
kind: Agent
metadata:
  name: greeter
  colony: acme
spec:
  description: says hello
EOF

cat > agentversion.yaml <<'EOF'
apiVersion: hived/v1alpha1
kind: AgentVersion
metadata:
  name: greeter-v1
  colony: acme
spec:
  agent: greeter
  version: v1
  instructions: "Say hello politely."
EOF

./bin/hived apply -f agent.yaml
./bin/hived apply -f agentversion.yaml
./bin/hived --colony acme get agents
./bin/hived --colony acme get agentversions
```

```bash
./bin/hived --colony acme run greeter --name run-1 --input '{"question":"hi"}'
./bin/hived --colony acme get runs
# PHASE is RUN_PHASE_PENDING and stays that way: the compose stack
# configures no executor.
```

`./bin/hived approve run-1` exits non-zero with a "not implemented" message.
That is expected until the Policy engine lands. `./bin/hived logs run-1` needs
a Keeper that runs Cells (`deploy/compose/cells.yaml`).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). All commits require DCO sign-off
(`git commit -s`).

## License

Apache 2.0 — see [LICENSE](LICENSE) and [NOTICE](NOTICE).
