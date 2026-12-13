# hiveD

**Status: pre-alpha. v0.3.0 released: M1 complete, M2 under way.** hiveD is a
standalone, open-source control plane that defines, schedules, governs, and
observes AI agents, running them inside isolated sandboxes (vibeD by default)
and giving them durable memory (mindD by default).

The resource API and the `hived` CLI work. A Keeper with an executor
configured schedules Runs into Cells, gives them access to mindD, and serves
them models and MCP tools. The Drone, the program that does an agent's work
inside a Cell, runs the agent loop there, so since v0.3.0 an agent runs end
to end and survives losing its Cell.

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
| Drone | The runtime binary injected into every Cell that executes the agent loop and talks to the Keeper. Binary `hived-drone`. Since v0.3.0. |

## What's in v0.3.0

v0.3.0 is the third tagged release. It completes M1 on top of v0.2.0
(authentication, Colony scoping, the Scheduler and `local-docker` Executor,
the Model Gateway, Tool Broker and mindD access) and v0.1.0 (resource proto
and API, Postgres-backed store, `hived` CLI, docker-compose dev loop):

- **The Drone** (ADR-0008). It runs the agent loop in a Cell, saves a
  checkpoint to mindD after every model reply, and resumes from it in a new
  Cell without asking the model again or running a tool twice.
- **Child Runs.** `spawn_run`, `wait_run` and `AGENT` Tools let a Run start
  child Runs and wait for their results.
- **`hived logs`**, with `--follow`, shows the output of a Run's Cells.
- **`examples/hello-agent`** and the acceptance test
  (`make test-acceptance`), which kills Cells mid-run and checks the Run
  resumes.
- **The `Policy` resource** (ADR-0009), the first M2 step: stored and
  validated, not enforced yet.
- **Signed releases**: the Keeper and Drone images and `checksums.txt` are signed with
  Sigstore cosign.

Upgrading from v0.2.0 needs no migration: see [CHANGELOG.md](CHANGELOG.md).
See [CLAUDE.md](CLAUDE.md) for the current milestone's scope and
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
resource API exist in M0. The Cell, Drone, `local-docker` Executor, Model
Gateway and Tool Broker are M1, complete in v0.3.0. Policy and the vibeD
Executor are M2.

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
test/acceptance/    the acceptance test (M1, and M2's Policies) against a real stack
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
docker pull ghcr.io/vibed-project/hived-keeper:v0.3.1
docker pull ghcr.io/vibed-project/hived-drone:v0.3.1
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

In v0.3.x `./bin/hived approve run-1` exits non-zero with a "not implemented"
message. On `main` it decides tool calls a Policy holds, by Approval name. `./bin/hived logs run-1` needs
a Keeper that runs Cells (`deploy/compose/cells.yaml`).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). All commits require DCO sign-off
(`git commit -s`).

## License

Apache 2.0 — see [LICENSE](LICENSE) and [NOTICE](NOTICE).
