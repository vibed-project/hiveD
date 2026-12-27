# Security Policy

hiveD is a control plane for running AI agents with an explicit identity,
policy, and audit model, see [docs/PROJECT.md](docs/PROJECT.md) sections 1 to 3.
This document covers how to report a vulnerability and the security model
the project is being built around. **hiveD is pre-alpha**: v0.5.0 is the latest
tag, and M1 and M2 are complete. Token issuance and verification
are implemented. Since v0.4.0 Policies are enforced, approval gates included;
in v0.3.x they were stored but not enforced. Since v0.5.0 the vibeD Executor
enforces the egress a Policy grants; `local-docker` cannot enforce it. See [docs/adr/](docs/adr/) for what is drafted versus
built, and treat this document as a statement of intent as much as current
behavior.

## Reporting a Vulnerability

**Please do not open a public GitHub issue for security vulnerabilities.**

Report suspected vulnerabilities privately to the maintainers via
[GitHub's private security advisory](https://github.com/vibed-project/hiveD/security/advisories/new)
("Report a vulnerability"). That is the only private channel we monitor.

If you cannot use GitHub Security Advisories, open a public issue that says
only that you have a security report and asks for a private contact — no
details, no reproduction steps — and a maintainer will follow up privately.

Please include, where you can:

- A description of the issue and the impact you believe it has
- The affected component(s) — e.g. `hived-keeper`, `hived-drone`, `hived` CLI
- Steps to reproduce, or a proof of concept
- The version / commit you tested against and relevant configuration

We aim to acknowledge a report within a few business days and will keep you
updated as we investigate. Please give us a reasonable window to release a
fix before any public disclosure. We are happy to credit reporters in the
advisory unless you prefer to remain anonymous.

## Supported Versions

hiveD is experimental and pre-1.0. Security fixes land on `main` and ship in
the next tagged release; there are no backports to earlier tags.

| Version | Supported |
|---------|-----------|
| `main` | ✅ |
| `v0.5.x` (latest tag) | ✅ |
| Older tags | ❌ |

### Verifying releases

Since v0.3.0, releases sign the Keeper and Drone images and `checksums.txt`
with Sigstore cosign (keyless). The certificate identity is
`https://github.com/vibed-project/hiveD/.github/workflows/ci.yaml@refs/tags/<tag>`
with issuer `https://token.actions.githubusercontent.com`; images built from
`main` carry `…@refs/heads/main`. See the
[quickstart](website/docs/quickstart.md#install-the-cli) for the commands.

### Known gap in v0.1.0 (fixed in v0.2.0)

In v0.1.0, `List` was not tenant-scoped when `options.colony` was empty: it
returned every Colony's resources, and `Principal.Colony` was not read
anywhere. Since v0.2.0 every colony-scoped RPC resolves its colony from the
caller's Principal (see CHANGELOG, 0.2.0). A colony-bound principal
cannot read or write another Colony, and no request can list across
colonies. v0.1.0 also has no authentication at all: do not expose a v0.1.0
Keeper to untrusted callers. v0.2.0 verifies tokens, described below.

## Security Model

### Identity and capability tokens

The Keeper is the sole issuer of PASETO v4.public tokens (ADR-0002). Since
v0.2.0, every RPC needs an explicit authorization rule, operator tokens are
confined to one Colony unless issued for all, and Cell tokens are confined to
their own Run and attempt. The Keeper does not start without a signing key
unless `HIVED_INSECURE_DEV_AUTH=true`, which accepts every request and is for
local development only. The compose dev stack turns it on and publishes the
Keeper on loopback only. v0.1.0 accepts every request.

Limits of the current implementation:

- The Keeper does not terminate TLS. Put TLS in front of it before sending
  tokens over any network.
- Operator tokens last at most 7 days, and the Keeper rejects any issued for
  longer.
- With `HIVED_OIDC_ISSUER` set (since v0.5.0), OIDC tokens from
  that issuer are operator credentials too, and the issuer then decides who
  is an operator of which Colony, through the `hived_colonies` claim. Give
  that claim only to the people who should manage a Colony, and `*` only to
  hive administrators: a hive-wide person can do anything a hive-wide
  operator token can. The Keeper trusts the issuer's published keys over
  TLS, so the issuer must use `https` (plain `http` only on loopback).
  Revoking a person at the issuer takes effect when their current token
  expires, so keep token lifetimes short. `hived login` keeps tokens,
  including a refresh token, in the user's config directory with mode
  0600.
- There is no per-token revocation. Removing a signing key from the trusted
  set, followed by a restart, invalidates every token it signed.
- Anyone who can read the signing key can issue any token. Protect it like an
  administrator password.
- Every token names one audience in `aud` (since v0.5.0), and
  the Keeper refuses one for another service. The Keeper still accepts a
  token without `aud`, issued before the claim, until it expires; other
  services must refuse it. The contract is on the website's Authentication
  page.
- A Run's `onBehalfOf` (since v0.5.0) comes only from a verified identity or
  from `Agent.spec.onBehalfOf`, which only a hive-wide operator may set, and
  is fixed when the Run is created. Whoever holds a hive-wide operator token
  can therefore make an Agent's Runs act for any person; services such as
  StewarD still require that person's own consent.
- Bootstrap succeeds once per attempt, and the Drone service and Event
  appends refuse an attempt that is no longer the Run's current one. The Event
  check and the write are not one transaction, so an Event sent just as an
  attempt ends can still be stored.

### SPIFFE workload identity

Since v0.5.0, and off unless `HIVED_SPIFFE_TRUST_DOMAIN` is
set. The Keeper takes its X.509-SVID from the SPIFFE Workload API and calls
the endpoints in `HIVED_SPIFFE_PEERS_FILE` over mTLS with it, admitting only
servers whose SPIFFE ID that file allows for the endpoint. A listed host is
never called over plain `http`.

- **Cells get no SVID** and no Workload API socket, since the agent's code
  could read them. Their environment is what the Scheduler sets and nothing
  of the Keeper's.
- **The SVID authenticates the hop, not the Run.** Requests keep their
  tokens.
- **The bundle at `/.well-known/hived-keys.spiffe.json`** holds the Keeper's
  token keys marked `jwt-svid`. Never federate it as a trust domain's
  bundle, or a stolen Keeper key could forge JWT-SVIDs as well as Keeper
  tokens.
- **Whoever can write the peers file** decides which servers the Keeper's
  SVID is shown to, and which servers it trusts for those endpoints.

### Running Cells

Since v0.2.0 the Keeper runs Cells only when `HIVED_EXECUTOR` is set. It is unset
by default.

- It refuses to start with an executor and insecure dev auth together: code in
  a Cell can reach the Keeper's API and would have full access.
- Code in a Cell can read the Cell's tokens. They are limited to its own Run
  and attempt.
- Every request is limited to 4 MiB, and Drone requests to 1 MiB. The limit
  applies before authentication, which needs the request to be read. There is
  no rate limit, so a Cell can still load the Keeper with many requests, and a
  Run token can append any number of Events to its own Run.
- Run one Keeper per hive. The Keeper removes every Cell of its hive that its
  database does not expect, so two Keepers with the same hive name on one
  engine, or a Keeper pointed at the wrong database, remove running Cells.
- A Cell's output, `hived logs`, is readable by operators of its Colony, and
  not by any Cell. Whatever a Cell prints, including secrets an agent writes
  out, stays on the engine as long as the Cell is kept: a lost attempt's
  stopped Cell until the Run is finished, and every Cell of a finished Run for
  `HIVED_CELL_RETENTION` (none by default). Anyone with engine access can read
  it there too.

### Keeper / Drone split

The Keeper (control plane) never executes agent logic; the Drone (per-Cell
runtime) never makes policy decisions — this invariant is structural,
enforced by which binary the code lives in, not by a runtime check. See
ADR-0001. **The Drone does not exist yet in M0.**

### Executor egress and isolation

Cell isolation and egress control are the responsibility of the pluggable
Executor (vibeD, local-docker, ...), never the Drone — see ADR-0003 for the
vibeD executor contract. No Executor is part of v0.1.0. Since v0.2.0 the
Keeper can use the `local-docker` Executor, and since v0.5.0 the vibeD
Executor, which needs vibeD v0.9.0 or later.

`local-docker` is for development and CI:

- **Access to the engine socket is equivalent to root on the engine host.**
  Whatever process uses this Executor holds that power. Cells never get the
  socket.
- Cells are containers that share the host kernel. They run as an
  unprivileged user with all capabilities dropped, `no-new-privileges`, a
  read-only root filesystem, a non-executable scratch `/tmp`, and CPU,
  memory and PID limits.
- Each Cell has its own internal network, shared only with the configured
  control plane containers. A Cell can reach **every port** those containers
  listen on, including the Keeper's metrics port.
- With Docker Engine 28 or later, the host has no address on that network.
- **Podman cannot do this:** a Cell can reach services on the engine host
  (the virtual machine, on macOS). The Executor therefore refuses Podman, and
  older Docker, unless host access is explicitly allowed.
- Podman keeps a small settings file on the engine host for each Cell network
  until that host restarts (ADR-0003).
- The bootstrap token reaches the Cell as an environment variable, which
  anyone with engine access can read (ADR-0003).
- `local-docker` cannot enforce egress to external hosts, so it refuses a
  Run that a Policy grants any.

The vibeD Executor runs each Cell as a vibeD job, in a Kata microVM where
vibeD has a RuntimeClass for it:

- The Keeper refuses to start against a vibeD without an egress allowlist. A
  Cell reaches the Keeper's and mindD's Services and the external hosts a
  Policy grants it, through vibeD's egress proxy over HTTP(S), and nothing
  else.
- The bootstrap token goes to vibeD as a job secret, kept in a Kubernetes
  Secret owned by the job, never in its spec.
- Without a microVM RuntimeClass in vibeD, a Cell is a Pod that shares its
  node's kernel; the Keeper accepts that with a warning.

### Memory scoping

hiveD delegates durable memory to mindD (ADR-0004). Since v0.2.0, a Keeper with
mindD configured gives each Drone a token for two namespaces, limited to
reading and writing keys and to appending to and reading event history. It is
signed with a key separate from the Keeper's own and lasts at most one hour
unless refreshed.

- **Runs of one Colony are isolated from each other only by a mindD that
  enforces `key_prefixes`, mindD v0.4.0 or later.** Since v0.5.0 the Keeper
  confines each Run's token to its own keys
  (`run/<uid>/`) and its own transcript session (`run/<uid>`), so a Run
  cannot read or overwrite another Run's checkpoint or transcript. mindD
  v0.3.0 and older ignore the claim (`deploy/compose` pins v0.4.0): there a Run's
  token can read and write any key and any history in the Colony, and the
  prefix only organizes data. With such a mindD, put Runs that do not trust
  each other in different Colonies.
- **Colonies are separated only if mindD runs with `tenant_isolation: true`.**
  hiveD cannot check this. The configuration in `deploy/compose` sets it.
- A mind token cannot be revoked, and mindD does not know that an attempt was
  replaced. The Scheduler removes the old Cell before it creates the next one.
- Code in a Cell can read the token, and can reach every port mindD listens
  on. The compose configuration enables only gRPC.
- The compose and test setups talk to mindD without TLS.

### Model Gateway

Since v0.2.0, a Keeper with a model provider configured serves the OpenAI-compatible
Model Gateway (ADR-0006). It accepts only a running attempt's Run token, allows
only the AgentVersion's model, and rebuilds each request from an allowed list of
fields, so a Cell cannot choose a fallback model, use tools hosted by the
provider or make the provider fetch a URL. The provider's API key stays in the
Keeper.

- **What a Cell sends goes to the provider.** The gateway checks the shape of a
  request, not its content. A Cell can put anything it can read into a prompt,
  so treat the provider as able to see all of it.
- `limits.max_tokens` is the only spending limit. A Run can pass it by the
  input of its last call, and only if the provider honours output limits. There
  is no limit for a Run without it, and none across Runs, so set spending limits
  at the provider too.
- A call the Keeper does not finish, because it stops or restarts, is not
  counted.
- The budget assumes one Keeper replica.
- The gateway shares the Keeper's API port, which has no TLS.
- The `fake` provider (`HIVED_MODEL_FAKE`) is for tests and demos. Its script
  is trusted configuration; a reply can hold the gateway's call for up to a
  minute, and quotes tool results back to the Cell.

### Tool Broker

Since v0.2.0, a Keeper that runs Cells serves the Tool Broker (ADR-0007). A Run
may call only the MCP tools its AgentVersion lists, and the Keeper contacts only
servers inside a URL in `HIVED_TOOL_ENDPOINTS`. With that variable unset, no
tool server is contacted.

- **A call is sent at most once.** If the connection breaks after a call was
  sent, the Broker reports an unknown outcome and does not send it again. The
  tool may or may not have run.
- **The Broker sends a credential only if a Tool asks for one** (since
  v0.5.0). Without `spec.credential` a tool server must accept the
  Keeper, and should accept nothing else: anyone who can reach the server can
  call its tools as the Keeper does. With one, the server gets a Run token for
  the Tool's own audience, or one for a service or a secret that the Keeper's
  `HIVED_TOOL_CREDENTIALS_FILE` allows for that endpoint. The Cell never holds
  any of them, and they are in no Event, call record or log. Whoever can edit
  that file, or read the secret files it names, controls where secrets go.
- **Tool servers are not trusted.** Their descriptions and schemas are bounded
  and reach the model, so a hostile server can still try to steer it. Allow only
  servers whose tools you would let the agent use.
- **Call records hold tool arguments and results** and are deleted after
  `HIVED_TOOL_CALL_RETENTION` (30 days by default). Events carry no content.
- Servers are reached over the URL you list, which may be plain http. The
  check on the URL is made on the name, not on the address it resolves to.
- The check for a call that is running is in memory, so it assumes one Keeper
  replica. So does the cap on child Runs.
- **A Run can start other Runs.** Only the Agents that `AGENT` Tools of its
  AgentVersion name, at most 8 per Run, one level deep. Children run with their
  own AgentVersion's tools and limits, not the parent's. A child is not stopped
  when its parent is cancelled or ends. A Run may wait only on its own children.

### The Drone

Since v0.3.0 the Drone, `hived-drone`, runs inside a Cell (ADR-0008). It holds the
Run's tokens and the code of the agent, and is treated as untrusted: the Keeper
checks every call it makes.

- **It makes no policy decisions.** The Broker denies a tool the AgentVersion
  does not declare, the Gateway refuses a model it does not allow, and the
  Keeper decides when a Run ends. A Drone that ignores a cancel is stopped by
  the Scheduler.
- **The transcript is in mindD**, under the Run's key prefix, and holds every
  prompt, reply and tool result of the Run. Runs of one Colony can read each
  other's transcripts (see Memory scoping). Do not put secrets in a Run's input.
- **A replaced Cell is stopped by mindD's `if_version` check** on the
  checkpoint, but only once it tries to save. The first write of a Run has no
  version to check, and a replaced Cell can still call tools and models until it
  notices, which the Broker and Gateway refuse for a stale attempt.
- The Drone image is distroless and runs as an unprivileged user. An Agent that
  builds its own image from it runs its own code there.

### Policy

Since v0.4.0. Policies (ADR-0009) are evaluated only in the
Keeper, from a copy made when a Run is first scheduled.

- **What they protect.** A Run is not offered, and cannot call, a tool its
  Policies deny; it cannot use a denied model; its limits cannot exceed a
  Policy's ceilings; and it cannot start more children than `maxChildren`. A
  child Run inherits its parent's Policies. A call an approval rule matches is
  not sent until an operator approves it, and is sent exactly as it was held.
- **Fail closed.** A Policy a Colony or AgentVersion names that does not exist
  fails the Run, and a Tool without a risk class counts as `destructive`.
- **What they do not protect yet.** Policies say nothing about memory,
  arguments or cost (egress rules exist since v0.5.0). A Policy tightened after a Run was scheduled does not
  reach that Run: cancel it. Any operator of the Colony can decide an
  Approval, including one who started the Run; an approver role comes with
  colony RBAC.
- **Who can change them.** Operator tokens for the Colony, or for all
  Colonies. A Run token cannot read or write a Policy, nor read or decide an
  Approval, so no Run can approve its own call or another Run's.
- **mindD with SPIFFE** (since v0.5.0): Cells, which hold no SVID, use mindD's
  token-only port and check its SVID against a trust bundle and mindD's
  SPIFFE ID. The bundle a Cell gets is public certificates only. Keep Cells
  off mindD's mTLS port with a NetworkPolicy.
- **Model calls through routeD** (since v0.5.0): with `HIVED_MODEL_AUTH=routed`
  the Keeper holds no provider key. Each model call carries a Run token for
  `routed` alone, so routeD can refuse callers that are not Runs of a
  trusted hive and attribute spend to a Run. The Cell never sees it.
- **The vibeD Executor's identity** (since v0.5.0): with
  `HIVED_VIBED_AUTH=keeper` the Keeper holds no vibeD API key. It signs a
  Run token for each job it creates and an operator token for its hive's
  jobs, both for the audience `vibed` and for 5 minutes, so vibeD can tell
  which Run made a job and a leaked token reaches only that hive's jobs.
- **A central PDP** (since v0.5.0, off unless `HIVED_PDP_URL` is
  set) is asked about each tool and model decision the Policies allow. It
  can only narrow them: it is not asked about anything a Policy denies, and
  no answer, an error or an unreadable answer is a denial. It sees the Run,
  the tool or model and on whose behalf the Run runs, never arguments,
  prompts or tokens. With `HIVED_PDP_CACHE_TTL`, a revocation at the PDP
  takes up to that long to apply.
- **What an Approval shows.** It holds the held call's arguments, which are
  tool content, so it is purged with the call record after
  `HIVED_TOOL_CALL_RETENTION`. The `ApprovalRequested` Event does not carry
  them.

### Cross-repository boundary

This module's `scripts/check-import-boundary.sh` (run in CI) asserts it
never imports `github.com/vibed-project/*` directly — which now covers mindD
(`github.com/vibed-project/mindD`) — so its
security posture does not implicitly depend on a sibling repository's
internals.

## Scope and Assumptions

- hiveD does not sandbox anything itself; sandboxing is the Executor's job.
  Treat hiveD's own configuration, secrets, and database credentials as
  trusted inputs.
- A Keeper running with insecure dev auth is unauthenticated by design. A way
  to reach that mode without setting it explicitly is a vulnerability.
- `examples/` and the acceptance test's stack are demonstrations: the example
  MCP server has no authentication, and the acceptance stack issues an
  all-colonies operator token. Do not expose either.

Thank you for helping keep hiveD and its users safe.
