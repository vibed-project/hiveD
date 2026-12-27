# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/)
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
hiveD is pre-1.0: the API surface under `proto/hived/v1alpha1` may still change
between minor versions.

## [Unreleased]

### Changed

- `deploy/compose`, `make test-mind` and CI run mindD v0.4.0 instead of
  v0.3.0, so Runs of one Colony are kept out of each other's memory there
  too, and `TestMindSeparatesRunsOfAColony` runs by default. The vendored
  mindD protos (unchanged) and vibeD's API definition now come from the
  releases mindD v0.4.0 and vibeD v0.9.0.

## [0.5.0] - 2026-12-27

Fifth tagged release. It carries the rest of M2's scope: the vibeD Executor
runs each Cell as a vibeD job, Policies grant Cells their egress, and hiveD
has its part of the stack's identity design: one audience per token,
`onBehalfOf`, Run-confined mindD tokens, per-Tool credentials, operator
sign-in with OIDC, and, off by default, SPIFFE and a central PDP. The vibeD
Executor needs vibeD v0.9.0 or later. Without the new settings a Keeper
behaves as v0.4.0 did, apart from the audience in its tokens.

Upgrading from v0.4.x:

- Run the Keeper and the Drone of the same version. A v0.4.x Drone ignores
  the new mindD trust fields of the Bootstrap manifest (`ca_pem`,
  `server_id`), so it cannot reach a mindD that runs with SPIFFE, and it
  still exits on a Keeper without mindD (see Fixed).
- Migration `00007_approval_decider_issuer` adds the column
  `approvals.decided_by_iss`. It runs on startup with `HIVED_AUTO_MIGRATE`
  (the default); otherwise run `hived-keeper migrate up` first.
- The Keeper refuses a token whose `aud` is not `hived`. Tokens without
  `aud`, issued by a v0.4.x Keeper, still work until they expire, an
  operator token within 7 days at most. Issue new operator tokens after the
  upgrade.
- An AgentVersion that lists hosts in `spec.runtime.egress` gets none unless
  a Policy allows them, and its Runs fail at scheduling with a
  `PolicyDenied` Event. Only the vibeD Executor grants egress; on
  `local-docker` such a Run fails. AgentVersions without egress are not
  affected.
- StewarD 0.3.0 requires `aud: steward` and refuses tokens of Keepers older
  than v0.5.0: upgrade the Keeper first. routeD's run-token mode (routeD
  v0.1.9 or later) needs this release with `HIVED_MODEL_AUTH=routed`.
- `HIVED_EXECUTOR=vibed` needs vibeD v0.9.0 or later, and
  `HIVED_VIBED_AUTH=keeper` a vibeD that trusts the hive (`auth.hived`).
  Run-confined mindD tokens take effect with mindD v0.4.0 or later; with
  mindD v0.3.0 nothing changes. A mindD with `audience: mindd` refuses the
  tokens of Keepers older than v0.5.0, so upgrade the Keeper first.

### Added

- Cells can reach a mindD that runs with SPIFFE, on its token-only port:
  `HIVED_MIND_SERVER_ID` makes the Drone check mindD's SPIFFE ID instead of
  its host name, against `HIVED_MIND_CA_FILE` or the Keeper's own SPIFFE
  bundle, which reach the Cell in its Bootstrap manifest. Cells still hold
  no SVID.

- mindD capability tokens carry `aud: mindd`, the token contract's audience
  for mindD. A mindD that checks the audience (`audience: mindd` on its
  issuer, mindD v0.4.0 or later) now accepts them; one that does not ignores it.

- The Model Gateway can send routeD a Run token instead of a provider key:
  `HIVED_MODEL_AUTH=routed`. Every model call then carries a token minted for
  that Run with the audience `routed`, for routeD's run-token mode, and
  routeD presents the upstream key. The default, `HIVED_MODEL_AUTH=key`, is
  unchanged.

- The vibeD Executor can present the Keeper's own tokens instead of a vibeD
  API key: `HIVED_VIBED_AUTH=keeper`. It creates each Cell's job with a Run
  token for that Run (audience `vibed`, with `onBehalfOf`), so vibeD owns the
  job as the hive and labels it with the Run, and uses an operator token for
  all Colonies for everything else. Needs a vibeD that trusts the hive
  (`auth.hived`). The default, `HIVED_VIBED_AUTH=token`, is unchanged.

- A central PDP, as an option (#76): the Tool Broker's and the Model
  Gateway's decisions go through one seam shaped as an OpenID AuthZEN request
  (subject, action, resource, context). By default it decides with Policies
  alone, as before. With `HIVED_PDP_URL` set, whatever the Policies allow
  (`tool.list` in one batch, `tool.call`, `model.call`) is asked of the PDP,
  which can deny it or hold a call for an Approval (`approval_required`) but
  never allow what a Policy denies. No answer within `HIVED_PDP_TIMEOUT`
  denies. `HIVED_PDP_CACHE_TTL`, `HIVED_PDP_TOKEN_FILE` and `HIVED_PDP_NAME`
  configure it; its denials are `PolicyDenied` Events with
  `policy: pdp:<name>`.
- SPIFFE workload identity, as an option (#75): with
  `HIVED_SPIFFE_TRUST_DOMAIN` set, the Keeper takes its X.509-SVID
  (`spiffe://<trust-domain>/hived/<hive>/keeper`, or `HIVED_SPIFFE_ID`) from
  the Workload API (`HIVED_SPIFFE_SOCKET`), follows its rotations, and its
  Tool Broker, Model Gateway and vibeD Executor call the endpoints in
  `HIVED_SPIFFE_PEERS_FILE` over mTLS, admitting only the SPIFFE IDs listed
  for each. The Keeper's token keys are also served as a SPIFFE bundle at
  `/.well-known/hived-keys.spiffe.json`. Cells never get an SVID. Without
  the trust domain nothing changes.
- Operator sign-in with OIDC (#74): with `HIVED_OIDC_ISSUER` and
  `HIVED_OIDC_CLIENT_ID` set, the Keeper also accepts OIDC ID or access
  tokens from that one issuer, verified against its published keys, `iss`,
  `aud` (`HIVED_OIDC_AUDIENCE`) and lifetime. The Colony comes from the
  `hived_colonies` claim (`HIVED_OIDC_COLONIES_CLAIM`): one Colony, or `*`.
  `hived login` signs in with the device flow and keeps the token per Keeper,
  renewing it; `hived logout` forgets it. The Keeper publishes the sign-in
  details at `/.well-known/hived-login.json`. A person's decision on an
  Approval records their issuer in the new `Approval.decidedByIss` and in
  `ApprovalDecided` as `decided_by_iss` (migration 00007). Operator tokens
  are unchanged, and without `HIVED_OIDC_ISSUER` nothing changes.
- The vibeD Executor (M2): `HIVED_EXECUTOR=vibed`, with `HIVED_VIBED_URL`,
  `HIVED_VIBED_TOKEN_FILE` and `HIVED_VIBED_STOP_GRACE`, runs each Cell as a
  vibeD job (ADR-0003). The bootstrap token goes to vibeD as a job secret,
  and a Cell reaches only the Keeper's and mindD's Services, which
  `HIVED_CELL_KEEPER_URL` and `HIVED_MIND_ENDPOINT` must name. The Keeper
  refuses to start against a vibeD that lacks the job features it uses or an
  egress allowlist. It needs vibeD v0.9.0 or later, the first vibeD release
  with jobs; `third_party/vibed/` pins the commit its client is generated
  from (`make vibed-client`).
- Lane hints: `Run.spec.executorHint`, else
  `AgentVersion.spec.runtime.executor`, is passed to the Executor as the
  Cell's lane. The vibeD Executor fails a Run that asks for `fast` or an
  unknown lane; `local-docker` ignores it.
- Egress granted by Policy (ADR-0009, "Update: egress"):
  `AgentVersion.spec.runtime.egress` lists the external hosts an agent needs,
  and a Policy's new `egress.allow` and `egress.deny` decide which it gets.
  Egress is denied unless a Policy allows it. A Run that asks for a host that
  is not granted fails at scheduling with a `PolicyDenied` Event (`what:
  egress`). The vibeD Executor sends granted hosts as the job's
  `allowed_hosts`; `local-docker` and the fake Executor refuse them.
- Token audiences (#73): every token the Keeper issues carries `aud`, the one
  service it is for: `hived` for the Keeper's own APIs, `routed`, `vibed`,
  `steward`, `mindd`, or `tool:<colony>/<tool>`. The Keeper refuses a token
  for another audience, so a token minted for one tool is refused by every
  other tool and by the Keeper. Tokens without `aud`, issued before this
  change, are still accepted by the Keeper until they expire. The new
  Authentication page publishes the token contract the rest of the stack
  verifies against.
- On whose behalf (#63): a Run that acts for a person carries `onBehalfOf`
  (the OIDC `sub`) and `onBehalfOfIss` (the issuer URL) in every bootstrap
  and Run token. The Keeper sets `Run.status.onBehalfOf` once, when the Run
  is created, from the signed-in person who creates it or from the new
  `Agent.spec.onBehalfOf` binding, which only a hive-wide operator may set.
  A child Run inherits it. `RunScheduled` Events name the person. Runs of
  unbound Agents carry no claim, as before.
- Run-confined mindD tokens (#66): each Run's mindD token carries mindD's
  `key_prefixes` claim, confining it to its own keys (`run/<uid>/`) and its
  own transcript session (`run/<uid>`). With a mindD that enforces the claim,
  mindD v0.4.0 or later, a Run can no longer read or
  overwrite another Run's checkpoint or transcript in the same Colony.
  mindD v0.3.0, which `deploy/compose` still pins, ignores the claim, so
  nothing changes there. `scripts/test-mind.sh` takes `HIVED_MIND_IMAGE` to
  test against another mindD.
- Tool credentials (#72): a Tool's new `spec.credential` makes the Tool Broker
  attach a credential to every request to its server: `runToken` (a Run token
  for the Tool's own audience `tool:<colony>/<tool>`, or for `routed`,
  `vibed`, `steward` or `mindd`) or `secret` (a named secret). The new
  `HIVED_TOOL_CREDENTIALS_FILE` holds the secrets and says which servers, and
  Colonies, may get each service audience and secret. The Cell never sees a
  credential, and none is in Events, call records or logs. Tools without a
  credential get none, as before. The example MCP server gains a `whoami`
  tool that verifies Run tokens with the Keeper's key set.
- `make test-vibed` runs the Executor contract against a real vibeD on Kind,
  and checks a Cell's token and network. The `vibeD` CI workflow runs it, on
  the vibeD commit `third_party/vibed/` pins, when the Executor, its vendored
  API or the test changes, on `main`, weekly and by hand.

### Changed

- ADR-0003 (the vibeD executor contract) restates the Cell contract as M1
  built it, and lists what hiveD needs from vibeD for a vibeD Executor.
  vibeD v0.9.0 is the first vibeD release with them.

### Fixed

- A Keeper with no mindD configured no longer loses every Cell (#91). The
  Drone required a memory endpoint even when the manifest carried none, and
  exited before its first model call. A manifest without memory now runs the
  Run with no checkpoint or transcript, as the Keeper's warning says. A lost
  Cell starts such a Run again from the beginning.

## [0.4.0] - 2026-12-13

Fourth tagged release. It completes the Policy half of M2: the Keeper
enforces every rule of a Policy (ADR-0009), and approval gates hold risky tool
calls until an operator decides them with `hived approve`. The acceptance test
checks both end to end in CI. The vibeD Executor, the other half of M2, is not
in it.

Upgrading from v0.3.x:

- Run the Keeper and the Drone of the same version: a v0.3.x Drone does not
  know `CallToolResponse.pending`.
- Migration `00006_approvals` runs on startup with `HIVED_AUTO_MIGRATE` (the
  default); otherwise run `hived-keeper migrate up` first.
- Re-apply any Tool whose `riskClass` is not `read`, `write`, `destructive`,
  `external-money` or empty. A Tool without one counts as `destructive`.
- Policies stored with v0.3.x are now enforced. Check that they say what you
  mean before you upgrade a Keeper with running Runs: a new Run, or one
  scheduled for the first time, gets the Policies of that moment.

### Added

- Policy enforcement for tools, models and limits (ADR-0009, M2). The
  Scheduler copies the Policies that govern a Run (its Colony's, its
  AgentVersion's and, for a child, its parent's) into `RunStatus.policy` when
  it first schedules the Run, and every check reads that copy. A Run fails
  when a Policy denies its model, a limit is over a ceiling, a named Policy is
  missing, or a child's parent is gone. The Tool Broker leaves denied tools out
  and refuses calls to them, the Model Gateway refuses denied models, limits
  the AgentVersion leaves unset get the Policies' ceilings, and `maxChildren`
  lowers the child Run cap.
- `PolicyDenied` Events (ADR-0005) from the Scheduler, the Tool Broker and
  the Model Gateway, naming what was refused and by which Policy.
- Approval gates (ADR-0009, M2). A tool call a Policy's `approvals` rule
  matches is held by the Tool Broker: recorded with its arguments, not sent,
  and an Approval is created. The Run is `RUN_PHASE_WAITING_FOR_APPROVAL`
  until nothing is held. `hived approve <approval>` lets the call be sent once;
  `--deny --reason` answers the model with the reason and sends nothing; no
  decision by the deadline expires it. The Scheduler expires overdue
  Approvals and those of a Run that ends. The time limit keeps counting while
  a Run waits. A lost Cell or a restarted Keeper finds the call still held.
- `ApprovalService` (`Get`, `List`, `Decide`), for operator tokens only, and
  `hived get approvals`.
- `ApprovalRequested` and `ApprovalDecided` Events (ADR-0005).
- Acceptance scenarios for Policies and approvals (`make test-acceptance`):
  a denied tool and model, an approved and a denied call, and a Cell killed
  and a Keeper restarted while a call waits.
- `CallToolResponse.pending`: the Drone asks again with the same call id while
  it is true. A Drone from v0.3.x does not know it, so run the Drone image of
  the same version as the Keeper.
- Database migration `00006_approvals`: an `approvals` table, and a `pending`
  state for tool call records. It runs on startup with `HIVED_AUTO_MIGRATE`
  (the default); otherwise run `hived-keeper migrate up` first.

### Changed

- **Breaking:** `Tool.spec.riskClass` must be `read`, `write`, `destructive`,
  `external-money` or empty; any other value is refused with
  `InvalidArgument`. A Tool without one counts as `destructive` for every
  Policy rule. Re-apply Tools stored with another value.
- Applying an AgentVersion is refused with `FailedPrecondition` when a Policy
  that exists then denies its model or sets a ceiling below one of its
  limits. Re-applying one that is stored with the same spec still succeeds and
  changes nothing, whatever Policies say since.
- `hived approve` takes the name of an Approval, not a Run, and has `--deny`
  and `--reason`. It no longer exits non-zero.

## [0.3.1] - 2026-12-13

v0.3.0 was tagged and its images were published, but its release failed
before the binaries were attached: GoReleaser refused archives with different
numbers of binaries. v0.3.1 has the same code as v0.3.0, and is the first
release with binary archives since v0.2.0. Use v0.3.1.

### Fixed

- The release archives: the Linux ones carry `hived-drone` and the others do
  not, which GoReleaser now allows explicitly. The local
  `scripts/goreleaser-in-podman.sh` uses the GoReleaser version CI uses
  (v2.20.6), so `check` catches this.

## [0.3.0] - 2026-12-13

Third tagged release. It completes M1 (first colony): a Run executes end to
end in a Cell, and when its Cell is killed it resumes from its last
checkpoint in a new one. The M1 acceptance test checks it in CI. It also
carries the first M2 step, the `Policy` resource, which is stored and
validated but not enforced yet.

### Upgrading from 0.2.0

- No new database migrations and no required configuration changes.
- To run agents, configure the Drone image
  `ghcr.io/vibed-project/hived-drone:v0.3.0` (see the Quickstart's "Running
  Cells").
- An AgentVersion's `spec.policies` must now name Policies that exist, and a
  Colony's or AgentVersion's `spec.policies` may not repeat a name or hold an
  invalid one. These lists were never read before, so clear them if a
  re-apply fails.
- The Cells of lost attempts are now kept, stopped, until the Run finishes,
  and with `HIVED_CELL_RETENTION` for a while after. Docker's default address
  pools hold about 30 Cell networks, so keep the retention short on a busy
  Docker host.
- `ColonySpec.modelAllowlist` is deprecated. It was never enforced; use a
  Policy's `models` rules.

### Added

- The Drone, `hived-drone` (ADR-0008): the runtime inside a Cell. It runs the
  default agent loop against the Model Gateway and the Tool Broker, saves a
  checkpoint to mindD after every model reply and before its tools run, and
  resumes from it in a replacement Cell without asking the model again or
  running a tool twice. It repeats `wait_run` itself, retries while the Keeper
  is away, and exits without `Finish` when cancelled or replaced. A new image,
  `ghcr.io/vibed-project/hived-drone`, and Linux archives of the binary.
  `ToolDescriptor.repeatable` tells it which tool calls it may repeat.
- `spawn_run`, `wait_run` and `AGENT` Tools in the Tool Broker (ADR-0007). A
  Run starts child Runs of the Agents its AgentVersion names, up to 8, one level
  deep, and waits for their results. A child is named from the call that starts
  it, so a repeat never starts a second one. Children carry `parentRunRef` and
  the label `hived.io/parent-run`.
- Releases are signed with Sigstore cosign (keyless): the Keeper image (the
  multi-arch index and every platform image, by digest; images from `main`
  too) and `checksums.txt`, which covers every archive, with a
  `checksums.txt.sigstore.json` bundle. See SECURITY.md, "Verifying releases".
- `hived logs <run>` and `RunService.Logs`: the output of a Run's Cells,
  oldest attempt first, with a line on stderr where each attempt starts. With
  `--follow` (`-f`) it keeps printing across new attempts until the Run is
  finished. Operator tokens only. `RunLogChunk.attempt` names the attempt of
  each chunk, and each Cell's part starts with a chunk without data. `since` is
  refused for now.
- `HIVED_CELL_RETENTION` (default `0s`): how long the stopped Cells of a
  finished Run, and with them its logs, are kept after it ends.
- `examples/hello-agent`: an Agent that calls a real MCP tool, on the fake
  model or on Ollama, with its MCP server (`greet`, `sleep`) and image.
- M1's acceptance test (`make test-acceptance`, Docker only, and a CI job):
  the compose stack with real Cells runs hello-agent, kills Cells at several
  points of a Run and checks it resumes from its checkpoint without running a
  tool twice, restarts the Keeper mid-run, cancels, times out, and has a Run
  start and wait for a child through an AGENT Tool.
- The fake model's script (`HIVED_MODEL_FAKE_SCRIPT`) may be an object keyed
  by model name with `"*"` as the default, a reply may set `delay_ms`, and
  `{{tool.<path>}}` in a reply quotes a field of the latest tool result.
- The `Policy` resource (ADR-0009, M2): `PolicyService` with Apply, Get, List
  and Watch, and `hived apply`, `get` and `watch` for it (aliases `policy`,
  `policies`, `pol`). The Keeper validates a Policy's tool, model, approval
  and limit rules when it is applied. Nothing enforces a Policy yet.

### Changed

- An AgentVersion's `spec.policies` must name Policies that exist, or the
  apply fails with `FailedPrecondition`. A Colony's `spec.policies` may name
  ones that do not exist yet. In both, a name must be a valid resource name
  and may appear only once, or the apply fails with `InvalidArgument`.
- The Scheduler stops the Cell of a lost attempt and keeps it, with its logs,
  until the Run is finished, instead of removing it at once. The next Cell is
  still created only once every earlier one has stopped.
- The toolchain scripts and the Makefile run on podman or docker
  (`HIVED_CONTAINER_ENGINE`, default podman when installed). On podman 6,
  which removed `slirp4netns`, they use pasta with the host's loopback mapped,
  so the integration tests still reach a Postgres on the host.
- hiveD builds with Go 1.27, and the compose stack runs Postgres 19. Its
  Postgres services keep no data between stacks, so nothing needs upgrading.

### Deprecated

- `ColonySpec.modelAllowlist` (`model_allowlist` in the proto). Nothing ever
  enforced it, and a Policy's `models` rules replace it (ADR-0009). It will be
  removed before v1.

## [0.2.0] - 2026-12-06

Second tagged release, part of M1 (first colony). The Keeper now
authenticates and authorizes every request, enforces Colony scoping, and can
schedule Runs as Cells with the `local-docker` Executor. It also serves the
Model Gateway, the Tool Broker and mindD access for Drones, but the Drone
itself is not built yet, so no agent runs end to end.

### Upgrading from 0.1.0

- **The Keeper no longer starts open.** `serve` fails unless
  `HIVED_SIGNING_KEY_FILE` is set (create a key with `hived-keeper key
  generate`), or `HIVED_INSECURE_DEV_AUTH=true` is set for local development.
  Clients need an operator token from `hived-keeper token issue`, passed with
  `hived --token`.
- Operator tokens last at most 7 days (`--ttl` up to `168h`). Re-issue them
  before they expire.
- This release adds the `run_usage` and `tool_calls` database migrations.
  They run on startup with `HIVED_AUTO_MIGRATE` (the default); otherwise run
  `hived-keeper migrate up`.
- Requests are limited to 4 MiB (Drone requests to 1 MiB).
- Colony-scoped reads need a colony: `hived get` and `hived watch` of a
  colony-scoped kind need `--colony`, and an empty colony is
  `InvalidArgument` instead of "all colonies".
- Writes now require the referenced Colony and Agent to exist, and names must
  be DNS-1123 subdomains. Existing resources with other names can be read but
  not re-applied until renamed.
- Manifests that set `limits.maxCost` are refused. Remove it.
- A Run's spec is frozen once created, except `spec.cancel`, which cannot be
  cleared once set. Create a new Run instead of editing one.
- The compose dev stack publishes the Keeper's ports on `127.0.0.1` only.

### Added

- A Scheduler and `DroneService`. With `HIVED_EXECUTOR=local-docker` the
  Keeper creates a Cell for each Run, replaces lost Cells up to three
  attempts, enforces cancel and `limits.timeout`, and removes Cells that are
  no longer needed. It is off by default, needs a signing key and refuses
  insecure dev auth. Enabling it schedules Runs already `PENDING`. The Drone
  is not built yet.
- `RunStatus.agentVersionRef` and `RunStatus.bootstrappedAttempt`.
- The Model Gateway (ADR-0006): `POST /v1/chat/completions` for Drones,
  non-streaming, when a provider is configured with `HIVED_MODEL_*`. It calls
  an OpenAI-compatible API or the built-in `fake` provider, keeps the key in
  the Keeper, allows only the AgentVersion's model and a listed set of request
  fields, and enforces `limits.maxTokens` from a per-Run ledger. It adds a
  database migration (`run_usage`). `RunStatus.tokens` then comes from the
  gateway, not the Drone. Runs naming a model provider that is not configured
  fail when scheduled.
- mindD access for Drones (ADR-0004): a client generated from mindD `v0.3.0`'s
  vendored `kv` and `episodic` API, and, when the `HIVED_MIND_*` variables are
  set, a memory token and layout from `Bootstrap`, refreshed by `Heartbeat`.
  The compose `mind` profile now runs mindD v0.3.0, pinned by digest, with
  `tenant_isolation: true` instead of a placeholder. `make test-mind` and a CI
  job test against it. Runs of one Colony are not isolated from each other.
- The Tool Broker (ADR-0007): `ToolBrokerService` lists and calls the MCP
  tools an AgentVersion allows, through the official MCP Go SDK. `ToolRef`
  `config.tools` lists a server's allowed tools, and `HIVED_TOOL_ENDPOINTS`
  lists the servers the Keeper may contact. A call is recorded before it is
  sent and is never sent twice: a repeat gets the recorded answer, and a call
  that may have run but has no answer is reported as an unknown outcome. Call
  records are deleted after `HIVED_TOOL_CALL_RETENTION`. It adds a database
  migration (`tool_calls`) and `RunManifest.toolBrokerUrl`. `spawn_run`,
  `wait_run` and `AGENT` Tools are not served yet.
- The `Executor` interface, an in-memory fake, and the `local-docker`
  Executor, which runs each Cell as a hardened container on its own internal
  network (ADR-0003). With Podman, or Docker older than 28, a Cell could reach
  services on the engine host, so both are refused unless host access is
  explicitly allowed.
- `make test-executor` and a CI job that run it against a real engine.

### Security

- **Operator tokens last at most 7 days.** `hived-keeper token issue` refuses
  a longer `--ttl`, and the Keeper rejects operator tokens issued for longer.
  **This is a breaking change** if you issued a longer-lived one from an
  earlier build: issue a new one.
- Every API request is now limited to 4 MiB, and Drone requests to 1 MiB.
  Before, a request was read in full whatever its size, even without a valid
  token.
- A Run token can append Events only while its attempt is the Run's current
  one and running (`RunFinished` once `Finish` was accepted), and `Bootstrap`
  succeeds once per attempt.
- **Authentication is real, and the Keeper no longer starts open.** Requests
  need a PASETO v4.public token (ADR-0002). `serve` fails unless
  `HIVED_SIGNING_KEY_FILE` is set, or `HIVED_INSECURE_DEV_AUTH=true` is set
  for local development. **This is a breaking change** for anyone running the
  Keeper without configuration. The compose dev stack sets the insecure flag
  and now publishes the Keeper's ports on `127.0.0.1` only.
- **Authorization is default deny.** Operator tokens manage resources and
  cannot append Events or act as a Drone. Run and bootstrap tokens are
  confined to their own Run and attempt, and a Run may only append
  Drone-emitted Event types.
- New: `hived-keeper key generate`, `hived-keeper token issue`,
  `HIVED_HIVE_NAME`, `HIVED_TRUSTED_KEYS_FILE` for key rotation, and the
  public key set at `/.well-known/hived-keys.json`.

- **Colony scoping is enforced on every colony-scoped RPC.** `List` and
  `Watch` no longer return every Colony's resources when `options.colony` is
  empty. All Agent, AgentVersion, Run, Tool and Event reads and writes now
  resolve their colony through one check (`internal/api/scope.go`) that reads
  `Principal.Colony`:
  - A principal bound to a Colony defaults to its own Colony and gets
    `PermissionDenied` for any other. Colony `Get`/`Apply` are limited to its
    own Colony, and Colony `List`/`Watch` return only that Colony.
  - An unscoped principal (the current dev stub) must name a colony
    explicitly. An empty colony is `InvalidArgument`, never "all colonies".
  - A request with no principal is `Unauthenticated`.
  Turning on real tokens that carry a colony claim (ADR-0002) now enforces
  tenant isolation without further handler changes.
- **Writes validate their references.** Agent, AgentVersion, Run and Tool
  writes require the Colony to exist. AgentVersion `spec.agent`, Run
  `spec.agent_ref` and AGENT Tool `spec.agent_ref` must name an existing Agent
  in the same Colony. Event appends require the Run to exist. A missing
  reference is `FailedPrecondition`.
- **Names are validated.** Colony names and `metadata.name` must be DNS-1123
  subdomains: lowercase alphanumerics, `-` and `.`, at most 253 characters.
  Anything else is `InvalidArgument`.

### Changed

- **`limits.maxCost` is refused.** Applying an AgentVersion that sets it, or a
  negative `limits.maxTokens`, fails with `InvalidArgument`, and a Run whose
  stored version does fails when scheduled. **This is a breaking change** for
  manifests that set it; it was never enforced.
- **A Run's spec is frozen once it is created, except `spec.cancel`.**
  Applying any other spec change to an existing Run now fails with
  `FailedPrecondition`. **This is a breaking change** for clients that edited
  Runs in place; create a new Run instead.
- Cancelling a Run is permanent. Once `spec.cancel` is set, an apply without
  it is rejected, so re-applying an older manifest cannot withdraw the
  request by accident.
- **A Run token can no longer append `ToolCalled` Events.** The Tool Broker
  writes them (ADR-0005), so a Cell cannot invent or hide tool calls. They also
  gain `attempt` and `outcome`.
- `ifResourceVersion: 0` on `Apply` now consistently means the resource must
  not exist yet.
- `hived get <colony-scoped kind>` without `--colony` now fails with
  `InvalidArgument` instead of listing every Colony.
- Existing resources whose names don't match the new rule can still be read,
  but can't be re-applied until they are renamed.

### Fixed

- With Postgres, `Apply` with a non-zero `ifResourceVersion` created the
  resource when it did not exist. It now fails with `Aborted`.
- Internal status writes are now conditional on the resource version, so a
  writer working from old data cannot overwrite a newer status. The in-memory
  store used in tests also no longer resets status on re-apply.

## [0.1.0] - 2026-08-23

First tagged release. hiveD is a control plane that defines, schedules,
governs and observes AI agents; at this tag the Keeper's resource API, the
`hived` CLI and the Postgres-backed store are usable, and nothing executes an
agent yet (see Known limitations).

### Known limitations

- **`List` is not tenant-scoped when `options.colony` is empty.** It returns
  every Colony's resources. Authentication is a deliberate no-op stub in this
  milestone (`internal/identity`), so there is no privilege boundary to cross
  today, but `Principal.Colony` is not read anywhere: enabling real auth will
  not close this by itself. Do not expose a v0.1.0 Keeper to untrusted
  callers. See `SECURITY.md`.
- No Scheduler or Executor exists, so a `Run` is created and stays `PENDING`.
  `hived logs` and `hived approve` exit non-zero by design.
- Writes do not check that the referenced Colony or Agent exists, so a typo
  creates an orphaned resource.
- `Watch` ignores `label_selector` (`List` honours it), holds a pool
  connection while delivering, and swallows query errors while continuing to
  emit bookmarks — a watcher cannot distinguish "idle" from "database down".
- `hived watch` ignores `--output` and does not reconnect after a Keeper
  restart.
- All five ADRs are Draft; the contracts they describe may still change.

### Fixed

- `hived apply -f` silently discarded manifests. Documents were split with a
  `^---\s*$` regexp, so the ubiquitous `--- # comment` separator did not match
  and everything after the first document was dropped while apply still exited
  0. A three-Colony manifest created one Colony. Splitting now uses a real YAML
  decoder, which also handles the `...` end-of-document marker and skips empty
  or comment-only documents instead of failing the whole apply.
- `hived get -o yaml` on a list emitted documents with no `---` separator, so a
  YAML parser saw duplicate top-level keys and kept only the last item.
  `-o json` emitted a bare sequence of objects, which is not valid JSON
  (`Extra data`). Both now emit every item: a JSON array, and `---`-separated
  YAML documents.
- Every CLI command hung indefinitely against a server that accepted the
  connection and never responded: all clients used `http.DefaultClient`
  (no timeout) and commands ran on `context.Background()`. There is now a
  `--timeout` flag (default 30s, 0 disables) applied as a context deadline to
  unary commands and as dial/response-header bounds on the transport, so
  `watch` streams stay open but are still protected from a black-hole server.
- `--token` was never sent on streaming RPCs. `connect.UnaryInterceptorFunc`
  has a no-op `WrapStreamingClient`, so `hived watch` sent no `Authorization`
  header at all and would have failed auth on day one of M1.
- Ctrl-C now cancels in-flight requests and streams: the CLI ran on a
  background context with no signal handling, so `ExecuteContext` had nothing
  to cancel.
- Unknown manifest fields are rejected. A typo such as `dispalyName` was
  silently discarded and apply created a resource with an empty spec, exiting
  0.
- `apiVersion` is validated. It was parsed and then never read anywhere, so a
  future `v1beta1` manifest would have been silently decoded as `v1alpha1`.
- apply errors no longer embed the whole manifest body, which put agent
  instructions and tool config into CI logs; they name the kind, colony/name
  and document position instead. A partial apply now reports how many
  documents landed before the failure and how many were never attempted.
- Directory applies are ordered by filename. `filepath.Glob` ran once per
  extension, so every `.json` manifest applied after every `.yaml` one.
- An invalid `--output` is rejected up front. The check lived in a code path
  an empty list never reached, so `--output bogus` printed nothing and exited
  0.
- Errors printed twice (Cobra and `main` both wrote them).
- `ColonyService.Apply` double-wrapped an already-typed connect error, so
  validation failures surfaced as `invalid_argument: invalid_argument: ...`
  and a marshalling failure was misreported as the caller's fault.

### Added

- Tests for the `hived` CLI, which previously had none: multi-document
  parsing across every separator form, apiVersion/kind validation, error
  redaction, directory ordering, and the JSON/YAML list encodings. The `race`
  job and `make test-race` now cover `./...` rather than `./internal/...`.

- Concurrent `Append` to the same Run silently dropped most events. `seq` was
  assigned with an unserialized `MAX(seq)+1`, so concurrent appenders computed
  the same value and `UNIQUE (colony, run, seq)` rejected all but one, with no
  retry. Measured before the fix: 200 concurrent appends, 78 persisted. Appends
  now take a transaction-scoped advisory lock keyed on (colony, run); appends to
  different Runs never contend.
- `List` pagination silently skipped rows. The keyset cursor was `name` alone,
  but name is unique only per `(kind, colony)`, so same-named resources in later
  colonies were never returned: three Agents named `bot` in three colonies
  paginated down to one. The cursor is now `(colony, name)` and page tokens are
  opaque.
- `resource_version` is now allocated from a transactional counter rather than a
  sequence. `nextval()` is non-transactional, so version order did not have to
  match commit order and a watcher could advance its cursor past a row that had
  not committed yet, losing it permanently. Relatedly, on a fresh database the
  `List` watermark equalled the version the first resource would receive, so the
  documented List-then-Watch handoff never delivered the first resource in a
  hive.
- `PageSize` of `MaxInt32` overflowed to a negative `LIMIT` and returned a raw
  Postgres error; no upper bound existed at all, so one request could ask the
  Keeper to load every row into memory. Page size is now clamped to
  `MaxPageSize` (1000), and a malformed page token is reported as
  `InvalidArgument` rather than `Internal`.
- `Append` discarded a caller-supplied event timestamp: `ts` was omitted from
  the INSERT column list, so every event silently took ingestion time.
- Re-applying an identical manifest advanced `resource_version` (twice), waking
  every watcher. A controller that reconciles on its own watch was a
  self-sustaining hot loop. Only a real spec/labels/annotations change now
  advances it, in both stores.
- `make test-integration` reported `ok` while running nothing: the toolchain
  container had no host network, so it could not reach a Postgres published on
  the host and every Postgres test skipped. The container now allows host
  loopback, and `HIVED_REQUIRE_PG` (set by that target and by CI) turns an
  unreachable Postgres into a failure instead of a skip.
- `MemoryStore` ignored `PageSize`/`PageToken` entirely, so no handler-level or
  conformance test could exercise pagination — which is why the cursor bug
  shipped. It now paginates identically to `PostgresStore`.

- Module path is now `github.com/vibed-project/hiveD`, matching the repository.
  It previously declared `github.com/hived-project/hived`, an org that does not
  exist, so `go get` and `go install` failed for every user by both paths.
- The published multi-arch image shipped x86-64 binaries under the `linux/arm64`
  manifest. `Dockerfile` gave BuildKit's `TARGETOS`/`TARGETARCH` defaults, which
  shadow the per-platform values BuildKit injects; the defaults are gone.
- `SECURITY.md` pointed at a 404 advisory URL and a `security@hived-project.dev`
  address on a domain that does not resolve, so there was no working way to
  report a vulnerability privately.

### Added

- Tag-triggered releases. Pushing `v*` now runs the full CI gate set, publishes
  a semver-tagged multi-arch image alongside `:latest`, and attaches
  cross-platform `hived` / `hived-keeper` binaries plus `checksums.txt` to a
  GitHub Release (`.goreleaser.yaml`, `release` job). Previously a tag triggered
  no workflow at all and produced no artifacts.
- Container images carry `org.opencontainers.image.*` labels, which links the
  GHCR package to this repository.
- `hived version`, mirroring `hived-keeper version`. The CLI compiled its
  build info in but exposed no way to read it, which matters now that the
  CLI ships as a release binary.
- `make release-check` / `make release-snapshot` to validate and dry-run the
  release locally via `scripts/goreleaser-in-podman.sh`.

### Changed

- Image `VERSION` and the `internal/version` ldflags come from the git tag on a
  tag build (they were always the commit SHA), and `BUILD_DATE` is now passed —
  it previously always reported `unknown`.
- `make build` / `make build-cli` inject version ldflags, so a local build no
  longer reports a bare `dev`.
- `make proto` uses host `buf` when present and falls back to
  `scripts/buf-in-podman.sh`, matching what CONTRIBUTING.md already described.

### Added (M1)

- `proto/hived/v1alpha1`: `Tool` resource (`ToolService` with
  `Apply/Get/List/Watch`; types MCP, BUILTIN, AGENT); `DroneService`
  (`Bootstrap/Heartbeat/Finish`) and `ToolBrokerService`
  (`ListRunTools/CallTool`) as the Drone ↔ Keeper contract; `RunService.Logs`
  (returns `CodeUnimplemented` until the Executor exists);
  `RunPhase.TIMED_OUT`; `RunSpec.cancel`; `RunStatus.attempt`,
  `observed_generation`, `last_heartbeat_at`. All additive.
- ADR-0005 (Draft): the Event `type` vocabulary and the Keeper/Drone
  emitter split.
- `hived apply/get/watch` understand the `Tool` kind.

### Added (M0)

- Repository scaffold: governance docs (LICENSE, DCO, NOTICE, CONTRIBUTING,
  SECURITY, CLAUDE.md), `docs/PROJECT.md` design brief, ADR-0001 through
  ADR-0004 (all Draft).
- `proto/hived/v1alpha1`: Colony, Agent, AgentVersion, Run, Event resource
  definitions and typed `Apply/Get/List/Watch` services, generated via
  `buf` + `connect-go` (`gen/` checked in).
- `internal/store`: Postgres-backed resource store (shared
  `resources`/`events` tables, optimistic concurrency via
  `resource_version`, `generation` bumped only on spec change, AgentVersion
  immutability enforced), plus an in-memory implementation for tests.
  Watch is a polling implementation in M0.
- `hived-keeper`: Keeper API server (`apply/get/list/watch` for all five M0
  resource kinds) with `serve`, `migrate`, and `version` subcommands.
- `hived` CLI (Cobra): `apply -f`, `get`, `watch`, `events`, and `run`
  (creates a `Run`, but it stays `PENDING` — no Scheduler exists yet)
  wired to a live Keeper; `logs` and `approve` exit non-zero with an
  explicit "not implemented until M1" message.
- `deploy/compose/docker-compose.yaml`: Keeper + Postgres by default; a
  mindD placeholder service gated behind the `mind` compose
  profile, not required for a clean `up`.
- CI (`.github/workflows/ci.yaml`): build, race, import-boundary, proto
  drift, lint, store-integration, and (main-only) container jobs.

### Deferred to M1+

Scheduler/reconciliation, the Executor interface and implementations, the
`hived-drone` binary and IPC contract, the Model Gateway, the Tool Broker,
real PASETO token issuance, real mindD memory integration, the Python SDK,
the Helm chart, and OpenAPI publication. See `CLAUDE.md` for the full
scope and out-of-scope breakdown of the current milestone.

[Unreleased]: https://github.com/vibed-project/hiveD/compare/v0.5.0...HEAD
[0.5.0]: https://github.com/vibed-project/hiveD/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/vibed-project/hiveD/compare/v0.3.1...v0.4.0
[0.3.1]: https://github.com/vibed-project/hiveD/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/vibed-project/hiveD/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/vibed-project/hiveD/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/vibed-project/hiveD/releases/tag/v0.1.0
