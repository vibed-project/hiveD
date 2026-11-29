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
