# Local dev compose stack

```bash
make compose-up      # Keeper + Postgres, default profile
make compose-logs
make compose-down
```

Uses `podman compose` (see the Makefile's `COMPOSE` variable) since this
project's dev workflow assumes podman, not Docker — see
[CONTRIBUTING.md](../../CONTRIBUTING.md). If you use Docker instead, the
same compose file works with `docker compose -f deploy/compose/docker-compose.yaml ...`.

Once `keeper` reports healthy:

```bash
curl localhost:8080/healthz
curl localhost:8080/readyz
curl localhost:9090/metrics
```

## The `mind` profile

mindD is hiveD's memory service
([ADR-0004](../../docs/adr/ADR-0004-mind-memory-usage.md)). The `mind`
profile starts a pinned mindD release with its own Postgres. `make
compose-up` does not start it, and the Keeper in this stack does not use it,
because the stack configures no executor.

mindD verifies tokens with the public half of a mind signing key and does not
start without it. Create a key, which must not be the Keeper's own signing
key, and pass the public key it prints:

```bash
hived-keeper key generate --out mind.key      # prints "public key: <hex>"
export HIVED_MIND_PUBLIC_KEY=<hex>
podman compose -f deploy/compose/docker-compose.yaml --profile mind up -d mind
```

Its configuration is [`mind.yaml`](./mind.yaml). Keep
`tenant_isolation: true`: without it every Colony can read every other
Colony's memory. gRPC is published on `127.0.0.1:7777`, without TLS.

`make test-mind` runs hiveD's tests against the same image and configuration,
using its own containers and a throwaway key.

**Development only.** The database password is public and nothing is
encrypted in transit.

## Running Cells: `cells.yaml`

The base file runs a Keeper that executes nothing. The overlay `cells.yaml`
turns the Scheduler on, so that a Run gets a Cell, with the Drone in it, a
Model Gateway with the built-in `fake` model, and mindD for the Drone's
checkpoint. **Development only.**

It needs two signing keys and the Drone image on the engine. The mind key must
not be the Keeper's, and mindD is given only its public half:

```bash
hived-keeper key generate --out keeper.key
hived-keeper key generate --out mind.key          # prints "public key: <hex>"

export HIVED_KEEPER_KEY=$PWD/keeper.key
export HIVED_MIND_KEY=$PWD/mind.key
export HIVED_MIND_PUBLIC_KEY=<hex>
export HIVED_DRONE_IMAGE=ghcr.io/vibed-project/hived-drone:latest   # or one you built
docker compose -f deploy/compose/docker-compose.yaml -f deploy/compose/cells.yaml \
  --profile mind up -d --build
```

Cells are created on the engine, not by compose, so the engine must already
have the Drone image (`docker build -f Dockerfile.drone -t hived-drone .`).

What the overlay changes, and what that costs:

- **The Keeper holds the engine socket**, which is equivalent to root on the
  engine host. It runs as root because the released image's unprivileged user
  cannot use the socket. Point `HIVED_ENGINE_SOCKET_HOST` at a Podman socket if
  that is your engine; the Keeper then needs `HIVED_ENGINE_ALLOW_HOST_ACCESS`.
- **Real tokens**: `HIVED_INSECURE_DEV_AUTH` is turned off, so the API needs an
  operator token: `docker exec hived-keeper hived-keeper token issue --subject me --all-colonies`.
- **The Keeper and mindD get fixed container names**, `hived-keeper` and
  `hived-mind`, which Cells use to reach them. Cells can reach every port those
  containers listen on.
- **No tool servers**: set `HIVED_TOOL_ENDPOINTS` to let Runs call MCP tools.
- **Logs**: `hived logs <run> --follow` prints every attempt's Cell. Stopped
  Cells are removed when the Run ends; export `HIVED_CELL_RETENTION` (such as
  `10m`) before `up` to read them afterwards.
- **The fake model** answers `done` unless `HIVED_MODEL_FAKE_SCRIPT` names a
  JSON script (format in `examples/hello-agent/README.md`). Set
  `spec.model.provider` to `fake` in the AgentVersion.
- **Each Cell gets a network of its own**, and keeps it while it is kept.
  Docker's default address pools hold about 30 networks, which bounds how many
  Cells, running and retained, one host can have. Add pools to the daemon's
  `default-address-pools`, or keep `HIVED_CELL_RETENTION` short.

`make test-acceptance` (Docker only) starts this stack with
`test/acceptance/compose.yaml` on top, runs M1's acceptance test against it,
and removes it again.
