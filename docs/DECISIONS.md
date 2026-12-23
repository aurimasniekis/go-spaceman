# SpaceMan — Architectural Decisions

> ADR log and open items. Each ADR has **Status · Context · Decision · Alternatives · Consequences**.
> Statuses: `accepted`, `proposed`, `superseded by ADR-NNNN`, `withdrawn`. ADR numbers are never reused.
> A decision that weakens a GOAL.md security requirement is labeled **security-relevant change**.

## 1. Decision log

### ADR-0001 — Modular monolith, single active central instance, cold standby
- **Status:** accepted (2026-11-02)
- **Context:** SM-INV-001 requires one active control plane that owns SQLite. Hallpass solved the same problem the same way (its ADR-0001).
- **Decision:** One Go binary `spaceman` (`serve` plus admin and client subcommands). An exclusive `flock` on `<data>/spaceman.lock`
  enforces one process per data dir. Recovery is restore-from-backup on a new host. SQLite on NFS/SMB is refused.
  A second binary, `spaceman-agent`, runs on nodes.
- **Alternatives:** active-active with PostgreSQL (out of scope by brief); replicated SQLite (adds failure modes).
- **Consequences:** Simple deployment. When the central host is lost, nodes enter disconnect policy (SM-NODE-007) until central returns.

### ADR-0002 — Storage stack follows Hallpass: modernc SQLite, WAL, split pools, goose, sqlc
- **Status:** accepted
- **Context:** Needs CGO-free static builds and predictable concurrency. Both Hallpass and Pulse use `modernc.org/sqlite` v1.61.0.
- **Decision:** `modernc.org/sqlite`. One writer connection with `_txlock=immediate`. N `query_only` readers. Pragmas: WAL,
  `synchronous=FULL`, `foreign_keys=1`, `busy_timeout=5000`, `trusted_schema=0`. Forward-only `pressly/goose` migrations from an
  embedded FS, with a `VACUUM INTO` snapshot before migrating. `sqlc` generates queries. Timestamps are INTEGER Unix microseconds.
  IDs are `<prefix>_` + 26-char lowercase Crockford base32 of a UUIDv7.
  `TxNamed(ctx, name, fn)` retries `SQLITE_BUSY`, and `tx.AfterCommit` carries side effects. The node journal uses the same stack.
- **Consequences:** Static multi-arch binaries. Callbacks must be safe to re-run.

### ADR-0003 — API is code-first OpenAPI 3.1 with huma v2
- **Status:** accepted
- **Context:** Hallpass hand-writes `api/openapi.yaml` and generates a dispatcher. Pulse uses `danielgtaylor/huma/v2` (v2.39.1) on
  stdlib `net/http`, which generates OpenAPI 3.1 from Go types and emits RFC 9457 errors natively. SpaceMan's API surface is very large.
- **Decision:** huma v2 on stdlib `http.ServeMux`. The generated `api/openapi.json` is committed and drift-checked in CI. The web client
  uses `openapi-typescript` + `openapi-fetch`, as Pulse does. HTTP conventions (problem `code` values, `If-Match: "<version>"`,
  `Idempotency-Key`, opaque cursor pagination with `{items,next_cursor}`, integer `version` per resource) follow Hallpass.
- **Alternatives:** hand-written spec plus generator (Hallpass): more drift risk at this scale.
- **Consequences:** One Go type is the single source for the server, docs, the TS client and the Terraform client.

### ADR-0004 — Authorization with Casbin (RBAC with domains)
- **Status:** accepted (operator direction, 2026-11-02)
- **Context:** The brief allows Casbin, and the operator asked for it explicitly instead of a hand-written matrix (Hallpass `internal/rbac`).
  SM-AUTH-003/004 need viewer/operator/admin roles with space scopes and separate permission objects.
- **Decision:** `github.com/casbin/casbin/v2` with an embedded model:
  - request `(sub, dom, obj, act)`;
  - role definition `g = _, _, _` (user, role, domain);
  - domain is a space ID or `*` (global);
  - the matcher allows global grants to apply to every space.
  The built-in roles `viewer`, `operator`, `admin` and their permission policies are seeded and versioned by migration. Objects:
  `space, node, terminal, terminal.takeover, recording, secret, account, queue, inbox, human_action, approval, template, subscription,
  replay, mcp, skill, kb, memory, prompt, backup, user, token, audit, admin`.
  Grant rows (user/token → role, domain) live in SQLite and are loaded through a small store-backed adapter (`internal/authz`). The
  adapter reloads policy after committed grant changes (AfterCommit). Every API operation declares exactly one `(obj, act)`. Handlers
  never hand-roll checks.
  API-token scopes are expressed as Casbin subjects: a token gets its own subject whose roles are a subset of its creator's.
- **Consequences:** The policy is inspectable, testable and documented. Agent/run identities are **not** Casbin users; they get scoped
  run credentials checked by the MCP gateway against space/role grants (see ADR-0012).

### ADR-0005 — Web UI on Mantine 8 with a Night Owl theme, TanStack Router/Query/Store/Form/Table
- **Status:** accepted (operator direction, 2026-11-02)
- **Context:** The operator asked for the component base that fits best among the sibling projects. Pulse, Porch and Deed all use
  Mantine 8.3.18 with TanStack Router 1.170.46, Query 5.104.5, Store 0.11.2, Table 8.21.3, Virtual 3.14.22 and openapi-fetch 0.17.0,
  on React 19.3.1. Hallpass uses Ant Design. The brief asks for a Night Owl-based design. The operator also asked for TanStack Form and TipTap.
- **Decision:** The same pinned versions as Pulse, plus TanStack Form, ghostty-web and TipTap (open-source extensions only). Mantine theme
  tokens come from the Night Owl palette (dark default, Light Owl for the light scheme), with a contrast test for WCAG AA. Production
  embeds the UI through the `embedui` build tag (Hallpass pattern).
- **Consequences:** Shared conventions across the author's projects. Mantine's CSS-variable theming makes the Night Owl identity cheap.

### ADR-0006 — Node connection: outbound WebSocket, versioned JSON protocol, execution leases with fencing
- **Status:** accepted
- **Context:** SM-NODE-001…009. Nodes may sit behind NAT. Central is the single authority.
- **Decision:**
  - **Transport.** `spaceman-agent` dials `wss://<central>/agent/v1/connect` (TLS required except on loopback in dev). It uses `coder/websocket`.
  - **Enrollment.** A one-time enrollment token (shown once, HMAC-stored, short TTL) is exchanged for a node credential `spaceman_nd_…`.
    Central stores only its verifier. Rotation issues a new credential with overlap, and revocation closes the live connection.
  - **Protocol.** `spaceman.node/v1`. Every frame is `{v, id, type, ts, …}`. Commands carry `command_id` (stable), `space_id`, `run_id`,
    `generation`, `idempotency_key`. The node acknowledges each command as `accepted|duplicate|rejected(reason)` and later reports
    observed state. Hello carries the agent version, protocol range, capability inventory (runner and harness versions, git, OS/arch)
    and capacity.
  - **Lease and fencing.** Each space has a central `execution_lease{space_id,node_id,generation,expires_at}`. Every run command and
    every node report carries the generation, and anything that does not match is fenced (rejected and audited).
  - **Renewal and disconnect.** Heartbeats renew leases in bulk. On disconnect, the node stops accepting authoritative operations,
    keeps a grace timer (default 2 min), then interrupts and stops runs per the space's disconnect policy. Recording and the journal continue.
- **Consequences:** Central restarts never duplicate work. Runs whose node is disconnected show `unknown`.

### ADR-0007 — herdr-core is the runner; launch idempotency via terminal name and labels
- **Status:** accepted; contract details in `docs/contracts/herdr-core.md`
- **Context:** `hc` 0.1.16 exposes `terminal.run{name,labels,env,cwd,parent}`. Names are unique among live terminals (`name_taken`).
  `terminal.list{labels}` filters. `server.restart` adopts running programs. Status comes from OSC 7501, which Claude Code and Codex
  both emit natively.
- **Decision:**
  - **Own core.** The node runs its own hc core with `HC_SESSION=spaceman-<node>` and private XDG dirs under the agent data dir.
    It never uses the operator's default core.
  - **Launch.** Each run gets terminal name `r-<run short id>` and labels `spaceman.run`, `spaceman.space`, `spaceman.gen`. The launch
    sequence is: journal intent → `terminal.list{labels:{spaceman.run}}` → adopt or `terminal.run` → journal the observed address and
    pid. `name_taken` resolves to adoption.
  - **Status.** Agent status comes from hc status and turn events, never from screen text.
- **Consequences:** Adoption works across both node and hc restarts.

### ADR-0008 — Harness isolation: per-space, per-instance native config dirs
- **Status:** accepted
- **Decision:**
  - **Config dirs.** Claude Code runs with `CLAUDE_CONFIG_DIR=<data>/spaces/<space>/harness/claude/<instance>`. Codex runs with
    `CODEX_HOME=<…>/codex/<instance>` and always passes `--no-daemon`.
  - **Launch flags.** The harness launches interactively inside hc. SpaceMan MCP is configured with Claude `--mcp-config <file>
    --strict-mcp-config` or Codex `-c mcp_servers.spaceman…`. Both point to the local stdio bridge `spaceman-agent mcp-bridge`.
    Session identity is fixed with Claude `--session-id <uuid>` (resume with `--resume`) and Codex `resume <id>`, the id being
    discovered from `CODEX_HOME/sessions`.
  - **Leakage.** No user-level config is shared across spaces.
- **Consequences:** Leakage tests only need to check directory scoping and the env passed to each run.

### ADR-0009 — Secret delivery to runs through a launcher shim
- **Status:** accepted (2026-11-02). K-2 verified: hc persists `terminal.run.env` in plaintext as `restart_env` in `terminals.json`
  (0644), so the "if hc persists env" branch below applies.
- **Context:** SM-ACCT-004 asks for runner persistence to be inspected before choosing a delivery mechanism. hc keeps
  `terminals.json`, and whether it stores `env` is unverified.
- **Decision (pending verification):**
  - **If hc persists env.** Never put secrets in `terminal.run.env`. The run argv is `spaceman-agent launch --run <id> -- <harness argv>`.
    The shim reads secrets from `<run dir>/secrets.json` (0600, tmpfs where available), unlinks it, exports `CLAUDE_CODE_OAUTH_TOKEN`
    or `OPENAI_API_KEY`/`CODEX_API_KEY` etc., and then `exec`s the harness.
  - **If hc does not persist env.** Env may be passed directly, though the shim stays for uniformity.

### ADR-0010 — Recording from the node via hc attach (observe) into zstd segments
- **Status:** accepted (2026-11-02). K-1 was decoded from real traffic (spike S-3 in `docs/contracts/herdr-core.md`). The PTY-tee fallback
  is not needed.
- **Decision:**
  - **Capture.** The node opens a framed hc connection, calls `terminal.attach{observe:true}` and writes each DATA frame plus resize and
    lifecycle events as JSONL records `{seq, t_us, kind, data_b64|cols,rows|state}`.
  - **Segments.** Records go into zstd segments of at most 8 MiB or 5 minutes. Each flush (≤1 s) is a complete zstd frame, so a partial
    segment decodes up to its last flush.
  - **Gaps.** A reattach after `missed` or a restart emits a `gap` record.
  - **Upload.** Closed segments are uploaded to central storage.
  - **Fallback.** If the frames cannot be decoded reliably, a PTY tee shim inside the terminal records instead. A decision update would record that switch.
- **Addendum (2026-11-17): central acknowledges only a durable, contiguous prefix (SM-REC-003).** Central acks a node's
  recording chunk with `recording.Writer.Stored()`, and the node prunes every record at or below its highest ack. So
  `Stored()` = N means *every record at or below N that the recording will ever hold is synced to disk and none is
  missing below N*, apart from jumps the node itself made (records it never had: `SkipTo`, its own lost disk). Three
  rules keep that true when central's disk fails:
  - **Unsynced tails are cut.** A failed write or sync closes the segment and truncates it to its size at the last
    successful sync (tracked per segment). A frame written after that may still decode from the page cache without
    being on disk, so a writer reopened later would otherwise ack it. If the cut fails, central does not reopen the
    recording (every chunk fails) until a retry of the cut succeeds.
  - **No storing past the hole.** A failed writer is dropped and reopened from disk on the next chunk, and the run is
    marked with the connection the failure happened on. On that connection, a chunk whose first new record is above
    `Stored()+1` (records the node sent behind the lost ones) is not stored and is acked `Stored()`. A chunk that starts
    at or below `Stored()+1` ends the mark. So does any chunk on a later connection, because the node's catch-up
    re-ships from its acknowledgement first, and a jump there is one the node made itself. Refusing it would stall the
    recording for good.
  - **The node re-ships because central closes the connection.** Any chunk central could not store (open, write or
    sync failure) is acked with what is stored, and then the hub closes the node connection (1013, try again later).
    Messages queued behind the chunk are never read. The node re-ships records above its acknowledgement only in the
    catch-up pass of a new connection, and that pass runs before the run's live output (`shipLive`). So the close is
    what makes the node fill the hole. We chose this over a node-side rule ("an ack below what was sent starts a
    catch-up") for three reasons. First, an ack below the sent sequence is also the normal state while chunks are in
    flight, so the node could not tell a lost chunk from a slow one without per-chunk correlation or a protocol
    change. Second, the close needs no protocol change. Third, it leaves the
    node's ack and catch-up handling (`internal/agent/record.go`, including the persisted acknowledgements of
    ADR-0097) unchanged.
  - **Consequence: what a close costs, and when central closes.** Closing the connection runs the node's disconnect
    handling: every live run of the node is marked `unknown` and its live terminals are cut, until the node reconnects
    (its backoff is 1 s, doubling to a 30 s cap) and reports them. A space's lease is not revoked by it, but the
    reconnect has to land within the lease TTL margin or the node's spaces lose their lease. Central therefore closes
    only when a re-ship can help, and at most once per run and connection. A write or sync failure closes (once;
    chunks already on their way behind it are refused in the backoff without closing again, and a refusal on a *new*
    connection, which needs a re-ship, closes it once more). A recording that cannot be opened (permissions, the
    object store) does not: central logs it, acks the chunk with what is stored (no ack at all when that is 0: ADR-0097
    addendum, decision 3) and stores
    nothing past that hole on the connection, so the node keeps the records and re-ships them on its next
    connection, whenever that is. Such a recording can stall until then; the alternative, a reconnect per failing run
    every few seconds, would flap every other run of the node. A storage failure that persists (a cut that keeps
    failing, a disk that stays broken) closes each new connection once while it holds, so at the node's reconnect
    backoff rate (about once per 30 s at its cap), and every such close marks the node's live runs unknown.
  - **Older nodes.** Agents before v0.1.4 ship live output *before* the catch-up on a connection (`proto.MinMinor` is
    0, so they are accepted). On a new connection their first live chunk can jump past the hole, end the resync mark
    and be acked over it, so for them the close does not guarantee a gap-free copy: the hole can stay as a
    gap in central's recording. The mark is not kept across connections for them (the node's
    catch-up on that connection cannot be told apart from its own jumps).
  - **Marks are pruned.** The marks above are dropped when the run ends and when the run has not been shipped to for
    an hour (swept every minute), except a failed segment tail that cannot be cut yet. The resync mark is not aged: it
    guards a live connection, so it ends with that connection (the hub's disconnect) or with the run.
  - **Reopen backoff.** After a failure central does not open the run's recording again for a short while (5 s). Opening
    reads the whole recording under the global lock, and a failed flush used to leave a new empty segment behind. A
    chunk inside the window is refused without touching the disk: it is acked with what was stored when the writer
    failed, and the hub still closes the connection, as for any chunk that is not stored (without the close the node
    never re-ships). A failed segment with nothing synced is removed rather than truncated to zero bytes. A successful
    chunk ends the backoff.
  - **Limitation.** A process restart right after a failed sync can still find that frame in the page cache. Linux
    reports a writeback error only to file descriptors that were open when it happened, so the new process cannot
    detect it. The cut covers failures within one central process.

### ADR-0011 — Pulse ingestion: one durable consumer per subscription generation
- **Status:** accepted; contract details in `docs/contracts/pulse.md`
- **Context:** In go-pulse v0.1.3, `Subscribe(Durable(name))` creates `<clientID>_<name>` with a single filter, and binds an existing
  consumer **without updating its config**. Grants are `durable:subject:name`. JetStream dedup lasts only 2 minutes.
- **Verified (K-4, `internal/natsauth/grants.go` @ v0.1.3):** durable grant names are exact (`^[a-z0-9][a-z0-9_-]{0,47}$`, no patterns).
  A `durable:<subject>:<name>` grant permits `$JS.API.CONSUMER.CREATE.<stream>.<clientID>_<name>.<subject>`, plus INFO, MSG.NEXT,
  **DELETE**, ACK and FC for that consumer only. The grant subject is a NATS permission pattern, so a narrower filter inside it is permitted.
- **Decision:**
  - **Durables.** Each space subscription has its own **fixed** durable name, `sm-<subscription short id>` (at most 48 chars), so fan-out
    is natural (SM-EVT-012). The UI and API show the exact grant the Pulse operator must add.
  - **Cursor.** "Continue" keeps the consumer. "Start now" or "replay from T/seq" **deletes and recreates** the same-named consumer with
    `OnlyNew` or `Since(T)`/`FromSeq(n)`. The grant allows the delete, and because the consumer is gone the SDK applies the new start
    position. That edit is audited, and replay is labeled distinctly from retry.
  - **Filter changes.** Changing the effective filter outside the granted subject needs a new grant, and SpaceMan validates this before activation.
  - **Handler.** The handler validates, renders and inserts the inbox item in one write transaction, with
    `UNIQUE(subscription_id, event_id)` where event_id is `Nats-Msg-Id`. It returns nil (ack) only after commit. Invalid events are
    recorded in quarantine first and then returned as `Terminal`.
  - **Transient errors.** These return an error, which naks with SDK backoff.
  - **Templates.** The GitHub template's `repository` variable becomes a payload filter on `repository.full_name`, because the
    go-pulse-github subject does not contain the repo.
- **Consequences:** Operators grant one durable per subscription. Spaces never share a consumer.

### ADR-0012 — Agent identity and MCP: run-scoped credentials via the node bridge
- **Status:** accepted
- **Decision:**
  - **Credential.** Each run gets a run credential (random, HMAC-stored) bound to space, run, instance and role, valid while the run
    lease is valid.
  - **Bridge.** Harnesses talk MCP to `spaceman-agent mcp-bridge` over stdio. The bridge forwards to central over the node connection,
    attaching the run credential.
  - **Checks.** Central authorizes every tool call against the run's role grants. It never uses Casbin user policy for agents and never
    takes the model's word for anything.
  - **Upstream.** Credentials for upstream MCP servers stay central.

### ADR-0013 — Attachments stored as artifacts, bodies as Markdown, TipTap composer
- **Status:** accepted (operator addition, 2026-11-02)
- **Decision:**
  - **Storage.** Attachments are artifacts (`att_…`) in the artifact store (local FS or S3), content-addressed by sha256 and tracked per
    space for quotas.
  - **Upload.** Upload is a separate idempotent multipart call. Items reference attachment IDs. Unreferenced uploads are garbage-collected
    after 24 h.
  - **Bodies.** Item bodies are Markdown. The TipTap composer serializes to Markdown. The server never accepts HTML bodies.
  - **Serving.** Downloads are authorized against the owning space with `Content-Disposition: attachment`. Only png, jpeg, gif and webp
    images are allowed inline. Responses carry `X-Content-Type-Options: nosniff` and `Content-Security-Policy: sandbox`.
  - **Implementation notes (M2-01).** Content is written before the database transaction (no I/O inside it). Garbage collection
    removes unreferenced rows after 24 h, then content no row points to, skipping content touched in the last hour so a
    concurrent upload of the same bytes is never lost. Only the local backend existed at first; the S3 backend followed
    with ADR-0048. Per-space quota: `artifacts.space_quota_bytes` (1 GiB); per-upload limit: `http.max_upload_bytes`.

### ADR-0014 — Memory sync via git bundles over the node protocol
- **Status:** accepted
- **Decision:**
  - **Layout.** The node keeps one bare repo per (space, kind) and an instance worktree per agent instance.
  - **Checkpoints.** Checkpoints are debounced commits (default 30 s quiet, at most 5 min).
  - **Sync.** The node sends `git bundle` ranges with an expected parent. Central applies them to its bare repo only as a fast-forward.
  - **Conflicts.** On conflict, central rejects and the node keeps `refs/spaceman/conflicts/<ts>` locally. The conflict is reported for
    reconciliation (a merge commit by an agent or operator). No force updates ever.

### ADR-0015 — Outbound events: transactional outbox relayed to Pulse
- **Status:** accepted
- **Decision:**
  - **Outbox.** Outbox rows (`evt_…`) are written in the same transaction as the state change. A single relay publishes them with
    `Publish(WithID(evt id))`, marks a row done only after the PubAck, and retries with 2^(n-1) s ±50% backoff capped at 5 min, dead-lettering after 24 h.
  - **Subjects and types.** Subjects are `evt.spaceman.<area>.<entity>.<action>` and types are `spaceman.<area>.<entity>_<action>.v1`
    (Porch convention).
  - **Correlation and causation.** Pulse defines no contract for these, so SpaceMan defines its own extension headers,
    `spaceman-correlation-id` and `spaceman-causation-id`, and documents them as SpaceMan-specific.

### ADR-0016 — Docs site: VitePress 1.6.4 + Mermaid via vitepress-plugin-mermaid (Porch setup)
- **Status:** accepted
- **Decision:** Use the Porch setup: `vitepress-plugin-mermaid` 2.0.17, `mermaid` 11.17.2, a `check-mermaid` script, base `/go-spaceman/`,
  and a `Shot` component for screenshots taken by Playwright from a seeded demo instance.

### ADR-0017 — Dead-daemon enforcement via a per-space lease-guard parent terminal
- **Status:** accepted (2026-11-02), based on spike S-2 in `docs/contracts/herdr-core.md`
- **Context:** SM-NODE-008: a dead `spaceman-agent` cannot enforce its own disconnect timeout. hc ends child terminals when their parent's
  program ends, unless `outlive_parent` is set.
- **Decision:**
  - **Guard terminal.** For each space with active runs, the node starts a guard terminal `g-<space short id>` (`no_parent:true`) running
    `spaceman-agent lease-guard --lease-file <space run dir>/lease.json`. It ends with the space's last live run (ADR-0043).
  - **Daemon side.** The daemon rewrites the lease file atomically. Its `valid_until` is the central lease expiry plus the disconnect grace.
  - **Guard side.** The guard checks the file every second, uses only local time and the file, and exits when `now > valid_until` or the
    file is missing or invalid.
  - **Runs.** Every run terminal is started with `parent: g-<space>`, never with `outlive_parent`.
  - **Restart.** When the daemon restarts it adopts the guard and its children if both are live. If the guard ended, the runs ended with it,
    and the daemon reconciles them as stopped by lease expiry.
- **Consequences:** Disconnect enforcement holds even if the daemon crashes or is SIGKILLed, as long as the hc core and holder are alive.
  Documented limits:
  - It does not hold if hc itself is killed (the programs die anyway, `holder_lost`).
  - It does not hold if a node operator edits the lease file.
  - Ending a terminal does not prove that processes spawned outside hc stopped.
  - The graceful path, where the daemon is alive, sends `terminal.interrupt` first, then `kill`, per the space's disconnect policy.

### ADR-0018 — Foundation packages derived from Hallpass
- **Status:** accepted (2026-11-02)
- **Context:** The brief asks SpaceMan to follow Hallpass's actual implementation for storage, keyring, audit and observability, and to prefer
  sibling repositories for exact conventions. Hallpass is Apache-2.0 by the same author, and its foundations are tested and security-reviewed.
- **Decision:** These packages are adapted from go-hallpass v0.7.0 (`bdd8329`) with renamed identifiers, SpaceMan migrations and SpaceMan metric
  families, rather than rewritten: `internal/{store,keyring,audit,ids,clock,buildinfo,obs,config}` and `tools/analyzers/txscope`.
  Inherited comments that cite Hallpass requirement IDs are marked "Hallpass HP-…". Attribution is in NOTICE.
- **Consequences:** Same crypto, transaction and redaction behavior as Hallpass, including its tests. Bug fixes in either project should be
  considered for the other.

### ADR-0019 — Root-token bootstrap, scoped API tokens, MFA for privileged grants
- **Status:** accepted (2026-11-02). **Security-relevant change** relative to Hallpass, reviewed as follows.
- **Context:**
  - SM-AUTH-005 requires a full-scope, non-expiring root token, shown once. Hallpass instead issues a 30-minute setup token and has no root token.
  - SM-AUTH-006 requires API tokens with scopes. Hallpass gives each token exactly one role.
- **Decision:**
  - **Bootstrap.** `spaceman admin bootstrap` runs offline, under the data-directory lock and with the KEK. It issues the root token `spaceman_rt_…`
    (HMAC-stored, hint only), which holds `admin` in `*`.
  - **First admin.** The root token creates the first administrator, through the API or the `/setup` UI.
  - **Rotation and revocation.** Rotation is available online (global admin or root) and offline (CLI). Revocation is refused while no enabled
    global administrator exists. Every step is audited.
  - **What root cannot do.** Root cannot issue API tokens, since it is not a user. Root authority does not bypass service-level invariants.
  - **API tokens.** Each token carries its own grant set, and each grant must be covered by the creator's grants (`authz.Covers`). Requests are
    authorized as both token and creator (`AllowedAll`), so a token loses whatever its creator loses.
    *Amended 2026-12-03 (ADR-0117):* a token grant may be narrowed to some permissions of its role, and is then covered
    when the creator holds every listed permission there; when a token issues a token, its grants must also be covered
    by the issuing token's own grants.
  - **MFA.** TOTP is mandatory for local accounts holding any operator or admin grant, and for all local accounts when `auth.require_totp` is on
    (the production default).
- **Consequences:**
  - The root token is a standing full-authority secret. Operators are told to store it offline and revoke it after creating administrators.
    The docs and the `/setup` flow say so.

### ADR-0020 — Web UI content security policy allows WebAssembly for the terminal
- **Status:** accepted (2026-11-02). **Security-relevant**: it relaxes the Pulse/Hallpass UI policy in two directives.
- **Context:**
  - The live and replay terminal uses ghostty-web 0.4.0 (MIT), which compiles Ghostty's VT parser as WebAssembly.
  - The package inlines the module as a `data:application/wasm;base64,…` URL. It fetches that URL and calls `WebAssembly.instantiate` (verified in
    `dist/ghostty-web.js`).
  - The Pulse/Hallpass UI policy (`script-src 'self'`, `connect-src 'self'`) blocks both steps.
- **Decision:** UI pages (not the API, whose policy stays `default-src 'none'`) are served with
  `default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:;
  connect-src 'self' data:; worker-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'`.
  - `'wasm-unsafe-eval'` allows compiling WebAssembly only. JavaScript `eval` and inline scripts stay forbidden, and `check-dist` fails a build
    that contains an inline script.
  - `connect-src data:` lets the page fetch its own inlined module. A `data:` URL carries no credentials and reaches no server, so it cannot be
    used to exfiltrate data to another origin.
  - `style-src 'unsafe-inline'` is inherited from Pulse and Hallpass (Mantine sets inline styles).
  - *Update 2026-11-12 (ADR-0076), tightening:* the page compiles the package's `ghostty-vt.wasm`, served as a hashed
    asset from its own origin, and no longer uses the inlined `data:` module. `connect-src` is back to `'self'` alone.
- **Consequences:**
  - Terminal output is untrusted program output. It is rendered by the VT parser onto a canvas, never as HTML.
  - The terminal is watch-only (`disableStdin`): keystrokes in the page are never sent to the run. Operator input goes through the separate,
    permission-checked `send-input` operation.

### ADR-0021 — Claude first-run state and folder trust are seeded for the run's directory only
- **Status:** accepted (2026-11-02). **Security-relevant**: SpaceMan answers Claude Code's folder-trust prompt.
- **Context:**
  - Each space and instance has its own `CLAUDE_CONFIG_DIR` (ADR-0008). A fresh one stops at the first-run theme picker and
    then at "Is this a project you trust?" (spike S-5). An unattended run would wait forever.
  - The run's working directory is created and owned by SpaceMan inside the space folder; operators chose to run an agent
    there when they launched the run.
- **Decision:**
  - Before a launch, the node agent merges into `$CLAUDE_CONFIG_DIR/.claude.json`: `hasCompletedOnboarding: true`, a
    theme, and `hasTrustDialogAccepted: true` for exactly the run's working directory and, when the run has one, the
    memory folder it adds with `--add-dir` (symlinks resolved). Nothing else in the file is changed, and no other directory
    is trusted. (The memory folder is trusted since Claude Code 2.1.326 started asking about `--add-dir` directories.)
  - The launcher shim removes inherited Claude Code and Codex session markers and node-level provider credentials
    (`ANTHROPIC_*`, `CLAUDE_CODE_*`, `OPENAI_API_KEY`, `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN`) before applying the run's
    own secrets, so a run uses only its SpaceMan account (SM-ACCT-004).
- **Consequences:**
  - Trusting the directory lets Claude Code read project settings and hooks committed in that repository. That is the
    same trust an operator gives by launching an agent there; the permission mode still governs tool use.
  - Keys are taken from observed 2.1.316 behaviour, not a documented API; a harness upgrade is re-verified by the real suite.

### ADR-0022 — Agent tools travel over the node connection; one sealed credential per run
- **Status:** accepted (2026-11-02). **Security-relevant**: run tokens are now also stored encrypted.
- **Context:**
  - ADR-0012 puts agents behind `spaceman-agent mcp-bridge`, forwarding to central over the node connection.
  - Launch commands are re-sent until the node acknowledges them. Issuing a new token on every send revoked the token
    the running harness already held, so its tool calls failed (found by `TestAgentToolsOverBridge`).
- **Decision:**
  - Node protocol minor 1 adds `tool.call` and `tool.result`. The node forwards a call only for a run whose token it
    issued; central authenticates the token itself, checks that the run belongs to that node, and runs the tool with a
    25-second deadline and at most 8 concurrent calls per node. The bridge waits at most 30 seconds.
  - The bridge asks central for the run's catalog (`_catalog`) and serves exactly those tools. Grants are by run kind,
    in code (`internal/agenttools`); arguments can never select another space or requester.
  - A run has one token for its lifetime. It is stored as a MAC (authentication) and sealed with the keyring purpose
    `credential` (re-delivery). Ending the run revokes it.
- **Consequences:**
  - A keyring compromise exposes active run tokens; they grant only that run's tools while it is active.
  - Internal errors reach the agent as "internal error"; details are logged centrally.

### ADR-0023 — The MCP gateway gives each run its own upstream session and dials only allowed addresses (security-relevant)
- **Status:** Accepted, 2026-11-02.
- **Context:** SM-MCP-001/002 require external MCP servers to be reached through SpaceMan: agents never get their
  address or credentials, grants are per space and role, and upstream sessions must not be assumed stateless or safe to
  multiplex. An upstream address chosen by an administrator could also point at internal services (SSRF).
- **Decision:**
  - Servers are registered centrally (streamable HTTP only). Request headers are sealed with the keyring purpose
    `credential` and are write-only; only their names are returned.
  - A grant names a space and a space role (or `*`) and optionally a subset of tools. A server may also restrict the
    tools it offers. Tools are exposed as `<slug>__<tool>`; slugs are unique and cannot contain `__`, so names never
    collide with each other or with SpaceMan's own `spaceman_*` tools. Names longer than 64 characters are not offered.
  - Agent calls travel the existing tool path (ADR-0022). Central opens **one upstream session per run and server**,
    never shared or reused by another run, closed when the run ends, the grant is revoked, the server changes, after
    10 idle minutes, or after a transport failure. At most 256 sessions are open at once.
  - Every call re-reads the grants. A per-server call timeout (≤ 20 s), a per-server concurrency limit across runs, an
    argument limit (256 KiB) and a result limit (≤ 4 MiB, enforced on the HTTP body as well) apply. Each call is audited
    with run, server, tool and outcome, never arguments or results.
  - The gateway client declares no client capabilities: upstream servers cannot ask the agent for sampling,
    elicitation or roots. The standalone SSE stream is disabled.
  - Egress: the dialer checks the address actually connected to, after DNS resolution. Link-local, multicast,
    unspecified and broadcast addresses are always refused. Loopback, RFC 1918, CGNAT, unique-local IPv6 and the IPv6
    translation prefixes are refused unless the server is marked `allow_private` by an administrator; plain http is
    accepted only then. Environment proxies are ignored and redirects are never followed.
- **Consequences:**
  - Upstream state is per run: a relaunched run starts a fresh upstream session.
  - Tools are listed when the harness starts its MCP bridge; tools granted later appear on the next launch, while a
    revocation applies on the next call.
  - Results are passed to the agent as the upstream sent them and are untrusted content (prompt injection risk).
  - Configured approvals for gateway calls arrive with the approval gateway (M3-05).

### ADR-0024 — Enforced approvals gate SpaceMan's own operations without waiting (security-relevant)
- **Status:** Accepted, 2026-11-02.
- **Context:** SM-APPR-001…005 distinguish advisory approvals from enforced ones, which bind the exact operation,
  resource, arguments, requester, expiry and uses, recheck authorization, prevent replay and keep approval state apart
  from execution state. Agents must not hold MCP calls open waiting for people.
- **Decision:**
  - Enforcement covers operations SpaceMan performs: built-in agent tools (`spaceman.<tool>`) and gateway tools
    (`mcp.<server>.<tool>`). Policies (global administration) name operations exactly or by a `.*` prefix, per space or
    for every space. The tools needed to ask and talk to people can never be gated.
  - A gated call without a matching approval returns at once with an approval request: an `approvals` row and a human
    action of type `approval` (created with a dedup key, so a crash between the two is repaired on the next call). The
    agent is notified of the decision and calls again. The `approval:` dedup namespace is reserved for this service,
    and an action under it that the service did not write is never linked (ADR-0087).
  - An approval matches only the same operation, resource (MCP servers by ID), space, requesting **run** and digest:
    SHA-256 over the operation, resource and canonical JSON arguments (sorted keys, numbers kept exactly).
  - Deciding needs `approval:decide` (API). Before every execution the approver is checked again (user active, API
    token unrevoked or root token current, policy still granting `approval:decide`); otherwise the approval is revoked.
  - One use is taken and the execution recorded in a single write transaction with a conditional decrement, so
    concurrent calls cannot overrun the uses. Executions (`executing`, `succeeded`, `failed`, `interrupted`) are
    separate from the decision (`pending`, `approved`, `denied`, `expired`, `revoked`). Executions found running at
    start-up are marked interrupted and never retried.
  - Previews redact secret-looking fields; the digest covers the real values; arguments are never logged or audited.
- **Consequences:**
  - A relaunched run needs new approvals for the same operation.
  - Shell commands and harness-native permission prompts are not covered.
  - An interrupted execution may or may not have taken effect; people decide whether to approve it again.

### ADR-0025 — Role memory is Git history owned by the node and preserved centrally by fast-forward only
- **Status:** Accepted, 2026-11-02.
- **Context:** SM-MEM-001…006: memory keyed by space and role, shared by every instance, one bare repository per
  collection with instance checkouts on the node, debounced checkpoints, bounded asynchronous sync, parent revisions for
  concurrency, conflicts preserved and reported (never overwritten or force-pushed), central guaranteeing only
  acknowledged history, and central edits following active ownership.
- **Decision:**
  - The node keeps `<data>/memory/<space>/<role>/shared.git` and `instances/<instance>` checkouts and runs the `git`
    command line with hooks and fsmonitor disabled, no system or global config and repository paths instead of
    remotes (agents can write their checkout's `.git`).
  - Checkpoints happen 15 seconds after a run reports idle or done, and at once when a run ends. A checkpoint publishes
    to the shared history by fast-forward or a clean merge. On a conflicting merge the shared version wins; the
    instance's history is pushed to `refs/conflicts/<instance>-<time>` and its versions of the conflicting files are
    committed under `conflicts/`, for the role to reconcile.
  - Within 5 seconds of a publish (backoff up to 10 minutes on failure; again on reconnect) the node sends a Git bundle
    from the last acknowledged head (`memory.sync`, node protocol minor 2, at most 2 MiB). Central fetches it into
    the collection's bare repository and moves `main` only if the new head descends from central's acknowledged head
    (compare-and-swap on the ref and the database). Otherwise it keeps the history under `refs/conflicts/node-<time>`
    and answers `conflict`; a bundle on a base central lacks is answered `missing_base` and resent in full.
  - Only the space's assigned node may sync a space's memory. Central offers read-only files and history; marking a
    conflict reconciled is its only write.
  - The node reports per-collection status (`memory.status`): uncheckpointed files, unsynced commits, pending sync,
    last acknowledgement, conflicts, retries and the last error.
- **Consequences:**
  - Central needs `git` to store memory; without it, syncs are refused and the UI says so.
  - Changes newer than the last acknowledgement exist only on the node.
  - Rewritten history (e.g. after a restore) is preserved but not applied; reconciling it is a person's decision.

- **Addendum, 2026-11-17 — harness configuration never travels through role memory (security-relevant change).**
  - Context: the checkout is passed to Claude Code with `--add-dir`, which loads `.claude/skills` and `.claude/commands`
    from it as project skills and commands (seen on Claude Code 2.1.325, and on 2.1.326 with folder trust; its prompt also
    mentions the folder's git settings). Role memory is shared by every instance of a role, so a skill or command one
    instance wrote would become active in all of them. Two options: (a) the node refuses harness-config paths, (b) memory
    is documented as trusted like code. (a) is chosen: memory stays notes, never a channel that carries behaviour, in line
    with the memory hardening of ADR-0094 and the node's Git hardening above.
  - Decision: the node writes two files into each checkout's `.git` before it creates, moves or stages one:
    `info/exclude`, so `.claude/`, `.codex/` and `.agents/` (at any depth) and a top-level `.mcp.json` are never staged,
    and `info/sparse-checkout` (non-cone, `core.sparseCheckout`), so those paths are never written to the working tree
    when a checkout is reset to, fast-forwarded onto or merged with history that already holds them (pushed by an older
    agent). `prepare` applies it to an existing checkout too (`sparse-checkout reapply`), which removes such files from
    its working tree. A conflict preserve skips such paths. `CLAUDE.md` and `AGENTS.md` notes stay allowed: they are text.
  - Why on the node and not at central: the node is the only place memory is materialised and loaded by a harness, a
    sparse checkout keeps the tree clean (no dirty status, so fast-forward is not blocked), and rejecting a bundle at
    central would stall a whole collection's sync over one bad commit. Central keeps the history it was given, old
    commits included; history is not rewritten. Central's file listing may therefore still show such paths.
  - Limits: the agent can edit its own `.git` (see above), so this is a guard against accident and against content
    arriving from other instances, not a sandbox; the guard is rewritten on every checkpoint and prepare. A harness-config
    file an instance writes into its own checkout is never staged or shared. It is removed from that checkout's working
    tree only by `sparse-checkout reapply`, which `prepare` runs when `core.sparseCheckout` was not already true (a
    checkout created before this filter); later files stay local until the operator removes them. Memory content is
    still untrusted text (AGENTS.md): it is never an authority source.
  - Evidence: `TestMemoryHarnessConfigDoesNotTravel`, `TestMemoryHarnessConfigInOldHistoryIsNotMaterialised`,
    `TestMemoryHarnessConfigRemovedFromExistingCheckout` (`internal/agent`); with the guard disabled they fail.

### ADR-0026 — KB support runs as per-requester kb sessions; KB changes are proposals accepted on the node
- **Status:** Accepted, 2026-11-02.
- **Context:** SM-KB-001…007 and SM-CTRL-005: optional KB repositories; any permitted agent asks; one support session
  per requester with continuity, limits, queuing, cancellation, timeouts, idle sleep, recovery and cleanup;
  correlation; mixed harnesses; concurrent KB writes in separate worktrees with serialized or reviewed acceptance and
  preserved conflicts; KB sessions must not orchestrate workers or change policy; no MCP call may wait for an answer.
- **Decision:**
  - A KB is configured per space (repository folder, knowledge branch, the space role its sessions run as — a template
    of kind `kb` —, entry instructions, an optional validator command, write policy `read_only` / `review` /
    `serialized`, admitted requester roles, session limits). Admission is that configuration: asking is a scoped
    operation, not permission to launch runs.
  - Each requesting agent **instance** gets one session: its own `kb` run, instance (harness configuration and
    conversation) and worktree on `kb/<kb>/<session>`. Sessions run within the KB's own `max_sessions` pool, separate
    from workers, so workers waiting on KB answers cannot starve it; further requests queue.
  - `spaceman_kb_ask` returns at once. One scheduler goroutine (woken by events, one timer for the nearest deadline)
    dispatches each session's requests one at a time as durable SpaceMan messages, starts or resumes sessions
    (resuming the harness conversation), times requests out, puts idle sessions to sleep by stopping their run, marks
    sessions whose run died as failed and offers their request again (at most twice), and closes old sessions.
  - The session answers with `spaceman_kb_answer` (basis `committed`, `proposal` or `none`, and evidence: paths and
    revisions); the requester is notified by message and reads it with `spaceman_kb_get`. Claude's SendMessage is not
    used (unverified across separate runs); the same tools work for Claude Code and Codex.
  - KB sessions commit only on their branch and offer commits with `spaceman_kb_propose`. Acceptance is a node command
    (`kb.accept`, protocol minor 2): the commit must be on the session's branch; the knowledge branch moves by
    fast-forward or a clean merge built with `merge-tree`/`commit-tree` (no checkout, no hooks), only after the
    validator passed in a temporary worktree, and only by compare-and-swap; a branch checked out anywhere is never
    moved; conflicts change nothing and are reported. Review KBs wait for a person; serialized KBs accept one proposal
    at a time. Results come back as `kb.result` and are resent after reconnects.
  - KB sessions get no orchestration tools; the KB repository, role memory and the support conversation stay separate.
- **Consequences:**
  - The validator runs on the node with the node user's rights, like agent programs; configuring it needs kb:write.
  - A session resumed after sleep continues its conversation only where the harness supports resume.
  - Knowledge branches must not be checked out in a linked worktree where SpaceMan should move them.
  - **Amendment (2026-11-20, v0.1.16): the repository's own checkout may hold the target.** KB repositories are ordinary clones
    with the default branch checked out, so "never moved when checked out anywhere" refused every acceptance. When the
    target is checked out in the repository's own checkout, SpaceMan advances it with `git merge --ff-only` in that
    checkout (the new tip always descends from the old one), after the validator passed and only if the checkout has no
    modified or staged tracked files, no merge, cherry-pick or revert in progress, and HEAD and the branch are still the
    commit the proposal was checked against. Untracked files alone do not block; the merge runs with
    `--no-overwrite-ignore`, so an untracked or ignored file the new tip would overwrite fails the acceptance (naming
    the checkout) and the ref does not move. A rebase of the target in the repository or any linked worktree refuses
    the acceptance before any ref is moved, also on the plain ref-update path. After the merge HEAD and the branch must
    both equal the new tip, else the proposal fails as moved; nothing is ever reset or forced. The merge passes
    `--no-verify-signatures`: the merge commit SpaceMan builds is unsigned, so `merge.verifySignatures` in the
    repository's config would fail every acceptance with a misleading reason; the commit was already vetted by the
    session-branch check, the validator and the compare-and-swap. A dirty or moved checkout fails the proposal naming
    the checkout and changes nothing. With no checkout holding the
    target the ref moves alone as before. A target held by a linked worktree is still refused (its `.git` is a pointer
    file, which the node's Git guard does not run in). Not security-relevant: no new authority, the node user already
    owns the repository, hooks stay disabled.

### ADR-0027 — Dreams consolidate memory through ordinary checkouts; evidence advances only after a checkpoint
- **Status:** Accepted, 2026-11-02.
- **Context:** SM-DREAM-001…004: a dreamer is a normal agent on the space's node; it reads permitted transcripts,
  memories, KB repositories and instructions without administrative APIs or recordings; scheduled and manual runs with
  time, token and evidence budgets; bounded discovery; evidence positions advance only after results are durably
  checkpointed; its own transcripts are excluded by default; a set prompt method; findings go to control, KB or human
  actions; a no-change dream is a success.
- **Decision:**
  - A dream configuration names a space role whose template is of kind `dreamer`, the role memories it consolidates,
    whose transcripts it may read (its own role excluded unless configured), an interval (0 = manual), a time budget
    (enforced: the run is stopped and the dream is `timed_out`), a token budget (told to the dreamer; not enforced) and
    an evidence budget (files and bytes). One scheduler goroutine with one timer starts due dreams and enforces budgets;
    one dream per configuration runs at a time; the configuration keeps one dreamer instance across dreams.
  - The node prepares `<space>/dreams/<run>`: the dreamer instance's ordinary checkouts of the target memories
    (`memory/<role>`), copies of transcript bytes written since the configuration's committed position (Claude Code
    `projects/**/*.jsonl` and Codex `sessions/**/*.jsonl` under the space's instances; at most 5000 entries walked;
    newest first, within the budget), and `DREAM.md`. The positions read are journaled as pending.
  - The dreamer reports with `spaceman_dream_report` (summary, changes, findings, `no_change`) and publishes findings
    with the ordinary tools. Central then sends `dream.commit`: the node checkpoints and publishes each memory checkout
    first and only then commits the pending positions; its ack marks the dream `succeeded` (or `failed`) and central
    stops the run. A dream that ends without reporting, or runs out of time, advances nothing.
  - The method is SpaceMan's own built-in prompt `dream-consolidation` (seeded in the prompt catalog): orient, search
    narrowly, consolidate, correct contradictions, preserve provenance, absolute dates, compact indexes, conservative
    pruning, flag instruction conflicts, never rewrite policy, never promote personal notes into authority.
- **Consequences:**
  - Dream memory changes merge with other instances' like any checkpoint; conflicts are preserved (ADR-0025).
  - Copies of transcript segments live in the dream folder on the node; they are as sensitive as the transcripts.

### ADR-0028 — Usage comes only from harness records; transcripts are stored apart from recordings
- **Status:** Accepted, 2026-11-02.
- **Context:** SM-REC-005 and §30: keep recordings, native transcripts and normalized metadata distinct; normalize only
  available data; unknown usage is unknown, not zero; estimates keep their pricing assumptions; do not claim hard
  currency limits when usage is delayed.
- **Decision:**
  - The node reads usage from the harness's own records: for Claude Code, its session transcript (spike S-7). Token
    counts are summed per model with streamed records counted once (last record per `message.id`). Claude Code's own
    `cost-state` estimate is kept as an estimate with its source and assumptions ("API list prices; subscription
    accounts are not billed per token"). SpaceMan has no price table of its own.
  - Codex's records are unverified, so its usage is reported with source `unavailable`; the API and UI show
    "unknown" and space totals count such runs separately instead of adding zero.
  - Usage is reported after idle periods (debounced 30 s) and finally when the run ends (`usage.report`); a final
    report is never overwritten.
  - After a run ends, the node uploads its native transcript (at most 64 MiB; longer ones keep their start, marked
    truncated) in 1 MiB chunks, stop-and-wait, resumable from central's offset after reconnects (`transcript.chunk` /
    `transcript.ack`); central verifies the SHA-256 before storing it under `transcripts/`. Transcripts are downloads
    only, need recording permissions and can be deleted.
- **Consequences:**
  - Usage during a run is "so far"; budgets that need exact spend cannot be enforced from it.
  - Transcripts contain whatever the session saw, including possible secrets.

### ADR-0029 — OIDC sign-in ported from Hallpass; SSO grants apply only to SSO sessions (security-relevant change)
- **Status:** Accepted, 2026-11-02.
- **Context:** SM-AUTH-001 asks for Hallpass's actual OIDC implementation; SM-AUTH-002 for Porch per its contract
  (`docs/contracts/porch.md`: discovery, PKCE S256 only, `porch.groups` via a dotted `groups_claim`, `porch.roles`
  always empty, stable `sub`). K-11 asked that SSO-sourced grants apply only to SSO sessions (Hallpass SR-26).
  Adding a second way to sign in and a second source of grants widens the authentication surface, so this is recorded
  as a **security-relevant change**.
- **Decision:**
  - `internal/oidc` is ported from go-hallpass `internal/oidc` at `bdd8329` (provider, flow, admin, remote, the
    in-process test IdP and the tests), with operators → users and `operator_identities` → `user_identities`
    (migration 0021). Unchanged from Hallpass: single-use 10-minute state bound to the browser by a cookie
    (`__Host-sm_oidc`), nonce, PKCE S256 always, ID tokens RS256/ES256/EdDSA only with iss/aud/azp/exp/iat/nbf/nonce
    checks and ≤ 60 s skew, a cached JWKS with rate-limited refetch on unknown key IDs, identity by `(iss, sub)` and never
    by email, no email merge for JIT users, JIT only with at least one matching rule (groups, verified email domain,
    `tid`, `hd`), access and refresh tokens discarded, upstream step-up with `prompt=login`, `max_age=0`, `auth_time` and
    optional `acr_values` (local TOTP fallback only where the provider allows it), self-link with recent
    authentication, admin link by subject, single-use link invitations (`link_code`, 72 h), test login with an
    in-memory preview, sanitized `return_to` (SR-24), audited denials.
  - Provider HTTP (discovery, JWKS, token): its own client with TLS verification always on (a CA bundle only adds
    trust), no environment proxy, no redirects, and a dial-time refusal of loopback, private, link-local, CGNAT,
    unspecified and multicast addresses unless the provider's `allow_private_network` is set; endpoints must be https
    (http on localhost only in development mode) on the issuer's registrable domain unless
    `allow_cross_origin_endpoints` is set. Client secrets are sealed with the keyring's credential purpose
    (AAD `oidc_provider:<id>`) and write-only in the API.
  - **Grants instead of Hallpass roles and groups.** A group mapping maps a claim value to a SpaceMan role in a domain:
    `*` or a space that exists (the mapping goes with the space). Mappings are re-applied at every SSO sign-in.
    The resulting grants are `role_grants` rows of the subject `user:<id>#sso` (source `sso`). Casbin treats that
    subject as holding its own grants plus the user's (`authz.SSOSuffix`); only SSO sessions act as it
    (`Principal.Subjects`). Password sessions, break-glass sessions and API tokens never get SSO grants, and tokens
    stay bounded by the user's own grants (K-11, SR-26). An approval decided in an SSO session is rechecked against the
    SSO subject (`audit.Actor.Via = "sso:<slug>"`).
  - SSO grants never count toward the last-administrator guard. Hallpass instead keeps an SSO administrator role when
    sync would remove the last administrator; SpaceMan does not need that, because a user with a manual global admin
    grant must always remain. Deleting a provider or unlinking an identity drops the user's SSO grants; unlinking also
    ends the user's sessions. A user cannot unlink their last way to sign in (a SpaceMan addition).
  - The authorization response's `iss` parameter (RFC 9207, which Porch sends) must equal the issuer when present
    (a SpaceMan addition against mix-up; Hallpass ignores the parameter).
  - The browser routes are API operations (`/api/v1/auth/oidc/{provider}/start`, `/api/v1/auth/oidc/callback`); the
    redirect URI is `<public_url>/api/v1/auth/oidc/callback`. Errors redirect to `/login` or `/account` with a stable
    `sso_error` code, never internals. Provider administration needs `user:write` in `*` with a recent step-up; the test
    login needs `user:write` through Casbin and a full (not MFA-pending) session.
- **Not ported (yet):** Hallpass's SSO-only enforcement (`local_login_disabled` switch and its SR-06 lockout guards),
  the "direct provider" sign-in setting and RP-initiated logout (`end_session_endpoint`). There is no switch that turns
  password sign-in off, so the guards have nothing to protect yet. *All three were ported later in ADR-0045.*
- **Consequences:**
  - A person's access can differ between their password session and their SSO session; the Users page shows SSO grants
    separately.
  - Porch behaviour is verified only against the in-process provider that mimics its contract; real Porch evidence is
    still missing (TRACEABILITY SM-AUTH-002).

### ADR-0030 — Outbound events: the outbox, its catalog and the loop guard (security-relevant change)
- **Status:** Accepted, 2026-11-03. Implements ADR-0015 (M4-03).
- **Context:** SM-OBS-004 asks for outbound publication through a transactional outbox using the verified Pulse contract
  (`docs/contracts/pulse.md`, go-pulse v0.1.3 `9aba53b`): stable IDs, versioned payloads, correlation and causation,
  at-least-once delivery, retry and backoff, lag and failure visibility, and safe metadata only for human actions.
  SM-OBS-005 keeps inbound subscriptions apart from publication and forbids publishing inside a write transaction.
  SM-EVT-016 asks that origin and causation prevent feedback loops. Publishing sends metadata about spaces, runs, tasks
  and people's requests to another system, a new egress channel, so this is recorded as a **security-relevant change**.
  It is off by default.
- **Decision:**
  - **Port.** `internal/outbox` is adapted from go-hallpass `internal/events` (its `event_outbox` recorder and relay,
    migration 0030, `queries/events.sql`) and the wake pattern of its `internal/outbox`, at `bdd8329` (Apache-2.0, same
    author). Migration `0022_outbox` adds `event_outbox` with `space_id`, `correlation_id` and `causation_id`.
  - **Enqueue in the change's transaction.** Services call `Outbox.Enqueue(ctx, tx, Event)` inside the write transaction
    that makes the change (runs, tasks, inbox items, human actions, approvals, memory, KB). It only inserts a row and
    registers `tx.AfterCommit(Kick)`; nothing touches the network inside the transaction (the `txscope` analyzer
    allows it because it takes the `*store.Tx`). A rolled-back change leaves no event.
  - **Relay.** One goroutine (`Outbox.Run`) dials Pulse with `pulse.Connect(url, WithCredsFile, WithSource, WithCAFile)`
    (retrying every 30 s while that fails), then publishes due rows with `Publish(subject, type, payload, WithID(row id),
    WithTime(created), WithHeader(…))` and marks a row published only after the JetStream acknowledgement. It sleeps on
    the kick channel and one timer set to the earliest retry (an hour when nothing is pending): no polling. A gauge
    refresh runs every 30 s.
  - **Retries.** A failed publish backs off `2^(n-1) s × (0.5 + jitter)`, capped at 5 min; one failure ends the round.
    After 50 attempts or 24 h the row is dead-lettered (logged at error level, counted, shown). Every attempt uses the
    same ID, so JetStream drops a duplicate inside its 2-minute window and consumers deduplicate on `Nats-Msg-Id`
    beyond it. Delivery is **at least once**.
  - **IDs, names, versions.** The event ID is the outbox row ID (`evt_<26 base32>`, ADR-0002), not a ULID; Pulse does
    not validate IDs. Subjects are `evt.spaceman.<area>.<entity>.<action>` and types
    `spaceman.<area>.<entity>_<action>.v<n>` (Porch, `docs/contracts/porch.md`). Payloads are Go structs in the package's
    catalog; only that package can define one, so nothing outside the catalog is published. A non-additive payload
    change gets a new type version.
  - **Safe metadata.** Payloads carry identifiers, kinds, states, outcomes, priorities and commit IDs. Never titles,
    bodies, objectives, results, reasons, requests, responses, comments, prompts, approval arguments or resources, error
    messages or terminal output. Free-form identifiers (origin IDs, correlation IDs from templates) are published only
    when they match `^[A-Za-z0-9][A-Za-z0-9._:/#@+=-]{0,127}$`.
  - **Correlation and causation (SpaceMan extension headers).** `spaceman-correlation-id` names the work an event
    belongs to (the run, task, human action's correlation or task, approval, memory collection, KB proposal, or an inbox
    item's correlation). `spaceman-causation-id` names what caused it when SpaceMan knows it: the inbound Pulse event of
    an inbox item, a task's origin, the human action that decided an approval, the run that used it, the node's memory
    sync, the node command of a KB acceptance, or else the API request (`req_…`). Pulse defines neither.
  - **Loop guard.** Every event carries `spaceman-origin: <source>`. While publication is enabled, the inbound side
    acknowledges an event whose `spaceman-origin` equals the installation's own source and records it as `filtered`
    ("published by this SpaceMan"), so SpaceMan never turns its own events into inbox items. Each installation needs its
    own `source`.
  - **Configuration.** `events.outbound` (`enabled` false by default, `url` nats:// or tls://, tls:// required in
    production except loopback, absolute `creds_file`, optional `ca_file`, `source` default `spaceman`, `retention`
    default 7 days). While disabled nothing is enqueued; rows left pending from an enabled period are dropped after the
    retention. Published and dead-lettered rows are deleted after the retention by the hourly housekeeping.
  - **Visibility.** Prometheus `spaceman_events_publish_total{outcome}`, `spaceman_events_pending`,
    `spaceman_events_dead` and `spaceman_events_lag_seconds` (age of the oldest pending event); `GET
    /api/v1/system/outbound-events` (`system:read`, global admins) and the Events page's Publishing tab show the
    connection, pending, retrying and dead counts, lag, attempts since start, the last error and recent failures.
- **Alternatives:** publishing every audit record (as Hallpass does) would leak audit details such as reasons and
  arguments into the bus; a poll ticker (Hallpass, Porch) wakes the process every few seconds for nothing; publishing
  from `AfterCommit` directly would lose events on a crash.
- **Consequences:**
  - Consumers must deduplicate on `Nats-Msg-Id`; ordering between subjects is not guaranteed.
  - Events of a period with publication off are never published. Automation depth across installations (event →
    item → task → event) is not bounded yet; only an installation's own events are dropped. (ADR-0049 bounds it with
    `spaceman-depth`.)
  - Verified against the in-process Pulse-shaped NATS server (real nats-server JetStream and the real SDK); no evidence
    against a running `pulsed` yet.

### ADR-0031 — Sealed backups and a paused restore with new execution authority (security-relevant change)
- **Status:** Accepted, 2026-11-03 (M4-04).
- **Context:** SM-STORE-003…006 ask for backups of the database, synced Git memory, catalog versions, subscription and
  configuration state, outstanding human actions, uploaded artifacts, transcripts, recordings and attachments and the
  encrypted credentials, with manifests, checksums, verification, scheduled and manual runs and retention; key recovery
  documented separately; and a restore that comes up paused with new execution authority, reconciles consumer positions
  conservatively and revalidates restored approvals. Central keeps recordings, transcripts, attachments and memory as
  plaintext files on its own disk, so a backup copied elsewhere would expose them. A backup also creates new copies of
  the keyring's wrapped keys and new egress (S3), so this is recorded as a **security-relevant change**.
- **Decision:**
  - **Port.** `internal/backup` is adapted from go-hallpass `internal/backup` at `bdd8329` (Apache-2.0, same author):
    the read-only `VACUUM INTO` source, the staged-and-renamed backup directory, the manifest with per-file SHA-256 and
    `manifest.sha256`, the verification walk (unlisted files, `integrity_check`, schema and KEK checks), the staged
    restore under the data-directory lock with `--force` moving data aside, the `HPBAK1` sealed object format and the
    remote layout. `internal/s3client` (and `s3test`) is ported unchanged apart from names. Hallpass's segment and anchor
    checks do not apply (SpaceMan recordings are not keyed segments).
  - **Everything is sealed.** Unlike Hallpass's local backups, every SpaceMan backup file is sealed (format `SMBAK1`,
    `sealed.go`): HPBAK1 with SpaceMan labels; ChaCha20-Poly1305 in 64 KiB frames with a final-frame flag, one random
    32-byte DEK per object wrapped by the KEK with associated data `spaceman/bak/dek/v1|<kind>|<backup_id>`, kind
    `file:<path>` or `manifest`, payload key HKDF-SHA256(DEK, salt). Standard-library and `x/crypto` primitives only; the
    construction has not had external review. `manifest.json` stays plaintext (metadata, no content) so backups can be
    listed and checked without the key; `manifest.json.smbak` authenticates it.
  - **Content.** The snapshot is read through a read-only connection (no lock, no writer blocked); then recordings,
    attachments (`artifacts/sha256/…`, not unfinished uploads), transcripts (including `.part` uploads in progress),
    one `git bundle --all` per central memory repository, and the effective configuration (YAML; no secret values) are
    sealed. Files removed between snapshot and copy are warnings. The KEK, `dev-kek`, node-side state and secrets
    referenced by path are excluded and every manifest says so.
  - **Targets and schedule.** `backups` configuration: `target` `local` (default `<data_dir>/backups`) or `s3` (keys from
    files, TLS verified, no redirects or proxy, private addresses refused unless allowed, objects uploaded with their
    SHA-256 checked, `manifest.sha256` last and deleted first). One scheduler goroutine with one timer (no polling): due
    an interval after the last success, five minutes after start when there is none, at least 15 minutes after a failure.
    One backup or verification at a time. Retention keeps `keep_last` complete backups and deletes those older than
    `max_age` except the newest, and incomplete leftovers after a day. Runs and verifications are recorded in `backups`
    (migration `0023`) and audited (`backup.started`, `backup.finished`, `backup.verified`, `backup.deleted`).
  - **Interfaces.** `GET/POST /system/backups` and `POST /system/backups/{id}/verify` (`system:read`, `backup:run`:
    global admins only), the Backups page, and `spaceman backup create|list|verify|restore`. Restore is CLI-only, offline,
    as in Hallpass: it needs the data-directory lock and the KEK; a backup is never restorable over the API. No download
    endpoint: backups are fetched from their target.
  - **Restore rules (SM-STORE-006).** Restore writes a pending marker into the restored database; the first start applies
    it once, in one transaction, audited as `backup.restored`, and keeps the result for the restore notice:
    - every active space is paused (`hold`);
    - every space's lease is revoked and its generation advanced by `LeaseGenerationStep` = 1,000,000, so the next grant
      exceeds anything the old installation could have issued after the backup; a node receiving it stops every run of
      another generation, and central fences reports and commands of older ones;
    - runs that were active become `unknown` with desired `stopped`; unacknowledged node commands are cancelled; every
      run credential is revoked (no pre-restore run can call tools);
    - every event subscription gets a new cursor that replays from its oldest stored delivery (`seq`), or from its
      creation (`time`) when no delivery with a sequence is stored, with replay marking off: the Pulse durable consumer
      may have been advanced by the old installation, and replaying with deduplication (inbox dedup key per
      subscription and event ID) can only duplicate deliveries, never skip events;
    - approvals that were approved with uses left are revoked (their use after the backup is unknown, and an approved
      operation must not run twice); pending approvals and open human actions are kept, and every use still rechecks the
      approver's authorization (SM-APPR-003) and the expiry; expired ones are expired by the usual job;
    - backup runs in progress are marked interrupted (the restored one succeeded).
    Pending outbox rows are published again with their original IDs (at least once); consumers deduplicate by event ID,
    since the JetStream window is two minutes. A change-feed position beyond the restored feed gets a `gap`.
- **Alternatives:** a single encrypted archive per backup (simpler upload, but no per-file verification or partial
  checks); plaintext local backups as in Hallpass (central's payload files are not encrypted at rest, so that would put
  terminal output and transcripts on backup disks in the clear); a passphrase-derived backup key (a second secret to
  lose; the KEK must be kept anyway to read the restored credentials); resetting subscriptions to "new" (would drop events
  that arrived after the backup) or disabling them for review (stalls every integration after a restore); keeping
  approved approvals (risks a second execution).
- **Consequences:**
  - Losing the KEK loses every backup; key recovery is documented separately (`site/operators/backup.md`).
  - A restore replays event history since each subscription's oldest stored delivery (bounded by delivery retention) and
    may republish outbox events; downstream consumers see duplicates, never gaps.
  - Nodes, users and tokens created after the backup are unknown after a restore; revocations after it are lost.
  - S3 objects are single PUTs (5 GiB each). The S3 target is tested only against the in-process fake (`s3test`).

### ADR-0032 — Human-action follow-up: policies, response routing and one deadline timer (security-relevant change)
- **Status:** Accepted, 2026-11-03 (M4-07).
- **Context:** SM-HUM-009 asks that a response wakes a sleeping requester per policy, notifies a busy one, survives
  session loss, goes to control or a successor when the requester is unrecoverable, keeps provenance and never reaches
  unrelated sessions. SM-HUM-011 adds rate limits, reminders and escalation, with no model turns spent polling. Until
  now a notification was addressed to the requester's run only (stuck forever once that run ended), every run of a
  space could read every response through `spaceman_human_get`, expiry ran on a once-a-minute ticker, and only pending
  limits existed. This changes who can read a response (narrower for unrelated runs, wider for the rerouted target), so
  it is recorded as a **security-relevant change**.
- **Decision:**
  - **Policies** (`human_policies`, migration `0024`) per action type (`all`, `question`, `approval`, `todo`,
    `message`, `custom`), as installation defaults (no space) or space overrides. The most specific row applies as a
    whole (space+type, space+all, default+type, default+all), then a built-in policy per type (reminders for questions,
    approvals, to-dos and custom types; escalation to high for questions and approvals; none for messages). Fields:
    reminder delay, repeat and count (≤ 20); escalation delay, priority (high/urgent, never lowers) and assignee (a
    user); `requester_ended` `reroute` or `next_launch` with a hold (≤ 7 days); successor role; `wake_idle`; rate limits
    per run and per space per hour (bounded 1–1,000 and 1–10,000). Changing a policy recomputes the schedule of pending
    actions in scope; the computation is deterministic, so central also recomputes it at start.
  - **Routing.** A notification carries a target kind: `run` (the requester's live run, a live run of its agent
    instance, or a live successor-role run, chosen when routed), `instance` (the next run of the requester's instance,
    held until the hold ends), `control` (whichever control run of the space reads it; at most one exists, SM-INV-006,
    and it counts while the supervisor restarts it) or `operators` (undeliverable). A requester is unrecoverable when its
    run exited, failed, was lost, is unknown and not wanted (after a restore) or does not exist. Order on an ended
    requester: `next_launch` → instance (or its live run); otherwise successor-role run → control → operators. A run that
    ends before acknowledging a routed response moves it on (`run_ended`); after five routings it goes to the operators.
    Every routing records the original run, the previous target, the reason (`requester_ended`, `run_ended`,
    `hold_expired`, `operator`, `too_many_routes`) and the time; it is audited (`human_action.rerouted`), published
    (`human.action.rerouted`, metadata only) and, for `operators`, a message to the space's operators (no response text)
    and **Send to control** in the UI (`POST …/notifications/{id}/route`, `human_action:respond`).
  - **No unrelated sessions.** Delivery (terminal notice, `spaceman_messages`, acknowledgement) matches the target
    exactly; there is no role broadcast. `spaceman_human_get` and `spaceman_human_list` hide the response, comments and
    status reason from runs that are not the requester's run or instance, a run the response was routed to, or control.
  - **Wake.** "Sleeping" is an idle program: the existing idle-gated terminal notice wakes it (`wake_idle`, default on);
    a busy run gets it when it turns idle. SpaceMan does not relaunch an ended run to deliver a response: workers are
    started only by control (SM-CTRL-001), and resuming a session outside its owner's decision would bypass that. The
    honest policy values are `reroute` and `next_launch` (a resumed control, a sleeping KB session or an operator
    relaunching the instance picks it up).
  - **One timer.** `human.Service.Run` sets one timer to the earliest expiry, reminder, escalation or hold (indexed
    `min()` queries) and to the earliest approval expiry (an extra deadline), capped at an hour, and is kicked after
    every commit that may move a deadline, after a run ends and when a run turns idle. Its first round routes
    notifications stranded while central was down. The once-a-minute expiry ticker is removed.
  - **Reminders** increment a count and time, schedule the next one, record a change-feed update, an audit event and
    `human.action.reminded`; they do not bump the version (a person answering is not interrupted) or move the action.
    **Escalation** raises the priority and/or assigns, bumps the version, keeps the rank (people's ordering is never
    changed silently), and is audited and published (`human.action.escalated`). Escalation targets a user; SpaceMan has
    no assignee groups.
  - **Rate limits** apply to agent requesters per type: per run and per space in a sliding hour, besides the pending
    limits (500 per space, 25 per run, now counted by an indexed query). The `rate_limited` error tells the agent that
    it is notified of responses, and the MCP tool descriptions say not to wait or check back.
- **Alternatives:** broadcasting a rerouted response to every run of a role (more sessions see it, against SM-HUM-009);
  relaunching or resuming the requester's session to deliver it (bypasses control; an unsupervised launch); a ticker per
  job or per space (polling); merging policies field by field (harder to reason about which policy applied).
- **Consequences:**
  - A response for an ended worker reaches control, which can read it; a configured successor role's run can too.
  - Pending actions created before `0024` get reminder and escalation times from the policies at the first start.
  - Built-in reminders and escalation apply to existing installations without configuration; set an `all` default
    with zero delays to turn them off.
  - Real-harness evidence for waking and routing is the simulated suite plus the dev stack (stub harness); no real
    Claude Code or Codex run was exercised for this package.

### ADR-0033 — Revocation reaches open streams at once, with a bounded periodic backstop (security-relevant change)
- **Status:** Accepted, 2026-11-03 (M4-01, SM-AUTH-007).
- **Context:** SM-AUTH-007 asks that revocation applies to requests and to active streams under a documented bounded
  policy. Every request is authenticated and authorized when it arrives, so requests were already covered. Long-lived
  connections were not: the change feed (`GET /watch`) and the live terminal (`GET …/runs/{run}/terminal`) re-checked
  their principal only every `auth.stream_revalidate` (default 30 s, accepted up to 5 min), and a node connection
  (`/agent/v1/connect`) was checked only when it connected. The policy defines how long revoked access may continue,
  so it is recorded as a **security-relevant change**.
- **Inventory (before → after):**

  | Credential or connection | Revoked by | Before | After |
  |---|---|---|---|
  | Session cookie (password, break-glass) | logout, revoking one or all sessions, rotation (step-up, MFA), password change or reset, MFA enrollment or removal, grant change, user disabled, identity unlinked | next request refused; open streams up to 30 s (5 min max) | next request refused; open streams end at once |
  | SSO session (OIDC) | as above; SSO grants change at sign-in | as above | as above |
  | API token | revoked (with the tokens it issued), creator disabled, creator's grants reduced | as above | as above (grant reduction: per-item filtering or `forbidden`, below) |
  | Root token | rotated, revoked | as above | as above |
  | Session or token expiry, session idle timeout | time | up to 30 s | up to `auth.stream_revalidate` (default 30 s, now at most 60 s) |
  | Grant removed or reduced (space access) | user grants, SSO grants, token deleted | change feed filtered per item at once; terminal up to 30 s | change feed filtered per item at once (stream stays open while its credential is valid); terminal ends at once with `forbidden` |
  | Node credential | node disabled or revoked, re-enrollment | connection closed at once | unchanged (closed at once) |
  | Node credential expiry, revocation outside central | time, database change | connection kept until it dropped | connection closed within `auth.stream_revalidate` |
  | Run credential | run stopped, ended, failed, relaunched; restore | every tool call authenticates it | unchanged (next tool call fails) |
  | Downloads (recording, transcript, attachment) | — | authorized when the request starts | unchanged: bounded by the file, not re-checked mid-transfer |
- **Decision:**
  - **Event-driven revocation.** `auth.Revocations` is a small in-process notifier. Every transaction that revokes a
    session, all of a user's sessions, an API token or the root token, or changes grants, registers a signal with
    `tx.AfterCommit` (never inside the transaction; a rollback signals nothing; the authorization engine reloads before
    the grant signal). Each open stream holds an `auth.StreamWatch` keyed by its user, session (token hash and display
    ID) and token ID. A signal wakes the matching watches (a grant change wakes all), and the stream re-authorizes: it
    resolves its principal again without marking the session active and applies its own permission check. A watch has
    a one-slot channel, so bursts coalesce and no signal is lost. A revocation generation counter closes the race
    between authenticating a request and registering its watch.
  - **Periodic backstop.** Every stream also re-authorizes every `auth.stream_revalidate` (1 s to 60 s, default 30 s;
    the maximum was 5 min). This covers expiry, idle timeout and anything changed outside this process (the offline
    CLI). Node connections re-check their credential and node state on the same interval.
  - **Stream endings.** A stream closed for access reasons ends with `event: end` and `{"reason":"unauthenticated"}`
    (the credential is no longer valid) or `{"reason":"forbidden"}` (still valid, but no longer grants
    `terminal:watch` in the space). The change feed never ends as `forbidden`: it filters each change by the current
    grants, so a space whose grant was removed disappears from the next change on. The web UI re-checks its session on
    `unauthenticated`: a session that is gone goes to sign-in; a session rotated by a step-up reconnects where it left
    off. A terminal that ends as `forbidden` shows "Access lost".
  - **Cost.** A re-check is one principal lookup on the read pool (session or token row, user, grants: about four
    indexed reads; tokens may record their last use at most once a minute) plus an in-memory Casbin check. Each stream
    re-checks once per interval and once per signal that matches it; a grant change re-checks every open stream once.
    No stream polls the database more often than that. Node connections cost two indexed reads per interval.
  - **Revocation never undoes completed actions.** Revoking a credential refuses its next request and ends its
    streams. Operations already committed with it stay committed and audited under it: users it created, runs it
    launched (which keep running), approvals it decided (each use still rechecks the approver, SM-APPR-003), messages,
    tasks and events. Stopping work is a separate, explicit action (stop the run, pause the space, disable the node).
- **Alternatives:** periodic re-checks only, as Hallpass's change feed does (the bound would be the interval for every
  revocation); a shorter interval (more database reads for every open tab, and still not immediate); closing streams
  from the eventbus topics (the bus may drop events for a slow subscriber, and it carried no session revocations);
  per-stream database polling at a high frequency (cost grows with open tabs).
- **Consequences:**
  - Revocations made by this central end affected streams within milliseconds (tests assert under 5 s with the
    periodic re-check at 60 s). Expiry and out-of-process changes are bounded by `auth.stream_revalidate`; a node
    connection's bound is the same.
  - A grant change wakes every stream for one re-check; grant changes are rare administrative actions.
  - Configurations with `auth.stream_revalidate` above 60 s no longer validate.
  - Not covered: a download already in progress continues to its end; data a viewer already received is not taken
    back.

### ADR-0034 — Packaging: what the images contain, and a looser sandbox for the node agent (security-relevant change)
- **Status:** Accepted, 2026-11-03 (M4-09).
- **Context:** SM-PKG-001 asks for binaries, the embedded UI, systemd units, container images, example configuration,
  deployment and upgrade docs, release automation, checksums, notices and SBOMs. SM-PKG-002 asks the docs to state
  which images include Git, herdr-core and harnesses, and forbids advertising an image as agent-ready without its runtime
  dependencies. SM-PKG-003 limits the production target to Linux. The packaging is ported from go-hallpass v0.7.0
  (`bdd8329`, Apache-2.0, same author): `Dockerfile`, `deploy/systemd/hallpass.service`, `deploy/compose.yaml`,
  `scripts/release-build.sh`, `scripts/container-smoke.sh` and `.github/workflows/release.yaml`. Two facts force
  departures from it. First, central runs `git` (`internal/memory` for role memory, `internal/backup` for memory
  bundles), so Hallpass's distroless base is not enough. Second, the node agent starts herdr-core and harnesses that run
  arbitrary developer tooling, which Hallpass's sandbox would break. Relaxing a sandbox and choosing a base image with a
  shell are recorded as a **security-relevant change**.
- **Decision:**
  - **Central image** (`Dockerfile`): Debian 13 slim, pinned by digest, with `git`, `ca-certificates` and `tini` as
    PID 1 (it reaps orphaned git helpers). It runs as non-root 65532, with the UI embedded (`-tags embedui`), and is
    built with `-trimpath`, an empty build ID and buildinfo ldflags. It contains no herdr-core, no harness and no
    `spaceman-agent`. Distroless static was rejected because it has no git. Without git, central would run with role
    memory disabled and refuse backups that contain memory, and an image should not ship a degraded central by default.
    The cost is a shell and the Debian package database in the image. Package versions are not pinned (no
    snapshot.debian.org), so rebuilds are not byte-identical.
  - **Node agent base image** (`Dockerfile.agent`): Debian 13 slim (glibc, so binaries the operator adds can run) with
    `spaceman-agent`, `git`, `openssh-client`, `ca-certificates` and `tini`. It runs as 65532 with
    `HOME=/var/lib/spaceman-agent`. Its labels (`io.spaceman.agent-ready=false`, `contains.herdr-core=false`,
    `contains.harnesses=false`) and the docs say it is **not agent-ready**, and `run` fails at startup without `hc`.
    Nothing is bundled whose redistribution terms are unverified:
    - **herdr-core.** `docs/contracts/herdr-core.md` and `docs/THIRD_PARTY.md` record Apache-2.0 from inspecting an
      installed binary, without a source checkout or an upstream licence file. No release download location, checksum
      source or redistribution terms have been verified.
    - **Claude Code and Codex.** These are third-party products whose licence terms this project has not reviewed for
      redistribution.

    The extension path is `deploy/examples/agent-runtime/Dockerfile`, which the operator builds from binaries they
    obtained themselves:
    - it is `FROM` the base image;
    - every file in its `bin/` must be listed in a `SHA256SUMS` the operator provides, and `hc` is required;
    - harnesses that need a language runtime get a marked section for the vendor's documented install method;
    - its labels say `operator-supplied` and `operator-assembled`.

    SpaceMan names no download URLs.
  - **Central unit** (`deploy/systemd/spaceman.service`): Hallpass's hardening, unchanged in substance. That means no
    capabilities, `NoNewPrivileges`, `ProtectSystem=strict` with only the `StateDirectory` writable, `ProtectHome`,
    private `/tmp`, `/dev` and IPC, `ProtectProc=invisible`, `ProcSubset=pid`, `RestrictNamespaces`,
    `MemoryDenyWriteExecute`, and `@system-service` minus `@privileged @mount … @debug …`. Its
    `AssertPathExists=/etc/spaceman/kek` matches the KEK rules (mode `0400`, owned by the service user, outside the data
    directory).
  - **Agent unit** (`deploy/systemd/spaceman-agent.service`). It keeps no capabilities, `NoNewPrivileges` (no `sudo` or
    setuid from agent sessions), `RestrictSUIDSGID`, `ProtectSystem=strict` with only the data directory writable,
    `ProtectHome`, private `/tmp` and IPC, kernel protections, `ProtectProc=invisible` and `@system-service`. These are
    the relaxations (marked RELAXED in the unit):
    - **`MemoryDenyWriteExecute` is not set.** JIT runtimes used by harnesses and tools need writable and executable
      memory.
    - **`RestrictNamespaces` is not set.** Harness and tool sandboxes may create namespaces. Which ones do is untested,
      and the unit tells operators to set it back when their tooling works without.
    - **`ProcSubset=pid` is not set.** Runtimes read `/proc/cpuinfo` and `/proc/meminfo`.
    - **`@debug` is not denied.** Debuggers, profilers and sanitizers use `ptrace` and `perf_event_open`.
    - **PTY devices are allowed.** `DeviceAllow=/dev/ptmx` and `char-pts` are explicit, because herdr-core needs pseudo
      terminals.

    `HOME` is the data directory (git and ssh configuration for SM-REPO-005). `RuntimeDirectory=spaceman-agent` holds
    the hc and bridge sockets. `KillMode=control-group` means stopping the unit stops the agent, its herdr-core core
    and every run on the node. The alternative was `KillMode=process` with `RuntimeDirectoryPreserve=yes`, which would
    let runs survive an agent restart and be adopted, bounded by the lease guard (ADR-0017). It was not chosen as the
    default: it is untested under systemd, `systemctl stop` would leave agents running until their lease file expires,
    and systemd discourages it. The unit documents it as an untested option.
  - **Release archives** (`scripts/release-build.sh`):
    - `linux/amd64` and `linux/arm64` by default. A `darwin/*` build happens only when named, and is labelled
      `_unsupported` in the file name with an `UNSUPPORTED-PLATFORM.txt` inside (SM-PKG-003).
    - `CGO_ENABLED=0`, `-trimpath`, `-buildid=`, buildinfo ldflags, `SOURCE_DATE_EPOCH` from the commit, the UI
      embedded, and GNU tar with sorted, numeric-owner and fixed-mtime entries for byte-reproducible archives.
    - Each archive holds both binaries, the units, the example configs, LICENSE, NOTICE, THIRD_PARTY.md and
      CHANGELOG.md.
    - SPDX SBOMs come from `syft` when it is installed: one per archive and one for the source tree, including the web
      UI's locked npm packages. `SBOM=auto` skips them with a printed notice when syft is missing; `require` fails.
    - `SHA256SUMS` covers the archives and SBOMs.
  - **CI** (`.github/workflows/release.yaml`, actions pinned by SHA like `ci.yaml`): runs on `v*` tags and manual
    dispatch. The steps are:
    1. a vet and race gate, then the UI build;
    2. archives, SBOMs (`SBOM=require`, syft `v1.54.0`) and checksums;
    3. both images for linux/amd64, built with `push: false` and run through `scripts/container-smoke.sh`;
    4. for a tag only, a **draft** GitHub release with the archives, SBOMs and `SHA256SUMS`. A maintainer publishes it
       by hand.

    No image is pushed to any registry, and the release notes say images are not published.
- **Alternatives:**
  - A distroless central with git copied in. A dynamically linked git plus its helpers is fragile without a package
    manager.
  - Chainguard or Wolfi git images. These add a second distribution and its licence review.
  - Bundling herdr-core and the harnesses. Redistribution terms are unverified.
  - An agent image that downloads them at build time from built-in URLs. That would invent upstream facts and hide a
    supply-chain step from the operator.
  - Reusing the central sandbox for the agent. It is safer on paper, but JIT runtimes and pseudo terminals break.
  - Publishing images from CI. Out of scope until a registry and its credentials are decided.
- **Consequences:**
  - Neither image is agent-ready. A containerized node needs an operator-built runtime image, and that combination
    (herdr-core and harnesses inside a container) is untested.
  - The agent's user can do more than central's: run JIT code, create namespaces and trace its own processes. The trust
    model is unchanged, since a space was never an isolation boundary (SM-INV-007, SM-SEC-001). The sandbox still
    protects the rest of the host: no privilege gain, a read-only OS and hidden `/home`.
  - `systemctl restart spaceman-agent` ends runs, so node upgrades need a pause or a quiet period
    (`site/operators/upgrade.md`).
  - The units passed `systemd-analyze verify` on systemd 257 in a Debian 13 container, but have not run a real
    installation on a Linux host. Release CI has not run yet.

### ADR-0035 — Terraform provider: nested module, write-only secrets, If-Match from private state, no silent replacement
- **Status:** Accepted, 2026-11-03 (M5-01 phase 1).
- **Context:** SM-API-004 asks Terraform to manage the durable configuration (spaces, roles, catalogs, account references,
  MCP and skills, events, human-action types and policies, KB, limits, schedules, cross-space and auth configuration),
  never runtime state; SM-API-005 asks for normal drift from UI edits, ownership of only the represented fields, safe
  relocation on a `node_id` change, and no perpetual plans from secrets or immutable publication. The API (ADR-0003) already
  has optimistic concurrency, idempotency keys and RFC 9457 problems; several catalog objects have no delete, and
  relocation (M4-05), limits and schedules (M4-02) and cross-space requests (M4-06) are not built.
- **Decision:**
  - **Layout.** *(Superseded by ADR-0047: the provider now lives in its own repository.)* A nested Go module
    `terraform-provider-spaceman/` in this repository (no separate repository) on HashiCorp
    terraform-plugin-framework v1.19.0 (protocol 6), framework-validators v0.19.0 and terraform-plugin-testing v1.16.0.
    It has its own small typed client over the API's JSON (`internal/client`) and imports nothing from the central
    module (whose packages are `internal/` anyway). Root `make check` runs its unit tests (`tf-test`); `make tf-acc` runs
    the acceptance tests.
  - **Authentication.** `Authorization: Bearer` with an API token or the root token (`SPACEMAN_ENDPOINT`,
    `SPACEMAN_TOKEN`). Plain `http://` only to loopback hosts unless `allow_insecure_http` is set (opt-in; the token would
    cross the network in clear text). Redirects are never followed, so the token never leaves the configured origin. The
    client logs nothing, and errors carry the problem's code, detail and field errors, never bodies.
  - **Concurrency and retries.** The server version of every object is kept in Terraform private state (refreshed on
    every read) and sent as `If-Match` on updates; a 409 tells the operator the object changed after the plan. Creates send
    a fresh `Idempotency-Key` where the API accepts one (spaces, accounts, MCP servers, OIDC providers) and only those, and
    GETs, are retried on transport errors and 502/503/504; other creates are never retried, so a lost response can never
    create a second object. One tolerated conflict: a subscription that follows a template's latest version is moved by
    the publication of that template in the same apply; the update is retried once when that move is the only change.
  - **Ownership (SM-API-005).** Optional fields are Optional+Computed with the prior value kept while unknown: a field the
    configuration sets is owned and UI edits to it are drift; a field it leaves out keeps whatever SpaceMan holds. Removing
    a field from the configuration therefore leaves the last value in place (documented). JSON attributes (schemas, UI
    metadata, template definitions) compare semantically, so formatting never causes a diff; subscription variables
    compare only the configured keys (defaults filled in by SpaceMan are not drift). `spaceman_space_accounts` owns a
    space's whole binding set because the API replaces it as a whole.
  - **Secrets.** Account secrets, MCP request headers, Pulse `.creds` and OIDC client secrets are Terraform write-only
    arguments (`<name>_wo`, Terraform ≥ 1.11), never in plan or state, sent on create and whenever the companion
    `<name>_wo_version` changes. The API's own counters (`secret_version`, `headers_version`, `client_id`,
    `has_client_secret`) make rotations visible without revealing values.
  - **Immutable versions.** Prompts, skills, event templates and human-action types are resources whose content describes
    the latest published version. A content change saves the draft and publishes it (one version per change); an unchanged
    configuration never publishes. A foreign unpublished draft is not drift; publishing replaces it with a warning (event
    templates have no draft discard, so refusing would deadlock).
  - **No silent replacement.** Where the API cannot change a field in place and the object cannot be deleted or holds
    history (space slug, catalog slugs, kinds, harness, a prompt's name and description, KB and dream slugs), a plan-time
    error refuses the change instead of `RequiresReplace`. A `node_id` change is refused at plan time with a diagnostic
    naming the missing relocation (SM-SPACE-005…008, M4-05); it is never a destroy and recreate (SM-INV-003). Objects
    that are cheap and safe to recreate (grants, mappings, approval policies, an account's kind, an MCP server's slug)
    use ordinary replacement.
  - **Destroy.** Objects without a delete API (prompts, skills, event templates, human-action types, harness profiles,
    role templates) leave Terraform's state with a warning; knowledge bases and dream configurations are disabled;
    spaces are archived, and purged only with `purge_on_destroy = true`.
  - **Scope of phase 1.** Resources for everything the API supports today (20) and data sources for nodes, spaces and
    event templates. Not managed: runtime state, nodes (one-time enrollment secret), API tokens (secret shown once; reversed by
    ADR-0116, which adds `spaceman_api_token` with the secret in the state).
    Phase 2: limits, schedules, cross-space configuration and relocation (after M4-02/05/06), space repositories (no API),
    backup target and schedule (configuration file only), users and role grants.
  - **Docs.** `tfplugindocs` is not available offline in this environment, so `docs/` (registry layout) is rendered from
    the schemas and `examples/` by `internal/provider/docs_test.go`, which also fails when the docs are stale.
- **Alternatives:** a separate repository (the plan keeps the provider next to the API it tracks); generating the client
  from `api/openapi.json` (large generated surface for ~60 operations, and the provider would still need hand-written
  semantics); the plugin SDK v2 (no write-only arguments or private-state ergonomics of the framework); `RequiresReplace`
  for `node_id` (would destroy and recreate a pinned space, which SM-INV-003 forbids); sensitive-but-stored secret
  attributes (secrets in state); keeping the object version as a computed attribute (UI edits would show as "known after
  apply" noise on every plan).
- **Consequences:**
  - Terraform ≥ 1.11 is required. Write-only values must be fed from ephemeral variables or resources to stay out of plans.
  - A value removed from the configuration is not reset; operators must set it explicitly to change it.
  - Catalog objects destroyed by Terraform remain in SpaceMan; re-creating one with the same slug fails until it is imported.
  - When relocation lands, `node_id` changes become in-place updates; the plan-time refusal is the only part to replace
    (done in ADR-0037).
  - No central API changes were needed. The provider is not published to a registry.

### ADR-0036 — One limits model, space schedules on the shared deadline timer, and replays recorded apart from retries
- **Status:** Accepted, 2026-11-03 (M4-02).
- **Context:** SM-LIMIT-001…003 and SM-EVT-015. Limits existed as scattered constants and per-feature settings: the
  queue's active limit (queue policy, default 1), each knowledge base's `max_sessions`, human pending limits (500 per
  space, 25 per run, constants), human rate limits (human-action policies, ADR-0032), the attachment quota
  (`artifacts.space_quota_bytes`), MCP gateway limits per server, the 512 MiB recording quota on the node and dream
  budgets per dream configuration. The node agent's `capacity` was reported in its hello and never enforced, and nothing
  bounded a space's concurrent runs, tool calls per run, ingestion per subscription, task run time or spending. A KB
  support session could ask another knowledge base, whose session could ask back (unbounded support recursion). Replays
  were cursor changes inside a subscription update; the replay boundary lived in memory (lost on restart), duplicates
  during a replay were indistinguishable from stream retries, and no schedule mechanism existed for spaces.
- **Decision:**
  - **One model, one owner per limit.** `internal/limits` defines every limit (key, unit, bounds, zero-means-none,
    enforcement point, what lowering does). Installation defaults come from the new `limits:` configuration section
    (bounds in `config.LimitRanges`, checked at load), the storage quota stays `artifacts.space_quota_bytes`. A space's
    overrides are one versioned row (`space_limits`, migration 0025), replaced as a whole by `PUT /spaces/{id}/limits`
    (If-Match once stored, audited `space_limits.updated` with from/to per changed key). `GET /spaces/{id}/limits` is the
    single effective read: value, default, override, source (`installation`, `space`, `queue_policy`) and the related
    limits owned elsewhere (node capacity, per-KB sessions, per-type human rates, per-server MCP limits, the recording
    quota, dream budgets). The top-level task limit stays in the queue policy (its default now comes from
    `limits.max_top_level_tasks`); subsystems are not rewritten, their existing knobs read the effective value.
  - **Enforcement points.** Run launch (inside the launch transaction, through a new `fleet.Options.Admit` hook):
    worker and diagnostic runs against the space's `max_concurrent_runs` (default 8) and the node's reported capacity
    (now enforced; 0 or unknown means unbounded); budgets for every kind. Human-action creation: pending limits.
    KB scheduler: `max_kb_sessions` per space on top of each KB's `max_sessions`. KB ask tool: `support_depth`.
    Agent tool gateway: `max_tool_calls_per_run`, counted durably per run (`run_tool_calls`; the catalog listing is not a
    call). Event ingestion manager: `ingest_per_minute` per subscription with a token bucket; an event waits at most 10 s
    and is otherwise left in the stream (negative acknowledgement), so nothing is dropped. Attachment upload: the space's
    storage quota. Deadline timer: `task_deadline_minutes`.
  - **Pools and recursion (SM-LIMIT-002).** Control (one per space), KB support (per-KB and per-space pools) and dreamer
    runs never count against the worker concurrency limit or node capacity, and workers never count against the support
    pools, so neither side can starve the other. Support depth defaults to 1: a KB session cannot ask a knowledge base at
    all (`kb_sessions.depth` records each session's depth; a deeper request is refused with `forbidden`), and it never
    started workers (ADR-0026).
  - **Lowering never kills work.** Every limit only refuses new work beyond it. The one policy that stops work is a
    space's explicit `on_lower: stop` for the concurrency limit: lowering it stops (interrupt, then kill after the grace)
    the newest worker and diagnostic runs beyond the new value, audited as stop requests. The default is `drain`.
    A passed task deadline is reported once (audit `task.deadline_passed`, a notification to the operators and to
    control) and never stops, fails or moves the task.
  - **Budgets are usage-based, never a currency guarantee.** `budget_tokens_24h`, `budget_cost_cents_24h` (sum of the
    harnesses' own estimates) and `budget_tokens_per_run`, all off by default. The 24-hour window is rolling over runs
    started in it; unknown usage is counted as unknown, never zero. At `budget_warn_percent` (default 80) operators get
    one notification per budget and window (`budget_notices`); past a space budget, new runs of every kind are refused
    until reported usage is below it or the budget is raised; running runs are never stopped and the per-run budget only
    warns. API, UI and docs say that usage is reported late, so this is not a hard limit (SM-LIMIT-003, SM-REC-005).
  - **Schedules.** `internal/schedule` (`space_schedules`, `schedule_occurrences`): a schedule creates an inbox item
    (new source kind `schedule`; `inbox_items` is rebuilt in 0025 to allow it, data-preserving) or a ready task (origin
    `schedule`) at cron or interval occurrences. Cron expressions are five-field or descriptors, parsed with
    `github.com/robfig/cron/v3` v3.0.1 (MIT, widely used, parser only; `@every` and `TZ=` prefixes refused) in an IANA
    time zone (`time/tzdata` embedded, so containers need no zone database); intervals are anchor + n × interval
    (60 s to 366 days). Each occurrence is recorded once (primary key schedule + time) and its key
    `schedule:<id>:<unix>` is the deduplication key of the item or task, so a crash between creating and recording never
    duplicates. An occurrence handled more than a minute late was missed: `skip` records missed occurrences (one summary
    row), `run_once` runs the latest once, `catch_up` runs up to `catch_up_max` (1-100) of the latest, oldest first;
    late items say so. `skip_if_open` (default on) skips an occurrence while what the previous one created is open.
    Archived spaces are not scheduled. One timer drives everything: schedules and task deadlines are jobs of central's
    single deadline timer (ADR-0032), woken after commits; nothing polls per schedule or space, and agents are never
    woken to wait for a schedule.
  - **Replay (SM-EVT-015).** `POST /spaces/{id}/subscriptions/{sub}/replay` (replay:execute, If-Match, a required
    reason, a position `all|time|seq`, optional `fresh_items`) is the explicit operation; it bumps the cursor generation,
    records a `subscription_replays` row and audits `event_subscription.replayed` with the reason. A cursor change
    through an update that re-delivers history is recorded the same way. The ingestion manager persists the replay
    boundary when it recreates the consumer, so events stored before it count as replayed across restarts. Every
    delivery records its origin (`live`, `redelivery` — the stream retrying after a nak, an acknowledgement timeout, a
    restart or a restore —, `replay`, `reprocess`), its attempt (deliveries of that event so far) and the replay ID;
    replayed items carry `delivery_origin` and `replay_id` in their trusted metadata. Inbox deduplication holds during a
    replay (an event that made an item is recorded as a duplicate replay); `fresh_items` adds the replay ID to the key,
    so each replay may create one new item per event.
- **Alternatives:** a generic key-value limits table per subsystem (no single effective read, sources unclear); moving the
  queue policy's limit into the new model (two write paths, or an API break for an existing object); counting KB and
  control runs against the worker limit with reserved slots (couples the pools, starvation still possible under a low
  limit); stopping runs on budget exhaustion (claims a precision usage reports do not have); a per-schedule goroutine or
  ticker (polling, SM-ARCH-004); writing a cron parser (error-prone; robfig's parser is small and stable); recording
  redeliveries as a new outcome value (would need another table rebuild and mixes "what happened" with "why").
- **Consequences:**
  - New launches can now be refused with `rate_limited` for concurrency, node capacity or budgets; KB sessions can no
    longer ask knowledge bases unless a space raises `support_depth`.
  - Each agent tool call is one more small write transaction (the per-run counter).
  - Throttled ingestion may make JetStream redeliver prefetched events after its acknowledgement timeout; they are
    deduplicated and recorded as redeliveries.
  - Terraform phase 2 (ADR-0035) can manage `space_limits` and schedules through these endpoints; not done here
    (done in ADR-0041).
  - Merging note: migration 0025 rebuilds `inbox_items`; later migrations that rebuild it must keep `schedule`.

### ADR-0037 — Explicit, resumable space relocation with clean-state checks and a fenced switch-over (security-relevant change)
- **Status:** Accepted, 2026-11-03 (M4-05).
- **Context:** SM-INV-003 allows only explicit relocation of a stopped space (UI, API, Terraform). SM-SPACE-005 asks for
  blocked launches, stopped runs, synced memory, code pushed or explicitly exported, uploaded artifacts, detection of
  dirty, untracked and unpushed state, no silent loss, a prepared destination, an atomic switch, a stopped space and a
  retained source folder; SM-SPACE-006 separates desired destination and effective assignment; SM-SPACE-007 makes
  unavailable-source recovery explicit with an acknowledgement; SM-SPACE-008 guarantees project continuity and labels
  native session resumption; SM-API-005 asks Terraform to relocate on a `node_id` change. Relocation moves execution
  authority between machines, accepts node-produced files on central, lets the node run Git in agent-writable
  repositories, and adds node commands that run without a lease, so it is recorded as a **security-relevant change**.
- **Decision:**
  - **State machine on central.** Table `relocations` (migration `0026`), one in progress per space (unique partial index,
    prechecks included). Modes `clean`, `source_unavailable` and `precheck`. States `draining → checking → [blocked] →
    [exporting] → preparing_destination → finalizing → done`, with `checked` (precheck), `failed` and `cancelled`.
    `spaces.desired_node_id` holds the destination while `spaces.node_id` stays the effective assignment; launches,
    resume and archive are refused and `syncLeases` revokes the source's lease. Every transition is one transaction that
    checks the relocation's version; I/O (memory bundles, digest checks) happens before it. Steps resume after a central
    restart: when a node connects, when a run ends, and at start (`RunRelocations`). Nothing creates a relocation except
    `StartRelocation` (API `POST /spaces/{id}/relocation`, `space:relocate` with step-up for sessions).
  - **Protocol minor 3** (by negotiation: both nodes must have last negotiated ≥ 3). Commands
    `space.relocate.check|export|prepare|release` are durable `node_commands` like every other command, carry the space's
    folder name, and are accepted by the node **without a lease** (they are not execution; the source's lease is revoked
    and the destination has none). A repeat re-sends the stored outcome. Outcomes travel as `relocation.report` (state:
    the node re-sends the last week's on reconnect; central applies only the one for the step it waits for, from the node
    it expects). Exported files go up as `relocation.upload` chunks (stop-and-wait, resumable, 1 MiB, SHA-256 checked,
    4 GiB per relocation) to `<data>/relocations/<id>/`; the destination pulls them and central's memory bundles with
    `relocation.fetch`/`relocation.data`, only while preparing and only as the destination.
  - **Check.** The source checkpoints and syncs the space's role memory, re-ships recordings, resumes transcript uploads and
    waits (60 s by default) for acknowledgements, then inspects the space folder without following symlinks: each
    repository (remotes with credentials removed, branches with commits not on their upstream or, without one, on no
    remote-tracking ref; changed, untracked, stashes, detached commits) and its worktrees, loose files outside
    repositories, and instance folders (reported, not carried). Git runs with the node's environment (its own
    credentials, SM-REPO-005) but with hooks and fsmonitor disabled. Unpushed is judged against the remote-tracking refs
    the node has (no fetch).
  - **Policy.** Unsynced memory, pending recordings or transcripts, active runs and inspection errors block (retry). Local-
    only Git state and loose files are refused by default (`dirty_state = refuse`, audited `relocation.refused`, outcome
    denied) and carried only by an explicit export.
  - **Export format.** Per repository a Git bundle of every ref (`repo-<n>.bundle`) plus temporary refs under
    `refs/spaceman-relocation/` for snapshot commits of the main work tree and each worktree (built in a temporary index:
    tracked changes, deletions and untracked non-ignored files on top of HEAD), detached HEADs and every stash entry; the
    refs are removed again. Loose files are a `loose.tar.gz` (regular files and symlinks). The manifest (branches,
    upstreams, remotes, worktrees, stashes, snapshots, blob digests) is stored with the relocation. The destination
    restores each repository from its bundle (branches, tags, remote-tracking refs, notes), re-adds remotes and upstreams,
    checks out the branch, applies the snapshot with `restore --worktree` (changes come back unstaged), re-stores stashes
    oldest first, re-adds worktrees, and unpacks loose files refusing traversal, overwrites and writes through symlinks
    (symlinks are created last).
  - **Prepare and verify.** The destination moves an existing folder of the space aside (`retained/…-previous-…`, never
    deleted; its own unfinished attempt is restarted), clones pushed repositories at the source's commit with their local
    branches and worktrees, restores role memory from central's acknowledged history (bundles of `main` at the recorded
    head; the node journal records it as acknowledged so later syncs fast-forward), and reports. Central checks every
    repository commit and memory head against what it sent.
  - **Finalize.** One transaction sets `node_id` to the destination, clears `desired_node_id`, moves the lease to the
    destination at generation `max(previous) + 1` (expired, so it is granted at the destination's next sync), cancels
    commands still queued for the source, revokes the space's run credentials, marks the source's runs lost in the
    unavailable flow, queues the source's release and audits `space.relocated`. The space stays paused. Central now fences
    the old node: run reports for a space assigned elsewhere are ignored and a still-running run gets a kill; memory syncs
    are refused (ownership); a node's claimed leases are checked when it connects, before commands are delivered.
  - **Source folder.** `recovery = retain` (default) moves the folder and the space's memory to
    `<data>/retained/<workdir>-<id>/` with a note; `retain_days` > 0 schedules deletion (one timer for the earliest due
    retention); `0` keeps it until `POST …/relocation/release`. `delete` removes it. Exported files on central are kept
    until the source copy is deleted.
  - **Unavailable source.** Allowed only while the source is not connected (offline, disabled or revoked). Requires
    `acknowledge_loss` and an acknowledgement text (10–500 characters), audited as `relocation.loss_acknowledged` (text
    sealed as a sensitive detail, also shown on the relocation). The loss report lists memory not acknowledged at the last
    node report, active runs, the last inspection and the kinds of state central cannot see. The destination is prepared
    from central's memory and operator-listed repositories (credential-free URLs) only.
  - **Session continuity.** Project continuity (repositories, memory, task and communication state) is guaranteed. Native
    sessions are node-local (`docs/contracts/harnesses.md`) and not carried: every relocation says "Fresh session, project
    continuity only", and a launch that asks to resume a session that only ever ran on another node starts a fresh one,
    recorded in the run manifest. No harness capability was added.
  - **Terraform.** A `node_id` change is an in-place update that starts (or resumes, retrying a blocked one with the
    configured policy) a clean relocation and waits (`relocation_dirty_state` default `refuse`, `relocation_stop_runs`,
    `relocation_recovery`, `relocation_retain_days`, `relocation_timeout`); a refusal fails the apply with the findings.
    The unavailable-source flow is not offered through Terraform. Replaces ADR-0035's plan-time refusal.
- **Alternatives:** moving the folder through central as one archive (copies pushed state too and makes central a relay for
  whole repositories); fetching on the destination from the source directly (nodes would need to reach and authenticate
  each other); auto-committing dirty work to a branch and pushing it (violates SM-REPO-004/006); carrying native session
  files (harness formats are not a contract and embed node paths); requiring a lease for relocation commands (the source
  must lose it before the check, or new work could start).
- **Consequences:**
  - A relocation with dirty state needs an operator decision; Terraform applies fail until it is made.
  - Exported state and memory bundles sit on central's disk in plaintext while the relocation needs them (like central's
    other payload files).
  - A source that never returns keeps `source_state = pending`; its folder is untouched until it reconnects.
  - Staged-versus-unstaged distinctions and ignored files are not carried; worktrees outside the space folder and linked
    worktrees of outside repositories block the check.

### ADR-0038 — Cross-space requests: two-sided grants, destination-owned execution, disclosure on the reply (security-relevant change)
- **Status:** Accepted, 2026-11-03 (M4-06).
- **Context:** SM-XSPACE-001…003, SM-INV-008 and SM-SPACE-001 ask for collaboration between spaces through authorized
  SpaceMan operations only: separate discovery, question, delegation, disclosure and knowledge permissions; the
  destination's control accepts or declines and owns its execution, with no remote worker creation; correlation,
  deadlines, cancellation, depth, quotas and loop protection; KB access only through explicit authorized requests. Until
  now no data crossed a space boundary at all. This opens a channel between spaces, so it is recorded as a
  **security-relevant change**.
- **Decision:**
  - **Grants per ordered pair, on both sides** (`xspace_peers`, migration `0027`). A space configures, per peer space,
    what it accepts (inbound: `discover`, `questions`, `delegation`, `knowledge` with an optional KB list, `disclosure`,
    `max_per_hour` 1–1,000, `max_pending` 1–100) and what its own control may send (outbound: `questions`,
    `delegation`, `knowledge`). Every flag is off unless set; a missing row allows nothing. A request of kind *k* from S
    to D needs D's inbound *k* **and** S's outbound *k*. The brief's "optionally the source" is tightened to "the source
    must also allow it": a request carries the source's information out of the source, so the source's operators decide
    too. Each space edits only its own row (`xspace:write` in that space, held by operators); there is no way to grant
    another space's side. Changes are versioned, audited (`xspace.peer_created/updated/deleted`) and in the change feed.
  - **Discovery is separate and not needed to ask.** With `discover`, the peer's control lists the space with its profile
    (`xspace_settings.profile`), what it may send, the KBs it may ask, the disclosure level and the limits. Without
    `discover` and without the requested grant, a request answers `not_found` exactly as for a space that does not
    exist, so existence is not disclosed; with `discover` but not the grant it answers `forbidden`.
  - **Only control asks or answers.** The eight tools (`spaceman_xspace_discover`, `_request`, `_get`, `_list`,
    `_accept`, `_decline`, `_reply`, `_cancel`) are registered for the control kind only and the service refuses any
    other kind as well. Control is the space's one accountable identity (SM-INV-006, SM-CTRL-001 "handles … cross-space
    requests"); letting workers, KB sessions or dreamers speak for a space would let any prompt-injected run move data
    out of it. Operators can withdraw outgoing and decline incoming requests through the API and UI; they do not answer
    for control.
  - **Destination-owned execution.** A question or delegation is stored together with an inbox item in the destination
    (source kind `cross_space`, the source's text marked as untrusted content) in one transaction; the supervisor's
    existing inbox notification wakes the destination's control through the idle-gated notice. Its control accepts
    (optionally creating its own task, origin `xspace_request`), declines, or replies (`completed` / `failed`). No tool
    of the source creates tasks, runs or messages in the destination; the destination's task, inbox item and deciding run
    are never shown to the source.
  - **Knowledge goes to the KB scheduler, not to control.** A `knowledge` request names a KB slug and kind; in the same
    transaction it becomes a KB request of the destination (`kb_requests.xspace_request_id`) on a support session whose
    requester key is `space:<source>/run:<run>` (one session per source run, a `kb` run in the destination's own KB
    pool). The KB's allowed roles are for its own space's agents; the cross-space grant (with its KB list) is the
    admission. The source never reads the KB repository; the KB session answers with `spaceman_kb_answer` as for local
    requesters and the outcome is reported to the source instead of as a local message.
  - **Disclosure applies to what crosses back.** The destination's level for that peer, read when the reply is given:
    `none` — the outcome only (no reply text, no decline or failure reason); `summary` — reply text up to 2,000
    characters and the KB basis, no evidence; `detailed` — reply text up to 20,000 characters and KB evidence (paths
    and revisions). The reply is reduced before it is stored; what is cut is not kept anywhere. Attachments never cross.
    Notifications to the source carry no reply text: the source reads it with `spaceman_xspace_get`.
  - **Chains.** Every request records its correlation (the first request's ID), `caused_by`, depth and the spaces its
    chain visited. A request is caused by the incoming request named in `caused_by`; without it, by the only open
    incoming request of the source; with several open, the caller must name one or declare `independent` (audited).
    Depth above the destination's `max_depth` (default 3, at most 8) is refused, and so is any destination already in
    the chain (A→B→A, A→B→C→A). Omitting causation cannot reset a chain by accident, and evading it on purpose takes an
    explicit, audited claim; quotas bound the rest.
  - **Quotas.** Per pair per hour and open at once (the destination's row), and per source per hour to all peers
    (`max_outgoing_per_hour`, default 60). Refusals are `rate_limited` with text telling the agent it is notified, and
    every refusal (`not_found`, `forbidden`, `rate_limited`, depth, loop) is audited with outcome `denied`.
  - **Lifecycle and delivery.** States `pending` → `accepted` → `completed` / `failed`; `pending` → `declined`;
    open → `cancelled` (by the source) or `expired` (deadline 5 minutes to 7 days, default a day). The source is told of
    every outcome by a durable message to the requesting run while it lives, else to the space's control with the
    provenance (`requester_ended`), as for human responses (ADR-0032). The destination's control is told of
    cancellations and expiries; what it started stays its decision. Deadlines join the human-action timer as an extra
    deadline (one timer, kicked after commits; its first round after a start expires what passed while central was
    down). Everything is in SQLite; nothing polls.
  - **Events.** `xspace.request.created` and `xspace.request.state_changed` (metadata only: IDs, kind, state, depth,
    correlation) are published once for each of the two spaces with `side` `source` or `destination`.
- **Alternatives:** grants on the destination only (the source's operators could not stop their control from sending
  their data out); one combined "trust" flag (against SM-XSPACE-001); letting workers ask (any prompt-injected worker
  could exfiltrate); a source tool that creates tasks in the destination (SM-XSPACE-002 forbids it); KB requests routed
  through the destination's control (adds a model turn to an operator-preauthorized read; KB sessions already cannot
  orchestrate, SM-INV-013); filtering replies when read instead of when stored (the unfiltered text would sit in the
  shared record); copying attachments across spaces (no per-file disclosure model yet).
- **Consequences:**
  - The destination sees the source's request text and the requesting run's ID and role; that is what the source's
    outbound grant authorizes.
  - A disclosure level lowered after a reply was given does not change that stored reply (it was disclosed already).
  - Removing a peer row stops new requests at once; requests already open stay open, and when it was the destination's
    row, replies to them disclose nothing.
  - Purging either space deletes the requests between them.
  - No Terraform resources yet (M5-01 phase 2, done in ADR-0041); no real-harness evidence: the simulated suite and the
    dev stack (stub harness) only.

### ADR-0041 — Terraform provider phase 2: limits own only configured overrides, grants are owned whole, users are never deleted
- **Status:** Accepted, 2026-11-03 (M5-01 phase 2). Extends ADR-0035; no central API change.
- **Context:** SM-API-004 also lists limits, schedules, cross-space and auth configuration; SM-HUI-008 human-action
  policies; SM-LIMIT-001 the limits themselves. M4-02 (ADR-0036), M4-06 (ADR-0038) and the existing user and OIDC APIs now
  provide the endpoints. Several of them do not fit ADR-0035's default pattern (Optional+Computed fields, `If-Match` from
  private state): the limit overrides are one map replaced as a whole, the queue policy and a user's grants have no
  usable `If-Match`, a cross-space peer row is an authorization grant, users cannot be renamed or deleted, and a
  human-action policy `PUT` with version 0 silently overwrites.
- **Decision:**
  - **Resources (9) and data sources (2).** `spaceman_space_limits` (`GET/PUT /spaces/{id}/limits`),
    `spaceman_space_queue_policy` (`PUT /spaces/{id}/queue/policy`, read from `GET /spaces/{id}/tasks`),
    `spaceman_schedule` (`/spaces/{id}/schedules`), `spaceman_space_xspace_settings` (`/spaces/{id}/xspace/settings`),
    `spaceman_xspace_peer` (`PUT/DELETE /spaces/{id}/xspace/peers/{peer}`, read from the list),
    `spaceman_human_action_policy` (`/human-policies/{type}` or `/spaces/{id}/human-policies/{type}`), `spaceman_user`
    (`POST /users`, `/users/{id}/enable|disable`), `spaceman_user_grants` (`PUT /users/{id}/grants`) and
    `spaceman_user_identity` (`POST/DELETE /users/{id}/identities`); data sources `spaceman_space_limits` (effective
    values, defaults, overrides and sources) and `spaceman_user` (by ID or email). All are importable.
  - **Limits own exactly the configured overrides.** One Int64 attribute per overridable limit key (13; the top-level
    task limit lives in the queue policy and is its own resource), Optional and not Computed: null means "not
    Terraform's". Every write reads the current overrides and merges: configured keys are set, keys Terraform owned at
    the last refresh but no longer configures are removed (SpaceMan's installation default applies again), all other
    overrides — set in the UI or the API — are kept. Refresh fills only owned keys, so a foreign override is never drift
    and a cleared owned one is. `on_lower` follows the same rule (removing it resets it to `drain`). Destroy removes the
    owned overrides only. Import has no configuration to tell ownership, so the first read after an import takes every
    stored override (a private-state flag); a later plan clears those the configuration does not set. Writes send
    `If-Match` with the version read at refresh (none while nothing is stored).
  - **No `If-Match` available: compare before write.** The queue policy API has no version, and `PUT /users/{id}/grants`
    checks only the user's version, which grant changes do not bump. Both resources re-read the object just before writing
    and refuse with a "changed after the plan" error when it differs from the last refresh. This narrows, but does not
    close, the window a real precondition would close.
  - **Authorization grants are owned whole.** `spaceman_xspace_peer` has every flag Optional with a default (off,
    disclosure `none`, SpaceMan's quota defaults), so a flag turned on outside Terraform is drift and the next apply turns
    it off; a working grant needs two resources (the destination's inbound side and the source's outbound side, ADR-0038).
    `spaceman_user_grants` owns the user's whole manual grant set like `spaceman_space_accounts`; SSO-mapped grants are
    never touched. A create of a peer configuration that exists fails (`already_exists`), and so does a human-action
    policy create: the provider lists the scope first instead of letting version 0 overwrite (import it).
  - **Human-action policies.** All fields are Optional+Computed (ADR-0035). Because the most specific policy applies as a
    whole, fields left out on create start from the policy in force for that type and scope (the `effective` list; for
    `all`, the installation's `all` default or SpaceMan's built-in values), not from zeros.
  - **Schedules.** Full replacement through `PUT` with `If-Match`. `cron` and `interval_seconds` are owned (default empty
    and 0) so a kind change never keeps a stale timing field. An unconfigured `anchor` is kept while kind and interval
    stay the same and is unknown otherwise (SpaceMan then re-anchors at the update), mirroring the API. Occurrences are
    runtime state.
  - **Users.** Email and display name cannot be changed through the API (the store has a profile update, no operation
    exposes it): changes are refused at plan time (ADR-0035 "no silent replacement"); the email must be configured in
    lower case because SpaceMan stores it lower-cased. Destroy disables the user (no delete API), with a warning;
    SpaceMan's last-administrator rule still applies. Terraform never sends passwords, `mfa_required`, reset tokens or link
    invitations: the first are the user's own credentials, the rest are shown once.
  - **Singletons on destroy.** Cross-space settings are reset to SpaceMan's defaults (profile empty, depth 3, 60 per hour);
    the queue policy has no removal API and is kept, with a warning.
- **Alternatives:** a `values` map for limits (no per-limit documentation or typo protection); Optional+Computed limit
  attributes (a removed attribute could not clear its override, and destroy could not tell owned from foreign ones);
  ADR-0035 ownership for peer flags (a UI-widened grant would never show as drift); grants inside `spaceman_user` (JIT
  users created by OIDC could not get managed grants; two owners of one set); a central `PATCH /users/{id}` or an
  `If-Match` on queue policies and grants (central changes outside this work package; recorded as gaps).
- **Consequences:**
  - After importing `spaceman_space_limits`, overrides the configuration does not set are planned for removal.
  - A grant or queue-policy change made between the provider's re-read and its write is still overwritten (no
    server-side precondition).
  - Renaming a user needs a new user; destroying one leaves a disabled account behind.
  - Still not managed: space repositories (no API), the backup target and schedule (configuration file only), user
    profile edits and `mfa_required` after creation, type permissions beyond space enablement (no API), and a real
    upstream (Pulse, IdP) in the acceptance tests.

### ADR-0039 — Security review fixes: serialized credential attempts, daemon Git that runs no repository code, contained relocation paths (security-relevant change)
- **Status:** Accepted, 2026-11-03 (M4-08).
- **Context:** The M4-08 review (SECURITY_REVIEW.md) found four medium and fourteen low issues. The fixes below change
  security behaviour. All of them tighten it, and none relaxes a requirement, but some refuse things that worked before,
  so they are recorded as a **security-relevant change**.
- **Decision:**
  - **Credential attempts are serialized per throttle key** (`internal/auth/attempts.go`): password login (account
    key), the current-password check (account key), every second-factor check and TOTP confirmation (MFA key). The
    throttle check, the verification and the recorded failure therefore act as one step, and a burst cannot outrun
    the throttle (T-28). The lock is in-process because one central owns the database (SM-INV-001). Logins from one
    IP to different accounts are not serialized, so a shared NAT does not queue unrelated users.
  - **Idempotent requests are serialized per (principal, operation, key)**, so concurrent retries create once (SR-L01).
  - **The node daemon's Git runs no repository code** (T-26):
    - Writer worktrees are prepared with `core.hooksPath=/dev/null`, `core.fsmonitor=false` and the scrubbed Git
      environment, as relocation already was.
    - Before any Git command in an existing repository (memory checkouts, KB worktrees, writer worktrees, relocation),
      the daemon lists the repository's own configuration (scopes `local` and `worktree`). It refuses to run when a key
      would make Git run a program or reach an unchosen transport: filter, merge or diff drivers, `diff.external`,
      `core.sshCommand`, `core.gitProxy`, `core.askPass`, `core.pager`, `core.editor`, `core.alternateRefsCommand`,
      `sequence.editor`, `include.path`, `includeIf.*.path`, `credential.*`, `uploadpack.packObjectsHook`,
      `remote.*.uploadpack`, `remote.*.receivepack`, `remote.*.vcs`, `gpg.*program`, `protocol.*allow`,
      `url.*.insteadOf` / `pushInsteadOf` and `ssh.variant`.
    - The node's global and system configuration are the node operator's and stay in effect (SM-REPO-005).
  - **Relocation paths are contained** (T-27):
    - Central refuses inspection reports with worktree or repository paths outside the space folder.
    - The destination refuses worktree paths outside the space folder, in `instances/` or `dreams/`, or through a
      symlinked parent (checked before and after creating parents), and refuses a worktree folder that already exists.
    - The loose-file archive re-checks each symlink when it creates it and refuses `instances` whatever its type. The
      relocation walk skips `instances` whatever its type.
  - **Smaller authorization fixes:**
    - Purging a space removes its grants through the auth service, which reloads the engine after commit (SR-L02).
    - Only a recipient may reply to a message (SR-L05).
    - Deleting a transcript needs re-authentication with MFA, as deleting a recording does (SR-L06).
    - Recording a queue decision needs `queue:write` (SR-L07).
    - Event-template instructions may use only the template's variables (`vars.*` placeholders), and are rendered with the variables alone (SR-L08, T-29).
  - **Fault behaviour** found by the fault suite (`make test-fault`):
    - A recording write failure (a full disk) hands its `trunc` record (`disk`) and the run's close record to the
      shipper, so central's copy ends visibly. The quota `trunc` record is shipped too.
    - A writer resuming after local loss continues above central's acknowledged sequence.
    - A stopped agent ends its recorders.
    - A storage-busy API error answers `Retry-After: 1`.
- **Alternatives:**
  - For the throttle: a database reservation of the attempt before verifying. It is equivalent with one central and
    costs a write transaction per attempt, including successful ones.
  - For Git: disabling filters per name with `-c filter.<name>.clean=`. Names are unbounded, and this does not cover
    merge drivers, includes or URL rewrites.
  - Moving the memory checkouts' Git directories out of the agent's reach is a larger change to ADR-0025 and remains an
    option.
- **Consequences:**
  - A repository whose `.git/config` defines a filter, such as Git LFS installed with `git lfs install --local`, is
    refused for daemon Git operations: memory checkpoints of that checkout, worktree preparation and relocation. The
    error names the key. Installing LFS in the node's global configuration keeps it working. Recorded in LIMITATIONS.md.
  - One extra `git config` process runs before each daemon Git command in a repository.
  - Concurrent logins to one account wait for each other (each verification takes one Argon2id hash).
  - The open low and info findings, with their follow-ups, are listed in SECURITY_REVIEW.md.

### ADR-0040 — Remote CLI bound to the build's OpenAPI document by operation ID; secrets never as flag values
- **Status:** Accepted, 2026-11-03 (M5-02).
- **Context:** SM-API-003 asks for a CLI and a generated, documented contract; SM-API-001/002 for one administrative
  application layer with typed versioned schemas, If-Match, idempotency, pagination and RFC 9457 errors. `spaceman` had
  only local commands (`serve`, offline `admin`, `keys`, `backup`, `openapi`); operators had the UI, the raw API and
  Terraform. The API has ~240 operations and 300 schemas, all with `additionalProperties: false`.
- **Decision:**
  - **One binary, a remote client package.** `internal/cli` adds 22 remote command groups to `spaceman` (nodes, spaces with
    relocation, runs, inbox, tasks, human actions, schedules, limits, accounts, prompts, skills, harness profiles, roles
    and role templates, events, MCP servers and grants, approval policies, cross-space, users, tokens, audit, system
    with backups, `whoami`). They only call `/api/v1`; nothing bypasses the API, so authorization, audit and rate limits
    are the UI's (SM-API-001).
  - **Hand client, contract by operation ID instead of generated Go types.** Every command names the operation IDs it
    calls; method, path, path parameters, accepted headers and request-body properties come at run time from the
    OpenAPI document of the same build (built in process, as `spaceman openapi` prints it). Updates read the object,
    project it onto the operation's request schema (dropping read-only fields, filling required ones that a GET omits)
    and change only the flags given. A test fails when a command names an operation the document lacks, offers
    `--idempotency-key` where the operation takes none (or omits it where it does), or offers `--if-match` where the
    operation takes no If-Match. The client itself is small (~250 lines over `net/http` and JSON). Generating a typed
    client (oapi-codegen or ogen pinned in `tools/`) was rejected: tens of thousands of generated lines for 300 schemas,
    a network-fetched generator, and the commands would still need hand-written semantics (merging, version selection,
    secrets); the same reasoning as ADR-0035 for the Terraform client.
  - **Conventions.** `Idempotency-Key` (random, or `--idempotency-key`) on every create whose operation accepts one;
    those creates and GETs are retried on transport errors and 502/503/504, other mutations never. `If-Match` is the
    version read just before the change, or `--if-match` from an earlier read (a stale one is a conflict, never an
    overwrite). `--all` follows `next_cursor`. Problems are printed with code, field errors, operation and request ID.
    Exit codes: 0 ok, 1 usage, 2 API error / transport / unwanted final state, 3 conflict (409, 412, 428), 4 not found,
    5 authentication or authorization (401, 403, no token). `--yes` guards `node revoke`, `space purge` and
    `space relocate release` (more since the amendment below).
  - **Secrets (security).** The brief's `--token` flag is not provided: flag values are visible in the process list. The
    token comes from `--token-file` (refused when group- or world-readable), `SPACEMAN_TOKEN_FILE` or `SPACEMAN_TOKEN`.
    Every secret input (account secrets, passwords, Pulse `.creds`, MCP headers) is `--…-file` or `--…-stdin`; a test
    fails when any command has a value flag named after a secret. One-time secrets the server returns (enrollment and
    API tokens) are printed once, or written to a new `0600` file (`O_EXCL`) with `--secret-file` and removed from the
    output. The client logs nothing and never prints request bodies.
  - **Transport rules as in the Terraform provider.** Plain `http://` only to loopback hosts unless
    `--allow-insecure-http` (opt-in, documented as sending the token in clear text); redirects are never followed.
  - **Generated reference.** `spaceman docs cli --out site/reference/cli` (`make cli-docs`) renders one VitePress page
    per top-level command from the cobra tree, with each command's API operations; `TestCLIReferenceUpToDate`
    (`make check`) and `make site-check` fail when it is stale.
  - **API gaps closed.** Read operations that the CLI (and Terraform imports) need were missing for resources that had
    only a list: `get-event-connection`, `get-harness-profile` and `get-role-template` (ID or slug), `get-space-role`,
    `get-approval-policy` and `get-xspace-peer` (with ETag). They reuse the list operations' permissions. The raw routes
    outside the OpenAPI document (attachment content, transcript download) are now described in the API reference.
  - **Backups.** `spaceman system backup list|create|verify` calls a running central; the existing offline
    `spaceman backup` commands (and offline restore) are unchanged.
- **Alternatives:** a generated typed client (above); a separate `spacemanctl` binary (a second artifact to version and
  ship for no isolation benefit: the client holds no more than the token); a `--token` flag "for convenience" (leaks
  through `ps` and shell history); following redirects within the same host (still lets a proxy move the token to
  another path or scheme); retrying every create (could create duplicates where the API has no idempotency key).
- **Consequences:**
  - The CLI must come from the same release as the server; an older client may name operations a newer server renamed
    (the API is versioned under `/api/v1`, so this is a compatibility break the API itself would have).
  - Each remote invocation builds the OpenAPI document in process (~60 ms).
  - Commands cover the operator surface (132 of the 248 operations), not every operation: KB requests and
    proposals, memory and its conflicts, messages, dreams, OIDC providers and mappings, human-action types and policies,
    quarantine, sessions, MFA and the root token have no command yet and stay reachable through the API, the UI or
    Terraform. Listed in PLAN.md M5-02. *(Superseded by the amendment below: 239 of 248.)*
  - API tokens are shown once by `token create` unless `--secret-file` is given; the root token cannot create them.
- **Amendment (2026-11-03, M5-02 completion): every scriptable operation has a command.**
  - **Coverage.** 107 more operations got commands, so 239 of the 248 operations are reachable from the CLI. New groups:
    `kb` (with `request cancel`, `proposal accept|reject`), `memory` (collections, sync status, files, history,
    conflicts), `message`, `dream`, `approval` (list, get, revoke; deciding stays `human respond`), `attachment`
    (upload, get, download), `oidc` (providers, group mappings, test-login preview, sign-in providers), `identity`,
    `session`, `mfa`, `password`, `watch`. Existing groups gained: `task block|unblock|escalate|depends|decisions|set-policy`,
    `run input|usage|recording|transcript`, `space usage`, `human create|assign|comment|move|route|approval` with
    `human type` (catalog and a space's enabled types) and `human policy` (installation defaults and space overrides),
    `account space|set-space`, `mcp space-servers`, `role options`, `prompt diff|discard-draft|fork|rollback`,
    `skill create|draft` (from a directory), `event template preview`, `event subscription quarantine
    list|reprocess|discard`, `user reset-token|link-invite|identity`, and `system outbox|restore|break-glass|root-token`.
  - **Coverage is enforced.** `cli.Excluded` lists the operations without a command, each with its reason;
    `TestEveryOperationHasACommand` fails when an operation of the build's document has neither a command nor an
    exclusion, when an excluded operation gains a command, or when an exclusion names an operation the document lacks.
    The generated reference lists the exclusions.
  - **Exclusions (9), all browser sign-in flows:** `login` (creates a browser session with a cookie and CSRF token; the
    CLI uses API tokens), `logout` (ends the calling browser session; a token has none, `token revoke` revokes tokens),
    `verify-mfa` (second step of an interactive sign-in), `reauth-password` and `reauth-totp` (step-up of a browser
    session; tokens are not subject to re-authentication), `recovery-login` (break-glass sign-in that creates a
    browser session), `start-oidc` and `oidc-callback` (browser redirects to and from the identity provider), and
    `reset-password` (public and token-less; central accepts an anonymous state-changing request only from its own web
    origin, and the CLI does not forge an `Origin` header to pass that check, so the user redeems the token that
    `user reset-token` issues on the sign-in page). Added with ADR-0083 (TG-4b): `create-telegram-link-code`,
    `get-telegram-link-code`, `cancel-telegram-link-code` and `confirm-telegram-link`, because linking a Telegram account
    works only in the browser session that created the code and refuses API tokens. ADR-0083 (TG-9a) also adds `create-telegram-session`, not a sign-in flow of the web but of the
    Telegram Mini App: `create-telegram-session` (served only on the Mini App host, from its origin, with initData
    Telegram signs for the app). ADR-0083 (amendment TG-10-4) adds `get-my-telegram-link-prefs` and
    `set-my-telegram-link-prefs`: a Telegram link's own preferences, served only on the Mini App host to that link's
    Mini App session. Of the raw routes, the live terminal stream has no command: it
    replays terminal output with its escape sequences, which belongs in the web terminal viewer
    (`run recording download` saves the recording instead). The change feed is followed with `spaceman watch`
    (`--after`, `--count`; JSON Lines with `-o json`).
  - **Conventions added (security).** One-time secrets of the new commands are shown **only on request**: `user
    reset-token`, `user link-invite` (the URL carries the token), `mfa enroll` (the otpauth URI carries the TOTP
    secret), `mfa confirm` and `mfa recovery-codes` (recovery codes) and `system root-token rotate` refuse to run
    without `--secret-file PATH` (new `0600` file, `O_EXCL`; every response field that reveals the secret is replaced) or
    `--show-secret` (printed once). `node create`, `node enrollment` and `token create` keep their documented behaviour.
    New secret inputs are files or standard input only: `--client-secret-file` (OIDC), `--code-file`/`--code-stdin`
    (TOTP), `--current-password-file`/`--new-password-file`. Downloads (`attachment download`, `run recording download`,
    `run transcript download`) and `memory file --out` write to `--out` only: a new `0600` file that appears under its
    name complete (temporary file and hard link), never replacing an existing one without `--force`; `--out -` streams
    to standard output only when it is not a terminal. `memory file` without `--out` prints the agent-written text with
    control characters removed. `--yes` now also guards `run recording delete`, `run transcript delete`, `oidc provider
    delete`, `system root-token rotate|revoke`, `mfa recovery-codes`, `identity unlink`, `user identity unlink`, `event
    subscription quarantine discard` and `prompt discard-draft`.
  - **Updates without a get operation.** Dream configurations and human-action policies have no single-item read, so
    their updates read the list, merge the flags given into the matching item and send its version as If-Match (a policy
    that is not stored yet starts from the policy in force, without If-Match). The queue policy carries its version in
    the body; `task set-policy` reads it just before the change. Knowledge base updates merge the `kb` object of the
    detail read. Downloads and the change feed use the raw routes (`site/reference/api.md`), which have no request
    timeout and are never retried; uploads are multipart forms with an Idempotency-Key.

### ADR-0042 — Core NATS subscriptions as a fixed, non-durable delivery mode; ingestion metrics with fixed-enum labels
- **Status:** Accepted, 2026-11-03 (M2-03).
- **Context:** SM-EVT-011 asks for JetStream durability where supported and for NATS Core ingestion "labeled
  non-durable"; SM-EVT-013 and SM-OBS-002 ask for lag and error metrics with bounded labels. Some sources publish plain
  NATS messages that no stream captures. go-pulse v0.1.3 has no core subscription call; its contract (and Pulse's
  `subscribe` grant) points to `Client.Conn()` with subscribe grants (`docs/contracts/pulse.md`). The SDK's
  `Subscription` exposes no pending counts.
- **Decision:**
  - **A subscription property, not a connection kind.** `delivery` is `durable` (default, unchanged behaviour) or
    `core`, set at creation and immutable (a changed mode would change what the history and the cursor mean). Both use
    the same Pulse connection and credentials; a core subscription subscribes on `pulse.Client.Conn()` and needs
    `subscribe:<subject>` instead of a durable grant. A separate `nats` connection kind (credentials without the Pulse
    client tag) was not added: nothing needs it yet, and Pulse issues every credential.
  - **The same path.** Core messages are decoded with `envelope.DecodeMsg` and go through the loop guard, the rate
    limit, `Process` (binding, filters, schema, quarantine, rendering, inbox dedup on `<subscription>:<event id>`) and the
    delivery history unchanged. Subjects keep the same validation (under `evt.>`, no variable wildcards, SM-EVT-010).
  - **Identity without an ID.** A well-formed `Nats-Msg-Id` (`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`) is the event ID;
    otherwise `sha256-` + the first 128 bits of a SHA-256 over the length-prefixed subject, `ce-type`, `ce-source`,
    `ce-time` and payload. `ce-time` is included so that a source re-sending a message deduplicates while repeated alerts
    with their own time stamps do not; identical messages with no ID and no time are one event (documented). A missing
    `ce-time` is replaced by the receipt time.
  - **Honest failure modes.** Nothing is acknowledged. A transient failure, a slow-consumer drop, a disconnection or a
    message over the ingestion rate loses the message; the subscription's last error says so, a warning is logged (IDs
    only) and the metrics count it. Every core delivery has origin `live` (core NATS never redelivers; a repeated ID is
    the source sending again, recorded as a duplicate). Replay, start-now and any `start` on update are refused with
    `precondition_failed`; creation accepts only `start.policy = new`; a subject change resubscribes without a cursor.
  - **Refused subscriptions are visible.** A permission violation is not an error of `Subscribe`; the manager flushes
    after subscribing and checks for a new `Permissions Violation for Subscription to "<subject>"`, and a connection error
    handler catches late ones. Either marks the subscription `error` with the grant it needs and retries it on the next
    round (not at once, to avoid a tight loop while the grant is missing).
  - **Labelled everywhere.** The API schema documents `delivery` as non-durable for `core`; the UI shows a
    "core NATS · non-durable" badge with the explanation on the subscribe form, the subscription list and page (where
    the cursor menu is disabled); the guide has a durable-versus-core table.
  - **Metrics.** `spaceman_ingest_*` families with labels from fixed enums only (`delivery`, `origin`, `result`,
    `state`, `connection_kind`); never subscription, space or event IDs or subjects. Lag comes from the JetStream API
    (`JetStream().Consumer(...).CachedInfo()`: `NumPending`, `NumAckPending`), summed over subscriptions, refreshed with
    the ingestion manager's rounds (changes and every 30 s); core pending and drops come from nats.go `Pending()` and
    `Dropped()`. Catalog in `site/operators/observability.md`, pinned by `TestCatalogGolden`.
- **Not a security relaxation.** The default stays durable, and GOAL SM-EVT-011 already provides for labelled
  non-durable NATS Core ingestion; nothing about authorization, credentials or authority changes (event content stays
  untrusted, and the grant needed is narrower than a durable one).
- **Alternatives:** an ephemeral (ordered) JetStream consumer for "core" sources (needs the stream, which such sources do
  not use); a `nats` connection kind (above); in-process retries for core messages (would hold the subscription's single
  handler goroutine and grow the client buffer under a storage outage, turning one lost message into many); per-
  subscription lag gauges (unbounded labels).
- **Consequences:** core subscriptions lose messages by design and say so; content-hash dedup can merge genuinely
  repeated identical messages without an ID or time; the durable lag gauge costs one consumer-info request per
  subscription and round; rate-limited events are counted with origin `live`.

### ADR-0043 — A space's lease guard ends with its last live run
- **Status:** Accepted, 2026-11-03 (traceability audit; amends ADR-0017).
- **Context:** ADR-0017 starts a lease-guard terminal "for each space with active runs". The node agent started the
  guard at a space's first launch and never ended it, so every space that had ever run kept a process on its node that
  read the lease file once a second for as long as central kept renewing the lease. That is a permanent polling loop
  per sleeping space, which SM-ARCH-004 forbids.
- **Decision:**
  - When a run of a space ends, the agent checks the runner for the space's live managed terminals. If there are none,
    it kills and removes the space's guard terminal. A space without live runs keeps no guard.
  - A launch starts a new guard (`ensureGuard`) before its run and starts the run under it. A per-space lock is held
    from `ensureGuard` until the run is started, and the retirement takes the same lock, so a guard is never ended
    under a starting run.
  - Nothing else changes: the guard's file check, the lease file, the parenting of runs and the dead-daemon bound are
    as in ADR-0017.
- **Not a security relaxation.** Enforcement is unchanged for every live run: each one still runs under a live guard.
  The guard is retired only when it has no live runs left to end.
- **Alternatives:** keep the guard and accept one 1-second file check per idle space (contradicts SM-ARCH-004 and
  ADR-0017's own scope). Make the guard wait on a file-change notification instead of polling (the guard has to
  notice lease *expiry*, a moment in time rather than a file change, so it would still need a timer).
- **Consequences:** a space's first launch after an idle period starts two terminals (guard and run), as its very first
  launch did. A guard left by an older agent is retired when that space's next run ends. Tested with the fake runner
  (`internal/app` `TestIdleSpaceKeepsNoLeaseGuard`). The real herdr-core suite still covers the guard ending a dead
  agent's runs (`TestRealNodeEndToEnd`), but it does not cover retiring the guard.

### ADR-0044 — Configured space repositories: a central list, node-side materialization and reports, node-owned Git authentication
- **Status:** Accepted, 2026-11-03 (gap closure for SM-REPO-001/003, SM-SPACE-001, SM-UI-002, SM-API-004; migration 0029,
  node protocol minor 4).
- **Context:** repositories were implicit folders in a space folder on the node. Central kept no list, so there was no
  repository API, page or Terraform resource; remotes, dirty state and unpushed commits were inspected only during a
  relocation; and only knowledge bases named a repository folder (`kb_repos.repo`). SM-REPO-005 says Git authentication
  is the node's and SpaceMan never requires managed Git credentials.
- **Decision:**
  - **A central list per space** (`space_repositories`): name (unique, fixed), folder (`path`, unique, fixed, relative,
    outside `instances/`, `worktrees/`, `work/`, `dreams/`), clone URL, default branch, role (`code` or `kb`) and clone
    policy (`auto`, `on_demand`, `manual`; a repository without a URL must be `manual`). At most 50 per space. API CRUD
    under `/spaces/{id}/repositories` with `If-Match` on updates (optional on delete), audited as
    `space_repository.*`, recorded in the change feed; reads need `space_config:read`, changes and syncs
    `space_config:write` (repositories are space configuration; no new permission object).
  - **No credentials, anywhere.** URLs with user information over http(s), with a password over ssh, Git's
    remote-helper syntax (`<transport>::…`, e.g. `ext::`), option-like values and whitespace are refused. Production
    accepts `https://`, `ssh://` and scp-like addresses; development mode also `http://`, `git://`, `file://` and
    absolute paths (local remotes for tests). The same validator (`proto.ValidateRepoURL`, local allowed) now also checks
    relocation repository URLs. Clones and fetches run with the node's own Git configuration and credentials (SSH,
    credential helpers, Hallpass Git roles), as worktrees and relocation already did. Account- or secret-backed Git
    credentials are deliberately not offered: they would make SpaceMan a Git credential store, which SM-REPO-005 excludes.
  - **The node materializes.** A new space-level command `space.repos.sync` (lease required) carries the space's list,
    which repositories to clone when missing and which to fetch. The node clones
    (`git clone --origin origin [--branch <default>]`, then one fetch), fetches from the configured URL into the matching
    remote's tracking refs
    (`+refs/heads/*:refs/remotes/<remote>/*`, no prune, no tags), asks the remote for its default branch (`git ls-remote`,
    30 s), and inspects every repository with relocation's inspection (remotes redacted, branches with unpushed commits,
    changes, untracked files, stashes, worktrees). It reports `repos.status`, journaled with the command so a repeated
    delivery re-sends it. A launch whose worktree names a configured repository carries it (`LaunchPayload.Repository`),
    so the node clones it first when missing (first use). Git runs as for relocation: node environment without
    repository-redirecting variables, hooks and fsmonitor off, `protocol.ext.allow=never` (added to all daemon project
    Git), no Git at all in a repository whose own configuration would run a program (`memory.UnsafeConfig`). A folder in
    the way is never overwritten; nothing is reset, merged, pushed or deleted (SM-REPO-006).
  - **Reports follow events, not a clock** (SM-ARCH-004): a repository created or edited (clone of `auto` ones), the node
    connecting (after its leases are granted), a run of the space ending (debounced 30 s while unanswered) and an
    explicit sync (`POST …/repositories/sync`, which also clones `on_demand` ones and fetches). Central keeps the latest
    report per space apart from the configuration (it never changes a repository's version), accepts it only from the
    space's current node, keeps only configured repositories, bounds branches, orders reports by the node's check time,
    and marks a report from an earlier node as stale. Worktree ownership is the latest run SpaceMan launched in that
    worktree folder.
  - **Worktrees and knowledge bases use the list.** A worker's `repo` may be a configured repository's folder or name;
    unlisted folders keep working (the report lists them as unlisted). A knowledge base keeps naming a folder; any folder
    no repository uses is registered as a `kb`, `manual` repository in the same transaction, and migration 0029 does the
    same for existing knowledge bases (one repository per space and folder, a name suffix on collision), so existing KB
    configuration keeps working. A repository a knowledge base uses cannot be removed. Knowledge bases do not accept a
    repository's name, so what Terraform configures is what is stored.
  - **Relocation reads the list.** A clean relocation's destination also clones configured `auto` repositories the
    source never cloned; a relocation from an unavailable source clones every configured repository with a URL besides
    the operator's list (a listed folder wins).
  - **Surfaces.** A space **Repositories** page (list, report, worktrees with their runs, unlisted folders, add, edit,
    remove, sync), worktree links on runs and tasks, a read-only agent tool `spaceman_repos_list` (control, worker, KB,
    diagnostic), `spaceman repo list|get|create|update|delete|sync`, and the Terraform resource
    `spaceman_space_repository` (configuration only; reports and syncs are runtime state).
- **Not a security relaxation.** No credential is stored or accepted; URL validation is new and stricter for relocation;
  Git hardening is extended (`protocol.ext.allow=never`). The node now runs network Git (clone, fetch, ls-remote) for
  configured repositories with the node's credentials. Operators with `space_config:write` can therefore make the node
  clone a URL its credentials reach; agents on that node already have the same credentials in their terminals
  (SM-REPO-005), and repository content stays untrusted.
- **Alternatives:** repositories as a field of the space (no per-repository versions, worse Terraform ergonomics);
  periodic polling of every space's repositories (SM-ARCH-004); credentials as SpaceMan accounts (SM-REPO-005); making
  knowledge bases reference a repository ID (a breaking API and Terraform change, and a table rebuild).
- **Consequences:** a report can be minutes old; it says when it was made. ls-remote needs a reachable remote at each
  report. The first launch of an uncloned repository waits for the clone. Nodes older than protocol 1.4 keep the
  configuration but get no syncs (an explicit sync says to upgrade). Worktrees are still never removed automatically.

### ADR-0045 — Retention as limits, plaintext space exports, a resumable audit log, memory flushed before backups and Hallpass sign-in parity (security-relevant change)
- **Status:** Accepted, 2026-11-03 (requirement gaps SM-REC-003, SM-HUI-007, SM-ATT-006, SM-SPACE-001, SM-OBS-003,
  SM-MEM-005, SM-AUTH-001; migration 0030).
- **Context:** Central kept recordings, transcripts, attachments and human actions until someone deleted them or the space
  was purged, and recordings had a fixed 512 MiB bound. There was no export. The audit log could only be paged newest
  first and was never pruned, so a consumer had no durable position and no gap signal. Backups held only the memory
  central had acknowledged, without asking nodes to flush first. Hallpass's SSO-only enforcement, direct-provider sign-in
  and RP-initiated logout were not ported (ADR-0029). Retention deletes data, an export takes data out of SpaceMan, and
  SSO-only turns a sign-in path off, so this is recorded as a **security-relevant change**.
- **Decision (retention):**
  - Retention periods are limits in the one limits model (ADR-0036): `retention_recordings_days`,
    `retention_transcripts_days`, `retention_attachments_days` and `retention_human_actions_days` (unit days, 0 keeps,
    0–36,500), with installation defaults in `limits:` (all 0) and per-space overrides in `space_limits`. No separate
    policy table. Audit retention is installation-wide only (`retention.audit_days`, 0 or 30–36,500): the hash chain is
    one chain for the installation.
  - Changing a space's retention override needs the new `retention:write` permission (admins only) on top of
    `space_config:write`, because a shorter period deletes data: operators could otherwise delete recordings, which needs
    `recording:delete` (admins).
  - One daily pass (`internal/retention`) runs on central's shared deadline timer (`human.Deadline{Name: "retention"}`):
    due ten minutes after the first start, then a day after the previous pass started. Nothing polls per space. A pass is
    recorded in `retention_passes`, audited (`retention.started`, `retention.finished`) and in the change feed;
    passes interrupted by a restart are marked `interrupted`. Administrators can run one at once (`POST /retention/run`,
    step-up `system:write`).
  - What it deletes, per space, once the period passed: central's copy of an ended run's recording (counted from
    `ended_at`, marked in `runs.recording_deleted_at`); a stored transcript; an attachment whose referencing inbox items
    are all done or rejected, unchanged for the period, and neither linked to nor the origin of an open task or human
    action (an attachment with an owner of another kind is kept); a resolved, cancelled or expired human action (with its
    comments and notifications) that no open task, blocker, open follow-up or open inbox item refers to and whose
    response notifications were all acknowledged. Candidates are re-checked inside the deleting transaction. Unreferenced
    uploads stay with the hourly collection.
  - Every deletion is audited (`recording.deleted`, `transcript.deleted`, `attachment.deleted`, `human_action.deleted`,
    `audit.pruned`; actor `system:retention`, details with the reason and period) and recorded in the change feed in the
    same transaction. Files are removed before that transaction (a crash in between only leaves an unmarked row that the
    next pass marks); attachment content is removed afterwards by the collection. No I/O in a write transaction.
  - Nothing is deleted while a restore is not acknowledged: the pass is not scheduled and a manual pass is refused (409).
  - Deleting a recording through the API now also needs the run to have ended and is audited and in the change feed.
  - Audit pruning deletes events older than the period in batches, never the newest event, and records the sequence and
    hash of the last deleted event in `audit_prune`. Verification (also of backups) starts from that hash; the backup
    check compares the head sequence and hash instead of the event count.
- **Decision (audit cursor):** `GET /audit?after=<seq>` lists events oldest first after a durable position;
  `next_after` is the position to store. When retention pruned events after the position the response carries
  `gap: {after, oldest}` like the change feed's gap event. Every page carries the pruned prefix (`pruned`), which the
  audit page shows. Newest-first paging with `cursor` is unchanged.
- **Decision (recording size):** `recording_quota_bytes` (1 MiB–64 GiB, default 512 MiB) is a space limit. Central sends
  it with each launch (`LaunchPayload.recording_max_bytes`, an optional field: older agents ignore it and keep 512 MiB);
  the node keeps it beside the run, so a recorder restarted after an agent restart applies the same bound.
- **Decision (export):** a space export is one ZIP of JSON Lines (inbox items, tasks with dependencies and blockers,
  human actions with requests, responses and comments, messages, attachment metadata and references), the attachment
  files, `space.json`, `README.txt` and `manifest.json` (format `spaceman.space-export/v1`, counts, every file's size and
  SHA-256). It is **plaintext, not sealed like backups**: an export exists to take data out of SpaceMan, and an archive
  sealed under the KEK could only be read by SpaceMan itself. The warning is in the API summary, the archive, the UI
  and the CLI help, and an `X-Spaceman-Export-Encrypted: false` header. It holds no credentials, tokens or sealed fields
  (no such table is read; binary columns are left out). Only space admins export (new `space:export`); each export is
  audited (`space.exported`). It is streamed from one read transaction (a consistent snapshot) straight to the
  requester, so central keeps no plaintext copy; `GET /spaces/{id}/export/summary` estimates its uncompressed size, an
  export over the space's `export_max_bytes` (default 2 GiB) is refused before it starts, and the stream stops if the
  archive grows past it. Recordings and transcripts are not included (they have their own downloads).
- **Decision (role memory before backups, SM-MEM-005):** node protocol minor 5 adds `memory.flush` (central → node:
  `flush_id`, `space_ids`, `wait_seconds` ≤ 600) and `memory.flushed` (node → central: per space `flushed`,
  `collections`, `detail`). It is not a durable command: nothing is journaled, no lease is needed, and the node does only
  what it would do on its own (checkpoint every instance, sync each collection). Before every scheduled or manual backup,
  before the database snapshot and outside any transaction, the backup service calls `PrepareMemory`, which asks every
  connected node with minor ≥ 5 about its non-archived spaces and waits at most `BackupMemoryWait` (one minute) plus a
  margin of 1–10 s. A space counts as flushed only when its node reports that every collection had no uncheckpointed
  files, no unacknowledged commits and no sync in flight; otherwise it is recorded as possibly stale with a reason
  (`node_disconnected`, `protocol_too_old`, `timed_out`, `not_acknowledged`). Answers from another node or for another
  flush are ignored. The backup never waits beyond the bound and never fails because of the flush. The manifest records
  `memory_flush` (attempted, flushed spaces, stale spaces with node and reason) inside the existing sealed, checksummed
  manifest, adds a warning naming stale spaces, and `backup.finished` audits the counts. Offline CLI backups record that
  no flush was attempted. Older manifests without the field still verify.
- **Decision (sign-in parity with Hallpass, SM-AUTH-001):** ported from go-hallpass `bdd8329` (`internal/oidc/admin.go`,
  `internal/opauth`, `internal/httpapi/h_{auth,sso}.go`); this lifts the "not ported" list of ADR-0029.
  - *SSO-only enforcement*: the `auth.local_login_disabled` setting refuses password sign-in; recovery (break-glass)
    logins are unaffected. It is set only through `PATCH /oidc/settings` (step-up `user:write`), never through the
    configuration file. Turning it on requires an enabled provider with a recorded successful test login and at least
    one enabled global administrator holding a manual admin grant with a linked identity on an enabled provider.
    SSO-mapped admin grants do not count because they are re-derived at every SSO sign-in (ADR-0029); this deviates from
    Hallpass, which counts every administrator role. While it is on, SpaceMan refuses, in the same transaction, any
    change that would break that precondition: disabling, deleting or changing the issuer or client of the last tested
    provider, unlinking the last SSO administrator's identity, removing that administrator's grant or disabling them
    (`ErrLastSSOAdmin`, Hallpass SR-06 and HP-AUTH-015). Turning it off needs no precondition. Both changes are audited
    (`auth.local_login.changed`). It is installation-wide, as in Hallpass; there is no per-user flag.
  - *Direct provider*: `auth.direct_provider` names one enabled provider (audited `auth.direct_provider.changed`),
    ignored when that provider is disabled or deleted, and exposed on the public `/system/info`. The sign-in page
    continues to it, except at `/login?password=1` and after a sign-out, so signing out never signs straight back in.
  - *RP-initiated logout*: per provider `end_session_enabled` (migration 0030). `end_session_endpoint` is read from
    discovery and validated like the other endpoints (https, the issuer's site unless cross-origin endpoints are
    allowed, private-network refusal); it is optional. Signing out of an SSO session returns `provider_logout_url` =
    endpoint + `client_id` + `post_logout_redirect_uri` (`<public_url>/login`), and `POST /auth/logout` answers 200 with
    that body instead of 204. No `id_token_hint` is sent, because ID tokens are not retained (Hallpass). The UI offers
    it as an extra step and follows only https (or localhost http) URLs; it ends the session at that provider only.
  - *Porch*: v0.3.0 ends its own session only with an `id_token_hint`; without one it only redirects to the registered
    post-logout URI (`docs/contracts/porch.md`). Against Porch, provider sign-out therefore leaves the Porch session.
- **Alternatives:** a separate retention policy table (a second model next to limits for the same kind of per-space
  number with an installation default; rejected). Per-space timers (contradicts SM-ARCH-004). Sealing exports under the
  KEK like backups (unreadable outside SpaceMan, so not an export) or with an export-specific passphrase (a new
  construction; rejected under the crypto rule). Storing exports on central for later download (a plaintext copy at
  rest). Keeping ID tokens to send `id_token_hint` (Hallpass does not retain them; a credential-like artifact at rest).
- **Consequences:**
  - Shortening a retention period deletes data at the next pass; it is admin-only, audited, and recoverable only from a
    backup. The node's own recordings are never pruned by SpaceMan.
  - Exports are as sensitive as the space's content and are the operator's to protect once downloaded.
  - A SIEM can follow the audit log with a stored position and learns when retention outran it.
  - A backup still guarantees only the history central acknowledged, but it now says which spaces might be missing
    newer memory. Agents older than minor 5 still connect (at minor 3 or 4) and their spaces are reported stale.
  - An installation can be made SSO-only without an administrator lockout. Provider sign-out works only with providers
    that honour hint-less logout.

### ADR-0046 — UI gap closure: terminal takeover, clarification notices, attention summary, per-user notification preferences (security-relevant change)
- **Status:** Accepted, 2026-11-03 (migration 0031; SM-UI-004, SM-HUM-006, SM-UI-003, SM-HUI-006, SM-ATT-001, SM-EVT-017).
- **Context:** the web UI could not take over a terminal, ask a requester for more information, gather what needs a
  person, or let a user choose notifications; only inbox items carried attachments. herdr-core 0.1.16 offers
  `terminal.send` (paste plus Enter), `terminal.keys` (named keys only: `"`, `\`, `$` and `~` are refused) and
  `terminal.attach` with `observe:false`, verified to type raw bytes (contract S-3 and S-5).
- **Decision — terminal takeover (security-relevant: it opens operator keyboard input to agent terminals):**
  - A takeover is a durable `run_takeovers` row held by one user (or root), started only with `terminal:takeover` in the
    space (admins by default) plus a recent sign-in for browser sessions. At most one active takeover per run.
  - The node opens an interactive attach at the terminal's current size on its own herdr-core connection, and closes
    that connection to detach. Keystrokes travel `takeover-input` → central → ephemeral `takeover.input` → attach,
    bounded to 4096 bytes per request and 50 requests or 64 KiB per second per takeover, never stored, logged or
    audited. Node protocol minor 6; older nodes are refused takeover.
  - While a run is taken over, central refuses `send-input` and terminal notices (`ErrTakenOver`) and the node refuses
    `run.input`, the one command through which all automated input passes. Held notices go out after release. Stop and
    interrupt still work.
  - It lasts 30 s per renewal (the UI renews every 10 s) and ends on release, on another permitted operator's end, on
    expiry (closed page, revoked session or token: bounded at 30 s; a revoked holder cannot type at once because every
    input request is re-authorized), on run end, or when the node's attach breaks. It survives a central restart until
    expiry. Start and end are audited with holder, reason, duration and bytes typed; every viewer of the run sees the
    holder.
- **Decision — clarification requests:** `POST …/human-actions/{id}/clarify` stores a `clarification` comment (comments
  now have a kind: comment, clarification, reply) and, for an agent requester, a `clarification` notification routed
  exactly like a response (`human_notifications.kind` widened; the table is rebuilt with its columns in order). The
  action stays pending; a clarification is never a response. The requester's run (or its instance, or control) answers
  with the `spaceman_human_reply` tool; other runs are refused, as they are from the response.
- **Decision — attention summary:** `GET /attention` is computed on request with one grouped query per category, plus
  the fleet's in-memory node connections and the cached readiness report; there is no background loop. Each category
  is included only where the caller holds its read permission (installation-wide sections need `system:read`, the node
  list `node:read`). Clients refresh it from the change feed; storage health has no change event.
- **Decision — notification preferences:** stored per user (`notification_prefs`, If-Match versions, audited), they
  decide only what the open web UI announces (in-app and, with the browser's permission, desktop notifications). The
  UI reads a changed action once per change-feed entry; nothing polls. SpaceMan sends no e-mail or chat notifications.
  (ADR-0083, Proposed, adds chat notifications through a Telegram bot; not implemented.)
- **Decision — attachments beyond the inbox:** tasks (at creation), human-action requests, responses and comments, and
  messages and replies reference attachments through the existing `attachment_refs` (owner kinds `task`,
  `human_action`, `human_response`, `human_comment`, `message`). Every referenced attachment must belong to the item's
  space (checked in the write transaction), and content stays served by the space's `attachment:read` route, so
  authorization matches the owning item's space as for inbox items.
- **Interpretation — custom definition editor (SM-EVT-017):** the subscribe dialog's custom path is a JSON editor with
  structural validation as you type, server validation and a sample-event preview. It is the custom editor GOAL asks
  for; a field-by-field visual editor is not built (LIMITATIONS).
- **Security notes:** takeover keystrokes may contain secrets; they cross only the node WebSocket and appear in the
  recording only as whatever the program echoes. Automated input stays paused until a revoked holder's takeover expires
  (at most 30 s). Clarification notices reveal the question only to runs related to the action. The attention summary
  reveals counts only for readable spaces.
- **Alternatives:** takeover through `terminal.keys` (cannot carry arbitrary text) or `terminal.send` (always presses
  Enter); clarification as a plain comment (does not reach an agent requester); a polled health summary (forbidden by
  SM-ARCH-004); browser-only notification settings (not per user).
- **Consequences:** migration 0031; node protocol 1.6; tests `internal/app` `TestTerminalTakeover`, `TestAttentionOverHTTP`,
  `TestHumanSearchClarifyAttachmentsAndPrefsOverHTTP`, `internal/human` `TestClarificationRequest`,
  `TestSearchFiltersAndSorts`, `TestActionAttachments`; real `TestRealTakeover` and `TestRealTakeoverTypesAndDetaches`
  (hc 0.1.16).

### ADR-0047 — The Terraform provider lives in its own repository
- **Status:** Accepted, 2026-11-03 (operator decision; supersedes the layout part of ADR-0035).
- **Context:** ADR-0035 put the provider in this repository as the nested module `terraform-provider-spaceman/`, with
  its unit tests in `make check` and `tf-*` Makefile targets. The operator decided the provider belongs in its own
  repository next to this one. Keeping Makefile targets that point at a sibling checkout would break `make` for anyone
  who checks out this repository alone.
- **Decision:**
  - The provider is the repository `terraform-provider-spaceman` (checked out as `../terraform-provider-spaceman` beside
    this one), Go module `github.com/aurimasniekis/terraform-provider-spaceman`. Its history was carried over with
    `git subtree split`, so its commits keep their messages and dates.
  - This repository no longer contains or refers to it in its build: no `tf-*` targets, nothing in `make check`, no CI
    step. The provider repository has its own Makefile (`test`, `lint`, `acc`, `docs`), lint configuration and CI.
  - The provider's acceptance tests build `spaceman` and `devpulse` from a SpaceMan checkout: `SPACEMAN_SRC`, or
    `../spaceman` next to the provider repository. A provider change that needs a new SpaceMan API needs the matching
    SpaceMan checkout; the API contract remains this repository's `api/openapi.json`.
- **Consequences:** a change to the administrative API is no longer caught by this repository's `make check` if it
  breaks the provider; run the provider's `make acc` against the change. Traceability rows that cite provider tests
  name tests in that repository.

### ADR-0048 — The artifact store: local directories or an S3 bucket behind one interface; backups copy S3 artifacts; Go interfaces for inbound sources and MCP transports (security-relevant change)
- **Status:** Accepted, 2026-11-03 (gap closure for SM-STORE-002 and SM-ARCH-003; amends ADR-0013's implementation
  notes, ADR-0028 and ADR-0031; no migration, no node protocol change).
- **Context:** `artifacts.backend: s3` passed validation but central refused to start with it: attachment content,
  central's copies of recordings and run transcripts were written straight to central's disk, and S3 existed only as a
  backup target (`internal/s3client`, ported from Hallpass). SM-ARCH-003 also asks for Go interfaces for artifact
  storage, inbound event sources and MCP transports; recordings and transcripts had none, inbound events were bound to
  the go-pulse SDK inside the ingestion manager, and the gateway built its streamable HTTP transport inline.
- **Decision — the store.**
  - `internal/artifacts.Store` is the artifact store: immutable objects under keys in three namespaces,
    `attachments/sha256/<aa>/<sha256>`, `recordings/<run>/seg-NNNNNN.smrec.zst` and `transcripts/<run>.jsonl`, with
    `Put` (size and SHA-256 known), `Open` (a seekable reader), `Stat`, `List` and `Delete`. Anything else under the
    prefix (temporary files, other tools' objects) is not an artifact and is never listed or written.
  - Two stores are compiled in. `Local` maps each namespace to a directory: attachments to `artifacts.local_dir`
    (default `<data>/artifacts`), recordings and transcripts to `<data>/recordings` and `<data>/transcripts`, which is
    the layout central already used, so the default backend needs no migration. `S3` keeps the same keys under
    `artifacts.s3.prefix` in one bucket through `internal/s3client`.
  - Writes never append to an object and never hold a whole file in memory. An attachment upload is streamed into a
    spool file in `<artifacts.local_dir>/tmp` while it is hashed and size-limited, then handed over (`PutFile`): the local
    store renames it into place, the S3 store uploads it in one PUT whose `x-amz-content-sha256` is the content's
    SHA-256, which the service verifies. Single PUTs bound an object to 5 GiB; attachments are bounded by
    `http.max_upload_bytes`, transcripts by 64 MiB and recording segments by 8 MiB, so no multipart upload is needed.
  - Reads stream. A seek turns the next read into a range GET from the new offset, so `http.ServeContent` answers
    `Range` requests for attachments and transcripts without downloading the object. A full sequential read of an
    attachment or a transcript is checked against its SHA-256 (`artifacts.Verified`): damaged content fails on the read
    that reaches the end, and those last bytes are withheld, so a download ends short instead of completing. Recording
    replay decodes every segment from its start and uses no ranges; zstd frame checksums cover segments.
  - Content addressing and deduplication are unchanged: an upload of content already stored is not uploaded again
    when the stored object is less than 30 minutes old, and is uploaded again (refreshing its modification time) when
    it is older. Garbage collection removes unreferenced content only when it is older than an hour, so it never
    removes content an upload has just found.
  - Quotas are unchanged: the attachment quota counts attachment rows in the database inside the upload transaction,
    whichever backend holds the bytes; the recording quota is the node's.
- **Decision — recordings and transcripts.**
  - Central's copy of a recording is spooled in `<data>/recordings/<run>/` while the node ships it (S3 has no append).
    With the S3 store it is archived when its close record arrives or its run ends: each segment is uploaded and then
    removed locally, in the background, outside any transaction. Reads, downloads and replays merge the spool and the
    bucket by segment name, so a recording reads the same before, during and after its archive. A node that re-ships
    its tail after the archive (it missed the acknowledgement) is deduplicated: the writer resumes from the last
    sequence of the last archived segment and numbers new segments after it. A failed archive leaves the spool;
    central archives the spooled recordings of ended runs at its next start.
  - A transcript is received into `<data>/transcripts/<run>.jsonl.part` as before and checked against its size and
    SHA-256; then it is handed to the store. If the bucket refuses it, the transcript is kept as `<run>.jsonl` on the
    local disk, recorded as stored, served from there, and uploaded at the next start. The node is never asked to
    send it again.
  - Deletes (an operator's, retention's and purge's) remove the objects as well as central's spooled copy. Purging a space
    now deletes its runs' recordings and transcripts after the purge commits, with either store; before, a purge left
    them in the data directory.
  - A deleted recording stays deleted (addendum): central checks the run's `recording_deleted_at` as well as its
    in-memory mark, so a node's catch-up after a restart of central or after the mark expired is acknowledged at the
    chunk's highest sequence and stored nowhere. The node's own copy is therefore not independent of a delete: central's
    ack tells the node that copy is fully shipped, and the agent's journal prune (which waits for a fully shipped
    recording) may then remove it.
- **Decision — credentials and isolation.** The bucket is configured like the backups' (`artifacts.s3`): keys come from
  files read at start, are never logged or put in an error, and `Location` shows only `s3://bucket/prefix`. TLS is always
  verified, a private-network endpoint needs `allow_private_network`, plain HTTP is development-only. The artifacts'
  prefix must not overlap `backups.s3.prefix` in the same bucket (configuration validation).
- **Decision — backups.** Backups still include every artifact, whatever the backend (SM-STORE-003 is not weakened):
  with the S3 store, every object is streamed from the bucket into the backup and sealed like a local file, in the
  same layout (`artifacts/`, `recordings/`, `transcripts/`), and attachment content is checked against its address on
  the way. A path the local spool already provided is not copied twice. The manifest records the store
  (`artifact_store: {kind, location, included: true, objects}`). There is no "reference only" mode: a backup that
  depended on the bucket surviving would not be a backup of the artifacts. A restore writes the artifacts to the local
  folders, as before.
- **Decision — migration.** Switching `artifacts.backend` moves nothing. The offline command
  `spaceman artifacts migrate --to s3|local [--remove-source] [--dry-run] [--json]` copies what the destination lacks
  (attachment content checked against its address), takes the data-directory lock (central must be stopped) and is safe
  to repeat. The procedure from local to S3: stop central, migrate to S3, set the backend, start central, then remove
  the local copies (`--remove-source` on a second run). After a restore into an installation with the S3 backend,
  `backup restore` prints the migrate command to run before starting central. Central with the S3 backend warns at
  start when attachment content is still on the local disk; it does not move it by itself.
- **Decision — interfaces (SM-ARCH-003).** Narrow interfaces, compiled in, with the existing implementations behind
  them and nothing new added:
  - artifact storage: `artifacts.Store` (`Local`, `S3`), with `attachments.Blobs` (content addressing) on top of it;
    `fleet.Options.RecordingStore` and `usage.New` take the store;
  - inbound event sources: `events.Source` (`Delivery`, `Start`), one per delivery mode; the ingestion manager picks
    the source by the subscription's delivery mode. The durable (JetStream through go-pulse) and core NATS sources are
    the existing code. A delivery mode without a source is reported on the subscription;
  - MCP upstream transports: `gateway.Transport` (`Name`, `Client`); `StreamableHTTP` is the only one and the default.
- **Security-relevant change.** No default changes and no existing guarantee is relaxed, but recordings, transcripts
  and attachments can now leave central's disk. Objects are stored as they are on the local disk, without client-side
  encryption, so the bucket must be private to SpaceMan, with server-side encryption if wanted; its credentials can
  read every artifact. One prefix belongs to one installation: attachment garbage collection deletes unreferenced
  content under it, so two installations (or a restored copy) sharing a prefix would delete each other's content.
- **Alternatives:** multipart or SigV4 streaming (chunked) uploads to avoid the spool (more protocol surface, and the
  spool is bounded and on central's own disk); an unsigned payload (gives up the service's integrity check); keeping
  recordings only on the local disk (does not meet SM-STORE-002); backups that only reference the bucket (rejected
  above); migrating automatically at start (moves data without the operator asking, possibly for hours).
- **Consequences:** central still needs local disk for the spool: live recordings, transcripts being received and
  uploads in progress. A backup of a large bucket copies all of it, which takes time and space in the backup target.
  Objects of runs that are not in a restored database stay in the bucket (attachment content is collected; recordings
  and transcripts are not). The transcript lock is held during the upload of a final chunk (at most 64 MiB). Resuming
  an archived recording reads its last segment from the bucket under the recordings lock. Evidence: the in-process
  fake bucket (`s3test`, which now serves ranges and modification times) and the opt-in MinIO suite
  (`TestRealS3Artifacts`); AWS S3 and R2 are unverified.

### ADR-0049 — Paused-space event policies, bounded automation depth across installations, routed responses as inbox items (security-relevant change)
- **Status:** Accepted, 2026-11-03 (gap closure: SM-EVT-014, SM-EVT-016, SM-INBOX-001).
- **Context:** Three requirements were partial. SM-EVT-014: a paused space always ingested, and with **Hold** a control
  run still running was told about new event items at once, so work was not deferred; GOAL asks that paused spaces keep
  ingesting by default but defer wakes and work according to policy. SM-EVT-016: the loop guard (ADR-0030) dropped only
  an installation's own events, so a loop through another installation (A publishes, B ingests and publishes, A ingests)
  was unbounded. SM-INBOX-001 lists routed human responses among the inbox's inputs, but the `human_response` source
  kind had no producer: routed responses were notifications only (ADR-0032). Putting responses into the inbox changes
  who can see what (every run of a space reads the inbox), and the depth bound drops inbound events, so this is recorded
  as a **security-relevant change**.
- **Decision:**
  - **Paused-space policy per subscription.** Migration `0035` adds `event_subscriptions.while_paused`: `defer`
    (default), `wake` or `stop`, in the API (`while_paused` on create and update; omitted on update keeps it), the CLI
    (`--while-paused`) and the UI (subscribe dialog and subscription page). A per-subscription setting was chosen over a
    per-space one because the right answer differs by source (an incident feed should wake a held control; a backlog
    feed should wait), and subscriptions already carry the error and consumer policy (SM-EVT-005).
    - `defer`: the event becomes an item as usual; whether its control notice is deferred is decided in the item's own
      transaction from the space's state at that moment (`inbox_items.notice_deferred`), so a pause or resume racing an
      ingestion cannot lose the notice. The supervisor does not notify control about a deferred item. When an operator
      resumes the space (fleet `OnSpaceState`), the supervisor sends each still-`new` item's ordinary control notice
      (the same message the notifier delivers for any new item, deduplicated per item) and then clears the flag, oldest
      first; a crash between the two sends it once more, never zero times. Clearing the flag changes no version.
      Central's start sends the notices of active spaces that a resume did not finish. Nothing polls.
    - `wake`: the item's notice goes to control at once (the behaviour before this ADR).
    - `stop`: the ingestion manager stops the subscription while its space is paused (state `paused`; the manager is
      woken by the pause and the resume). A durable consumer keeps its position on the server (go-pulse v0.1.3
      `Subscription.Stop`), so its events are ingested after the resume; a core NATS subscription receives nothing
      meanwhile. Events delivered before the stop took effect are treated as `defer`.
    - Launches stay refused while paused (SM-SPACE-003), so "work" is deferred by not telling control; other inputs of a
      paused space (operator items, messages, schedules) are not covered.
  - **Automation depth (`spaceman-depth`).** A new SpaceMan extension header, beside `spaceman-origin`,
    `spaceman-causation-id` and `spaceman-correlation-id` (ADR-0030); no Pulse envelope field is used or invented.
    - An item made from an inbound event gets depth = the event's `spaceman-depth` + 1 (no header: 0, so an event from a
      non-SpaceMan source makes a depth-1 item); `inbox_items.depth`. A task created from an inbox item
      (`origin_kind` `inbox_item`) or under a parent gets the deeper of their depths (`tasks.depth`). The outbox stores
      the depth of each event (`event_outbox.depth`) from the item or task it reports, and the relay sends
      `spaceman-depth` when it is above 0.
    - The inbound side checks the depth after the definition accepted the event (so filtered events are not
      quarantined for depth): at or over the space's limit `event_depth` (limits model, ADR-0036; default 8, 1–64,
      `limits.event_depth`, space override on the Limits page, API and CLI), or a header that is not a plain decimal
      number of at most 1,000,000, the event is **quarantined** with the reason and terminated (never redelivered), and
      its depth is kept (`event_quarantine.depth`). Quarantine rather than a silent drop: the loop is visible (the
      quarantine count, the Attention page) and an operator can **reprocess** it, which ingests it without the depth
      check at depth + 1, so the next installation stops it again.
    - The depth follows only links SpaceMan records. Runs, human actions, approvals, memory and KB events carry none:
      a change control makes on its own judgement after reading an item starts a new chain, as a person's would, and is
      bounded by the run, tool-call and budget limits. Pulse does not authenticate the header; a non-SpaceMan publisher
      can send any value, which only affects its own events.
  - **Routed responses as inbox items (decision for SM-INBOX-001).** The kind is kept and given a producer, not
    removed: GOAL lists routed responses among the inbox's inputs, and an answer whose asker is gone is exactly the
    kind of input control should triage (reply, task, defer, associate) instead of only acknowledging. Migration `0035`
    adds `human_policies.response_inbox`: `off` (default and built-in), `routed` (a response routed to control or the
    operators because the requester's run ended, or sent to control by a person) or `always` (every answered action of
    the type, whoever asked: an agent, an operator or SpaceMan). In the API (`response_inbox` in the policy fields;
    omitted is `off`), the CLI (`--response-inbox`) and the policy dialog.
    - The item is created in the routing (or finalizing) transaction through `inbox.CreateTx`, with source kind
      `human_response`, source ID the action, the action's title (as `Response: <title>`) and priority, correlation the
      action's, and dedup key `response:<action>`: at most one item per action however often it is routed. Only answers
      (`resolved`) make items; withdrawals, expiries and clarification requests stay notifications.
    - **The item never contains the response.** Its body and trusted metadata name the action, type, outcome, who
      answered, the requester and the routing (target, reason, notification); the body tells control to read the
      response with `spaceman_human_get`, which keeps the ADR-0032 rule that only related runs and control see
      responses. Every run of a space can read the inbox, so copying the response would widen who sees it.
    - A response routed to control already reaches control as its notification, so the supervisor does not send a
      second "new inbox item" notice for that item.
  - Node protocol: unchanged (no minor bump).
- **Alternatives:** a per-space paused policy (one answer for every source); deferring every control notice of a paused
  space (also hides operators' own requests from a held control, which they may want it to see); polling paused spaces
  for resumption (forbidden, SM-ARCH-004). A hop list of origins instead of a depth counter (detects exact cycles but
  grows without bound and leaks installation names into every event); dropping over-deep events as `filtered` (no
  inspection or override). Removing `human_response` with a migration (drops a GOAL input); copying the response into
  the item (discloses it to every run of the space).
- **Consequences:**
  - New subscriptions defer by default: a control run kept running under Hold no longer hears of event items until the
    space resumes, unless the subscription says `wake`. Existing subscriptions get `defer` too.
  - An event loop between installations ends after `event_depth` ingestions in quarantine; legitimate chains longer
    than the limit need a higher limit or a reprocess.
  - With `response_inbox` set, control sees an inbox item and, for responses routed to control, its notification;
    operators see items for undeliverable responses in the inbox.
  - The Terraform provider (separate repository, ADR-0047) manages both: `while_paused` on
    `spaceman_event_subscription` and `response_inbox` on `spaceman_human_action_policy` (provider `e52e68c`).
  - Evidence is simulated: the in-process Pulse-shaped server with the real go-pulse SDK, including two centrals in
    one test; no real pulsed and no real harness ran these paths.

### ADR-0050 — Incident policy (trusted triggers, worker handling, resumption), run:diagnose, human-action type permissions and user profile edits (security-relevant change)
- **Status:** Accepted, 2026-11-03 (gap closure for SM-QUEUE-009, SM-CTRL-004, SM-HUI-008 and the user part of SM-API-004;
  migration 0034, no node protocol change).
- **Context:** The incident policy set insertion, preemption, the active limit and escalation reordering, but any caller
  that could create a task could raise an incident, a preempted task's workers kept running without anyone being told,
  and nothing defined resumption. `run:diagnose` existed but diagnostic launches were checked with `run:control`.
  Human-action types had no permissions beyond space enablement, and a user's email, display name and `mfa_required`
  could not be changed after creation, so Terraform refused those changes at plan time (ADR-0041).
- **Decision:**
  - **Trusted triggers.** A space's queue policy lists the sources trusted to raise incidents: `operator` (a person
    through the API or UI, including the root token), `control` (the space's control on its own judgement),
    `subscription:<id>` and `template:<id or slug>` (an event delivered by that subscription or rendered by that
    template). Default: operator and control (what spaces had before). The trigger is where the request comes from:
    an operator's call is `operator`; control's own request is `control`; control creating an incident from an inbox
    item takes the item's source: an event's subscription and template, an operator's item `operator`, and the source
    kind (worker, dreamer, kb, cross_space, webhook, schedule, human_response) for everything else. Those kinds can
    never be listed, so a worker or another space can never raise an incident, even through control. An untrusted
    request is, per policy, **proposed** (default: created as an ordinary task, inserted by priority, nothing preempted,
    marked `incident_proposed_by`, audited `task.incident_proposed`, control told) or **refused** (403, audited
    `task.incident_refused` in its own transaction). An operator confirms or dismisses a proposal
    (`POST /spaces/{id}/tasks/{task}/incident`, `queue:write`, If-Match); confirming is itself a trigger check
    (`operator` must be trusted) and applies insertion and preemption then. Agents have no tool to confirm.
    Trusting `control` trusts its judgement: control acting on untrusted content can still call the tool without an
    inbox item; remove `control` from the list to make control relay only trusted sources.
  - **Worker handling** (`incident_workers`), for the assigned runs of each preempted task and of its subtasks, recorded
    per run in `task_preemptions` and audited (`task.preempted` with the runs and actions; `run.paused` /
    `run.stop_requested` per run): `finish` (default; the run keeps going and gets an idle-gated notice to wrap up and
    report; a preempted task may then go ready → review), `pause` (central queues the existing `run.interrupt` command:
    herdr-core sends Esc or Ctrl+C and the program stays, idle, with its session; skipped as `finish` while an operator
    has taken the terminal over) or `interrupt` (the run is stopped politely, session resumable). Control gets a
    durable notification listing the preempted tasks and what happened to their workers.
  - **Capacity.** `incident_capacity` (0-20, default 0) adds top-level slots only incident tasks may use, so an
    incident can start beside ordinary work without preempting it.
  - **Resumption** (`incident_resume`), evaluated in the transaction that ends an incident (done, failed or cancelled),
    never by polling: `manual` (default) tells control which preempted tasks wait; `auto` resumes every preempted ready
    task of the space in queue order: one that is eligible and still has a live worker runs again and its paused
    workers get an idle-gated "continue" notice; one whose workers are gone stays ready ("relaunch") for control to
    start a new worker; one that is not eligible yet keeps its preemption ("waiting") for a later resume. An explicit
    resume (`POST .../resume`, `queue:write`, or `spaceman_task_resume` for control) does the same for one task, and
    starting a preempted task by hand resumes its paused workers. Each resumption closes the preemption records with
    its outcome and is audited (`task.resumed`). Escalation is unchanged: it reorders only when the policy says so.
  - **`run:diagnose`.** A diagnostic launch needs `run:diagnose` in addition to `run:control`, checked after the space
    role decided the kind (a launch naming a diagnostic role is a diagnostic launch). Operators now hold
    `run:diagnose` (GOAL SM-CTRL-004 lets operators launch audited diagnostics), admins hold everything, viewers
    neither, so existing operators and admins keep working. Agents cannot launch diagnostics: control's worker tool
    launches workers only, and a space role cannot change its kind. Launches stay audited with their kind.
  - **Human-action type permissions.** `space_human_type_permissions` stores, per space and type (a built-in type or a
    custom type's ID), the weakest role that sees actions of the type (default viewer), asks with it through the API
    (default operator) and responds, assigns, comments, clarifies, moves or cancels (default operator), and which
    agents may ask (`any`, only listed space roles, or `none`). They only narrow the role permissions
    (`human_action:read`/`respond`, `approval:decide` still apply). Hidden actions are left out of the space and global
    lists and of the global pending counts; reading or acting on one is "not found", acting on a visible one without
    the responder role is forbidden. Changing them needs the new admin-only permission `human_type_permission:write`
    (authorization is admin business; operators read them with `space_config:read`), audited
    (`human_type.permission_set` / `_deleted` with before and after). Create without If-Match refuses an existing
    permission; update needs If-Match.
  - **User profile edits.** `PUT /users/{id}/profile` (global `user:write` with step-up, If-Match against the user's
    version) replaces email, display name and the administrator's MFA setting, audited `user.profile_updated` with
    the old and new email, the number of linked SSO identities and how the user was provisioned. Email is never an
    SSO key (identities are matched by issuer and subject, HP-OIDC-009), so a change never links, unlinks or merges an
    identity; an address in use is refused; a user with a password keeps an email (their sign-in name) and an email
    change ends that user's sessions (API tokens keep working). The users API now returns `mfa_required_set` (the
    administrator's setting) beside the effective `mfa_required`; clearing the setting never lifts MFA that policy
    forces (`auth.require_totp` in production, operator or admin grants on a password account). The last-administrator
    and SSO-only guards are checked relative to before the change.
  - **Terraform** (provider repository): `spaceman_human_action_type_permission`; `spaceman_user` updates email,
    display name and `mfa_required` in place; `spaceman_space_queue_policy` manages the incident fields.
- **Alternatives:** an incident lane or automatic incidents from events (the brief forbids an immutable lane; events
  stay inbox items for control); per-user type permissions (roles are the authorization model; a per-user list would
  bypass Casbin); keeping diagnostics on `run:control` (the separate permission existed precisely to separate them);
  treating `mfa_required` as the effective value on write (Terraform would see drift whenever policy forces MFA).
- **Consequences:**
  - **Security-relevant:** incidents from untrusted sources no longer preempt work; operators can hide or restrict
    human-action types; diagnostics need their own permission (operators keep it by default). Tests:
    `internal/queue` `TestIncidentTriggers`, `TestIncidentProposalDecision`, `TestPreemptedWorkers`,
    `TestIncidentResumption`, `TestIncidentCapacity`; `internal/agenttools` `TestIncidentTriggersFromTools`;
    `internal/authz` `TestDiagnoseAndTypePermissionRoles`, `TestHoldsRole`; `internal/human` `TestTypePermissions`;
    `internal/auth` `TestUpdateProfile`; `internal/app` `TestIncidentPolicyEndToEnd`,
    `TestOperatorRestartsControlAndDiagnostics`, `TestHumanTypePermissionsOverHTTP`, `TestUserProfileOverHTTP`.
  - Pausing is simulated: the in-memory runner exits on an interrupt; with a real harness Esc stops the turn
    (herdr-core contract) but no real-harness run has exercised a pause and resume.
  - The attention summary still counts pending actions of hidden types (a number per space, never their content); the
    change feed announces their IDs, which then read as not found.
  - A paused worker stays paused until resumed; nothing times it out.

### ADR-0051 — Starter roles: example profiles, prompts and role templates added once, given to spaces on request
- **Status:** Accepted, 2026-11-03 (operator request: a new installation should be usable without configuring every
  role by hand; SM-PROMPT-005; no migration, no node protocol change).
- **Context:** A space launches a configured role only after an operator has created a prompt, a harness profile, a
  role template and a space role. A first-time user had to do all of that before the first useful run, and KB sessions
  and dreams also need space roles of kind `kb` and `dreamer`. Role templates and profiles could not be deleted.
- **Decision:**
  - **Starter set, added once.** On the first start, central adds two harness profiles (`starter-claude-code` and
    `starter-codex`, the harnesses' own defaults), a published prompt for each starter role (`starter-<role>`) and six
    role templates: `starter-control` (control), `starter-planner`, `starter-implementor`, `starter-reviewer` (worker),
    `starter-kb` (kb) and `starter-dreamer` (dreamer, with the built-in `dream-consolidation` prompt). The templates
    use the Claude Code profile. An entry whose slug exists is left alone. When the set is complete, the setting
    `catalog.starter_roles_seeded` records it, and later starts add nothing, so an operator's edits and deletions are
    final.
  - **Ordinary entries.** They are edited, versioned and deleted like any other profile, prompt or template. The
    `starter-` slugs keep them apart from an installation's own entries.
  - **Spaces get them on request.** `POST /spaces/{id}/starter-roles` (`role add-starters`, **Add starter roles** on the
    space page) adds a space role named after each starter role (control, planner, implementor, reviewer, kb, dreamer)
    whose template still exists and whose name the space does not use. Existing roles are never changed. Creating a
    space with `starter_roles: true` (`--starter-roles`, a checkbox the create dialog ticks by default) does the same.
    A failure there is logged; the space is created either way. Spaces created through the API without the option get
    no roles, as before.
  - **Deleting templates and profiles.** `DELETE /role-templates/{id or slug}` and `DELETE /harness-profiles/{id or
    slug}` delete an entry nothing uses, and are refused while a space role (or, for a profile, a template) refers to
    it, naming up to five users. Runs already launched keep their manifests.
- **Consequences:**
  - A new installation can create a space and launch control, planners, implementors and reviewers at once.
  - The prompts give guidance only: they name tools the role's kind already has and grant nothing (SM-SEC-001).
  - Codex users switch the templates' profile to `starter-codex` (one edit per template) or launch with a space-role
    profile override.
  - Installations that existed before this change get the starter set at their next start (the setting is new).

### ADR-0052 — Notices to finished turns, a sensible terminal size, and a web terminal that survives reopening (security-relevant change)
- **Status:** Accepted, 2026-11-03 (operator reports from a dev stack running real Claude Code: a second inbox item
  never reached control; the run page hung the browser tab when reopened; the terminal was far taller than the page;
  no node protocol change, no migration).
- **Context:**
  - herdr-core's idle gate takes one exact status (`if: idle|working`, hc 0.1.16). Claude Code reports `done` after
    every turn and stays there, so every notice after control's first turn was refused, and the refused notice was
    then held for the 5-minute retry meant for notices that were typed (S-6).
  - ghostty-web 0.4.0: disposing a terminal that drew Claude Code's full-screen start-up (alternate screen, mouse and
    keyboard modes, synchronized output, a path in its banner) leaves the shared WebAssembly module in a state where
    the next terminal's resize never returns; the tab hangs (Chrome `RESULT_CODE_HUNG`). Leaving the run page and
    coming back inside the app does exactly that; a page load starts a fresh module, so it was fine.
  - herdr-core starts programs at 200×120 when nobody is attached; agents lay out for 120 rows, about two screens of a
    browser, and a watch-only viewer never resizes a program. ghostty-web cancels wheel events over the terminal, so
    the box could not be scrolled with the wheel, and the view stayed at the top while the program drew lower down.
  - Over HTTP/1.1 a browser opens at most six connections per host for all its tabs; each tab held two streams (the
    change feed and a live terminal), so a few tabs exhausted them (reproduced: a fourth tab could not load).
- **Decision:**
  - **Notices reach finished turns.** `Runner.Send` with the idle gate sends `if: idle`; when herdr-core refuses and
    `terminal.get` still reports `done`, it sends ungated. A `done` program has finished its turn and waits for input,
    as an idle one does; a working, blocked or erroring program is still refused. **Security-relevant:** between the
    status check and the send the program could start working (only through other input); herdr-core still waits
    ~3 s without human typing before pressing Enter, and a notice carries no content (it only says to call
    `spaceman_messages`). A refused notice is due again at once, so the run's next idle report retries it.
  - **Terminal size.** The agent writes `headless = "<runner.terminal_size>"` (default `160x48`, validated
    40-400×10-200) into its core's `config.toml`; programs started afterwards use it, with no core restart. Running
    programs keep their size.
  - **Web terminal.** A terminal is reset (RIS, `ESC c`) before it is disposed; `Terminal.reset()` does not avoid the
    hang. *Amended 2026-11-09:* the reset only hid part of the cause and is gone. ghostty-web's shared instance does not
    clear a freed terminal's memory, so the next terminal started out with its cells (another run's lines showed
    through, reset or not), and memory of a terminal with many styles was never reused (the page grew until the tab
    crashed). Each terminal now runs in a WebAssembly instance of its own, released with it
    (`web/src/features/terminal/ghostty.ts`, `wasm.test.ts`, `e2e/terminal-switch.spec.ts`; since ADR-0076 the instances
    share one compiled module, never memory). The view follows the cursor's row as output arrives (until the viewer scrolls away), and the wheel scrolls
    the box before it reaches ghostty-web's scrollback.
  - **Connections.** One change-feed stream serves all tabs of a browser: the tab holding the Web Lock
    `spaceman-watch` opens it and relays it over a BroadcastChannel; another tab takes over when it closes. Without
    Web Locks (not a secure context: plain HTTP to another host) each tab keeps its own stream. A tab hidden for 5 s
    releases its live terminal and resumes from the last record it drew when shown again.
- **Consequences:**
  - Control and workers get notices after every turn, as SM-COMM-003 intended. The fake runner always behaved this
    way, which is why the tests did not catch it; `TestRealSendIdleOrDone` now runs against real herdr-core.
  - `make e2e` reopens a full-screen run terminal (the stub harness's `/fullscreen` prints the start-up with neutral
    text); without the reset the journey hung (with an instance per terminal, since 2026-11-09, it needs none).
  - Existing runs keep 200×120 until relaunched; an agent restart applies the new size to later launches.
  - ghostty-web's `onRender` is declared but never fired in 0.4.0; the view follows `onCursorMove` and resizes.

### ADR-0053 — Codex ChatGPT logins as one live file per account on the node, and Codex skills (security-relevant change)
- **Status:** Accepted, 2026-11-03 (closes SM-ACCT-002 and SM-MCP-004; migration 0036, no node protocol change).
- **Context:** Codex runs used only an OpenAI API key (K-9), and got no skills because Codex's skill loading was
  unverified. A spike against codex-cli 0.166.0, with an isolated `CODEX_HOME` and no credential, settled both
  (docs/contracts/harnesses.md): skills in `$CODEX_HOME/skills/<name>/SKILL.md` reach the model's prompt input; logins
  are stored in `$CODEX_HOME/auth.json` by default; a symlinked `auth.json` is rewritten through the link; and a
  ChatGPT login's refresh token works only once ("your refresh token was already used").
- **Decision:**
  - **Skills.** The Codex adapter materializes skills into `$CODEX_HOME/skills`, like Claude Code's, and advertises
    `skills.files`. Codex's own `.system` skills are left alone (they carry no SpaceMan marker).
  - **ChatGPT login kind.** `codex_chatgpt_login` holds the `auth.json` `codex login` writes: a JSON object with
    `auth_mode: chatgpt` and a non-empty `tokens` object, at most 64 KiB, stored compacted and sealed like every
    secret (migration 0036 rebuilds `accounts` to allow the kind). It reaches a launch under the payload key
    `CODEX_AUTH_JSON`, never as an environment variable and never in the launcher's secret file.
  - **One live copy per account and node.** The node keeps the login in `<data>/logins/<sha256(account)[:32]>/auth.json`
    (0600, folder 0700) with `auth.lock` beside it, and links every instance's `$CODEX_HOME/auth.json` and `auth.lock`
    there, so refreshes by any run are what the next run reads, and concurrent refreshes share one lock. The seed from
    central replaces the live copy only when it differs from the seed the copy started from (`seed.sha256`): a
    rotation applies, a refresh is never undone. An instance launched with an API key loses links left by a login; a
    regular `auth.json` of its own is kept.
- **Consequences:**
  - **Security-relevant:** unlike other credentials, a ChatGPT login stays on the node's disk between runs (the agent's
    user and root can read it), and it is not removed when the account is deleted in SpaceMan.
  - One ChatGPT login should be used on one node: two nodes refresh separate copies, and the first refresh breaks the
    other (single-use refresh tokens). This is documented, not enforced.
  - A real ChatGPT login and a real Codex turn remain unverified (no account or credential); the layout is verified
    with an API-key file (`TestRealCodexReadsNodeLayout`, codex-cli 0.166.0).

### ADR-0054 — An OpenAI API key reaches Codex as a stored login in its CODEX_HOME (security-relevant change)
- **Status:** Accepted, 2026-11-04 (found by a dry run of the real Codex suite through SpaceMan with codex-cli 0.166.0;
  no migration, no node protocol change).
- **Context:** SpaceMan handed an `openai_api_key` account to Codex as `OPENAI_API_KEY` through the launcher (ADR-0009),
  as for Claude Code. The interactive Codex 0.166.0 ignores that variable, and `CODEX_API_KEY` too, even with
  `forced_login_method="api"`: it stops at its first-run screen ("Choose how you want to use Codex") and reports no
  status, so such a run never starts working. With `$CODEX_HOME/auth.json` in API-key mode (what
  `codex login --with-api-key` writes) it starts at once, sends the prompt and reports its status through OSC 7501.
  Only fakes had run Codex before, so nothing had shown this.
- **Decision:** For an API key, the Codex adapter also returns a credential file:
  `$CODEX_HOME/auth.json` = `{"auth_mode":"apikey","OPENAI_API_KEY":…}`. The node writes it with mode 0600 through a
  temporary file and a rename, after removing links left by a ChatGPT login (ADR-0053), so it replaces a link and never
  writes through one. It is rewritten at every launch, so a rotation applies at once. The key still also goes to the
  launcher as before.
- **Consequences:**
  - **Security-relevant:** an OpenAI API key bound to a space stays on the node's disk between runs, in each instance's
    `CODEX_HOME` (0600, readable by the agent's user and root), and is not removed when the account is deleted.
    ADR-0009's "secrets only through the launcher's file" no longer holds for Codex API keys; Claude Code credentials
    are unchanged.
  - Codex's OSC 7501 status is now verified live (`status {app: codex, state: working}` in herdr-core), so terminal
    notices work for Codex runs.
  - The real-run suite (`make test-real-codex`) needs only a key or a ChatGPT login to verify a full turn.

### ADR-0055 — Release images are published to Docker Hub
- **Status:** Accepted, 2026-11-04 (operator request; amends the publishing part of ADR-0034, which pushed no image).
- **Context:** The release workflow built and smoke-tested both images but published none, so evaluators had to build
  them. The repository now has a `DOCKERHUB_TOKEN` secret, as the sibling projects do (Porch publishes
  `docker.io/aurimasniekis/porch` the same way).
- **Decision:** For a `v*` tag, the release workflow pushes `docker.io/aurimasniekis/spaceman` and
  `docker.io/aurimasniekis/spaceman-agent` for linux/amd64 and linux/arm64, built from the same Dockerfiles and build
  arguments as the smoke-tested images, tagged with the version (and `latest` for a final release only), with SBOM and
  `mode=max` provenance, and a GitHub build provenance attestation of each digest. Without the secret the release goes
  ahead without images and says so. The draft release notes list the pushed digests.
- **Consequences:** Images appear on Docker Hub when the tag is pushed, before the draft GitHub release is published
  by hand. What the images contain is unchanged (ADR-0034): no herdr-core and no harness, and the agent image is not
  agent-ready by itself. Images are not scanned in the release job; CI's security job runs govulncheck on the code.

### ADR-0056 — Control starts for waiting work and stops when idle
- **Status:** Accepted, 2026-11-04 (operator decision: on by default; stop after an idle timeout).
- **Context:** Control only woke if a control run was already live. An operator had to launch control by hand, and an
  idle control kept its harness session running for as long as nobody stopped it. Events still became durable
  notifications to control (SM-CTRL-002), but they waited until someone started it.
- **Decision:**
  - **Auto-start.** The notifier's sweep lists the active spaces where something waits for control that no control has
    seen and no control run is authoritative: a stored message to control, or a pending human response that wakes it.
    The sweep runs on every new message and once a minute. For each such space the supervisor launches control as the
    system actor `control-autostart`, unless:
    - the space turned auto-start off;
    - its node holds no valid lease;
    - it already started control six times in the last hour (it then raises a human action).

    The launch resumes the newest control run: role, harness, instance, model, settings, account and workspace
    *(amended by ADR-0125: the model and settings are the role's and profile's current ones, except what a launch chose
    over them)*. It
    resumes that run's session only when the run finished a turn, because a session with no turn was never saved. A
    space that never had a control run gets its control role: the space role named `control` when its template is of
    kind control, otherwise the first such role by name. A refused launch (account, budget, relocation, validation)
    raises a high-priority human action, "Control could not start", deduplicated per hour. The unique index on one
    authoritative control run per space settles a race between two starts.
  - **Idle stop.** When a control run reports idle or done, the supervisor arms a timer. When the timer fires, it stops
    the run (interrupt, then kill after the grace) as `control-idle`, but only if the run is still idle at the same
    turn. If an operator holds a takeover, or a stored message or unwoken human response waits for the run, the timer
    starts over instead. The stop sets desired=stopped, so recovery does not restart the run; the next waiting work
    auto-starts it. Timers live in memory. Serve re-arms them for idle control runs at start, each with its full idle
    time.
  - **Settings.** Both are space limits in the one limits model (ADR-0036): `control_autostart`, a new unit `switch`
    (0 off, 1 on, default on), and `control_idle_stop_minutes` (0: never, default 30, at most 10,080). This gives them
    installation defaults, per-space overrides, audit, the API, the Limits page and Terraform without a new resource.
    The in-process test environment defaults both to off so run counts stay predictable. `TestControlAutostart` turns
    them on.
  - Control recovery after a crash (bounded restarts) now also resumes a session only when it finished a turn.
- **Consequences:**
  - Control costs harness time only while there is work. Each start after an idle stop is a new run, with a new
    recording and a new run token.
  - An item a control saw (noticed or fetched) but left unacknowledged does not start control on its own. The next
    control is told about it when it first becomes idle.
  - An idle stop interrupts a program that is waiting at its prompt. Work in the middle of a turn is never stopped.
  - Not security-relevant: the launch goes through the same resolution, admission (limits and budgets) and audit as
    any launch, as a system actor.
- **Note (2026-11-07, human responses):** a response whose requester's run has ended went to control only while a
  control run was wanted (ADR-0032), so with no control running it became undeliverable: auto-start never saw it, and
  a control started later was not told about it. With auto-start on, the routing now also sends it to control when the
  space can start one (it had a control run or has a space role of kind control), as a pending, waking notification.
  The sweep then starts control for it, and that control, or one an operator launches later, gets one notice per
  unacknowledged response. With auto-start off, or with no control to start, it stays undeliverable as before.

### ADR-0057 — Repository SSH keys held by SpaceMan (security-relevant)
- **Status:** Accepted, 2026-11-05 (operator decision; amends ADR-0044, which offered no SpaceMan-held Git credentials).
- **Context:** On the first deployment, clones of private repositories failed: the node agent's user had no SSH key,
  so git failed with "Host key verification failed". Giving that user a key would expose it to every agent, because
  agents run as the same Unix user as the node agent (SM-INV-007). The operator wants SpaceMan to clone private
  repositories without agents being able to take the credential. Options considered:
  - a HallPass route for the node: its key would still sit in the node user's home;
  - a GitHub App minting short-lived tokens: GitHub only, and it needs an App per installation;
  - SSH deploy keys held by SpaceMan: chosen. They work with any Git host, and the key never lands on the node.
- **Decision:**
  - **Key and storage.** A repository may have one SpaceMan SSH key (Ed25519), generated by central on request
    (`POST /spaces/{id}/repositories/{id}/ssh-key`; again to rotate; `DELETE` to remove; `space_config:write`, audited
    with the fingerprint). The private key is sealed with the keyring's credential purpose, with the repository ID as
    associated data. The API, the change feed, audit, exports and logs carry only the public key and its SHA256
    fingerprint.
  - **Delivery.** The key reaches the node only on the wire message of a `space.repos.sync` or a launch that names the
    repository. The hub attaches it at dispatch time, as it does run secrets, and only on sessions that negotiated
    protocol minor 7. Stored command payloads never contain it.
  - **Use on the node.** The node never writes the key to disk, the environment or its journal. For each clone,
    fetch or `ls-remote` it loads the key into an in-memory `ssh-agent` keyring and serves it on a socket in a fresh 0700
    folder that is removed afterwards; open connections are cut. Git runs with this ssh command:
    `GIT_SSH_COMMAND=ssh -F /dev/null -o IdentityAgent=<socket> -o UserKnownHostsFile=<pins> -o GlobalKnownHostsFile=/dev/null -o StrictHostKeyChecking=yes -o BatchMode=yes`.
    So no node SSH configuration applies, and only pinned host keys are accepted.
  - **Host-key pins.** The built-in pins are GitHub's published keys (from api.github.com/meta, with their fingerprints
    checked). Other hosts need the repository's `known_hosts` (validated: at most 32 entries, 16 KiB).
  - **URLs.** A key applies only to SSH URLs: generating one for an https repository is refused, as is changing the
    URL of a keyed repository to a non-SSH one. Repositories without a key keep the node's own Git authentication
    (ADR-0044, unchanged).
- **Consequences:**
  - Agents never receive the key. While an operation runs, an agent on the same Unix user could connect to the
    socket and have it sign: it cannot read the key, and with a read-only deploy key it gains read access to a
    repository it already has checked out. Full isolation needs agents under another Unix user (not done).
  - The key is long-lived until rotated, and its strength rests on central's keyring and KEK (backups contain it
    sealed).
  - Agents' own git commands (pushes, fetches in their worktrees) still use the node's own authentication.
  - Relocation does not pre-clone keyed repositories on the destination; the first sync after the move does.
  - Agents older than minor 7 ignore keys, and the repository shows a note.
  - Terraform manages `known_hosts` and generates or rotates the key, exposing the public key for a host's
    deploy-key resource.

### ADR-0058 — Shared Git SSH keys (security-relevant)
- **Status:** Accepted, 2026-11-06 (operator request; extends ADR-0057).
- **Context:** A repository's own key (ADR-0057) is a GitHub deploy key, and GitHub allows a deploy key on one
  repository only. An operator with many repositories wants one key, added once to a Git account, that all their spaces
  can clone with.
- **Decision:**
  - **Keys.** Administrators (`account:write`, like harness accounts) generate shared Git SSH keys: Ed25519, with a
    unique name and a description. The private half is sealed with the keyring's credential purpose, with the key ID as
    associated data. The API, CLI and UI show only the public half and its fingerprint. A key can be renamed, rotated
    (the old pair stops working at once) and deleted. Deletion is refused while a repository uses the key.
  - **Scoping.** Each key lists the spaces that may use it, or `all_spaces`. A space's operators see only the keys their
    space may use (`GET /spaces/{id}/git-ssh-keys`). A space can't be taken off a key's list while one of its
    repositories uses the key.
  - **Repositories.** A repository chooses a shared key with `git_key_id`, an SSH URL only. It has its own key or a
    shared key, never both.
  - **Delivery.** The repository service's `Key` resolves the repository's own key, else its shared key while the space
    may still use it. The key then travels exactly as in ADR-0057: on the wire message of a clone or fetch only, served
    from an in-memory agent with pinned host keys. If a space is no longer allowed to use the key, the repository shows a
    note, and the node falls back to its own Git authentication.
- **Consequences:**
  - One key on a person's account can push to every repository that person can reach. The UI and docs recommend a
    read-only machine user.
  - The exposure while a fetch runs is the same as in ADR-0057: an agent on the node's Unix user could ask the agent
    socket to sign, but can never read the key. A shared key reaches more repositories, though, so the same signing
    window could read any repository its account can.
  - Relocation leaves repositories that use a shared key to the first sync after the move, as it does for repositories
    with their own key.
  - Terraform manages keys as `spaceman_git_ssh_key`, with `public_key` exposed for the account's SSH key resource, and
    repositories reference them with `git_key_id`.

### ADR-0059 — Claude Code settings on harness profiles (security-relevant)
- **Status:** Accepted, 2026-11-06 (operator request: full control of a run's settings.json).
- **Context:** SpaceMan writes only `.claude.json` into a run's `CLAUDE_CONFIG_DIR`, so runs get Claude Code's built-in
  settings. As a result, operators couldn't tell auto mode what to trust, give permission rules, or add hooks. An
  operator whose agents reach Git through a gateway host had auto mode refuse ordinary work (pointing a remote at the
  gateway). Node-wide managed settings would change every Claude Code session on the machine, not only SpaceMan's runs.
- **Decision:**
  - **Model.** A claude-code harness profile has `claude_settings`: a JSON object of settings.json keys, any keys
    (`permissions`, `autoMode`, `env`, `hooks`, `statusLine`, `model`, …). A codex profile can't have them. Saved
    objects are at most 256 KiB. Only the keys SpaceMan edits are checked for shape:
    - `permissions.allow`, `ask`, `deny` and `additionalDirectories` must be string lists;
    - `permissions.defaultMode` must be a known mode;
    - `autoMode.environment`, `allow` and `soft_deny` must be string lists;
    - `env` values must be strings.

    Central checks them on save and the node again before writing.
  - **Ceiling.** `permissions.defaultMode` above central's `harness.max_permission_mode` is lowered to it when a run is
    resolved, like the `permission_mode` setting, and the effective configuration says the policy decided. The stored
    profile keeps what was written.
  - **Resolution.** The settings come from the role's profile only; templates, space roles and launches don't layer them.
    They are recorded in the run manifest after policy, shown in a role's preview, and apply to later launches.
  - **Delivery.** The launch payload carries them (`claude_settings`, protocol minor 8). At every launch the node sets
    each of the profile's top-level keys in the run's `$CLAUDE_CONFIG_DIR/settings.json`. It removes keys it set at an
    earlier launch that the profile no longer has (recorded in `settings.json.spaceman-keys`), and keeps keys Claude Code
    wrote there itself.
  - **Old nodes.** Central fails a run with settings as `node_too_old` instead of dispatching it to a node below
    minor 8, which would ignore them and drop what they add, deny rules included.
  - **UI.** The profile form edits permissions (default mode, allow, ask, deny, additional directories), auto mode
    rules (with a switch for Claude Code's defaults instead of a typed `"$defaults"`) and environment variables, and
    every other key as JSON.
- **Consequences:**
  - Whoever can edit harness profiles (`prompt:write`) controls the profile's runs' Claude Code settings, hooks
    included. Hooks and status lines run commands on the node as the agent's user, as runs themselves already can.
    Profile changes are audited (`profile.created` and `profile.updated` record the changed top-level settings keys
    and a sha256 of the new settings, never their values), and the settings are in every run's manifest.
  - **Accepted risk (operator decision, 2026-11-07):** settings may set `env` (including endpoint and credential
    variables such as `ANTHROPIC_BASE_URL`), credential helpers (`apiKeyHelper` and the like) and hooks, and only
    `permissions.defaultMode` is held to the permission mode ceiling. Profile editors (admins) are trusted with run
    credentials and node command execution (THREAT_MODEL T-32).
  - Settings are stored in clear and recorded in manifests, so they must not hold secrets; accounts carry credentials.
  - A key a run writes into its own settings.json carries over to the next launch unless the profile sets or once set
    that key. The node records the keys it owns before writing settings.json, so an interrupted write never leaves a key
    it set behind. A corrupt record can't say which keys those are: the node then moves settings.json and the record
    aside (`.corrupt-<unix nanoseconds>`), logs a warning naming both, and starts from fresh settings, so no stale key
    survives and the instance recovers without a fix on the node (Claude Code's own keys in that file are set aside
    too).
  - Terraform manages them as `claude_settings` on `spaceman_harness_profile`, a JSON string (`jsonencode`). An API
    update that leaves `claude_settings` out keeps the stored settings, so older clients don't wipe them.
  - **Note (2026-11-07, ADR-0064):** SpaceMan adds one key of its own, `"tui": "default"` (Claude Code's classic
    renderer), when the profile's settings have no `tui`. The full-screen renderer, Claude Code's default for a fresh
    configuration, keeps earlier output out of the terminal, so watchers couldn't scroll back without a takeover. A
    profile's `tui` always wins, and the profile's other keys are written unchanged.

### ADR-0060 — Harbor Pilot gateway: one central connection, spaces opt in per harness, per-run child tokens (security-relevant change)
- **Status:** **Accepted**, 2026-11-08 (HP-T8), with the operator's answers to Q1–Q7 of 2026-11-06 and their later
  decisions (listed at the end; the points they settle are marked **(Qn)**). Proposed 2026-11-06. Accepted with:
  - **Project choice: option b** (2026-11-07). Setting or changing a space's `project_id` needs `account:write`, like
    binding an account to a space (decision 2, "Open points").
  - **Minimum Harbor Pilot version 0.1.3** (decision 8), checked by the mint probe. **0.1.4 recommended** (2026-11-08,
    below).
  - **Q3 as built:** a per-space `on_budget_status_unavailable`, `proceed` by default or `refuse`. Since HP-T8 it also
    covers SpaceMan's own failures while reading status (a token that can't be opened, a database error), with a fixed
    reason.
  - **Q4 stays open.** Where unscoped Harbor Pilot events go (quota, `access.request.blocked`, binding, workspace,
    account and global budgets) is **not decided** and is not decided by this acceptance. The interim default is
    control's proposal, not an operator answer: no automatic routing, delivery only to spaces that subscribe
    (DECISIONS K-12).
  - **Q7 is not met yet:** all real evidence is `serve --demo` 0.1.3 with synthetic upstreams; a real model provider
    behind a real gateway is **not verified** (evidence map: RELEASE_READINESS §13).
  - **Implemented:** HP-T2, the connection and space settings (decision 1; decision 2 for the stored tokens; decision 3's
  central-side rules) and the version probe of decision 8. HP-T3: central's side of decisions 4 and 5 (routing without
  fallback, mint-or-reuse at dispatch, revocation on every end path; see "Implementation notes (HP-T3)" below). HP-T4:
  decision 6, delivery to the harness on the node (protocol minor 9; see "Implementation notes (HP-T4)" below). HP-T5:
  the budget pre-check, the Limits card and per-run usage (decisions 4 and 7; see "Implementation notes (HP-T5)"
  below). HP-T6: event templates (§7). HP-T7: Terraform resources and the combined example, in terraform-provider-spaceman.
  HP-T8: verification, the threat model (T-03, T-05, T-34 to T-37, T-39), LIMITATIONS and release notes. Contract:
  `docs/contracts/harbor-pilot.md` (v0.1.3); live spike: `docs/contracts/harnesses.md` (Harbor Pilot gateway spike, and
  the 0.1.3 re-run).
  - **Updated 2026-11-07 for Harbor Pilot 0.1.2/0.1.3**, which answered SpaceMan's upstream requests (Q5): per-run usage
    by trusted ref, budget refusals as `access.request.blocked`, `system`-role messages (K-13 resolved), the minting
    credential as `created_by`, and an optional budget check on mint. **The minimum Harbor Pilot version is 0.1.3**
    (decision 8).
  - **Updated 2026-11-08 for Harbor Pilot 0.1.4**, which answered SpaceMan's two later requests (PLAN §4 D-20's
    candidates, filed through a cross-space request): a version endpoint (`GET /api/v1/system`) and budget status
    filtered by project (`?project_id=…&binding_id=…`). Both are **closed**. SpaceMan reads the version with the
    service-principal token and, when it answers, reads only the covering budgets; a 404 means older than 0.1.4 and
    keeps the 0.1.3 path (every budget, workspace looked up). The minimum stays 0.1.3 (decision 8 is unchanged, its
    probe still checks it); 0.1.4 is recommended. 0.1.4's one-time budgets (`period_end: null`, states `scheduled` and
    `expired`) and `remaining_e10` are handled; only `exceeded` with `block` refuses, so no new state can refuse a
    launch (decision 4 unchanged). Not a security-relevant change: no requirement, guarantee or default is relaxed.
- **Context:**
  - **What operators want.** Run model traffic should go through Harbor Pilot (HP), a self-hosted LLM gateway. HP gives
    failover, hard per-project spend limits and usage for every harness.
  - **How HP issues tokens.** It mints short-lived child tokens from a parent token that holds `tokens:mint`. Each child
    carries trusted `bound_refs`, which HP records on every request.
  - **SpaceMan today.** Accounts are per-harness secrets that reach the run unchanged (`accounts.SecretEnv`).
  - **The spike showed both harnesses work with only a secret env.**
    - Claude Code 2.1.317 runs with `ANTHROPIC_BASE_URL` + `ANTHROPIC_AUTH_TOKEN` and the ADR-0021 seed.
    - Interactive codex-cli 0.166.0 runs with a custom `model_provider` whose `env_key` is `HARBOR_PILOT_TOKEN`,
      without a login screen or `auth.json`.
    - HP's request detail shows `trusted_refs.spaceman.run` for both.
- **Decision:**
  1. **A central integration, not an account kind.**
     - **One connection per central.** It is a singleton `harbor_pilot_connection` row and holds:
       - the base URL;
       - the **parent token** (`hpk_`, scopes `gateway:invoke`, `gateway:models`, `tokens:mint`);
       - an optional **service-principal token** (`hpa_`, `usage.read` + `config.read` for budget status and per-run
         usage, plus `activity.read` for request activity and Harbor Pilot's events API).
     - **Each space opts in** through `space_harbor_pilot`, which has these fields:
       - `enabled`;
       - `project_id` (required when enabled);
       - `harnesses`: the list of harnesses routed through HP **(Q6)**. It is open to any harness HP can serve, not
         only Claude Code and Codex. A harness not in the list keeps its direct accounts;
       - `ttl_seconds`: default 86400 (24 h), min 900 (15 min), max 604800 (7 days) **(Q2)**;
       - `on_budget_status_unavailable`: `proceed` (default) or `refuse` **(Q3)**;
       - `allowed_model_aliases`: optional.
     - **Why not an account kind:**
       - an account's secret is, by construction, the value delivered to the run, so one bug would hand `tokens:mint`
         to an agent;
       - a kind carries one harness;
       - project, TTL and aliases are per-space settings, not credentials;
       - the service principal is not a harness credential.
     - **Precedent.** The pattern follows ADR-0058 shared keys and the MCP gateway servers.
  2. **Sealing.**
     - **Stored tokens.** Both tokens are sealed with `keyring.PurposeCredential`, with associated data
       `harborpilot:parent:<conn id>` and `harborpilot:sp:<conn id>`.
     - **Write-only everywhere:** API, CLI, UI, Terraform, audit, change feed and exports. The API shows only `has_*`,
       the version counters, and the binding id found during validation.
     - **Never sent to a node.** Only central's HP client opens these tokens.
     - **Run child tokens.** They are sealed the same way (`harborpilot:run:<run id>`) in `run_gateway_credentials`, so
       an at-least-once dispatch resend reuses the token instead of minting again.
     - **Permissions** go through Casbin:
       - the connection needs `account:write`, and its writes (replace, delete) a step-up (recent sign-in and second
         factor), as event connections do;
       - space settings need `space_config:write`, except the **project**: setting or changing a space's `project_id`
         needs `account:write` (a global administrator or the root token), because the project decides who pays, as
         binding an account to a space does (`set-space-accounts`). The operator decided this on 2026-11-07 (option b
         of the HP-T2 review). An empty `project_id` on an update keeps the stored project, so a space's operators can
         still enable, disable or tune their space; the audit entry records `project_changed`;
       - status needs space read.
     - **Stored tokens go only to the address they were entered for.** A connection write that changes `base_url` or
       `run_base_url` (scheme, host, port or path), or newly allows insecure HTTP, must carry `parent_token` again, and
       `service_token` (or `remove_service_token`) when one is stored; otherwise it is refused with 422 before any
       outbound call. Without this rule, whoever could write the connection (or a stolen administrator session) could
       point it at their own host and receive the write-only tokens in the validation call (HP-T2 review, finding 1).
  3. **Transport.**
     - **Central's own client** (validation, mint, revoke, budget status): https is required unless the host is
       loopback or `allow_insecure_http` is set (as in ADR-0035).
     - **The run-facing base URL is checked from the node's side.** The base URL also goes to nodes
       (`ANTHROPIC_BASE_URL`, the Codex `base_url`), and every run request carries its child token. A loopback host on
       central means the node's own loopback on another machine, so the loopback exemption doesn't carry over:
       - the URL delivered to runs must be https, with no loopback exemption, unless `allow_insecure_http` is set;
       - the node checks the URL in the launch payload against the same rule before it writes the secrets file, and
         refuses the launch otherwise. So a central that skipped the check can't make a node send a token over plain
         HTTP;
       - if central reaches HP on another address than runs do (a loopback HP next to central, say), a separate
         run-facing URL is configured: the connection's optional `run_base_url` (HP-T2). Without it, runs use
         `base_url`, which then has to pass the run-facing rule itself (a loopback `http` `base_url` is refused unless
         `run_base_url` or `allow_insecure_http` is set).
     - **`allow_insecure_http` exposes child tokens.** With it, every run's token crosses the network path in clear for
       its whole TTL, as does the parent token on central's calls. It is for tests and a trusted local network only,
       and the connection's status says it is set.
     - Redirects are never followed, and no proxy is used (one from the environment would see every token).
     - **SSRF stance.** `base_url` is chosen by an administrator (`account:write`). Central's client refuses to dial
       link-local (cloud metadata), unspecified and multicast addresses, checked on the resolved address. Private and
       loopback addresses stay allowed on purpose: a Harbor Pilot gateway usually runs on an internal network. What
       comes back from a wrong target is bounded (status, error type and a 300-character sanitised message), and the
       tokens are only ever sent to the address they were entered for (decision 2). THREAT_MODEL T-34 (T-33 is taken by an open branch).
     - Errors keep HP's status, error type and its `error.message`, cut to a fixed bound and treated as untrusted text
       (T-03), so failure reasons stay readable (SM-GW-003). Raw response bodies are never kept.
     - Tokens are never logged.
  4. **The gateway replaces accounts for an opted-in harness.**
     - `LaunchRun` skips account resolution.
     - A launch that names an account is refused (`precondition`).
     - The resolved manifest records `{gateway: "harbor-pilot", project_id}`.
     - If HP is unavailable (no connection, or a mint that fails), the launch or dispatch is refused. **There is never a
       fallback to a direct account**, silent or audited **(Q1)**. A harness configured for HP goes only through HP.
     - A launch is refused early when a blocking HP budget covering the space is `exceeded`. HP stays authoritative and
       enforces with 429 mid-run.
     - **The pre-launch budget check is HP's own: the dispatch mint sends `check_budget: true`** (HP 0.1.3, its
       D-043). HP then refuses a run whose binding, project, workspace or global blocking budget is used up with 429
       `budget_exceeded` and the `budget_id`, and the run fails with that reason before its harness starts. This uses
       HP's own figures and scope rules instead of SpaceMan recomputing which budgets cover the space. The budget
       status that `LaunchRun` reads still gives the earlier refusal and the Limits page (HP-T5). Two limits stay: HP
       doesn't check account budgets at mint, and a budget with spend under its limit passes even when the first
       request is then refused for its own estimate. A mint that fails with 502 (`could not check budgets`) is a mint
       failure, not a budget refusal.
     - When budget status can't be fetched, the space's `on_budget_status_unavailable` decides: `proceed` (the default;
       the gateway still enforces) or `refuse` **(Q3)**.
  5. **A per-run child token, minted at dispatch** (not in `LaunchRun`; see Alternatives):
     - scopes `[gateway:invoke, gateway:models]`;
     - the space's TTL;
     - `bound_refs = {spaceman.space, spaceman.run, spaceman.instance, session, project_id}`, plus `spaceman.task` when
       the run has one.
     - **Bindings shared by many spaces must not pin `spaceman.space`.** HP refuses a bound value that differs from a
       binding's pinned one.
     - **Revocation.** The token is revoked on every end path (exit, failure, stop, relocation, purge, lease loss,
       connection change) through a durable queue written in the end path's own transaction. The TTL is only a backstop.
  6. **Delivery only through the launcher secrets file (ADR-0009).**
     - **Claude Code** gets `ANTHROPIC_BASE_URL` + `ANTHROPIC_AUTH_TOKEN`, and no other Anthropic or Claude credential.
     - **Codex** gets the five `-c model_provider…` overrides with `env_key = "HARBOR_PILOT_TOKEN"`, and that variable.
       No `auth.json` is written, and the node removes any ADR-0054 API-key `auth.json` or ChatGPT-login link from that
       instance's `CODEX_HOME`.
     - **Node protocol.** This needs node protocol minor 9. Gateway launches to older agents are refused with a clear
       reason.
     - **Model choice.** The run's model must be one the HP plan routes. How the default is chosen per space is settled
       in the implementation, through `allowed_model_aliases` or a default model. Since HP 0.1.2, Claude Code's default
       model works: its `system`-role messages are accepted (K-13, resolved by the 0.1.3 re-run). HP forwards them
       unchanged to models not on its no-support list, so a model without support gets the provider's own 400.
  7. **Events and usage.**
     - **Events.** HP events become shipped event templates. Their text is untrusted (T-03).
       - Only project-scoped budget events map to one space.
       - **Unscoped events stay open (Q4).** These are quota, `access.request.blocked`, and binding/workspace/global
         budget events. **Interim default (control's proposal, not the operator's choice): no automatic routing.**
         They reach only the spaces that explicitly subscribe with the template.
       - **Budget refusals arrive as `access.request.blocked`** (HP 0.1.2, its D-040): one event per refused request,
         with `reason` naming the budget, alongside the once-per-period `budget.threshold.exceeded`. The HP-T6
         templates include it. It carries only `request_id` and `binding_id`, so it is an unscoped event under Q4. A
         space-level mapping through the request's `trusted_refs.spaceman.space` would need an HP API read per event
         and is not decided. Its volume (one per refused request) also argues for dedup or a digest.
       - **Shipped (HP-T6, 2026-11-07):** `harbor-pilot-budget` (`budget.threshold.*`; optional `project_id`,
         `budget_id`, `exceeded_only`, `blocking_only`), `harbor-pilot-quota` (`quota.window.*`; optional `account_id`,
         `monitor_id`, `exhausted_only`) and `harbor-pilot-access-blocked` (`access.request.blocked`; optional
         `binding_id`, `budget_only`, which matches the 0.1.3 reason prefix `budget `). Filters use ADR-0061's
         `if_set`. Correlation: a budget and its period (warning and exhaustion group), a quota monitor (exhaustion
         and recovery group), a binding (a burst of refusals groups); redeliveries carry the same event id and are
         duplicates. Titles and correlation keys use only values Harbor Pilot constrains, and each template's input
         schema enforces those formats, so an event with other text there is quarantined rather than rendered. No
         digest yet; the interim Q4 default stands.
     - **Usage: per-run usage is in scope (HP-T5).** HP 0.1.2 filters usage by trusted ref (its D-041).
       - **Run-end reconcile.** After a gateway run ends, central reads
         `GET /api/v1/usage/summary?ref=spaceman.run:<run id>&binding_id=<binding>` with the service-principal token,
         and records the run's usage with source **`harbor-pilot`**: tokens, attempts and HP's cost categories, labelled
         as gateway-observed figures. `binding_id` is always passed, because ref values are chosen by the minting
         client and only the binding makes them SpaceMan's.
       - **What it fills.** It gives Codex runs usage, which today is `unavailable`. It never overwrites usage a harness
         reported itself (Claude's transcript usage); how both are shown for a Claude run is settled in HP-T5.
       - **Timing.** HP writes ledger rows as requests finish, so the reconcile runs after the token is revoked (no new
         requests) and may be retried later; a figure read before the run's last request settled is not final.
       - **Reading fails or the connection has no service-principal token:** the run keeps its current usage, never a
         zero.
       - The Limits page also shows project-level HP usage, labelled with its source.
  8. **Minimum Harbor Pilot version: 0.1.3.** SpaceMan relies on 0.1.2's ref filters, budget-refusal events and
     `system`-role support, and on 0.1.3's `check_budget`. hptest and the contract pin v0.1.3, and the docs state the
     minimum. No HP API that reports its own version was found at v0.1.3, so connection validation detects an older
     gateway with a feature probe (HP-T2): the validation mint always sends `check_budget` (false). HP decodes the
     mint body refusing unknown fields, before it checks scopes (`internal/gateway/models.go:230-235` at v0.1.3), so a
     gateway before 0.1.3 answers 400 `invalid body: json: unknown field "check_budget"`, and the connection is
     refused as "older than Harbor Pilot 0.1.3". An older gateway is never used without `check_budget` or per-run
     usage. The probe can't tell a later gateway that dropped the field from an old one; HP's D-043 keeps it.
     **Since 0.1.4** HP reports its version (`GET /api/v1/system`, `config.read`); SpaceMan reads it for display and to
     choose the budget-status path, never to replace the probe (it needs a service-principal token, the probe doesn't).
- **Consequences (security-relevant):**
  - **Agents can read their own child token.** A leaked one is worth one binding's routing and budget for at most the
    TTL. It is labelled with the run and revoked at the run's end. A run that outlives its TTL loses model access,
    because HP can't refresh a token inside a running harness. The 24 h default and the per-space maximum of 7 days
    bound this **(Q2)**.
  - **HP clamps a child's TTL to its parent's expiry** (contract: Mint). A parent that expires sooner than a space's TTL
    silently gives that space's runs shorter tokens, and they lose model access earlier. Validation (HP-T2) learns
    the parent's expiry by minting its probe credential with HP's maximum TTL (7 days) and reading the clamped
    `expires_at`; the connection and the space settings then warn when the parent expires before an opted-in space's
    TTL. The probe's token is discarded at once and the credential revoked; if the revoke fails, the credential goes to
    the durable revocation queue.
  - **Revoking the parent in HP cuts every live run at once.** That gives an emergency stop, and is also a single point of
    failure.
  - **Hard spend limits come only from HP.** SpaceMan's own budgets stay soft (ADR-0036).
  - **An HP outage stops new runs** for the harnesses that opted in.
  - **The parent token is long-lived and high-value.** Its protection rests on central's keyring and KEK, as for accounts.
  - **Evidence ceiling (Q7).** Until a real upstream is available, evidence is "real `serve --demo` 0.1.3 with
    synthetic upstreams" (0.1.1 for the first spike). A live run against a real HP and provider is a placeholder in TRACEABILITY (SM-GW-010); the
    operator says one is coming soon.
- **Alternatives:**
  - **An account kind:** rejected (above).
  - **One parent token per space:** more secrets, no gain.
  - **Minting in `LaunchRun`, before its transaction:** rejected. Relocation may clear the session id inside the launch
    transaction, and a node that stays offline past the TTL would receive an expired token. Early refusal comes from a
    pre-check instead.
- **Open points:**
  - ~~**HP-T4: should the gateway env win over a profile's env in gateway-enabled spaces?**~~ **Settled in HP-T4
    (2026-11-08) by control's instruction that no other Anthropic or Claude credential may sit next to the gateway's:
    the second option, refused, done on the node** (see "Implementation notes (HP-T4)"). Kept as built at acceptance
    (2026-11-08).
    - ADR-0059 lets a claude-code profile's `claude_settings.env` set any variable, `ANTHROPIC_BASE_URL` included. The
      operator accepted this on 2026-11-07 (ADR-0059 accepted risk, THREAT_MODEL T-32).
    - In a space with HP enabled for Claude Code, a profile `env` could point a run's model traffic away from HP or
      replace its token. Those requests would escape HP's hard budgets and its per-run attribution, so this is a
      budget-bypass consideration, not only a configuration one.
    - The options for HP-T4 are:
      - the node lets the gateway's `ANTHROPIC_BASE_URL`/`ANTHROPIC_AUTH_TOKEN`/`HARBOR_PILOT_*` win;
      - central refuses such profiles for gateway harnesses;
      - or both stay as they are, documented as the operator's choice.
    - Whoever edits profiles can already run hooks on the node (ADR-0059), so the decision is about budget
      enforcement, not about a new privilege.
  - ~~**Who may choose a space's project?**~~ **Resolved: the operator's decision of 2026-11-07 (option b).**
    - HP-T2 first let `space_config:write` set the project, so a space's operators could point their space at any
      project the connection's binding allows, another space's project included, and charge that project's budget.
    - Now setting or changing `project_id` needs `account:write`, like binding an account to a space (decision 2). The
      check runs before the project probe (an unauthorised caller causes no call to Harbor Pilot) and again in the
      write transaction against the stored project.
    - **Residual risk (accepted, not changed):** a space's operators can still disable Harbor Pilot for their space,
      or delete its settings. Its runs then go back to the space's direct accounts and SpaceMan's soft budgets
      (ADR-0036), outside Harbor Pilot's hard limits. Q1 forbids a per-run fallback while the space is enabled, not
      this. If it matters, `enabled` going from true to false could need `account:write` too.
- **Implementation notes (HP-T3, 2026-11-07).** Choices made while implementing decisions 4 and 5; none weakens them.
  - **Hook shape.** `fleet.Options.Gateway` (`fleet.Gateway`, implemented by `harborpilot.Lifecycle`) has three parts:
    `PreLaunch` before the launch transaction (no connection; the budget part is a `BudgetChecker` that HP-T5 fills),
    `Route` inside it (instead of account resolution for a routed harness), and `Token` at dispatch. The gateway and
    project are stored in the run's launch spec (`launch.gateway`) and manifest, so a dispatch uses what the launch
    decided, and a space that later disables Harbor Pilot doesn't move its pending runs to an account.
  - **Allowed aliases.** With a non-empty list, a launch must name one of the models; a launch with no model (the
    harness default) is refused, since central can't tell what it would use.
  - **Session.** A fresh Claude Code gateway run gets its session ID from central (a UUID chosen after the relocation
    check), sent with `resume: false`; the run row learns it from the node's report as before, so a run that never
    started has none and isn't resumed. Codex and resumed runs bind their own session; a fresh Codex run binds the run ID.
  - **Token storage.** The sealed child token is dropped as soon as its revocation is queued (not when the revocation
    is done): nothing needs it after its run's end. A row without a token means the run's token is gone, and a later
    dispatch of that run fails as `gateway_unavailable` instead of minting again. A token minted for a run that was
    stopped meanwhile is queued for revocation at once.
  - **Revoker.** It runs on central's deadline timer (ADR-0036), woken by the commit that queued a revocation, at most
    10 revocations per round with 5 s per call. 204 settles as revoked. 404 and 401 settle as revoked only when the
    parent that asked is the one that minted the credential (a 401 then means the parent itself is revoked or expired,
    which ended its children; audited). From any other parent they prove nothing and settle as failed. 403 and other
    refusals settle as failed. Failed rows are audited (`harbor_pilot.revocation.failed`), logged, counted in the
    connection's `failed_revocations` and on its page, and in the `spaceman_gateway_revocations_failed` gauge. Network
    failures, 5xx and 429 are retried after 1 s, ×4 each time, at most 5 min, until the credential expires. No human
    action is raised yet.
  - **Which parent minted a credential (review F1, 2026-11-07).** `run_gateway_credentials` and `gateway_revocations`
    record `parent_fp`, the first 8 bytes of a domain-separated SHA-256 of the minting parent token, hex-encoded. The
    tokens are random, so this reveals nothing usable. NULL means unknown, and only a 204 counts for such a row. The
    columns are in migration 0040, which is not released yet, so no migration was added.
  - **Parent rotation.** Harbor Pilot answers 404 to a parent revoking another parent's child, so queueing these for
    later would record them as done while they stay valid. Replacing the parent therefore revokes with the old parent,
    at the stored address, everything it minted that may still be valid: live run tokens and pending revocations (for
    example ones queued while Harbor Pilot was unreachable). This happens before the new parent is saved. The outcomes
    are recorded, and the warning says those runs have no model access until restarted. One that can't be revoked is
    recorded as failed with the advice to revoke the old parent in Harbor Pilot (its cascade ends the children). The
    window where a run token is minted during the rotation is closed from both sides:
    - the connection write's transaction lists the old parent's credentials again and, if one is new, runs another
      revocation round (at most 3, then the write fails with "retry");
    - a mint whose store transaction finds the parent version changed revokes its own credential with the old parent
      (queueing it if that fails) and mints again with the new one.
    If the connection write fails after the revocations (a version conflict, another binding while spaces use Harbor
    Pilot), the old parent stays and those runs keep tokens that no longer work. That fails safe:
    `TestParentRotationWriteFailureFailsSafe`.
  - **Lease loss.** Runs a node left `unknown` keep their tokens while it may come back; once the space's lease has
    expired by the disconnect grace plus one minute (the node's interrupt grace), the node's lease guard has stopped
    them and the sweep queues their revocation. The runs stay `unknown`.
  - **Agents before HP-T4 are refused (review F2, 2026-11-07).** A node whose agent doesn't know
    `SPACEMAN_GATEWAY_TOKEN` drops it, and the harness then starts on whatever login the node user has. That is a
    fallback to a direct account, which Q1 forbids. A gateway launch to a node below `proto.MinorGatewayToken` (9)
    therefore fails as `agent_too_old`, before anything is minted: "gateway runs need protocol minor 9, which delivers
    the run's token to the harness; the node negotiated 8: upgrade its agent". HP-T4 raised `MaxMinor` to 9 and removed
    the test-only `GatewayMinMinor` seam that HP-T3 needed before any agent spoke minor 9.
  - **A mint holds up dispatch for at most 5 s (review F3).** A node's dispatch loop waits at most 5 s
    (`fleet.Options.GatewayMintWait`) for a new launch's token. A slower mint (Harbor Pilot retries take about 75 s at worst) goes
    on in the background, once per run and bounded to 2 min. The launch stays pending, the node's other commands
    (stops and kills included) are sent, and the finished mint kicks the loop, which then reuses the stored token.
    Only the pass that starts a mint waits for it; while it runs, later passes skip that launch at once, so many slow
    mints don't add up before a stop (HP-T3 review N1, fixed in HP-T4). Central's shutdown waits up to 5 s for
    background mints, then cancels the rest and waits for them before it closes the store. A cancelled mint that already
    reached Harbor Pilot still queues its credential for revocation (N3).
  - **Failed revocations decay (HP-T3 review N2, fixed in HP-T4).** `failed_revocations` and the gauge count only
    failed rows whose token hasn't expired yet. The deadline timer also wakes at the next such expiry, so the gauge
    drops back without other activity. The rows are kept for the record.
  - **Known gaps.** A crash between a successful mint and the transaction that stores the token leaves a child that
    SpaceMan doesn't track; it stays valid until its TTL. The deadline timer that runs the revoker and the lease-loss
    sweep runs only in `spaceman serve`; anything queued by another process is done at the next `serve` start. Both
    are in LIMITATIONS.
- **Implementation notes (HP-T4, 2026-11-08).** Decision 6 on the node; none weakens it.
  - **Wire shape (minor 9).** At dispatch, central adds `gateway: {kind: "harbor-pilot", base_url, allow_insecure_http}`
    to the launch next to `secrets[SPACEMAN_GATEWAY_TOKEN]`. `base_url` is the connection's `run_base_url`, or its
    `base_url`. The plan's `kind: anthropic | openai-responses` was not used: the harness, not the gateway, decides the
    API, so the kind names the gateway. The address is read at dispatch (`fleet.Gateway.Address`), after the token.
    Moving the gateway needs the parent token again, which revokes every run token (decision 2), so a launch never
    carries a token to an address it wasn't minted for. Both are dispatch-time only: the stored command has neither.
  - **The node checks before it writes the secrets file.** `proto.GatewayLaunch.Origin`: absolute https, no
    credentials, query or fragment; plain http only with `allow_insecure_http`, and no loopback exemption. A launch
    whose token and address don't travel together, or that carries any other secret or names an account, is refused
    (`build launch`). That would be a central bug, and the node doesn't guess.
  - **Claude Code.** `SecretEnv` is exactly `ANTHROPIC_BASE_URL` and `ANTHROPIC_AUTH_TOKEN`. The shim scrubs every
    inherited `ANTHROPIC_*`, and now also `HARBOR_PILOT_TOKEN` and `SPACEMAN_GATEWAY_TOKEN`. The ADR-0021 seed is kept.
    A stored login (`$CLAUDE_CONFIG_DIR/.credentials.json`, from a `/login` inside an earlier run) is removed before
    the launch. A profile whose `claude_settings` would add another credential or endpoint fails the launch with the
    key named. That covers `apiKeyHelper`, `proxyAuthHelper`, `awsCredentialExport`, `awsAuthRefresh`, `gcpAuthRefresh`
    and `forceLoginMethod` (from the 2.1.317 settings schema), and `env` entries `ANTHROPIC_*` and every
    `CLAUDE_CODE_*` but an allowlist of output and UI switches (2.1.317 has over 800, among them OAuth tokens, key file
    descriptors, host-managed auth, base URLs, proxies, client certificates and Bedrock/Vertex/Foundry switches; the
    HP-T4 review asked for the allowlist shape so new ones are refused), plus `HTTP(S)_PROXY`/`ALL_PROXY` in either
    case, `NODE_TLS_REJECT_UNAUTHORIZED`, `NODE_EXTRA_CA_CERTS`, `SSL_CERT_FILE`, `SSL_CERT_DIR` and `NODE_OPTIONS`.
    The check is on the node, so it holds whatever central sent.
  - **Codex.** The five `-c model_provider…` overrides from the HP-T1 spike, `base_url = <origin>/v1`, and
    `HARBOR_PILOT_TOKEN` in `SecretEnv`. No `auth.json` is written. Any `auth.json` in the instance's `CODEX_HOME` is
    removed, and the launch fails if it is still there. That covers an ADR-0054 API-key file, and a link to an ADR-0053
    login, whose `auth.lock` link goes too.
  - **Codex's shell snapshot is off for every Codex run** (`-c features.shell_snapshot=false`). The real HP-T4 run found
    that codex-cli 0.166.0 writes the run's environment, `HARBOR_PILOT_TOKEN` and `SPACEMAN_RUN_TOKEN` included, to
    `$CODEX_HOME/shell_snapshots/*.sh`, where it outlives the run (`docs/contracts/harnesses.md`, THREAT_MODEL T-36).
    Every Codex launch, gateway or not, also removes the `shell_snapshots` folder an earlier run left
    (`Launch.RemoveDirs`: a link is removed itself, `os.RemoveAll` never follows one inside, and the launch fails if it
    is still there): on earlier releases it could hold a direct account's API key, which a later gateway run of the
    same instance must not start next to (HP-T4 review F1). Operators rotate such keys (CHANGELOG).
  - **Codex `config.toml` and the provider (HP-T4 review).** With codex-cli 0.166.0 the `-c model_provider…` overrides
    win over a `config.toml` root `model_provider`, a `<name>.config.toml` profile (even under `--profile`) and a
    `[model_providers.harbor-pilot]` table there; a legacy `profile =` key makes Codex refuse to start. So no
    `-c profile=` is passed and nothing is refused (LIMITATIONS).
  - **Model choice.** Not changed. Codex's own default model may not be routed by the plan (the demo refuses it with
    403), so a gateway Codex run needs the role's model or the space's allowed aliases. This is in LIMITATIONS.
  - **Evidence.** Unit tests (`internal/harness`, `internal/proto`, `internal/agent`, `internal/fleet`), the fleet e2e
    test with the real node agent (`TestHarborPilotGatewayDeliveryOnNode`), and real Claude Code 2.1.317 and codex-cli
    0.166.0 runs through SpaceMan against `serve --demo` v0.1.3 (`TestRealHarborPilotGatewayRuns`, 2026-11-08).
- **Operator questions and answers (asked and answered 2026-11-06):**
  - **Q1, fallback to a direct account:** never.
  - **Q2, token TTL:** 24 h by default, set per space between 15 min and 7 days.
  - **Q3, budget status unavailable:** a per-space setting, defaulting to proceed.
  - **Q4, unscoped events:** **undecided (open)**; the operator was not sure. The interim default is control's proposal,
    not an operator answer: they are not routed automatically and go only to spaces that explicitly subscribe.
  - **Q5, upstream issues:** yes, through cross-space requests to the Harbor Pilot space in SpaceMan once it exists.
    These cover a ref filter for usage, a service-principal token resource in its provider, project-id outputs in
    scenario 07, the doc mismatches and the K-13 protocol gap. Harbor Pilot 0.1.2 (2026-11-07) answered the ref
    filter, the doc mismatches and K-13; 0.1.3 added `check_budget` on mint.
  - **Q6, per-harness opt-in:** yes, with a `harnesses` list open to any harness HP can serve.
  - **Q7, real upstream:** coming soon. Until then, evidence is real `serve --demo` (0.1.1, then 0.1.3), with a
    placeholder kept for a live run.

- **Implementation notes (HP-T5, 2026-11-08).** Decisions 4 and 7; none weakens them.
  - **Which budgets cover a space.** Budget status has no filters, so central selects: `project` = the space's
    project, `workspace` = that project's workspace (looked up with `config.read` only when a workspace budget exists,
    cached 10 min), `binding` = the connection's client binding (every run token is minted under it, so its trusted
    refs carry it), and `global`. `account` budgets are left out: they cover whichever upstream account serves a
    request, not a space, and Harbor Pilot doesn't check them at mint either. A disabled budget is shown as disabled.
  - **Cache.** One budget status read per connection, reused for 30 s (a failed read for 5 s), single flight, read
    outside any transaction. A cached read is keyed on the connection's id, version, service-token version and
    address, so a connection write is never answered from an older read.
  - **Refusal.** A covering budget that is enabled, enforced with `block` and `exceeded` refuses the launch in
    `PreLaunch` with `rate_limited`, for example: `Harbor Pilot budget "daily" (project prj_web) is used up for
    this day: 0.12 of 0.10 USD spent; it resets at 2026-11-09T00:00:00Z`. Names and ids are Harbor Pilot's text, so they
    are sanitised and bounded (T-37). Warn-only budgets never refuse. Control's auto-start already turns a launch
    error into "Control could not start" with the error, so nothing was added there. Status that can't be read (no
    service-principal token, a failed read, a failed workspace lookup) follows `on_budget_status_unavailable`:
    `proceed` logs and goes on, `refuse` answers `unavailable` with the reason.
  - **Mint check.** The dispatch mint sends `check_budget: true`. Harbor Pilot's 429 `budget_exceeded` is not retried
    and fails the run as `gateway_unavailable` with Harbor Pilot's message. Its 502 "could not check budgets" is
    retried like any 5xx, then fails the run the same way (decision 4: a mint failure, not a budget refusal).
  - **Status API.** `GET /spaces/{id}/harbor-pilot/status` (space configuration read): the overall state (`off`, `ok`,
    `warning`, `exceeded`, `unavailable`), the covering budgets with decimal amounts, and the project's usage from
    `usage/summary?group_by=project` since the start of the project budget's current period (the last 30 days
    without one). The usage is labelled `clients: all`.
  - **Per-run usage: how both are shown for a Claude run (the point decision 7 left to HP-T5).** The read-back is kept
    in its own table (`run_gateway_usage`, migration 0043) and returned as `gateway` on the run's usage, next to
    what the harness reported. It is written into `run_usage` (source `harbor-pilot`) only when that row is missing
    or `unavailable`, or is its own earlier fill. A harness's report replaces a fill, even a final one, and a node's
    `unavailable` report never replaces a fill. A node can't claim the `harbor-pilot` source.
  - **When.** The end path's transaction queues the read-back next to the revocation (every path that queues a
    revocation, and also when the token was already given up), first due 15 s later. Reads are at 15 s, 2 min and
    10 min after the end; each replaces the last, and the third is final. A network failure, 5xx or 429 is retried
    (30 s, doubling, at most 5 min) until an hour after the end, then the row fails. A refusal fails it at once. No
    service-principal token or connection settles it as `unavailable`. The reads run on central's deadline timer, at
    most 10 per round with 10 s per call, like the revoker. Query: `group_by=model`, `ref=spaceman.run:<run>`, the
    connection's `binding_id`, and `from`/`to` around the run's lifetime. A model whose every request had no
    reported usage gets unknown (nil) token counts. The cost estimate is Harbor Pilot's `actual_api_charge` in USD if
    present, else its `estimated_api_charge`, labelled with its source.
  - **Numbers.** Migration 0043. 0042 is retired and never used: the admin MCP branch (#18) took 0044, and goose runs without `AllowMissing`, so a 0042 landing after 0043 had been applied would fail to migrate. THREAT_MODEL T-37. PLAN D-18.

### ADR-0061 — More shipped GitHub event templates; optional filters and the `absent` operator
- **Status:** Accepted, 2026-11-07 (operator request: spaces should react to pull request conversation, reviews, CI and
  issue comments).
- **Context:** SpaceMan shipped only `github-issue` and `github-pull-request`. go-pulse-github v0.1.0 publishes every
  webhook it receives on `evt.github.<account>.webhook.<event>.<action>` with GitHub's payload unchanged, so comments,
  reviews and CI completions were available but nothing presented them. The template engine could not express what
  such templates need: a filter that a subscription turns on (one repository or owner, one author to ignore) or off
  (bots, successful runs), and "this field is missing" (GitHub sends comments on issues and on pull requests as one
  `issue_comment` event; only a pull request's has `issue.pull_request`).
- **Decision:**
  - **Engine.** A filter may name a variable in `if_set` (it applies only when that variable has a value) or
    `unless_set` (only when it has none). Bind drops the filters a subscription's values turn off, so the bound
    subscription and its preview show the filters that really apply. A new operator `absent` is the inverse of
    `exists` (missing or JSON null). Both names must be variables of the definition; the web editor checks the same.
    Filters still only narrow what a subscription accepts: the subject is untouched (SM-EVT-010), variables are still
    pattern-checked, and instructions still see only variables.
  - **Six new built-in templates,** seeded as version 1 at central's start when missing (existing installations get
    them on upgrade; existing templates are not touched): `github-pr-comment` and `github-issue-comment`
    (`issue_comment.created`, split on `issue.pull_request`), `github-pr-review` (`pull_request_review.submitted`),
    `github-pr-review-comment` (`pull_request_review_comment.created`), `github-workflow-run`
    (`workflow_run.completed`) and `github-check-suite` (`check_suite.completed`).
  - **Variables.** All six take `account_key` (required) and optional `repository`, `owner` and `exclude_author`
    (the actor's login, for a space's own agent account). Conversation templates ignore bot actors unless
    `include_bots` is `true`; CI templates keep them unless `exclude_bots` is `true` (a bot's pull request can fail CI
    too) and accept only `failure`, `timed_out`, `cancelled` and `startup_failure` unless `include_successes` is
    `true`. `github-check-suite` has an optional `app` (the suite's app slug). Flags accept only `true`.
  - **Untrusted text (T-03).** Item titles carry only values GitHub constrains: repository, number, login, review
    state, CI conclusion and trigger, app slug and a short SHA. Issue and pull request titles, comments, review
    bodies, file paths, workflow, app and branch names go only into the body (as text or inline code) and the raw
    payload attachment. Instructions use only variables, as before.
  - **Correlation and dedup.** Conversation items correlate on `github:<owner>/<repo>#<number>`, the key the
    `github-pull-request` and `github-issue` templates use, so a pull request's events, comments and reviews group.
    CI items correlate on `github:<owner>/<repo>@<head_sha>`, so reruns and both CI templates for one commit group.
    A redelivery is the same event ID and is deduplicated by ingestion as before. Edits and deletions are other
    actions, which these subjects do not match.
  - **Not added.** `check_run` and `workflow_job` (one item per job; the suite and the run summarise them),
    `pull_request_review_thread`, discussions, releases and deployments. Pull request and issue lifecycle actions
    (closed and merged, reopened, ready_for_review, review_requested, assigned, labeled) are already matched by the
    existing templates' `*` action and are not duplicated; their rendering stays as it is, because changing a
    published built-in needs a new version that existing installations would not get.
- **Consequences:**
  - The Terraform provider's typed definition (`TemplateFilter`) lacks `if_set` and `unless_set`, and it refuses
    unknown fields: custom definitions using them cannot be written through it yet, and the new built-ins'
    definitions lose the fields when read through its data source. That is a provider follow-up.
  - The existing `github-issue` and `github-pull-request` templates still put the issue or pull request title into
    the item title. Moving it to the body needs a new published version of each.
  - **Follow-up (2026-11-08, ADR-0072):** `github-pull-request` version 2 adds `exclude_author`, `ignore_updates`
    and the optional scope filters and moves the title to the body; built-ins can now gain versions on existing
    installations. The provider's `TemplateFilter` gained `if_set` and `unless_set` in terraform-provider-spaceman
    v0.1.0, and its acceptance test round-trips them (checked against version 2 as well). `github-issue` is unchanged.
  - The fixtures are derived from GitHub's documented payload shapes and pulse-github's normalisation code, not
    captured from a live pulse-github (SM-EVT-002 notes).

### ADR-0062 — CI scope: 250 ms write-transaction guard on hosted runners, path-gated site audit, fuzzing nightly and at release
- **Status:** Accepted, 2026-11-07 (operator decisions Q1 b, Q2 b and Q3 "nightly and release", after the CI duration
  investigation on PR #15).
- **Context:**
  - `storetest` fails a test when a successful write transaction takes longer than `MaxTxDuration`: Hallpass
    HP-DB-004's short-transaction rule, 100 ms by default.
  - On GitHub's hosted runners the non-race coverage job failed it intermittently on unchanged code, at 101–178 ms. It
    failed on `main` before PR #15 as well, so each such run needed a manual rerun. The hosted runners run the same
    tests about 1.7× slower than a developer machine.
  - With the Go checks split into parallel jobs, the site job's axe audit (one Playwright test, about 4.5 minutes) is
    the longest step of most pull requests, including ones that change no page.
  - Fuzz smoke (13 targets × 10 s plus their builds) ran on every pull request and push. Nightly CI already fuzzed each
    target for 10 minutes. The release workflow ran neither fuzzing nor the site audit.
- **Decision:**
  - **Q1 b: the guard is 250 ms on hosted CI.** `SM_TEST_TX_MAX=250ms` is set for the non-race coverage step in
    `ci.yaml` and in the release workflow's test gate. Both run on GitHub-hosted runners, and the release gate flaked
    the same way, so it takes the same value. `make check` and plain `go test` keep the 100 ms default. The race steps
    keep their own relaxed limits (1 s in CI, 500 ms in `make race`). The HP-DB-004 evidence is therefore
    "100 ms locally, 250 ms on hosted CI".
  - **Q2 b: on pull requests the axe audit runs only when the site can change.** The audit runs when the PR changes
    `site/`, `docs/` (included into site pages), `web/` (the audit spec and its tooling), `api/` (the API reference is
    generated from `api/openapi.json`), `CHANGELOG.md` (the changelog page), the `Makefile` or `ci.yaml`. The changed
    files are the diff between the PR's merge commit and its base (first parent), computed in the job with `git`. No
    third-party path-filter action is added. The site build, dead links, screenshot references, Mermaid and the
    API/CLI/configuration reference drift (`make site-verify`) still run on every PR. Pushes to `main`, the nightly run
    and the release workflow always run the full audit (`make site-check`).
  - **Q3: fuzzing runs nightly and at release only.** The PR/push workflow no longer fuzzes. The nightly run fuzzes
    every target for 10 minutes. The release workflow runs the 10 s smoke as a gate.
  - **The release workflow gates on all of them.** It builds no archive or image until vet, race tests, the coverage
    floor (250 ms guard), fuzz smoke and the full site check with the audit have passed.
- **Alternatives:**
  - **Keep 100 ms and rerun failed jobs:** a manual step on most days, and it teaches people to rerun red CI.
  - **Turn the guard off in CI:** it would then be enforced only by whoever runs `make check`.
  - **The audit on every PR, as before**, or **only nightly:** the first keeps the slowest step on PRs that change no
    page; the second finds a site regression a day late.
  - **`dorny/paths-filter`:** one more third-party action with access to the job token, for a single `git diff`.
- **Consequences:**
  - A transaction that takes between 100 and 250 ms on a hosted runner no longer fails CI. That is roughly 60–150 ms
    on a developer machine, and `make check` still fails it there.
  - What the guard exists to catch still fails at 250 ms: network or file I/O, a wait or an unbounded scan inside a
    write transaction costs far more than that. I/O in a transaction is also rejected statically by the `txscope`
    analyzer in every run.
  - A PR that breaks a page's accessibility only through a file outside the list (say, a Go change that alters
    generated reference pages without their regenerated output) is caught by the drift check on that PR and by the
    audit on the next push to `main`, the nightly run or the release.
  - A fuzz regression is found by the nightly run, at the latest by the release gate.
  - When a release fails its coverage step with `write transaction … took … (> 250ms …)`, rerun the job first.
    If it fails again, run that package locally with `make coverage`, which uses the 100 ms default
    (`site/development/testing.md`).
  - Not security-relevant: no product behaviour, default or requirement changes, and the 100 ms rule is still
    enforced by `make check`. Only how much variance CI tolerates on shared hardware changes.
- **Update, 2026-11-08 (gate wait time, T9):** the Q2 b path rule moved from `ci.yaml` into
  `scripts/site-affected.sh`, its one home; the list is unchanged except that the script itself is added. CI calls it
  with `HEAD^1` on a pull request. A local `make site-check` calls it against the merge base with `main` (committed,
  uncommitted and untracked files) and skips the audit when nothing site-affecting changed; it runs the audit when it
  can't tell, and `SM_SITE_A11Y=1` forces it (the release workflow sets it, so the release still always audits). The
  audit itself is sharded over `SM_A11Y_SHARDS` parallel tests and workers (two in CI) and waits for VitePress to
  hydrate instead of for network idle; it audits the same pages, schemes and rules.
- **Update, 2026-11-09 (every hosted Go test job):** Q1 b covers every non-race job on a hosted runner that opens a
  store, not only the coverage steps. The login-timing jobs (ADR-0071, `ci.yaml` and the release gate) and the fuzz
  jobs (nightly and the release smoke; `internal/keyring`'s targets open a store) ran with the 100 ms default. The
  login-timing job failed on it with `auth.login_failed` holding the lock 120–186 ms while its timing check passed.
  They now set `SM_TEST_TX_MAX=250ms` too. The race steps keep 1 s. Not security-relevant, for the reasons above.
- **Update, 2026-11-13, coverage at 1 s (operator decision):** during the v0.1.2 merges the hosted coverage job
  failed repeatedly on transactions holding the lock 260–750 ms in packages the pull requests didn't touch (auth,
  human, oidc, keyring, messages), and passed on rerun. Shared runners vary more than the 250 ms margin allows. The
  coverage step in `ci.yaml` and in the release gate now sets `SM_TEST_TX_MAX=1s`, the same as the race steps. Local
  runs keep the 100 ms default and the full gate (`SM_TEST_TX_MAX=500ms make check`) keeps 500 ms, so a slow
  transaction is still caught before a pull request; I/O in a transaction is still rejected by `txscope`. The
  login-timing and fuzz jobs keep 250 ms. Not security-relevant, for the reasons above.
- **Update, 2026-11-15, race-scaled default (not security-relevant):** a bare `go test -race` on a loaded machine
  tripped the 100 ms guard on unrelated tests. The default is now 500 ms under `-race` (a `race` build tag in
  `storetest`) and stays 100 ms without it; `SM_TEST_TX_MAX` still wins unscaled. The non-race runs (local
  `make check-fast`, coverage) keep enforcing HP-DB-004 at its original value, and `make race`, CI and release already
  set 500 ms to 1 s, so no run that was strict becomes looser.
- **Update, 2026-11-16, load-scaled bound (not security-relevant; supersedes "`SM_TEST_TX_MAX` still wins unscaled" in the 2026-11-15 update):** with `-cover` and no race detector, at a load of
  about 40 on 32 CPUs, ordinary transactions (`human.create`, `human.respond`, `human.policy_set`, about 20 ms of CPU)
  held the lock 100-136 ms and tripped the guard in `internal/human` and `internal/auth`. A hold is wall-clock time, so
  CPU starvation lengthens it without any slow work in the transaction. When a hold exceeds `MaxTxDuration` (whatever `SM_TEST_TX_MAX` sets it to, not only the 100 ms default), the
  guard now reads `/proc/loadavg` and compares the hold with the bound times `1 + r` (capped at 8), where `r` is the
  one-minute load average over the CPU count, and only when `r > 1`. The instantaneous run queue is not used: it counts
  the test binary's own parallel goroutines, so a heavy-parallel run would loosen its own guard. Rationale: a
  thread gets about `1/r` of a CPU, and SMT and cache sharing cost about as much again. The 100 ms bound applies when
  `SM_TEST_TX_MAX` isn't set (without the race detector). The bound stays as it is on an idle machine, on a machine with
  `r <= 1`, wherever `/proc/loadavg` is missing, and when `SM_TEST_TX_STRICT=1` is set. CI runs strict
  (`SM_TEST_TX_STRICT=1`) in every job that runs the guard, so the scaling is for the shared node only. It applies to an explicit `SM_TEST_TX_MAX` as well, because `make check` and CI
  set one (a first version that skipped explicit values did not help the gate: `fleet.limit_wait_claim` held 580 ms
  against the Makefile's 500 ms at that load). The guard's own tests use `storetest.OpenStrict`.
  A transaction that really is slow still fails on an idle or moderately loaded machine, and everywhere CI
  runs (strict); only a shared machine whose one-minute load is over its CPU count gets the margin. The alternative,
  raising the number, was rejected because it loosens the idle case too. `TestBudget` could not be reproduced; only its mapping-write bound, which depends on elapsed time, now says so.
- **Update, 2026-11-13, hold analysis (why transactions held the lock so long; limits unchanged):** The v0.1.2 merges still tripped
  the guard: `keyring.load` held the lock up to 3.7 s and `auth.touch_session` 1.33 s in the race job. Per-transaction
  tracing measured three things: the hold (ADR-0070: from BEGIN IMMEDIATE returning to the end of the commit, so lock
  waits never counted), the callback and commit split, and the transaction's own on-CPU time (thread CPU time). The
  work inside the transactions was small: under `-race`, p50 8 ms and p99 32 ms of CPU. `keyring.load` used 12 ms
  (its AES-GCM work is negligible); `touch_session`, a single primary-key UPDATE already debounced to once a minute,
  used about 1 ms. About 60% of the in-transaction CPU was SQLite compiling statements. The holds came from three
  causes.
  - **The first commit flushed the seeded database.** `storetest.Seed` copied a 1.2 MB migrated database without
    syncing it. The store's first commit (`keyring.load`, in every test) creates the WAL, and SQLite fsyncs the new
    WAL and its directory. On ext4 that flushed the whole fresh copy while the lock was held. This node's `/tmp` is
    tmpfs, which hid it; hosted runners use ext4. With `TMPDIR` on ext4, 4 CPUs, `-race`, `keyring.load` commit took
    up to 320 ms, and 23 ms once `Seed` fsyncs its copy and directory.
  - **CPU starvation.** On 1 CPU, holds were 10–25 times the transaction's CPU: the goroutine was runnable but not
    running. More than half of the test processes' CPU went to `store.Open`, where every reader connection
    (`max(4, GOMAXPROCS)`) parses the whole schema, and about a quarter to `checkptr` instrumentation of modernc's
    transpiled SQLite. `checkptr` also accounted for half of the CPU inside transactions. Test stores now open
    `storetest.Readers` (2) reader connections; internal/store still tests the production size. `scripts/race.sh`
    passes `-gcflags=modernc.org/...=-d=checkptr=0`: the race detector stays on everywhere, and `checkptr` stays on
    for our own packages. Non-race runs have no `checkptr`.
  - **Argon2id inside two transactions.** `auth.breakglass` (new administrator) and the `auth.login` rehash of an old
    parameter version derived the key while holding the lock. They now hash first.
  - **Result:** `-race` over auth, oidc, human, messages, keyring and audit (`-p 4 -parallel 4`, pinned with
    `taskset`), hold p50 / p99 / max in ms:

    | disk, CPUs | before | after |
    |---|---|---|
    | ext4, 4 | 28 / 144 / 418 | 18 / 86 / 145 |
    | ext4, 1 | 98 / 581 / 817 | 70 / 331 / 526 |
    | tmpfs, 4 | 21 / 140 / 218 | 11 / 71 / 106 |
    | tmpfs, 1 | 82 / 519 / 799 | 35 / 300 / 391 |

    The remaining holds on one CPU are scheduling waits, not work. The heaviest transactions (`human.*`) use about
    15 ms of CPU.
  - `synchronous` stays `FULL`, and no limit changes. Committed transactions must survive a power loss (HP-DB-004
    is about holding the lock briefly, not about durability), and a test that waits for an fsync measures what
    production does.
  - Not done, recorded as follow-ups: a prepared-statement cache on the writer (statement compilation is most of the
    remaining in-transaction CPU), and batching `touch_session` (its cost is the commit, not work).
  - Not security-relevant: tests and the race run's build flags only, plus two auth paths that now hash before
    their transaction, with the same parameters and stored result.
- **Update, 2026-12-23, login-timing jobs at 500 ms (not security-relevant):** `TestLoginTimingWallClock` failed in CI (run 51206867118). `keyring.load` held the write lock for 253 ms against the login-timing job's 250 ms guard with `SM_TEST_TX_STRICT=1`. That hold is store setup, not the login path the job measures, and the 25% wall-clock band of HP-AUTH-005 is unchanged. `ci.yaml`'s login-timing job and the release gate's login-timing job now set `SM_TEST_TX_MAX=500ms`. The fuzz job keeps 250 ms, and `make check`, `make test` and a bare `go test` keep 100 ms. Not security-relevant: no product behaviour changes, and only the hosted CI bound for the two login-timing jobs moves. The guard still runs at 500 ms in those jobs, and I/O in a transaction is still rejected statically by `txscope`.

### ADR-0063 — SpaceMan admin MCP: SpaceMan's own API as an MCP server for a space's runs, through a secretless internal token (security-relevant change)
- **Status:** **Accepted**, 2026-11-08 (proposed 2026-11-07). The operator's decisions are recorded with the design;
  question numbers (Q1–Q9) refer to the questions of the admin MCP plan. The operator's decisions of 2026-11-08 on the
  security review (SR-MCP-01) and the final review (F1, F2, F6) are listed under §Operator decisions on the reviews
  below; none of them changes behaviour.
  Implemented so far: migration 0044, the internal token and its principal, the audit attribution and the approver
  exclusion (AM-2); the tool catalog, classification and in-process executor (AM-3, AM-4); the gateway kind with its
  create, edit and re-issue operations, `approvals.Require` and the wiring in central (AM-5); the CLI (AM-6); the
  external endpoint (AM-10, §External endpoint below); the web (AM-7); the end-to-end test over the run bridge, the
  CHANGELOG and the security review entry (AM-8). The Terraform resource (AM-9) is in terraform-provider-spaceman
  PR #12. Requirements SM-MCP-005..009; threats T-33, T-38.
- **Context:**
  - The operator wants an "infra" space whose agents administer SpaceMan itself: create spaces, launch and stop runs,
    manage tasks, limits, roles, schedules and the other things an administrator does with the CLI or the API. Today an
    agent only has the built-in `spaceman_*` tools (ADR-0012), which are scoped to its own space and run, and the
    gateway's external HTTP servers (ADR-0023).
  - Everything the CLI can do is an API operation (ADR-0040), and every operation has an authorization `Rule`. API
    tokens act for their creator with grants covered by the creator's, are authorized as both token and creator, and
    skip re-authentication and MFA (only a browser session can step up). There are no service principals.
  - This hands administrator power to agents, so it is security-relevant: prompt injection into such a space reaches
    everything the server's grants reach (T-33).
- **Decision:**
  1. **Placement.** A new gateway server kind, `spaceman` (`mcp_servers.kind`, default `http`). It runs **in central,
     in process**. Agents reach it through the existing `spaceman-agent mcp-bridge` → node connection → central tool
     path, granted per space and role with the existing `mcp_grants`. No new binary, transport or node protocol minor.
  2. **Identity: a secretless internal API token** (`api_tokens.purpose = 'spaceman_mcp'`), one per server.
     - Created with the server, in the same transaction, by an administrator. Owner: the creator. Parent: the
       creator's API token when a token created it. Its grants must be covered by the owner's current grants and, when a
       token creates it, by that token's grants. A token issued by another token, the root token and an internal
       principal cannot create one (`auth.CreateInternalTokenTx`).
     - It has **no secret**: its stored MAC is over a random value that is discarded, and `AuthenticateAPIToken`
       refuses any row with a purpose, so it can never be presented as a bearer token. There is nothing to mint, store,
       rotate, deliver or leak: nothing reaches nodes, runs, configuration, the secrets file, the manifest, logs, the
       audit log, exports, backups or Terraform state.
     - Per call, central builds the principal from the token ID (`auth.InternalPrincipal`): it fails like a bad bearer
       token when the token is unknown, not internal, revoked or expired, or its owner is disabled. The principal carries
       the run (`Principal.RunID`) and is authorized as token **and** owner, as every API token is, so it loses what its
       owner loses. Revoking the token (Tokens page, or revoking its parent), disabling the owner, deleting the server
       (revokes the token in the same transaction, `auth.RevokeAPITokenTx`), disabling the server (its tools are hidden
       and calls refused; the token stays, so re-enabling needs no re-issue), revoking the grant or reaching the expiry
       stops it on the next call.
     - A child token never outlives its parent: when a token creates the server, the internal token's expiry is capped
       at that token's (a "never" request becomes the parent's expiry). Revocation also cascades from parent to child.
     - "Re-issue" revokes the token and mints a new one in one transaction: for grant changes, owner transfer and expiry
       renewal.
  3. **Audit.** Calls are attributed to the owner, with `via: spaceman_mcp:<token id>` and `run: <run id>`
     (`audit.Actor.Run`, `api.Actor`). The gateway's `mcp_server.tool_called` event also gains the operation and class
     (AM-5).
  4. **Never an approver.** The approver re-check (SM-APPR-003) refuses any `spaceman_mcp:` actor and any internal
     token named as an API token. (A decision's stored actor carries no run, so the check keys on `via`.) The approval
     operations themselves are excluded (below).
  5. **Tool surface: one tool per API operation** (operator decision on plan question Q8), generated from the build's in-memory API
     document and the `Rule` table, named `<slug>__<operation_id>`. A reviewed classification puts each operation in
     `read`, `write`, `dangerous`, `sensitive-read` or `excluded`, and `TestEveryOperationIsClassified` keeps it
     complete (AM-3). Calls run through the API's own handler chain (authorization, validation, idempotency, audit)
     with the internal principal (AM-4).
     - Presets (`internal/spacemanmcp`):
       - `read`: read tools, viewer grants on one space;
       - `operate`: read and write tools, operator grants on one space;
       - `admin`: the default, labelled "infra". Read, write **and dangerous** tools, with `admin@*` (operator
         decision: full admin, with dangerous operations available and each one approved by a person);
       - `custom`: only the tools named.
     - `read` and `operate` add dangerous tools only by name. No preset includes sensitive-read tools; a server adds
       them by name. Every dangerous tool is flagged approval-required whatever the preset (`Tool.ApprovalRequired`,
       enforced in AM-5).
     - The catalog also hides tools that the token's grants can never reach.
     - Calls run only with an internal token's principal: the in-process handler and the executor refuse any other
       (a bearer token's would skip step-up). Path values `.` and `..` are refused, and any status from 300 up is a tool
       error. A create's idempotency key needs the run.
     - Session-rule reads filtered by the principal are read tools. These operations allow "any signed-in principal,
       filtered by grants", such as `list-spaces`, event connections and templates, and attention; their rule carries
       `Filtered` (`api.FilteredRead`, AM-5). The API refuses internal principals on every other Session rule, so
       personal operations (sign-in, MFA, own session, own tokens and preferences) stay excluded.
     - Creates get an `Idempotency-Key` derived from the run, the token, the operation and the canonical arguments, so
       a retried call returns the first result. Problems become tool errors; results above the server's cap are
       replaced by their size and a note.
  6. **Hard exclusions (kept, operator decision).** Never exposed, whatever the server's settings:
     - every operation whose rule is Public, Session, UserOnly, Reauth or MFA (sign-in, own account, step-up, token
       creation, user writes, root token, break-glass). The API also refuses an internal principal on these rules
       directly, although bearer tokens skip step-up (`authorizeOps`);
     - approvals and approval-policy writes; responding to, assigning, moving or commenting on human actions;
     - takeover and terminal input;
     - operations that return a one-time secret (node enrollment);
     - sign-in provider writes;
     - SpaceMan MCP management (`create-spaceman-mcp`, `update-spaceman-mcp`, `reissue-spaceman-mcp`), token operations,
       and gateway operations that target a `spaceman` server: the gateway service refuses an actor acting through a
       SpaceMan MCP server on a `spaceman` server (grant, revoke, check, delete), and `update-mcp-server` refuses a
       `spaceman` server for everyone;
     - restore acknowledgement.
  7. **Defaults (operator decisions for a trusted infra space).**
     - **Preset: full admin on all spaces** (`admin@*`), labelled "infra" in the UI. Narrower presets (read-only or
       operate, one space or all) stay available.
     - **Grant: the control role** of the chosen space.
     - **Approvals: none by default, but dangerous tools always need one** (operator decision on plan question Q3): deletes and purges, retention runs,
       harness profile settings (T-32), diagnostic launches, SSH key generation and rotation, account and event
       connection secrets, prompt, skill, role template and human-type publication, space role saves, HTTP MCP server
       and grant writes, node state and updates, relocations, and launches of diagnostic runs (`launch_run` with
       `kind: diagnostic` is classed dangerous per call). `approvals.Require` gates them with a matching policy or,
       without one, a synthetic one-use policy (policy ID `required`). A stored `mcp.*` policy that matches replaces
       the synthetic one, so a policy with `uses` above 1 lets one approval cover repeats of the identical call (the
       digest binds the arguments); policies are written by people only. The approval operation is
       `mcp.<slug>.<class>.<tool>`, so a policy can name a class (`mcp.infra.write.*`).
       - **A diagnostic launch is gated on its resolved kind.** The gateway classes a call by its arguments, but
         `launch-run` may leave `kind` out and take it from the space role's template, which only the API resolves.
         So the API refuses a diagnostic launch by an internal principal unless the call's context carries the
         gateway's mark (`gateway.WithApprovedCall`, set only after `approvals.Require` succeeded for that exact
         dangerous `launch-run` call). A role-only diagnostic launch is refused with a hint to pass
         `kind: diagnostic`, which the gateway then gates. No other operation resolves a run's kind on the server:
         schedules and subscriptions create inbox items and tasks, and dream and KB runs have fixed kinds.
       - **Saving a space role is dangerous** (`save-space-role`). A space role picks the template (its kind),
         profile, permission mode and settings every launch by that role inherits, so a save can make a role
         diagnostic or widen its runs' access with no later launch naming it. All saves are gated, not only the
         widening ones: whether a template is diagnostic or a profile or setting widens access depends on other
         catalog entries that can change after the check, and a per-field comparison would be a second, weaker
         policy to keep in step. Deleting a space role was already dangerous.
       - **`launch-run` stays a write, also with overrides** (operator decision 2026-11-08, final-review F2). A
         launch may override the role's `settings.permission_mode` (still held to the installation's
         `harness.max_permission_mode` ceiling) or its `account_ref`. Unlike a role save, such an override affects
         only the run being launched, which the call names and the audit records; it can't make a later launch
         diagnostic or widen runs nobody asked for, and a diagnostic launch is still gated on its resolved kind. A
         role save is persistent and reaches every later launch by that role, so it is dangerous; a launch's
         override is not. Accepted residual risk under T-33.
       - **Who approves in-run calls** (operator decision 2026-11-08, final-review F1). An in-run call's approval is
         requested in the run's own space, so anyone with `approval:decide` there may approve it, also when the call
         acts on another space or on an installation-wide target (an `admin@*` server's dangerous tools). This is
         deliberate for a trusted infra space, whose operators are trusted with the server's reach; accepted residual
         risk under T-33.
       - A server's `approval` is `none` (default) or `writes` (every write tool needs
       an approval too). Without an approval gate, such calls are refused (fail closed). Human-action responses and
       approval decisions refuse an actor acting through a SpaceMan MCP server at the service level as well.
     - **Expiry: never** by default (operator decision on plan question Q5); 1–366 days on request.
     - Only control and worker runs get the tools; KB, dreamer and diagnostic runs never do.
  8. **External endpoint in this release** (operator decision on plan question Q9; AM-10, SM-MCP-009). Central also serves the tool surface at
     `/api/v1/mcp` for operators' own MCP clients, authenticated with a bearer API token (never an internal one), with
     the same classification, exclusions and approval rules. The rules are in §External endpoint below.
  9. **API (AM-5):** `create-spaceman-mcp` (`POST /mcp-servers/spaceman`), `update-spaceman-mcp`
     (`PUT /mcp-servers/{id}/spaceman`: tools, approval mode, limits) and `reissue-spaceman-mcp`
     (`POST /mcp-servers/{id}/reissue`: new grants, expiry or owner), all `StepUp(mcp:write)`. Servers carry `kind` and,
     for a spaceman server, its settings and token (ID, owner, grants, expiry, state). The run manifest's `mcp_servers`
     entries gain `kind`. A spaceman server can't take the slug `spaceman` (it would read as a built-in `spaceman_*`
     tool). The database requires a token exactly for the spaceman kind.
  10. **Terraform:** a new resource `spaceman_admin_mcp_server` (grants, preset, tools, approval, expiry; computed
      token ID, owner, expiry and effective tools; no secret attributes), granted with the existing `spaceman_mcp_grant`
      (AM-9).
  11. **Numbers:** migration 0044 (four `ADD COLUMN`s: `mcp_servers.kind`, `api_token_id`, `spaceman_json`;
      `api_tokens.purpose`, forward-only like every migration; numbered 0041 until the control reminders took that
      number, then 0042 until Harbor Pilot's usage migration took 0043), T-33, T-38 (external endpoint),
      SM-MCP-005..009. No protocol minor.
- **External endpoint (AM-10, SM-MCP-009, threat T-38).** `/api/v1/mcp` (`api.MCPPath`) serves the same catalog and
  executor over streamable HTTP to an operator's own MCP client (`internal/spacemanmcp` `Endpoint`). It is not an API
  operation: it is absent from the OpenAPI document and the CLI.
  - **On by default, no switch** (operator decision 2026-11-08, final-review F6). Every user API token can use the
    endpoint, within its own grants; there is no configuration setting or per-token flag to turn it off. A token
    already reaches the same operations on the API, so the endpoint adds no authority; an operator who doesn't want
    it can keep `/api/v1/mcp` out of the reverse proxy. Accepted with T-38.
  - **Who can call it:** a user's bearer API token, acting as itself (token **and** owner, as on the API). The guard
    (`api.Deps.mcpEndpoint`) refuses a session cookie and the root token (403). Internal tokens
    (`purpose = 'spaceman_mcp'`) never authenticate as bearers (`AuthenticateAPIToken` refuses any purpose, 401), and
    the guard refuses a principal with a purpose as well. The guard passes on a copy of the principal marked
    `MCPEndpoint`; only the guard sets it.
  - **Same rails as the in-run tools** (`auth.Principal.ViaMCP` covers both): the API refuses Session (unless
    `Filtered`), UserOnly, Reauth and MFA rules for such a principal, although bearer tokens otherwise skip step-up;
    the hard exclusions keep the same operations out of the catalog; the in-process handler and the executor accept
    this principal (and an internal one) only. Human-action responses and approval decisions refuse an actor on the
    `mcp_endpoint` channel at the service level (`audit.Actor.MCP`), although the catalog never offers them. As defence
    in depth the other service-level refusals written for internal tokens cover the endpoint too: issuing API or
    internal tokens (`Principal.ViaMCP`), and creating, editing, re-issuing, granting, checking or deleting a SpaceMan
    MCP server (`audit.Actor.MCP`); none of these is in the endpoint's catalog.
  - **Tool selection: the token's grants as they are.** The endpoint offers the `admin` preset's classes (read, write,
    dangerous) filtered by what the token's grants can reach. Of the two options (a preset stored on the token, or the
    grants as they are), this is the simpler one: it needs no migration, no token setting, no UI or Terraform attribute,
    and the grants are already the scope the operator chose for that token; a narrower client gets a narrower token.
    Two kinds of tool are left out: sensitive reads (recordings, transcripts), which no preset includes; and dangerous
    tools that act on no space (accounts, Git SSH keys, HTTP MCP servers and grants, harness profiles, role templates,
    publishing, installation-wide human policies, node writes), because an approval belongs to a space. Those stay on
    the API, the CLI and the web UI.
  - **Approvals: dangerous calls always need one, decided by another person.** A dangerous tool, and a `launch_run`
    asking for `kind: diagnostic`, goes through `approvals.RequireFor` with the operation
    `mcp.endpoint.dangerous.<tool>`, the resource `api_token:<token id>` and the requester key `api_token:<token id>`
    (role `mcp_endpoint`): only calls with the same token and the identical arguments can use the approval. A stored
    policy for that operation sets the uses and lifetimes; without one a synthetic one-use policy does (one hour after
    the decision, a day to decide). Before asking, the endpoint checks that the token may use the tool in that space,
    so nobody is asked about a call the API would refuse. Read and write calls run at once, as the same token's calls
    on the API would.
    - **Rule: the token's own user never approves it.** Not through the token, not in a browser session, not with
      another of their tokens: `onFinalized` refuses an approving decision when the deciding user owns the requesting
      token, and the gate revokes an approval that such a user decided anyway. The token acts for its user, so the user
      approving their own client's call adds no second check; a stolen token plus that user's session would otherwise
      approve itself. That user may still **deny** or **withdraw** (cancel) their own client's pending request from
      a session or the API (not through the MCP channel, which never decides): that only stops the call. Consequence:
      an installation with one administrator can't run dangerous tools through the endpoint with a user's decision;
      that person uses the API, CLI or web UI for them.
    - **The root token may approve a token's request** (operator decision 2026-11-08, SR-MCP-01: kept). The rule
      above matches user decisions only (`audit.ActorUser`), so an approval decided with the root token is accepted.
      This is the documented path for a single-administrator installation, where no second user exists to approve the
      endpoint's dangerous calls. The root token is itself refused on the endpoint, so it can't make the call it
      approves.
  - **Diagnostic launch gate:** `authorizeLaunchKind` refuses a diagnostic launch by any `ViaMCP` principal unless the
    call carries `gateway.WithApprovedCall("launch-run")`, which the endpoint sets only after `RequireFor` succeeded
    for that call. A launch by a space role whose template is diagnostic, without `kind`, is refused with the hint.
  - **Edge protection:** the API's own middleware (security headers, request IDs, the body limit
    `http.max_body_bytes`, the failed-bearer limit of 20 per minute per address) and, per token, 5 requests per second
    with bursts of 50 (429). The limit counts calls because a request carries exactly one JSON-RPC message: a batch
    (a body whose first non-space byte is `[`) is refused with 400 before any message in it runs, and so is an
    `Mcp-Protocol-Version` older than 2025-06-18 (the version that dropped batching; the go SDK accepts batches for
    older or missing versions). A request without the header is accepted, as a client's first request may not send
    it. A request with an `Origin` or `Sec-Fetch-*` header (a browser) is refused, and no CORS
    headers are ever sent. The MCP SDK's localhost DNS-rebinding check is off: central normally sits behind a reverse
    proxy on the same host, and rebinding needs a browser, which is refused, plus a bearer token, which a page doesn't
    have. The server is stateless (no `Mcp-Session-Id`; GET and DELETE answer 405) and answers in JSON.
  - **No derived idempotency key.** A run's retries are deduplicated (decision 5); on the endpoint a person drives the
    client and a repeated create is meant, as with a CLI command without `--idempotency-key`.
  - **Audit:** every operation is attributed to the token's user with `via: api_token:<id>` and `channel:
    mcp_endpoint` (`audit.Actor.Channel`). Each tool call is also audited as `mcp_endpoint.tool_called` (target the
    token; tool, operation, class, result, duration, and the space of a dangerous call; never arguments or results).
    Approval requests and uses carry the same actor.
- **Alternatives:**
  - **A first-class service principal** (`svc:<id>`), independent of any person. Access would survive admin turnover
    without a re-issue, but it roughly doubles the authentication work (new subject kind, grants, management, audit) and
    adds an identity nobody is accountable for. Rejected for now (plan question Q1).
  - **Register central's own HTTP API as an ordinary `http` server**, with a bearer token in its sealed headers. It
    needs a private-address exemption for loopback, keeps a real admin secret at rest, and adds a network hop to itself.
  - **A node-side binary with the token in the run's secrets file.** It puts an administrator secret within the agent's
    reach on the node, needs a protocol minor and collides with Harbor Pilot's secrets delivery (ADR-0060).
  - **Three meta-tools** (search, describe, call) instead of one tool per operation: smaller catalogs, but every call
    is opaque to approval policies and to the harness's own tool permissions. Revisit if `admin@*` (about 150 tools)
    strains a harness's context (plan question Q8).
  - **Read-only, one space, 90-day expiry and writes gated by default** (the plan's recommendation): safer defaults,
    but the operator chose full admin, no expiry and no approvals for their trusted infra space; dangerous tools stay
    gated either way.
- **Consequences:**
  - With the defaults, an agent in the infra space can do what its owner can, except the hard exclusions and without a
    person's approval for anything but dangerous tools. Prompt injection into that space is accepted risk T-33.
  - Access depends on a person: if the owner is disabled or loses grants, the server stops until someone re-issues it.
  - Tools granted later reach runs launched afterwards; revocation applies on the next call, while a revoked server's
    tools stay listed until the harness restarts.
  - A future operation added without a classification fails `TestEveryOperationIsClassified`; a misclassified one is a
    review risk.
  - Secrets that an agent writes through these tools (account keys, event connection secrets) pass through the model's
    context; those operations are dangerous and need an approval.
  - The external endpoint gives an operator's MCP client what the operator's token can do on the API, short of the
    hard exclusions and with dangerous calls approved by someone else or the root token (T-38).
- **Operator decisions on the reviews (2026-11-08).** All four keep the behaviour as built:
  1. **Root approval kept (SR-MCP-01).** The root token may approve dangerous calls made through `/api/v1/mcp`; this
     is the documented path for single-administrator installations (§External endpoint).
  2. **F1, accepted as is.** In-run dangerous calls are approved in the run's own space: any operator there with
     `approval:decide` may approve admin-scope calls (other spaces, installation-wide targets) made by the infra
     space's SpaceMan MCP server. Deliberate for the trusted infra space; part of T-33's accepted risk (decision 7).
  3. **F2, accepted as is.** `launch-run` stays a write, also when it overrides `settings.permission_mode` (up to the
     installation ceiling) or `account_ref`; diagnostic launches stay gated. Accepted residual risk under T-33; the
     reasoning beside `save-space-role` (dangerous) is in decision 7.
  4. **F6, accepted as is.** `/api/v1/mcp` is on by default for every user API token, with no switch (§External
     endpoint; T-38).

### ADR-0064 — Scrolling back through run terminals: Claude Code's classic renderer by default, scrolling handled by the web view
- **Status:** Accepted, 2026-11-07 (operator request: scroll the terminal without taking it over; follow-up bug: in a
  takeover the wheel showed "Scroll wheel is sending arrow keys · use PgUp/PgDn to scroll").
- **Context:**
  - Without a `tui` setting, Claude Code 2.1.317 chooses its renderer itself. It picks the full-screen one for a recent
    install (`fresh_install_on`, once `.claude.json` has a `firstStartVersion`, which every launch after an instance's
    first has) or when a server-side feature flag says so. The operator's runs used it. That renderer draws in the alternate screen with mouse tracking (DEC modes
    1000/1002/1003, SGR 1006) and keeps its own virtualized scrollback. The terminal itself never holds earlier output:
    the recording, the live stream and the browser's terminal have only the current screen.
  - A watch-only viewer sends no input (SM-UI-004), so they can't ask the program to scroll. The operator had to switch
    to Replay to read a long reply, and Replay shows the same screens.
  - ghostty-web 0.4.0 turns every wheel event in an alternate screen into `ESC[A`/`ESC[B` arrow keys, whatever mouse
    mode the program asked for. In watch mode nothing listens, so the wheel did nothing. During a takeover the arrows
    reached Claude Code, which answers them with the warning above instead of scrolling.
  - On a normal screen ghostty-web keeps a 10,000-line scrollback, but it jumps to the bottom on every write, so a
    viewer reading earlier output was pulled back about once a second.
- **Decision:**
  - **Claude Code runs get `"tui": "default"`** (the classic renderer) in the run's `settings.json`, unless the
    profile's Claude Code settings (ADR-0059) set `tui`. The classic renderer writes to the normal screen, so the
    output goes into the terminal's scrollback, the recording and the live stream. A profile that sets
    `"tui": "fullscreen"` keeps the full-screen renderer and accepts that watchers can't scroll back. Verified in the
    2.1.317 binary: the `tui` setting is checked before the fresh-install default (`settings_off`).
  - **The node applies the default**, where it writes the run's `settings.json` (`internal/harness/claude.go`), not
    central. It therefore needs the agent from SpaceMan 0.1.0 or later; a run on an older node keeps Claude
    Code's own choice of renderer. The resolved `claude_settings` that central's API returns are the profile's own and
    don't show the default.
  - **The web view handles the wheel and touch itself** (`web/src/features/terminal/scroll.ts`). Scrolling up moves
    the box around the terminal first, then the scrollback; scrolling down goes back the same way. In an alternate
    screen, a watch-only viewer sends nothing. A takeover holder sends what a terminal would: SGR (or X10) mouse-wheel
    reports while the program tracks the mouse, arrow keys only under xterm's alternate-scroll mode 1007 (`ESC O A`/
    `ESC O B` when the program set application cursor keys, DECCKM; `ESC [ A`/`ESC [ B` otherwise), else nothing.
    ghostty-web's arrow keys never reach anyone.
  - The view keeps a scrolled-up viewer on the same lines while output arrives, and shows **Jump to live** until they
    return to live output.
- **Alternatives:**
  - **(a) A client-side scrollback rebuilt from the stream:** a full-screen renderer repaints its screen in place, so
    lines that scroll out of its view never pass through the terminal as scrolled-off lines. Rebuilding them means
    guessing from screen diffs, and the guesses would be wrong for any redraw that isn't a plain scroll.
  - **(b) A server-side scrollback snapshot:** the node has the same screens as the browser; there is nothing more to
    snapshot.
  - **(c) A "recent output" pane fed by the transcript:** it would show the conversation, not the terminal, and needs
    its own view and its own access rules for transcripts in the terminal page.
  - **`CLAUDE_CODE_DISABLE_ALTERNATE_SCREEN=1` in the run's environment:** it has the same effect, but a profile
    couldn't opt back in without a new setting. `tui` already is one.
- **Consequences:**
  - Watchers can scroll back through everything a Claude Code run printed, up to the browser terminal's 10,000-line
    scrollback, on desktop and on a phone (touch). No input is sent.
  - Claude Code's classic renderer repaints its input area on the normal screen. The recording is somewhat larger than
    with the full-screen renderer and the screen may flicker briefly during a repaint. Runs started before this change
    keep the renderer they started with until they are relaunched.
  - The `tui` key is SpaceMan's in the run's `settings.json` (ADR-0059): a `/tui fullscreen` typed during a takeover is
    undone at the next launch. Set it in the profile instead.
  - Other full-screen programs (and Claude Code with `"tui": "fullscreen"`) still can't be scrolled back while
    watching; in a takeover the wheel scrolls them the way it would in a desktop terminal (LIMITATIONS, Web UI).
  - Not security-relevant: watch mode still sends no input, and a takeover holder's wheel reports go through the same
    audited takeover input as their keys.

### ADR-0065 — Control schedules reminders to itself: scheduled messages to control
- **Status:** Accepted, 2026-11-07 (operator request: control asks to be woken later, e.g. in 6 h, when the inbox and
  queue are empty and it has stopped).
- **Context:**
  - With control auto-start and idle stop (ADR-0056), an idle control stops and is started again only for waiting work:
    a stored message to control, or a pending human response that wakes it. Control had no way to have itself woken
    later to check on something nobody will report, such as a deploy, a slow review or an answer that should arrive.
  - The `schedule` package runs recurring schedules (cron with missed-run policies) that create inbox items. A
    one-off, agent-set time doesn't fit it, and an inbox item would be work for people too.
  - Messages already carry everything else: the dedup key, audit, the notifier's terminal notice, the "a new control is
    told once" path (SM-COMM-003), and the auto-start sweep (`ListSpacesWantingControl`).
- **Decision:**
  - **A scheduled message is a message to `control` with `deliver_at`** (migration 0041, a new nullable column with a
    partial index on pending ones). `spaceman_message_send` takes `deliver_at` (RFC 3339) or `delay` (a Go duration),
    from 1 minute to 30 days ahead. Only control runs may schedule (`forbidden` otherwise), only `to: control`, and not
    replies. Operators don't schedule. The API's send operation is unchanged.
  - **Until it is due, it does not exist for delivery.** `ListMessagesFor` (fetch, notices, `Waiting` for idle stop)
    and `ListSpacesWantingControl` (auto-start) skip messages whose `deliver_at` is in the future. A pending reminder
    therefore doesn't keep control running and doesn't start it.
  - **When it is due, it is an ordinary stored message to control.** A running idle control gets the usual notice; with
    none running, the notifier's sweep asks the supervisor to start control within `control_autostart` and its hourly
    cap; a control started later is told about it once. A run never receives its own messages, *except* a scheduled
    one: the control that set a reminder and is still running receives it. `deliver_at` stays set after delivery, so
    the UI keeps showing "scheduled for".
  - **The notifier wakes for the earliest due reminder** (`NextScheduledMessage`), instead of waiting up to its
    one-minute sweep. Due times come from `messages.Service.Clock` (default: the store's clock), so tests inject a
    fake clock.
  - **Limits:** at most 50 pending per space (`rate_limited`). A `dedup_key` on a scheduled send returns the pending
    reminder with that key from any sender, so a later control run re-scheduling is idempotent. A key the sender
    already used for a message that is not a pending reminder (one already delivered, or a plain message) is a
    `conflict`, so a reminder is never silently dropped. Moving one means cancel and send again.
  - **Listing and cancelling:** control has `spaceman_message_scheduled` and `spaceman_message_cancel`. Operators use
    `GET …/messages?scheduled=true` and `POST …/messages/{id}/cancel` (`message:write`), and the Messages page's
    Scheduled view. A cancelled reminder is resolved as "cancelled before delivery". Audit: `message.sent` carries
    `deliver_at`, and a cancel is `message.cancelled`.
- **Alternatives:**
  - **A future `available_at`:** no migration, but `available_at` is overwritten at delivery, so nothing would mark the
    message as scheduled afterwards, and the control that set it would never receive it.
  - **One-shot schedules in the `schedule` package:** they create inbox items for everyone rather than a note for
    control, and they need a second listing and cancelling surface.
  - **Deferred tasks (`spaceman_task_create` with `not_before`):** the request asks for a wake-up rather than queued
    work. Recorded as a possible follow-up.
- **Consequences:** the change adds no new authority. Scheduling is limited to control writing to control, the
  existing message permissions cover the operator operations, and the content stays untrusted data that is never
  typed into a terminal. The limits on reminders (50 pending, 30 days, auto-start's hourly cap) mean a control can't
  wake itself in a tight loop.

### ADR-0066 — Agents ask people only through human actions: Claude Code's terminal question picker and plan mode denied by default
- **Status:** Accepted, 2026-11-08 (operator request: a control run asked the operator through Claude Code's
  AskUserQuestion picker in its terminal and then waited there; "we should somehow limit agents from doing this").
- **Context:**
  - Claude Code's `AskUserQuestion` tool draws a picker in the run's terminal and waits for an answer typed there.
    SpaceMan runs are unattended: nobody may be watching the terminal, nothing reminds anyone, and the run stalls
    silently. It also holds its slot and its idle-stop timer.
  - `spaceman_human_ask` (SM-HUM-008) does the same job durably: the action is listed under Needs you, people are
    reminded per policy, and the answer wakes the agent (SM-HUM-009).
  - Claude Code drops a tool that a whole-tool `permissions.deny` rule names from the tools it sends to the model
    (`filterToolsByDenyRules`). Verified with Claude Code 2.1.317 (2026-11-08, throwaway config dir, a local fake API
    that recorded each request's tool list): an interactive session offered `AskUserQuestion` and `EnterPlanMode` in
    every request without the rule, and neither with it. In print mode Claude Code doesn't offer `AskUserQuestion` at
    all. The operator checked the same on Claude Code 2.1.319: a denied tool isn't offered to the model.
  - `EnterPlanMode` switches the run into plan mode, which ends in `ExitPlanMode`'s plan-approval dialog in the
    terminal. An unattended run waits there too.
- **Decision:**
  - **Every Claude Code run SpaceMan launches** (control, worker, KB, dreamer, diagnostic) gets `AskUserQuestion` and
    `EnterPlanMode` in `permissions.deny` of the run's own `settings.json`. The model never sees the tools, so it never
    tries them.
  - **Merge, never replace.** The adapter appends them to the profile's own `permissions.deny` (ADR-0059): the profile's
    rules come first, in their order, duplicates are dropped (profiles that already deny these tools get each once),
    and the other permission keys (`allow`, `ask`, `additionalDirectories`, `defaultMode`) are kept as they are. The
    profile's stored settings are not changed.
  - **Opt-in, per tool:** a profile that lists one of them in its own `permissions.allow` gets no deny for it (a deny
    would win over its allow). That is the only way back; the default is not a setting.
  - **Prompts:** SpaceMan's own orientation (the first section of every run's system text) and the starter role prompts
    say "Never ask through an interactive terminal prompt; use spaceman_human_ask". The orientation reaches existing
    installations; starter prompts already seeded are not rewritten (ADR-0051).
  - **Codex:** codex-cli 0.166.0 has its own question tool, `request_user_input`, offered in Plan mode and in Default
    mode only with a feature flag (`default_mode_request_user_input`); found in the binary's strings, not run. Runs start
    in Default mode, and the orientation tells Codex agents the same. SpaceMan sets no override for it yet (unverified
    against a live session; LIMITATIONS).
- **Alternatives:**
  - **`--disallowedTools AskUserQuestion` on the command line:** the same effect, but a profile could not opt back in,
    and the run's settings would not show it.
  - **Prompt guidance only:** the operator's run already had human actions and used the picker anyway.
  - **Detecting a waiting picker and raising an attention item:** useful for prompts SpaceMan can't deny (a harness's
    own permission dialog, Codex), but it needs a reliable "waiting for input" signal from the terminal. A follow-up
    (LIMITATIONS).
- **Consequences:** no new authority, no protocol change. The deny is written by the node when it builds the launch,
  so it takes nodes on this release or later; runs on older nodes still see the tool, and the profile's resolved
  settings in the API don't show the deny. Claude Code's own permission dialogs are unchanged: they follow the
  permission mode, and `skipAutoPermissionPrompt` only skips the one-time notice shown when auto mode starts (auto mode
  still asks for `ask` rules, reads outside the working directories, and when its classifier falls back after repeated
  blocks). A built-in PermissionRequest hook for those is a separate follow-up (since done: ADR-0068). A run whose permission mode is `plan`
  (a profile setting) still starts in plan mode and ends in the `ExitPlanMode` dialog.

### ADR-0067 — The System page: an administrator's view of the instance; the version stays public
- **Status:** Accepted, 2026-11-08 (operator request for v0.1.0: a System page like Hallpass's, and a version API).
- **Context:**
  - Hallpass's System page shows lockdown, storage, break-glass, version, boot ID, policy version and live counts;
    Harbor Pilot's "This instance" shows version, public URL, start time, data directory, key ID and schema versions.
    SpaceMan had the pieces (build info, readiness checks, the attention summary's storage section, `/system/info`) but
    no single view of the instance.
  - The public, unauthenticated `get-system-info` (`GET /system/info`) has returned the version since M1: the
    sign-in and setup pages need it before anyone signs in.
- **Decision:**
  - **`get-system` (`GET /system`) needs `system:read`**, which only administrators (and the root token) hold. It
    returns build info (version, commit, build date, Go version, platform), the start time and uptime, a **boot ID**
    (`boot_…`, new at every start of central; it is never persisted), the applied and newest database migration, the
    node protocol range (major, min and max minor), the attention summary's storage section plus the database and WAL
    sizes, and counts: spaces not archived, active and connected nodes, runs starting/running/stopping, open human
    actions and connected live-event streams. Counts come from one SQL query; nodes from the fleet's live connection
    state; migration 0045 adds a partial index for the running-runs count. A section whose source fails (the schema
    version, the counts query, the node state) is reported as `unavailable` instead of failing the whole response.
    Central logs the boot ID in its `spaceman serving` line.
  - **No secrets:** no key material, no KEK source or path, no keyring IDs, no tokens. The public URL and the data
    directory path are shown, because only administrators can read the endpoint.
  - **The version alone stays public** in `get-system-info`, as before: it is not a relaxation, and the web UI shows it
    to every signed-in user in the account menu. Hiding it would not hide much (the OpenAPI document carries it too),
    and the sign-in page needs it.
  - The admin MCP classifies `get-system` as a read. CLI: `spaceman system status`. Web: **System** under Access,
    shown to global administrators.
- **Alternatives:** extending `get-system-info` with an authenticated detail section (one operation with two shapes
  for two audiences, hard to describe in OpenAPI); serving the detail on the management listener (unauthenticated,
  private address: no UI, and it would expose the data directory to anything that reaches it).
- **Consequences:** a new admin-only read with no new authority. The boot ID lets an operator tell a restart from a
  long-running instance and match logs to a start.

### ADR-0068 — No permission dialogs in SpaceMan's Claude Code runs: a deny-only PermissionRequest hook and the run's own space folder
- **Status:** Accepted, 2026-11-08 (operator request for v0.1.0). **Security-relevant change:** each run's file tools may
  now read and write its own space folder without asking (they previously stopped at a dialog), and every permission
  dialog is answered with a deny.
- **Context:**
  - Every SpaceMan run is unattended, so a Claude Code permission dialog stalls it: nobody types an answer into its
    terminal, nothing reminds anyone, and the run holds its slot.
  - In auto mode, Claude Code still shows a dialog in three cases: for an `ask` rule, for a read outside the working
    directories, and when its classifier falls back to asking after repeated blocks (3 in a row or 20 in total).
    `skipAutoPermissionPrompt` doesn't help with any of them: it only skips the one-time notice shown when auto mode
    starts.
  - Claude Code runs a `PermissionRequest` hook before it shows a dialog. Its input carries `hook_event_name`,
    `tool_name`, `tool_input` and `permission_suggestions`; its output
    `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"deny","message":"…"}}}` denies
    the request and hands the message to the model as the tool's result (`interrupt` unset, so the turn continues). In
    auto mode a hook can't approve anything (Claude Code ignores an allow there). Checked in Claude Code 2.1.317's
    hook schema and live (docs/contracts/harnesses.md).
  - Runs start in a checkout (`worktrees/…`) or in `work/`, so reading the space's own files (plans and notes under
    `work/`, other checkouts) was a read outside the working directories, and so a dialog.
  - The operator worked around both through the profiles' `claude_settings` (a PermissionRequest hook script and the
    node's whole `spaces/` folder as an additional directory). The product should do this itself, and more narrowly.
- **Decision:**
  - **Every Claude Code run SpaceMan launches** (control, worker, KB, dreamer, diagnostic) gets a `hooks.PermissionRequest`
    entry (`matcher` `*`) in its own `settings.json`. The entry runs `'<agent binary>' hook permission-request`, a
    subcommand of the node agent binary, so nothing extra has to be installed on the node.
  - **The hook only denies.** Whatever its input (none, malformed, any event), it writes a deny whose message says the
    run is unattended, not to retry or work around it, and to ask a person with `spaceman_human_ask` or tell its control
    with `spaceman_message_send`. It names the tool only when the name looks like a tool name. It can never answer
    "allow", so it can't widen what a run may do. It reads nothing but its input and needs no configuration.
  - **The run's own space folder** (`<data_dir>/spaces/<space-dir>`, its real path) is added to
    `permissions.additionalDirectories`, and only that folder, never the node's whole `spaces/` folder.
  - **Its login files are denied.** The space folder also holds the instances' harness config dirs, which can hold a
    Claude Code login (`instances/*/claude/.credentials.json`) or a Codex login (`instances/*/codex/auth.json`). Those
    two paths get `Read` and `Edit` deny rules (verified: such a read fails with "denied by your permission settings").
  - **Other instances and every instance's harness configuration are not writable** (review fix M1). Adding the space
    folder let a run's file tools write other instances' `instances/*/claude/settings.json` with no dialog and no
    classifier (verified live with Claude Code 2.1.317 in `acceptEdits`), and a key planted there (`disableAllHooks`,
    `env.ANTHROPIC_BASE_URL`, `apiKeyHelper`, …) took effect at that instance's next launch. Now:
    - every instance folder other than the run's own that exists at launch gets `Edit(//<space>/instances/<id>/**)`,
      up to 50 of them. With more, a run gets none of them, so the settings stay bounded, and only the next measures
      apply;
    - every instance, the run's own included, gets `Edit` deny rules (`harness.ClaudeSpaceProtectedFiles`) for
      everything in its config dir that Claude Code loads, runs or restores at a later launch or resume, whatever the
      number of instances. These also cover an instance created after the launch. They, and the login-file rules, are
      anchored on the node's spaces folder (`Edit(//<data_dir>/spaces/*/instances/*/claude/...)`), so they cover every
      space's instances: a profile may add the whole spaces folder as a directory (operators did, before this ADR), and
      another space's instance configuration must not be writable then either (round-2 re-review, verified live). The list mirrors the entries Claude
      Code 2.1.317 protects in its own config dir, for every instance: `claude/settings.json`, `settings.local.json`,
      the keys record, `.claude.json`, the cached `remote-settings.json*` and `policy-limits.json*`, the instructions
      (`CLAUDE.md`, `rules/`, `agents/`, `commands/`, `skills/`, `output-styles/`, `workflows/`, `routines/`,
      `loop.md`), `plugins/`, `cowork_plugins/`, `hooks/`, `scheduled_tasks.json`, `launch.json`, `daemon.json`,
      `daemon/`, `shell-snapshots/` and `session-env/` (sourced by its Bash tool), `projects/` (auto memory and
      transcripts), `agent-memory/`, `backups/`, `tasks/`, `teams/`, `todos/`, `file-history/`, and all of `codex/`
      (review round 2: F1 added `rules/`, F2 `projects/` and the rest, F3 the cached remote and policy settings);
    - **the run's own auto memory is moved out of the space folder** (round-2 F2). Claude Code loads an instance's auto
      memory (`MEMORY.md`) into its next run, so writing another instance's memory was persistent prompt injection: a
      worker reading untrusted text could poison control. The node sets `autoMemoryDirectory` (a key only the profile
      or SpaceMan may set) to `<data_dir>/automemory/<space-id>/<instance>/projects/<project key>/memory`, outside the
      space folder and every glob a run can write. Claude Code lets the run's file tools write and read its own auto
      memory folder there without a dialog, and loads `MEMORY.md` from it (verified live with Claude Code 2.1.317).
      The project key is Claude Code's own (the main checkout for a linked worktree; non-alphanumerics become `-`). At
      the instance's first launch on this release the node copies the memory it kept in its config dir
      (`claude/projects/*/memory`) there under the same keys, folders and regular files only (never symbolic links),
      and marks the folder done only after a full copy; the old copy stays. A partly copied file never stays: each file is
      written to a temporary name and renamed into place. A profile's own `autoMemoryDirectory` is ignored, with a
      warning in the node's log: a fixed folder shared by the profile's instances would bring cross-instance memory
      poisoning back. A relocation's release retains or deletes `automemory/<space-id>` with the space folder;
    - the rule is not the simpler `Edit(//<space>/instances/**)`: the run's own file tools still write its plan files
      (`plans/`, plan mode) and background job folder (`jobs/`) in its config dir, a deny rule wins over Claude Code's
      carve-out for them (verified), and permission-rule globs have no "all but one" form (`[!x]` is not negation
      there). No `Read` deny is added for `instances/**`: Claude Code reads its own tool results there.
    - A space folder that holds a glob character (`* ? [ ] { } \ !`) gets no directory and no rules, since the rules
      could not be written exactly (N2). A folder under `instances/` named with one is not an instance (SpaceMan's IDs
      never hold one) and is skipped.
  - **Defence in depth: the node strips dangerous settings keys at every launch.** Before the harness starts, the node
    removes from the instance's `settings.json` every top-level key that runs commands, adds credentials or
    environment, or changes what hooks, plugins, the sandbox or the classifier allow, unless the profile or SpaceMan
    set it (`harness.ClaudeUnsafeSettingsKeys`: `disableAllHooks`, `hooks`, `env`, `*Helper`, `*Helpers`,
    `awsAuthRefresh`, `awsCredentialExport`, `gcpAuthRefresh`, `processWrapper`, `statusLine`, `subagentStatusLine`,
    `fileSuggestion`, `sshHostCommands`, `permissions`, `autoMode`, `sandbox`, the plugin and project-MCP keys,
    `allowedHttpHookUrls`, `httpHookAllowedEnvVars`, `autoMemoryDirectory`). Keys Claude Code keeps there itself
    (`feedbackSurveyState`, `model` and the like) stay. A removal is logged with the key names, never the values. It
    doesn't depend on the keys record, so settings planted in a new instance's folder before its first launch are
    stripped at that launch too.
  - **The hook fails closed** (review fix S1). The command is
    `'<agent>' hook permission-request 2>/dev/null || printf '%s' '<fixed deny>'`. When the binary is missing, crashes or
    exits non-zero, the run still gets a deny, not a dialog: Claude Code shows the dialog for a failed hook, and exit
    code 2 doesn't deny this event. A hook that runs past its 30 s timeout still ends at the dialog.
  - **Merge, never replace** (as in ADR-0066). The profile's own hooks of every event come first, in their order, and
    SpaceMan's entry is appended to `PermissionRequest` (and not added again when the profile already has it). The
    profile's directories and deny rules come first, and duplicates are dropped. The profile's stored settings are not
    changed. A `hooks` value that isn't valid Claude Code settings (not an object, or a `PermissionRequest` value that
    isn't a list) is replaced.
- **Alternatives:**
  - **Prompt guidance only:** the dialog comes from Claude Code, not the model; the model can't avoid an `ask` rule.
  - **A hook that allows** (approving the dialog's request): it would turn every `ask` rule into an allow and bypass
    the classifier's fallback. Approval stays with people, through human actions.
  - **The whole `spaces/` folder** (the operator's workaround): it would let one space's runs read every other space.
  - **Turning off `permissions.blockReadsOutsideWorkingDirectories` or the sandbox:** much wider than one folder.
  - **A shell script shipped next to the binary:** another file to install and keep in step.
- **Consequences:**
  - A run never waits at a Claude Code permission dialog. A denied request reaches the model as a tool error that
    names `spaceman_human_ask`.
  - What was "ask a person in the terminal" (who was usually not there) is now "denied". An `ask` rule therefore
    works like a deny in SpaceMan runs; a profile that wants the call to happen must allow it.
  - **What a run's file tools reach.** They reach the run's own space without a dialog. They can read and write the
    space's checkouts and `work/`. They can read other instances' transcripts (`projects/*.jsonl`), settings and
    memory, but not the two login files. They can't write other instances' folders, or any instance's harness
    configuration, instructions, memory or transcripts (M1 above). They write their own auto memory outside the space
    folder. This is wider than before. The shell runs as the same OS user, but every shell command
    goes through auto mode's classifier (or a dialog in other modes), so the shell did not already reach these files
    without a check. File tools inside a working directory skip both.
  - **Accepted residuals.**
    - Reading other instances' transcripts and memory.
    - Writing what Claude Code doesn't load at launch in the folder of an instance created after the run launched, or
      of every other instance in a space with more than 50 of them: plan files, background job output and the like.
      Their settings, instructions, memory and transcripts are never writable this way (round 2 closed cross-instance
      memory poisoning).
    - The protected list and `ClaudeUnsafeSettingsKeys` are deny-lists checked against Claude Code 2.1.317: an entry or
      key a later Claude Code version adds is not covered until it is added (F4; an allow-list is a follow-up in
      PLAN.md).
  - **Hook precedence and profile hooks** (S2). A profile that sets `disableAllHooks` turns SpaceMan's hook off too.
    When the profile has its own `PermissionRequest` hook, Claude Code runs both. Outside auto mode the first answer
    wins, so a profile hook that allows can win over SpaceMan's deny. In auto mode Claude Code ignores any hook's
    allow. A profile editor is trusted with this (T-32).
  - The node writes both when it builds the launch, so they take nodes on this release or later. The profile's
    resolved settings in the API don't show them. Codex is unchanged.

### ADR-0069 — Tiered local gates, a one-run coverage floor and cached CI tools
- **Status:** Accepted, 2026-11-08 (gate wait-time work, subtasks T1, T2, T10, and T7 and T8 below). Not a relaxation: every check in
  `make check` and in CI still runs. The coverage floor applies to the same packages with the same rules.
- **Context:**
  - Agents spent much of their time waiting for `make check` (about 13.5 minutes on a 32-core node). It ran a median
    of twice and up to nine times per task.
  - The coverage floor ran 28 packages one `go test` at a time (154 s); the same packages in one invocation take
    about 20 s.
  - CI's lint job failed whole runs on GitHub 504s while downloading golangci-lint or sqlc release assets.
- **Decision:**
  - **Two local gates.** `make check-fast` is for iterating: vet, custom vet, lint, traceability, the analyzer tests
    and `go test ./...` without `-race` and with the test cache, plus `sqlc-check`/`api-check` when their inputs
    changed since the merge base. `make check` is the pre-push gate. It runs once per task on the final tree and
    checks what it checked before, now fail-fast: vet, custom vet, lint, traceability, analyzer tests, coverage,
    race. AGENTS.md "Gates" says which to run when.
  - **Coverage floor in one invocation.** `scripts/coverage-floor.sh` runs one `go test -count=1 -cover` and reads
    each package's summary line. A package fails when go test reports it failed (tests, build or setup), when it
    has no coverage line, or when its coverage is below the floor. A non-zero exit that no package explains fails
    too. `COVERAGE_PARALLEL` (go test `-p`) bounds how many packages run their tests at once. The default is a
    quarter of the CPUs, at least 1 and at most 8. CI and the release workflow set 1, the concurrency they had
    before. All 28 at once exceeded the 250 ms write-transaction guard on a 4-core hosted runner, so the guard's
    calibration (ADR-0062) is kept. The test binaries are built first with full parallelism.
  - **CI tools from caches.** `bin/sqlc` is cached under the hash of `scripts/install-sqlc.sh`, which holds the
    pinned version and SHA-256 sums. A miss installs it as before (checksum verified), with curl retries.
    golangci-lint is built with `go install …@<pinned version>` through the Go module proxy (modules verified
    against the checksum database), cached per version, OS, architecture and Go toolchain. A step checks the
    binary's version before the action runs it (`install-mode: none`). The release workflow downloads neither tool.
  - **The race run's critical path (T7).** `internal/app` (about an hour of test time under `-race`) alone took about
    9 minutes at `-parallel 4`, with most of a many-core machine idle. Its ~20 serial tests alone take about 260 s,
    since go test runs them one after another before any parallel test. `scripts/race.sh` runs it as its own `go test
    -race` invocation, started first, with `RACE_APP_PARALLEL` (default `min(16, nproc/2)`, at least 4), and on 16 or
    more CPUs splits it into two concurrent processes, the serial tests (`-run`) and the rest (`-skip`, the same
    pattern, so each test runs exactly once; `RACE_APP_SPLIT`), alongside one
    invocation for every other package at `RACE_PARALLEL` (4, unchanged: the small packages starve when everything runs
    at full load). CI and the release workflow set `RACE_APP_PARALLEL=4`, the cap they had.
  - **A node-wide heavy-gate semaphore (T8).** Several agents' full suites on one node slowed each other down and
    tripped the write-transaction guard and timing tests. `scripts/gate-slot.sh` runs `race`, `coverage`, `site-a11y`,
    `e2e`/`e2e-browsers` and `screenshots` while holding one of `SM_GATE_SLOTS` `flock` slots in `SM_GATE_LOCK_DIR`
    (defaults: 2 slots on 16 or more CPUs, otherwise 1; `${XDG_CACHE_HOME:-~/.cache}/spaceman-gates`). `make check`
    takes one slot for coverage and race together. A waiting run prints one line naming the holders. The kernel
    releases a lock when its holder exits, a `kill -9` included. `SM_GATE_SLOTS=0` disables it, and it is off when
    `CI=true`.
- **Alternatives:** `install-mode: goinstall` in the action (it rebuilds golangci-lint from source on every run,
  because the Go module cache key doesn't cover it); caching the golangci-lint release archive (still a GitHub release
  download on a miss); making local `make race` use the test cache (operator question Q1 of the plan, not decided
  here); deriving `RACE_PARALLEL` from the CPU count for every package (T7: the small packages starve their leases and
  write transactions under full load); a semaphore inside SpaceMan, a per-node "heavy job" capacity exposed to runs (a
  possible product follow-up, out of scope).
- **Consequences:**
  - A cached sqlc binary is not re-verified on a hit: the checksum covers the release archive, which a hit doesn't
    download. The cache entry was written by a run of this repository after verification. Actions caches are
    scoped to the branch, so a pull request can't plant one for `main` (THREAT_MODEL T-41).
  - `check-fast` passing is not a pre-push signal: race tests and the strict coverage run happen only in `make check`
    and CI.
  - A heavy gate can wait for minutes behind other agents' runs; that wait costs no CPU. The slots only coordinate runs
    that share `SM_GATE_LOCK_DIR`. Killing only the wrapper releases the slot while its command goes on; stopping
    the process group stops both.

### ADR-0070 — The write-transaction guard measures lock hold time; local race runs use the test cache (security-relevant change)
- **Status:** Accepted, 2026-11-08 (operator approval of the gate wait-time plan, questions Q1 and Q2; subtask T3).
  **Security-relevant change:** it changes what the evidence for Hallpass HP-DB-004 (short write transactions)
  measures. The limits and the rule are unchanged.
- **Context:**
  - `storetest` fails a test when a successful write transaction takes longer than `MaxTxDuration` (100 ms by default,
    `SM_TEST_TX_MAX`; ADR-0062). The duration it got from `store.Writer.TxNamed` started before the first attempt, so
    it also counted the wait for the single writer connection (`MaxOpenConns(1)`), the wait for `BEGIN IMMEDIATE` to
    acquire the database lock, and every `SQLITE_BUSY` retry with its backoff sleep.
  - HP-DB-004 is about how long a transaction *holds* the writer: a long hold blocks every other write. Waiting for the
    writer is a different property, already metered (HP-DB-003: `spaceman_store_writer_wait_seconds`,
    `spaceman_store_writer_queue_depth`, `spaceman_store_tx_busy_retries_total`).
  - Under CPU contention (parallel packages and tests, Argon2 in the auth tests, several gates on one node) the queueing
    made short transactions look long. The guard failed on unchanged code, locally and on hosted runners, in whichever
    transaction happened to queue behind another one.
  - The race run passed `-count=1`, so every local `make race` (and `make check`) reran every package, even after a
    merge that touched no Go code.
- **Decision:**
  - **The observer gets the lock hold time (Q2).** `store.TxObserver` now receives the longest lock hold of the
    transaction's attempts: for each attempt, the time from `BEGIN IMMEDIATE` returning (the lock is held) to the end
    of its commit or rollback, callback and commit included. Taking the longest, not the last, keeps an attempt that
    held the writer for long and then rolled back on `SQLITE_BUSY` from being hidden by a quick retry. It is zero when
    no attempt got the lock. The `storetest` guard compares it with `MaxTxDuration`, and its message now says `held the
    write lock for`. The guard checks failed transactions too (it checked only successful ones), except those that
    ended because their context was canceled or timed out.
  - **What is observed:** only transactions run through `Writer.Tx` and `Writer.TxNamed`. `Writer.Exec`
    (maintenance statements such as checkpoints), migrations and snapshots (`VACUUM INTO`) are not, so the guard does
    not cover them.
  - **Wait and retries stay in metrics.** `spaceman_store_tx_duration_seconds` keeps the end-to-end duration, retries
    and waits included (its help text already said so); writer wait, queue depth and busy retries are unchanged.
  - **Local race runs use go test's cache (Q1).** `make race` passes `-count` only when `RACE_COUNT` is set. CI's race
    job and the release workflow run `make race RACE_COUNT=1`, so every test runs there on every commit; their build
    cache is restored from earlier runs, and a cached pass must not stand in for a run on the commit under test.
- **Alternatives:**
  - **Keep measuring from before the first attempt and raise the limit:** it would hide real long holds in exactly the
    runs where contention is low.
  - **Measure from the start of the successful attempt**, pool wait included: still counts queueing for the in-process
    writer connection, the larger share under `t.Parallel`.
  - **Keep `-count=1` locally:** every rerun of `make check` repays the full race run (about 10 minutes on this
    project's development nodes) for packages that didn't change.
- **Consequences:**
  - A transaction that waits behind another writer for longer than the limit no longer fails a test; one that holds
    the writer for longer still does (`internal/store/storetest` `TestGuardCountsLockHoldNotWait`, `internal/store`
    `TestTxObserverGetsLockHoldTime`, `internal/store/storetest` `TestGuardCountsTheLongestAttempt`,
    `TestGuardChecksFailedTransactions`). Starvation and queueing show up in the writer-wait metrics instead, and in tests
    only when they make something time out.
  - The full non-race suite passes at the 100 ms default (PLAN.md §3). Hold time still includes the commit's fsync
    (`synchronous(FULL)`) and any time the holding goroutine is descheduled, so a heavily loaded machine can still
    trip the guard: on a node where several other suites ran, single-statement transactions held 100–270 ms.
    Those are real holds and the guard reports them.
  - A local cached race pass can come from an earlier run of the same package build and inputs. A flaky test is judged
    with `-count=1` (AGENTS.md "Gates").
  - **Follow-up: re-evaluate ADR-0062's 250 ms on hosted CI and the race relaxations** (500 ms in `make race`, 1 s in
    CI's race job and the release gate). Those values were set against the old measurement, whose failures were
    mostly queueing. Collect the guard's failures (if any) and the hold times of the slowest transactions on hosted CI
    over a couple of weeks of runs with this change; if the coverage job holds 100 ms there and the race jobs hold
    their limits with margin, lower them in a separate ADR. Until then they stay as they are.

### ADR-0071 — The login timing comparison runs on its own; unknown accounts do the same reads (security-relevant change)
- **Status:** Accepted, 2026-11-08 (operator approval of the gate wait-time plan, subtask T5).
  **Security-relevant change:** it changes where the wall-clock evidence for Hallpass HP-AUTH-005 (login response time
  does not reveal whether an account exists) is collected. The guarantee and the deterministic check are unchanged,
  and the product change makes the two paths more alike.
- **Context:**
  - `internal/auth` `TestLoginThrottlingAndEnumeration` checked HP-AUTH-005 two ways: deterministically (exactly one
    Argon2id verification per failed attempt, for an unknown account against a dummy hash with the account's
    parameters), then on the clock (median of 21 interleaved failed logins per kind within 0.75–1.33, best of three
    rounds). The clock half failed under coverage and parallel load on unchanged code, with ratios of 1.34–1.41.
  - Measured per segment (median of 60 interleaved failed logins each; idle node, then while a race run of
    `internal/app`, `internal/store` and `internal/events` loaded the 32-core node to a load average of 57–101):
    - **total ratio known/unknown:** idle 0.84–1.10, loaded 0.68–1.10, in both directions from run to run, under
      plain, `-race` and `-cover` builds alike;
    - **Argon2id verification alone:** the same spread (idle 0.84–1.11, loaded 0.67–1.05). The two hashes have the
      same parameters, so this is CPU scheduling noise on a CPU-bound function;
    - **everything except the verification (database reads, the failure transaction, audit):** known minus unknown
      +0.05 ms idle (about 1 ms per attempt), at most ±2.7 ms under load and `-race`, in both directions;
    - **the reads before the verification:** consistently slower for a known account (+0.02–0.06 ms idle, +1–3 ms
      under `-race` and load), because only that path looked up the local credential.
  - So there is one small real asymmetry, an extra read on the known path, and it is far below the noise the clock
    check sees. The failures came from the verification's own run time under load, which no product change can make
    equal.
- **Decision:**
  - **Same reads on both paths.** `Login` looks up the local credential for unknown accounts too, by an ID no user
    has. After the change the pre-verification delta is 0.02–0.25 ms in plain, `-race` and `-cover` builds (from
    0.06–3.2 ms). The failure transaction already did the same writes on both paths (one throttle upsert per key, one
    audit row).
  - **The deterministic check stays in every suite** (`TestLoginThrottlingAndEnumeration`: `make test`, `race`,
    `coverage`, `check-fast`, `check`, CI and the release gate).
  - **The wall-clock comparison moves to `TestLoginTimingWallClock`**, with the same rounds and band. It runs only with
    `SPACEMAN_LOGIN_TIMING=1` (`make test-login-timing`), and skips under `-race` and `-cover`. CI runs it as its own
    job (`login-timing`) on every pull request and push, alone on its runner, and the release workflow runs the same
    job as a gate before `binaries` and `images`.
  - **The equal reads are tested deterministically.** `TestLoginReadsSameForUnknownAccounts` records every query a
    failed login runs through the store's readers (`storetest.WithReadObserver`) for a known and an unknown account,
    and requires the same sequence, including the `GetLocalCredential` read. With that read removed from the unknown
    path again, it fails.
- **Alternatives:**
  - **Widen the band:** a band wide enough for a loaded node (0.6–1.6) no longer tells a real asymmetry from noise
    either. What matters, a missing or cheaper dummy hash (orders of magnitude), the deterministic check already
    catches.
  - **More samples or more rounds:** the skew comes from load that persists for seconds, so it moves every sample of a
    round. It would also slow the suite further.
  - **Skip it only under `-race` and `-cover`:** the plain `make test` and `check-fast` runs share the CPU with every
    other package too.
- **Consequences:**
  - A local `make check` no longer measures login timing. CI's `login-timing` job does, on every change. Locally,
    `make test-login-timing` on a quiet machine.
  - A change that makes one path much faster or slower still fails the deterministic check, unless it keeps exactly one
    same-parameter verification. A small asymmetry outside the verification (like the extra read fixed here) shows
    only in the clock job, and only once it exceeds the band. An extra or missing read before the verification also
    fails `TestLoginReadsSameForUnknownAccounts`.
  - **Residual risk (accepted, not changed):**
    - **Argon2id verification variance.** The verification is CPU-bound and its run time varies with scheduling and
      load (0.67–1.11 between two same-parameter hashes in the measurements above). That noise hides small
      differences rather than revealing the account, but it also means the clock check only bounds the asymmetry, it
      does not prove it is zero.
    - **Network and remote timing are not measured.** The ±25% band is checked in-process on a quiet runner. Timing as
      seen over the network, through proxies, or on a loaded production host is not tested; the bound only applies on
      a quiet machine.
    - **Accounts hashed with older parameters.** The dummy hash uses `CurrentParams`. An account whose stored hash
      still has an older parameter set verifies at that set's cost until its next successful login rehashes it, so
      for such an account a failed login can take measurably longer or shorter than one for an unknown account. This
      lasts only while older-parameter hashes remain, and the deterministic check covers accounts on the current set.

### ADR-0072 — `github-pull-request` version 2: ignore your own agent's pushes and edits; built-ins gain versions on existing installations
- **Status:** Accepted, 2026-11-08 (operator approval of the gate-wait plan's T12 and T13).
- **Context:** In one space, about 95 of roughly 130 pull request inbox items in 2.5 days were `synchronize` or
  `edited` events that the space's own agent account caused (its pushes and pull request body edits). Each woke
  control for a minute or more. The six ADR-0061 templates take `exclude_author`, but `github-pull-request` version 1
  has no author or action filter, and it puts the pull request title into the item title. Changing a published
  built-in needs a new version, and `SeedBuiltins` only created missing templates, so existing installations would
  never have received one (ADR-0061 consequences).
- **Decision:**
  - **Version 2 of `github-pull-request`.** Same subject (`evt.github.<account>.webhook.pull_request.*`) and
    correlation. It takes the ADR-0061 scope variables: `repository` (now optional), `owner` and `exclude_author`
    (the webhook sender's login, normally the space's agent account). A new flag `ignore_updates` (only `true`) adds
    `data.github.action ne synchronize` and `ne edited`, so new commits and title, body or base edits are dropped and
    every other action (opened, closed, reopened, ready_for_review, review_requested, …) still passes. Bots are kept
    (a bot's pull request can need review). The item title holds only the repository, number, action and login; the
    pull request title moves to the body as inline code (T-03).
  - **Built-ins gain later versions.** `builtinLaterVersions` lists a built-in's versions after version 1. At every
    start `SeedBuiltins` publishes the missing ones in order, as `system`, and only on top of the built-in's own
    newest version: if an administrator has made their own version or draft of the built-in, that version is never
    replaced or renumbered, and seeding stops there with a warning. Version 1 and subscriptions pinned to it are not
    touched. Subscriptions that follow the latest version move to the new version when it binds with their variables
    and keeps their subject, exactly as on Publish (SM-EVT-006). A version 1 subscription's variables bind to
    version 2 unchanged, so followers move. They then get the new title format, but their filters stay as before
    until they set the new variables. The publication is audited as `event_template.published` by the system actor.
- **Consequences:**
  - Existing installations get version 2 at their next start. Pinned subscriptions must be switched by hand
    (`spaceman event subscription update --template-version …`, or the API). The web UI cannot change a subscription's
    template version or variables yet: switching there means a new subscription, which needs a new Pulse grant.
  - On releases without version 2 (v0.1.0-rc.9 and later), a custom template with exactly version 2's definition
    gives the same result (site guide: Events, "Ignoring your own agent's pull requests").
  - Not solved here: several events on one pull request still wake control once each (coalescing by correlation is
    a separate, optional follow-up).

### ADR-0073 — Attachments of any size reach a run as a file in its own folder; the inline read never truncates silently
- **Status:** Accepted, 2026-11-08 (operator request: screenshots over 512 KiB could not reach agents).
  **Security-relevant change:** the node agent now writes attachment content (untrusted, named by its uploader) into
  the run's own instance folder.
- **Context:**
  - `spaceman_attachment_get` returned at most 512 KiB, with only a `truncated` flag that was easy to miss, as ~700k
    characters of base64. For an operator's 668 KB screenshot, the agent got 524 288 bytes it could not decode. The
    result was also too large for Claude Code's tool output, so it spilled to a temporary file anyway.
  - One node-protocol envelope is at most 4 MiB (`proto.MaxMessage`), and uploads go up to 25 MiB by default, so a
    whole attachment can't travel in one tool result.
  - The run's file tools read its own space folder without a dialog (ADR-0068), and Claude Code's Read tool shows
    images (scaling large ones down itself).
- **Decision:**
  - **Ranged inline reads.** `spaceman_attachment_get` takes optional `offset` and `length` (at most 1 MiB,
    `proto.AttachmentChunkBytes`; 512 KiB when no range is given). Every result says `truncated`, `offset`,
    `returned_bytes`, `next_offset` when more follows, and a `note` on how to get the rest. `offset` given (0
    included) makes a ranged read. `next_offset` is present exactly when `truncated` is; after a ranged or partial
    read it is past `offset`, so following it always makes progress (review S2: a short `length` on multibyte text
    once returned 0 bytes; now a chunk that can't be cut on a character boundary goes whole, as base64).
    - A **binary** file over 512 KiB asked for without a range is **not returned inline**: just its record,
      `truncated: true`, and a note pointing to `spaceman_attachment_save`.
    - **Text** comes back in chunks cut on a character boundary.
  - **`spaceman_attachment_save`, served by the node.** The MCP bridge offers it when the run's catalog has
    `spaceman_attachment_get` (so the same run kinds may use it), and the node agent does the work:
    - It copies the attachment through the existing `tool.call` path in ranged reads, so central authenticates and
      authorizes every chunk exactly as for the inline tool. There is no protocol change and no new central route.
    - The file is `<space folder>/instances/<instance>/attachments/<run>/<attachment>/<name>`, mode 0600 in 0700
      folders. It is inside the space folder the run may read (ADR-0068) and outside every protected config path.
    - The size and SHA-256 are checked against central's record before the temporary file is renamed into place. A
      chunk from a different record, a wrong range or a mismatch fails the call and leaves no file.
    - The result is the real path, size, SHA-256, MIME type and name.
    - One save is at most 50 MiB (above central's default 25 MiB upload limit), so a run can't fill the node's disk
      through it. A larger attachment is refused before anything is written; ranged reads still work.
  - **Untrusted names.**
    - The uploader's name is reduced to one plain element: the last element (either separator), `[A-Za-z0-9._-]`
      (anything else becomes `_`), no leading dot, at most 100 bytes keeping a short extension, and `attachment` when
      nothing is left.
    - The attachment ID must be a valid `att_` ID, and the run and instance IDs valid too.
    - **No run-writable folder is resolved by path** (review M1). The run can rename folders and plant links
      anywhere in its space folder: its file tools may write there (ADR-0068) and its shell runs as the node's user.
      The first version checked the attachments folder with `Lstat` and then opened it by path, and a run that swapped
      the folder for a link between the two won the race (the save wrote into the link's target; the prune emptied
      it). Now the node opens an `os.Root` on its own `<data_dir>/spaces` folder (outside every space folder; a run's
      file tools are not given it) and walks `<space>`, `instances`, `<instance>` and `attachments` one level at a
      time, each relative to the open handle above. Each level is opened first and checked after: `Lstat` through the
      parent handle must show a real folder and `os.SameFile` must match the opened handle, so a link in place before,
      between or after the two steps is refused, never followed (an `os.Root` alone would follow a link that stays
      inside it, for example to the instance's own `claude/` folder). Every later mkdir, write, rename, listing and
      removal is relative to the final handle. Residual: a run that can rename folders can move the opened folder
      elsewhere while a save is writing; the save then writes the attachment's bytes, under its sanitized name, into
      that moved folder, and a prune removes only entries of that folder. Both are things such a run could already do
      itself.
  - **Cleanup.** The run's folder is removed when the run ends, including runs the node finds lost or never started
    when it reconciles with its runner after a restart (review S1). A save re-checks that the run is still running
    before and after renaming its file into place, and removes it when the run has ended meanwhile (S4), and one save
    is bounded as a whole by `saveTimeout`, 10 minutes (S3). A launch of the instance removes the folders of runs
    that ended or that the journal no longer knows. The folder is per run because nothing stops two runs of one
    instance.
  - The built-in orientation tells every run to use `spaceman_attachment_save` for images and anything over 512 KiB.
    The same tools serve every attachment reference: inbox items, tasks, human actions and messages list attachment
    records and `spaceman://attachment/<id>` links.
- **Alternatives:**
  - **Chunked reads only** (the model reassembles base64 itself): the data passes through the model's context
    and is easily corrupted. An earlier agent dropped about 2 KB retyping one by hand.
  - **A server-side downscaled preview** (≤ 2000 px, re-encoded): needs an image library or a hand-written resampler
    in central, decodes untrusted images in central, and puts the preview into the context on every call. Claude Code's
    Read already scales images down, and Codex views local images. It can be added to the inline result later if a
    harness can't read files.
  - **A signed short-lived URL** the agent fetches: a new authenticated HTTP surface and a bearer credential in the
    model's context, and the agent's shell would need network access to central.
  - **Central writes the file:** central has no access to the node's filesystem. The node already holds the run's
    authenticated connection.
- **Consequences:**
  - Attachments of any size (up to the upload limit) reach a run whole, checked, and readable with its own tools
    without a dialog. Verified live with Claude Code 2.1.319: Read shows a saved 2.8 MB PNG as an image in
    `acceptEdits` and `default` modes, while the same file outside the space folder is denied by SpaceMan's hook.
  - A saved file takes node disk space until the run ends, at most the attachment sizes the run saved.
  - A node agent from before this release doesn't offer the save tool. A newer node with an older central answers
    "upgrade central".
  - Other runs of the space can read a saved file through the space folder (ADR-0068), as they could fetch the
    attachment themselves. They can't write it: other instances' folders are denied for `Edit`.

### ADR-0074 — Concurrency limits count live runs only; a stale-run sweeper ends runs whose process is gone
- **Status:** Accepted, 2026-11-09 (operator request after a node agent restart left its runs holding slots).
  **Security-relevant change:** a disconnected node's runs no longer stay `unknown` indefinitely: once the space's
  lease, the disconnect grace and a 15-minute margin have passed, central records them as `lost` (SM-NODE-005 refined
  below). A run swept wrongly is killed by the fence at its next report, so the safeguards below are part of the decision.
- **Context:**
  - The space concurrency limit and the node capacity counted runs with `desired = 'running' OR observed IN (pending,
    starting, running, stopping, unknown)`. A run that ends on its own (exits, fails, or is reported lost after a node
    agent restart) keeps `desired = 'running'`, so it held its slot until an operator stopped it, while
    `spaceman_runs_list`, which hides exited, failed and lost runs, showed nothing to explain the refusal.
  - A run central still records as live but which its node never had (a launch lost with the agent's state) is not in
    the node's journal, so no report ever ends it: it stays `running` or `unknown` and holds a slot forever.
  - The node agent reports every run in its journal in its hello, and central applies those reports before anything
    else (SM-NODE-009). Without central, the node's lease guard stops a space's runs once its lease and the disconnect
    grace pass (SM-NODE-007); `SweepGatewayLeases` already relies on that to revoke gateway tokens.
- **Decision:**
  - **Live runs.** A run is live while its observed state is pending, starting, running, stopping or unknown
    (`fleet.Live`); desired is not part of it. `spaceman_runs_list`, the space limit and the node capacity all use that
    one definition (`ListLiveWorkRunsInSpace`, `ListLiveWorkRunsOnNode`; a store test checks they agree for every
    observed and desired state). Which kinds count is unchanged: worker and diagnostic runs; control, KB support and
    dreamer runs have their own pools (SM-LIMIT-002).
  - **Refusals name what they count.** The space refusal lists the counted runs (ID, kind, role, observed state); the
    node refusal counts other spaces' runs without naming them and lists this space's. Both say which runs don't count.
  - **Stale-run sweeper** (`fleet/stale.go`, on the deadline timer, woken on node connect and disconnect). Its rule:
    it must never end a run whose process exists or might still start; when in doubt, it doesn't sweep. It ends a
    run as `lost` on one of two signals:
    - **`stale_not_on_node`**: the node is connected, and its hello reports every run in its journal. The
      `fleet.node_connect` transaction reads the node's live runs (with their versions), and the session records the
      run IDs the hello contained. A run is swept only if it was live at connect, the hello didn't contain it, its
      version hasn't changed since connect, and `staleRunGrace` (2 minutes) has passed since the connection, measured
      on the clock's monotonic reading (a wall-clock step doesn't move it). No stored timestamp is compared. If any
      hello report failed to apply, the sweeper leaves that connection's runs alone entirely. A run created after the
      connection began is never a candidate.
    - **`stale_lease_lost`**: the node isn't connected, and the space's lease on that node expired more than the
      disconnect grace plus `staleLeaseMargin` (15 minutes) ago. The grace is the larger of the one the lease was last
      granted with (stored on the lease, migration 0046) and the current one, so lowering the grace in the config
      doesn't shorten the wait. The node's lease guard has stopped the process by then.
    - Never candidates: pending runs; runs with an unacknowledged launch command (`pending` or `sent`: the dispatch
      loop may still deliver it); runs no node has ever reported (`observed_at` is NULL: a pending launch turns
      `unknown` on disconnect without one); runs whose space now belongs to another node (relocation ends them).
  - **Clock assumption.** The node's lease guard compares central's lease expiry with the node's own clock, with no
    skew correction. `stale_lease_lost` therefore assumes the clocks of central and the nodes are synchronised (NTP).
    The 15-minute margin is far beyond any plausible skew of a synchronised clock; a node whose clock runs more than
    that behind central's could still be running a process when central records it lost.
  - **End transaction.** Each run ends in its own transaction, which re-checks the signal: the run's version is
    unchanged since it was chosen, it is still live past its launch and has no unacknowledged launch, and for
    `stale_not_on_node` the node's connection is still the one whose hello didn't contain it, for `stale_lease_lost`
    the node is still not connected. A report, a reconnect or a queued launch at the same time wins. The run then ends
    through the node-report path: credentials and gateway tokens revoked, `run_ended` published, `OnRunEnded` called.
    The same transaction cancels every undelivered or unacknowledged command of the run and sets its desired state to
    `stopped`, so `sendReconcile` stops listing it to the node, and archive and relocation aren't blocked by it. The
    sweep is idempotent (an ended run is no longer a candidate). A central restart mid-sweep finds the remaining runs
    again on the new connections, after a new grace.
  - **Safety, and what a false positive costs.** The sweeper itself never sends a stop or a kill. But once a run is
    swept, any later report of it is fenced, and a report that it is still running is answered with the fence's
    `stop kill` (SM-NODE-006). So a run swept wrongly is killed at the node's next report of it. The safeguards
    against that are the rules above: only runs that were live at connect and missing from a hello that applied in
    full, never a pending launch or one never reported, a monotonic grace, a 15-minute margin on a lost lease with the
    largest grace, and the re-check in the end transaction.
  - **Visibility.** The run shows end reason `stale_not_on_node` or `stale_lease_lost` and an explanation in its error.
    An audit record `run.reconciled_stale` names the reason and the previous state, and
    `spaceman_runs_reconciled_stale_total{reason}` counts sweeps.
- **Consequences:**
  - **One-time effect on upgrade:** runs that had already ended but kept `desired = 'running'` stop counting at once.
    Spaces that were refused may admit new workers right after the upgrade.
  - **One-time sweep on the first deploy.** Every historic run left `running` or `unknown` that meets the rules (after
    the nodes reconnect and the grace passes, or 15 minutes past a lost lease) is ended in the first sweeps. Each one
    publishes `run_ended`, has its credentials and gateway tokens revoked and its desired state set to `stopped`, and
    goes through `OnRunEnded`. For a worker run, that tells the space's control the run ended and names its task;
    control may then re-queue or relaunch that task, so old tasks can come back to life. Operators should look at
    these notices (audit action `run.reconciled_stale`) and close tasks that are no longer wanted. A swept control run
    isn't restarted by the control supervisor (its desired state is `stopped`), so a space whose control is swept
    needs control launched again.
  - **Fencing trade-off.** Once swept, a run stays exactly as the sweeper ended it: any later report for it is fenced.
    A node that reconnects after `stale_lease_lost` and reports the run's real exit (its exit code) doesn't change the
    record.
  - SM-NODE-005 is refined, not withdrawn: execution on a disconnected node is `unknown` while it may still be running.
    It is never recorded as `failed`, and it becomes `lost` only once the lease guard must have stopped it.
  - Migration 0046 adds `execution_leases.grace_us`. No node-protocol change.
  - ~~Follow-up: `ListActiveRunsBySpace` and `ListActiveRunsByNode` still count ended runs with `desired = 'running'` as
    active.~~ Resolved by the amendment below.
- **Amendment (2026-11-09, review follow-ups of #28):**
  - **Active runs are live runs.** `ListActiveRunsBySpace` and `ListActiveRunsByNode` use the live predicate
    (`fleet.Live`), not `desired`. A run that ended on its own no longer blocks archiving the space, a relocation without
    `stop_runs` or a relocation's drain, and isn't counted in "N active run(s)". Pausing with interrupt or emergency no
    longer queues a stop for such a run. `sendReconcile` needs nothing else: the node reports every journal run whether
    or not it is listed and only acts on runs listed as `stopped` or with another generation, and an ended run with
    `desired = 'running'` was listed as `running`, which the node treats like an unlisted run.
  - **Only active leases count for `stale_lease_lost`.** `RevokeLease` stores the revoke time as the expiry, but the
    node keeps the expiry it was last given, up to `lease_ttl` later. A revoked lease is therefore not a basis for the
    sweep: those runs wait for the node to report them. `nodes.lease_ttl` is also bounded at 10 minutes
    (`config.MaxLeaseTTL`), well inside the 15-minute margin.
  - **A replaced connection's end records nothing.** Before, when a node reconnected while its old connection was
    still open, the old connection's end still recorded a disconnect and marked the node's runs `unknown`, over the new
    connection's state. Each connection now gets a sequence number and claims the node in its `fleet.node_connect`
    transaction; the disconnect transaction records the disconnect only if its connection is still the node's newest.
    Write transactions are serialized, so a disconnect and a reconnect can't interleave.
  - No migration and no protocol change.

### ADR-0075 — Run terminal sizes: per run, held by the node through an attach that never types
- **Status:** Accepted, 2026-11-09 (operator request for v0.1.1: "configurable terminal size from web"; design agreed
  with control before building).
- **Context:**
  - herdr-core's `terminal.run` takes no size. A program starts at the core's `headless` size, which the node sets
    from `runner.terminal_size` (default 160×48, S-6). The web view scaled the font to fit a run's columns, but the
    size itself could not change.
  - An interactive attach resizes a program only while it is open. Once it closes, the program goes back to the
    headless size. With two interactive attaches open, the newer one (or its later resize) sets the size, and closing
    it brings the other one's size back. `events.subscribe` reports each change as `size {cols, rows}`. These
    behaviours were verified on hc 0.1.17 (docs/contracts/herdr-core.md S-7, `TestRealTerminalSizeHold`).
  - The recorder attached as an observer and wrote a `size` record only when it re-attached. A live resize would
    therefore have replayed at the wrong size.
- **Decision:**
  - **The size belongs to the run, not to a viewer.** An operator with `terminal:takeover` in the run's space sets it,
    the same permission as takeover, because it changes what the agent's program sees. While the terminal is taken
    over, only the holder may change it. With two operators, the last change wins. Every viewer sees the run at its
    real size, and the browser scales the font to the viewer's window or scrolls horizontally, as before. Viewers
    without the permission get no control. Operators see it disabled, with the reason.
  - **Central stores it.** Migration 0047 adds `runs.terminal_cols` and `terminal_rows`. Both are NULL (the node's
    default) or both set, with 40–400 columns and 10–200 rows, the bounds of `runner.terminal_size`.
    `PUT /spaces/{space}/runs/{run}/terminal-size` sets the size and `DELETE` clears it. Both are audited as
    `run.terminal_resized`, with the previous size. The run's `terminal_size` shows it, and `terminal_sizing` says
    whether the run's node can hold a size now. The admin MCP excludes both operations (a person's at the keyboard,
    like takeover).
  - **Node protocol minor 10, additive.** Central sends `terminal.sizes`, the complete set of the node's sized runs
    (space, run, generation, cols, rows), after the node connects and on every change, the same pattern as
    `takeover.state`. For each listed run whose space lease and generation are valid, the node opens an interactive
    attach on a connection of its own (`runner.Takeover`, at the current size) and resizes it. The hold **never
    writes**: no input reaches the program through it. The node closes a hold when the run leaves the set, when the
    run ends, when the space's lease is revoked or expires (fencing), and at shutdown. A run that is not live yet is
    held once it is. A failed attach is retried while the size is still wanted. An open takeover attach is resized
    along with the hold, and back to the node's default when the hold closes. A node below minor 10 is never sent the
    set, and resizing one of its runs fails with **409**.
  - **Recordings.** The recorder writes a `size` record for every change. The node notes the size itself before it
    resizes or releases a hold, so the program's redraw for the new size follows the record. The runner's `size`
    events note changes the node did not make (a takeover attach, a hold that dropped). A pending size note is written
    before the next output chunk. Replay already redraws at `size` records.
  - **Default for new runs:** the space limits `terminal_cols` and `terminal_rows` (installation defaults in
    `limits:`, 0 = the node's default). A size applies only when both are set. Each must be 0 or within the bounds.
    Launch resolution copies them to the new run, and the node holds it from the start. A node connected below minor
    10 cannot hold it, so its new runs keep no size (they would show one they don't have). **Changing either key needs
    `terminal:takeover`** in the space, like resizing a live run: `set-space-limits` otherwise needs only
    `space_config:write`, which operators hold, and that would let them set every new run's held size. A change that
    leaves both keys as they are needs only `space_config:write`, the same way retention periods need
    `retention:write` (review of PR #33, S1).
  - **Node holds are race-free.** `reconcileHolds` plans under the agent's lock and opens holds after unlocking, so
    `startHold` checks again under the lock before it records a hold: the size is still wanted exactly as planned,
    the space's lease is valid and the agent has not stopped. Otherwise it opens nothing. Central serializes its
    `terminal.sizes` pushes per node session (read and send under one lock), so an older set is never sent after a
    newer one.
  - **Web:** the live terminal has a size menu: Fit to window (the terminal area at the regular font size, refitted
    after the window changes while it stays applied), 80×24, 120×40, 160×50, 200×60, Custom… and Node default. The
    browser remembers the last choice and shows it selected, but **never applies it on its own**, so opening a run's
    page never resizes it for everyone else.
    - Fit refits only when the browser's window or visual viewport changes size, never when the terminal box does:
      the box follows the run's size, so refitting on it undid other people's resizes. Once the run's size differs
      from the last size this browser sent (someone else resized or cleared it), the browser stops fitting and shows
      the run's size as the selected choice.
    - The fit measures the regular cell the way ghostty-web 0.4.0's renderer does (`measureText("M")` at the
      regular font size), not by scaling the cell shown now, so the same window always fits to the same size.
    - When the viewer can't resize, the control stays focusable (`aria-disabled`) and its reason is its accessible
      description. The choices are `menuitemradio` items with `aria-checked`.
- **Alternatives:**
  - Sizing tied to a takeover. This needs no migration, but the size is lost on release and resizing needs a takeover
    that pauses automated input. Rejected by control.
  - Per-viewer sizing. A program has one size, so viewers would fight over it.
  - Restarting the core with a new `headless` size. That changes every new program on the node and never a running one.
- **Consequences:**
  - One extra herdr-core connection per sized run on the node.
  - This is not a security relaxation: the permission is takeover's, the hold types nothing, and the size is bounded
    and audited.
  - CLI: `spaceman run terminal-size set|clear` resizes a live run. `spaceman limits set --set terminal_cols=… --set
    terminal_rows=…` takes the new limits as they are (its keys are generic).
  - Terraform: the provider's `spaceman_space_limits` resource declares one attribute per known limit, so it cannot
    set these two yet. Its data source shows them in `values`. Adding the attributes is a follow-up in the provider
    (PLAN.md).

### ADR-0076 — The web terminal loads stored output in slices and works around ghostty-web 0.4.0's per-row viewport parse
- **Status:** Accepted, 2026-11-12 (operator report on v0.1.1: opening Terminals or Spaces on a fresh cache froze the
  whole tab for about a minute, and for minutes on a phone).
- **Context:**
  - A cold-cache Chromium trace with CPU throttling (2026-11-12) found the cause. It was neither the WebAssembly loading
    nor the chunk-reload logic: it was the stored output a terminal applies when it opens.
  - A live terminal's stream starts with the run's whole recording (catch-up), which is tens of megabytes for a long
    Claude Code session. Each record was applied in the task that delivered it, with a React render per record. A
    replay applied the whole recording in one task (the former `renderTo`).
  - ghostty-web 0.4.0's `GhosttyTerminal.getLine(y)` copies and parses the whole viewport to return one row, and its
    renderer calls it for every row it draws. A full redraw therefore costs rows × rows × columns cell parses (2.9
    million at 200×120). Output that scrolls changes every row, so each frame during catch-up redrew the whole
    screen. The renderer also calls `fillText` for every blank cell.
  - For a 22 MB recording at 4× throttling, the main thread was saturated for 33 s: 123 long tasks, the longest
    933 ms. With 5 MB (`e2e/terminal-load.spec.ts`), the longest task was 917 ms live and 1.5 s in a replay (5.0 s at
    6×), and a key press waited up to 2.8 s.
  - #27 (ADR-0052's 2026-11-09 amendment) gave every terminal its own WebAssembly instance through `Ghostty.load()`. That
    fetched and compiled the module again from a 560 kB `data:` URL for every terminal. Compiling is asynchronous, so
    this was not the freeze, but the work was repeated for nothing.
- **Decision** (`web/src/features/terminal/`):
  - **Stored output is applied in slices** (`records.ts` `feed`). Records are queued and applied in slices of about
    12 ms, then the page gets the main thread back. Consecutive output records go to the terminal in one write of at
    most 32 kB. The badges update twice a second, and "Loading output…" shows until the terminal has caught up. A
    replay seek works the same way, and playback waits for it to finish. A replay reads its recording in pages of
    1000 records, so each response parses in a short task.
  - **No drawing while catching up** (`ghostty.ts` `holdDrawing`). The terminal's renderer is paused from the
    stream's first record, or while a backlog remains, and draws once in full when the backlog is gone. `fitFont`
    holds drawing the same way while it steps through font sizes.
  - **Two patches to ghostty-web 0.4.0's prototypes**, applied once:
    - `cacheViewport` keeps the parsed viewport until the terminal changes (`write`, `resize`, `free`) or the current
      task ends, so a redraw parses the viewport once.
    - `skipBlankCells` skips the text call for a blank cell unless it is underlined, struck through or part of a
      hovered link. A blank cell has no ink, and its background is drawn separately.

    Both patches are checked against the real module (`viewport.test.ts`) or the 0.4.0 renderer's contract
    (`ghostty.test.ts`). They must be re-checked when ghostty-web is upgraded. Upstream ghostty-web has the defects;
    these are our side's smallest fixes (upstream report pending: drafted, not filed; the operator decides).

    The patches are applied only when the installed ghostty-web is exactly 0.4.0 (`patchGhostty`, against the
    version Vite reads from the package at build time). On any other version they are skipped with a console warning:
    drawing is slower again, never wrong. `version.test.ts` fails while the package is not 0.4.0, so an upgrade
    re-verifies them first.
  - **The module is compiled once per page** from the package's `ghostty-vt.wasm`, served as a hashed, immutable asset.
    Each terminal still instantiates it. The module defines its own memory and imports nothing but a log function, so
    every terminal keeps a fresh, zeroed memory of its own and no shared state, as #27 requires.
    `check-dist` fails a build without the asset.
  - **ghostty-web's inlined copy of the module is stripped from the build.** Its `Ghostty.load()` carries the module
    as a base64 `data:application/wasm` URL (564 kB of the terminal's chunk), which the page never uses. A Vite
    transform (`vite.config.ts` `stripGhosttyInlineWasm`) replaces it with a URL that fails to load, so a stray
    `Ghostty.load()` falls back to the package's `./ghostty-vt.wasm`. The `RunWorkbench` chunk goes from 687 kB
    (204 kB gzipped) to 122 kB (37 kB). The transform fails the build when it finds nothing to strip, and `check-dist`
    fails it when any `data:application/wasm` is left in `dist`.
- **Consequences:**
  - At 4× CPU throttling on a cold cache, with 5 MB of stored output, the longest task is now 96–129 ms while a live
    terminal loads and 111–131 ms in a replay. At 6× they are 174 ms and 228 ms. A key press is handled within
    0.6 s at 4× (2.8 s before). With 22 MB, the 33 s of blocked main thread became tasks of at most about 0.26 s
    (the longest is the page's own first render), and the page answers input while the output loads.
  - A terminal shows its previous picture and "Loading output…" until it has caught up, instead of drawing each
    intermediate screen.
  - Opening a page still costs React's render: Spaces takes 140–250 ms at 4× (the same before and after), and the
    Terminals page's first render about 420 ms. The change feed's refetch burst on load is one task. Neither is
    terminal work. They are the next things to measure if pages still feel slow on a phone.
  - ADR-0020's `connect-src data:` is no longer needed and is removed (see its update).
- *Update 2026-11-13, stale glyphs (operator report on v0.1.1: a watched 160×48 control run showed older lines of the
  same session through its new lines, character by character):*
  - **Root cause: ghostty-web 0.4.0's WebAssembly module, not the renderer.** The run's recording was complete
    (11,407 records, no sequence gaps, no size changes). Fed to the 0.4.0 module alone, with no canvas, it produced
    the screenshot's rows in the terminal's own cells. Replayed record by record against xterm.js, it first diverged
    when rows scrolled in at the bottom: they still held cells of output from hundreds of lines earlier. Upstream
    ghostty-web #180 (`bec9e16`, first released in 0.4.0-next.18): `Screen.cursorDownScroll()` cleared a newly grown
    row only when the cursor's style had a background colour. After `ESC[0m`, the row kept whatever its reused page
    memory held.
  - Claude Code shows this because of how it writes a line: it places each word with a column move (`CSI n G`) and
    skips the cells between words, which it expects a fresh row to have blank. Those cells showed the stale text, as
    in `losparseeline 14xxxx…`. Truecolour output that ends each line in a reset triggers it after a few hundred
    lines (`scrolled.test.ts`). Not the cause: glyph overhang between rows, the dirty-row redraw set, the scaled
    fixed size, the device pixel ratio, or catch-up slicing. A simulated renderer drew exactly the module's cells.
  - **Decision:** the terminal keeps ghostty-web 0.4.0's JavaScript and loads the WebAssembly module of
    `ghostty-web@0.4.0-next.21.g640db46` (2026-10-28), which contains the fix. It comes in as the pinned package
    alias `ghostty-web-vt` (`web/package.json`; the lockfile holds its integrity hash), and no binary is committed.
    The module exports everything 0.4.0's does, plus two hyperlink functions, imports only the same log function,
    and takes the same configuration layout. Replayed under 0.4.0's JavaScript, the whole control recording matches
    xterm.js after every record.

    The JavaScript is not upgraded. Its about 2,000 changed lines include a new input handler (beforeinput, mouse
    tracking), which would need a fresh review of watch-only (SM-UI-004), and the prototype patches above are
    verified only on 0.4.0. `version.test.ts` pins both versions, so changing either fails until the pairing is
    re-verified. `vtmodule.test.ts` checks the pairing automatically: the module exports every function 0.4.0's
    JavaScript calls, imports only the log function, and reads the configuration in 0.4.0's layout (colours,
    palette, scrollback limit). The pairing is temporary. It goes away when the terminal upgrades to an upstream
    ghostty-web release that contains the fix: a follow-up task, with a fresh SM-UI-004 review of the new input
    handler and the prototype patches re-verified.
  - **Tests:** `scrolled.test.ts` runs the stub's pattern against the shipped module (blank rows) and against 0.4.0's
    module (the defect). `e2e/terminal-stale.spec.ts` drives the stub harness's new `/sparse 1000` line live and in
    replay, at DPR 1 and 2, and at the node's 160×48 both unscaled and scaled down to fit. It checks that every row's
    cells read what the program wrote, and that the canvas has only background after each row's text. Both checks
    fail on 0.4.0's module. The browser test probe now reads an empty cell as a space: ghostty-web's
    `translateToString` drops it, which shifted the rest of the row.
  - **Side finding, not changed:** ghostty's `scrollbackLimit` is in bytes, but ghostty-web passes the `scrollback`
    option through as-is, so `scrollback: 10_000` keeps only about 290 lines at 160 columns. Fixed in ADR-0080
    (24 MiB, at least 10,000 rows at 160 columns).

### ADR-0077 — Node-managed Claude Code versions (security-relevant change)
- **Status:** Accepted, 2026-11-13 (the operator chose the managed design and authorized shipping it in v0.1.2;
  proposed 2026-11-13). The operator decided on 2026-11-12: always use the latest version, unless the harness profile
  pins one; then use that version, downloading it if it is missing or reverting to it. Implemented in PRs #41–#44
  (PLAN.md, CC). This ADR is security-relevant because **the node downloads and executes
  vendor binaries** that no operator installed by hand.
- **Context (code, at v0.1.1):**
  - SpaceMan doesn't manage Claude Code. The node runs whatever `claude` the run's `PATH` resolves to
    (`harness.claude_binary`, default `"claude"`). `Detect` resolves it on the agent's `PATH` when the node connects,
    but the launch shim resolves it again on the herdr-core core's `PATH`, so the reported version and the binary a run
    executes can differ.
  - The reported version is refreshed only on a reconnect more than 5 minutes after the last detection. The run
    manifest's `dependencies.claude-code` copies that value when central creates the run, not what the node launched.
  - SpaceMan never sets `DISABLE_AUTOUPDATER`, so every interactive Claude run updates itself into the node agent's
    `HOME` (about 340 MB per version). The spike below shows this happens even when the binary was launched from
    elsewhere.
  - No profile or node setting can choose a version.
  - Release metadata (contract: `docs/contracts/harnesses.md`, Distribution): channel pointers `latest` and `stable`,
    a per-version `manifest.json` with each platform's SHA-256 `checksum` and `size`, and two signature sidecars.
    Older versions stay downloadable.
- **Decision:**
  1. **Resolution precedence: the profile pin, then the node channel, then `latest`.**
     - A new typed profile field `harness_version` (for `claude-code`; keyed by harness kind so Codex can follow)
       takes `""` (follow the node), `latest`, `stable` or an exact `X.Y.Z` checked with a strict regexp. API, web
       and Terraform validate it. Central passes the pin to the node as `LaunchPayload.harness_version`.
     - The node's `harness.claude.channel` (default `latest`) accepts the same values.
     - The node resolves, because it owns the network, the cache and the platform. An exact version is used as is
       and downloaded first if it is missing (the run waits in `starting`), so a pin "reverts" by being launched
       again. A channel is resolved with `GET {base_url}/{channel}`, validated as strict semver and memoised for
       `refresh` (default 15 min). A background loop re-resolves and prefetches. If a channel's target isn't cached
       yet or the pointer can't be fetched, the run uses the newest verified cached version and reports both the
       requested and the actual version. With nothing cached, the launch waits up to `download_timeout`.
  2. **A fixed HTTPS host; `base_url` is operator-only.** The default is
     `https://downloads.claude.ai/claude-code-releases`, the same base compiled into Claude Code. `base_url` is node
     configuration only (so an operator can mirror it), must be `https`, and is never settable from a profile, space,
     API or MCP. Request paths are built only from a validated version and a platform from `runtime.GOOS/GOARCH`
     (plus a musl check on Linux), never from response text.
  3. **Integrity: SHA-256 and size against the manifest; no signature check yet.**
     - Fetch `{base_url}/{version}/manifest.json` and require `manifest.version == version`.
     - Stream the binary through SHA-256 with a hard cap at the manifest's `size`; it must equal both.
     - This is the integrity Claude Code's own updater has whenever its server-side signature enforcement is off
       (`manifestSignatureEnforcement: "flag"`). The manifest's signature is **not** verified: the raw-signature
       format and key are not documented publicly, so checking it would copy constants out of a vendor binary, and
       OpenPGP for the `.sig` sidecar is outside the Go standard library and `x/crypto` (AGENTS.md). Open item
       **K-14**; LIMITATIONS says "checksum-verified, not signature-verified". Anyone who controls the release host
       or `base_url` controls the binary, the same as for Claude Code's own updater.
  4. **An immutable cache, with GC.**
     - Layout `<data_dir>/harness/claude-code/<version>/claude` (0755 inside the 0700 data dir) plus `verified.json`
       (`version`, `platform`, `sha256`, `size`, `manifest_sha256`, `fetched_at`).
     - A download goes into a temporary directory, is verified, `fsync`ed and renamed into place. A version directory
       never changes after the rename. A failed check deletes the temporary directory and raises a node event, so
       nothing partial is ever executable. A per-version singleflight and a `flock` serialize downloads.
     - At start the agent re-checks size and SHA-256 of the versions it will use against `verified.json`.
     - **Tamper check at launch.** When a launch acquires its version, the node compares the binary's stat
       fingerprint (device, inode, size, mode, ctime) with the one recorded when it last hashed the file, at install
       or at the startup check. It re-hashes only when the fingerprint changed, and removes and re-downloads a version
       that fails. **Accepted:** runs share the node's uid, so a same-uid process can still replace the binary between
       that check (`Acquire`/`HoldCached`) and the exec. The window includes the launch preparation done after the
       hold: building the launch and writing its files. A same-uid process can already change much else the node
       runs, and re-hashing every launch wouldn't close the window either.
     - GC keeps the newest `cache_keep` (default 3), every version a profile seen by the node pins, and every version
       a live or adoptable run in the journal uses. Nothing goes under `~/.local`.
  5. **Absolute-path launch with the updater off.**
     - The node passes the cached binary's **absolute path** as the harness binary, so the core's `PATH` no longer
       matters.
     - `Claude.Build` sets **both `DISABLE_AUTOUPDATER=1` and `DISABLE_UPDATES=1`** in the run's (non-secret,
       hc-persisted) environment. The spike showed that `DISABLE_AUTOUPDATER=1` stops the background updater, but an
       explicit `claude update` (which an agent can run from its shell) still installs a native copy into `HOME` and
       switches `installMethod` to `native`. `DISABLE_UPDATES=1` refuses that too ("Updates are disabled by your
       administrator"). The launch shim's `inherited()` must keep not scrubbing these names.
     - A profile's `claude_settings` `autoUpdatesChannel`, `minimumVersion` or `env.DISABLE_*` have no effect on the
       version under managed mode; nothing launches a self-updated copy. The node warns when a profile sets them.
  6. **The `manage: false` escape hatch.** `harness.claude.manage: false` keeps today's behaviour (`claude_binary`
     through `PATH`) for operators who install Claude Code themselves. The node still sets both updater variables
     unless `harness.claude.self_update: true`. A profile pin that differs from the detected version then **fails the
     launch** ("this node does not manage Claude Code versions"); it never silently runs another version. Central
     likewise never sends a pin to a node below protocol minor 11: such a launch fails with a clear error.
  7. **Live runs keep their binary.** A version change affects new runs only. A run's version directory is protected
     from GC while the run is live or adoptable (and on Linux a deleted file's inode lives on for its process anyway).
     herdr-core has no method that re-executes a terminal with a new binary, so moving a conversation onto a new
     version would mean stopping the run and launching it again with `--resume`. The spike shows that works from
     2.1.317 to 2.1.322 in print mode; an automatic `on_update: resume_when_idle` policy for control runs is left out
     of this decision.
  8. **Reporting.**
     - `RunReport.harness_version` and `harness_requested`, sent with the first `starting` report, stored on the run
       (`runs.harness_version`) and shown in the run detail and API. Adopted runs take the version from the agent's
       journal, which gains a column.
     - The manifest stays the configuration resolved at creation: `dependencies["claude-code"]` becomes
       `{requested, node_default}`; the run row holds what ran. Pre-11 nodes keep today's string.
     - A new node→central `node.capabilities` message carries the full capabilities when the cache or a channel
       resolution changes, and at least every 30 minutes. `HarnessInfo` gains `managed`, `channel`, `resolved`,
       `cached` and `cache_bytes`; `version`/`path` then mean "what a new run would get now". Unmanaged nodes re-run
       detection on the same timer. Central stores a report only from the node's current connection; migration
       0049 adds `nodes.capabilities_updated_at`, shown with a stale hint after an hour (CC-5).
  9. **Protocol minor 11 and migration 0048.** Minor 11 adds `LaunchPayload.harness_version`, the two `RunReport`
     fields, `node.capabilities` and the `HarnessInfo` fields, all additive. Migration 0048 adds
     `harness_profiles.harness_version` and `runs.harness_version` (`TEXT NOT NULL DEFAULT ''`).
- **Alternatives:**
  - **Leave installation to configuration management** (a node-wide pin plus `DISABLE_AUTOUPDATER`). It is the
    interim, but it can't pin per profile and its version report stays stale.
  - **Let Claude Code update itself** (`~/.local/bin` first in `PATH`). Every run downloads, concurrent runs race,
    the version can change between two runs of one task without anyone deciding, and a profile's
    `autoUpdatesChannel` would steer every run sharing the `HOME`.
  - **Verify the manifest signature now.** Rejected until the key and procedure are documented (K-14).
- **Consequences:**
  - The node makes outbound HTTPS requests to one host and runs what it downloads. That is a new trust in the release
    host (and, if set, the operator's mirror), bounded by the checksum, the size cap, the version check and the
    fixed path shape; THREAT_MODEL gains a row when the downloader lands.
  - About 340 MB per cached version (2.1.322 linux-x64), so about 1 GB by default; the cache size is reported.
  - Runs stop writing self-updates into the agent's `HOME`.
  - Evidence so far is the contract and the spike (`docs/contracts/harnesses.md`, Distribution); none of the
    decision is implemented yet (SM-HARN-005..008 are `todo`).

- **Implementation notes (CC-4, 2026-11-13):**
  - Migration 0048 adds the pin to `harness_profiles.harness_version` (decision 9 now names that table). Runs gain
    `harness_version`, `harness_requested` and `harness_fallback`, and run reports carry all three
    (`harness_fallback` is added to decision 8's fields).
  - On an unmanaged node a channel pin (`latest`, `stable`) also fails, because such a node can't resolve a channel.
    An exact pin that matches runs by the absolute path that was checked, so the core's `PATH` can't substitute
    another binary.
  - The node learns pins only from launches. GC keeps the exact versions that profiles pinned on runs the node
    started (in this process, or in the journal) in the last 30 days, at most `harness.claude.cache_keep_pinned`
    (default 5) of them, the most recently launched. A launch that failed before its run started doesn't count.
    Versions in use by live or adoptable runs are always kept and don't count against the cap (PR #43 review S1).
  - The `{requested, node_default}` manifest dependency is for managed Claude Code only; unmanaged Claude Code and
    other harnesses keep the plain string. Central stores a reported `harness_requested` only when it is a valid
    request and `harness_fallback` only when it is a known reason, and drops anything else (PR #43 review S2, N2).
  - An API update that leaves `harness_version` out keeps the stored pin, so an older Terraform provider never
    clears it; `""` clears it.

### ADR-0078 — Changes must not fan out: no-op run reports, lean run lists, a live change feed, coalesced and cached UI queries, progress-bounded responses
- **Status:** Accepted, 2026-11-13 (incident: nodes lost their connection every 15 s after central restarted while a
  web UI tab was open; the operator stayed on v0.1.1 until the fix). Shipped in v0.1.3 (2026-11-13).
- **Context (code, at v0.1.2; v0.1.1 behaves the same):**
  - A node's hello reports every run in its journal, ended ones included; the journal is never pruned. Central applied
    each report in its own write transaction, always bumping the run's version and writing a change-feed entry, so a
    node of 2500 runs emitted 2500 `run` changes per connect. The apply took about 9 s on a disk, with the session
    reading nothing from the node meanwhile.
  - The web UI invalidated a space's runs list on every `run` change. Invalidation cancels the fetch in flight and
    starts another, but the runs query ignored the abort signal, so the cancelled request stayed open. A tab ended up
    holding hundreds of `runs?limit=200` requests it never read.
  - Each listed run carried its manifest and launch prompt and system text: a list of 200 runs with a realistic role
    prompt was 2.2 MB. Central kept each response until the client read it; there was no write deadline.
  - The memory and TCP-buffer pressure clamped every socket's receive window, including the nodes'. A node's write
    that could not complete in 15 s closed its connection; the node reconnected and the cycle started again.
- **Decision:**
  1. A run report that would change nothing stored (only `observed_at` would move) writes nothing: no version bump and
     no change entry. Fencing, real transitions, and a stop for a run central wants stopped are unchanged. The
     stale-run sweeper relies on the hello's run IDs, not on version bumps. A hello stops applying once its
     connection has ended; the next hello reports every run again.
  2. Run lists leave out `manifest`, `launch.prompt` and `launch.system` unless `include=manifest` or `include=prompt`
     asks for them. A single run's GET is unchanged. This is an API change, listed under **Changed**.
  3. The web UI collects change-feed invalidations for 250 ms and applies each distinct key once with
     `cancelRefetch: false`. Query functions that can be superseded pass the abort signal to `fetch`.
  4. Every response write must make progress: each piece of at most 32 KiB gets `http.write_idle_timeout` (default
     1m, 1s to 10m) to reach the client. A client that stops reading is disconnected. The bound is on progress, not
     the whole response, so no route is exempted: downloads, exports, backups, attachments, recordings and event
     streams that keep moving are unaffected. WebSocket upgrades (nodes, terminals) are passed through untouched; they
     keep their own timeouts.
  5. A fresh tab doesn't replay history. `GET /watch?live=1` without a position starts at the newest change and sends
     a first `position` event (with its id, so EventSource resumes from it). The tab refreshes its active queries once
     on that event, which covers what changed between loading its data and the position. Without `live=1` the feed
     still replays from the start (the CLI's `spaceman watch` relies on it).
  6. Cached queries are fresh for 60 s (was 5 s): the change feed is the freshness signal, so mounts and navigation
     reuse the cache. Every query function passes TanStack Query's abort signal to its requests.
  - Measured: with 60 space and 60 human-action changes in the history, a fresh tab visiting the inbox, overview,
    terminals and spaces pages made 318 API requests (122 `human-actions`, 64 `spaces`, 62 `system/restore`) before
    and 21 after (`web/e2e/ui-request-budget.spec.ts`).
- **Consequences:** an idle node's reconnect costs central one read per journaled run and no writes. A list of 200
  runs is about 90 KB. A tab's change-feed refetches are bounded by the window, not by the change rate. A stalled
  reader costs at most a minute of one response. Pruning the node journal or slicing the hello is a follow-up.
- **Not a security-relevant change:** nothing is relaxed. Responses are bounded more tightly, and lists return less.
- **Follow-up (journal prune and hello slicing, 2026-11-14):**
  - No protocol minor bump and no journal migration. Central already answers a hello with a reconcile that lists the
    node's runs it still considers active, after it applied the hello's reports. The agent treats an ended run it sent
    and that central no longer lists as acknowledged (memory only; after a restart nothing is acknowledged until the
    next connection went through the exchange).
  - The hello carries live and adoptable runs, plus ended runs not yet acknowledged that ended within 24 hours. Older
    unacknowledged ended runs follow the welcome as `run.report` in slices of 100 every 250 ms, outside the connect
    deadline. Acknowledged ended runs are not sent at all, so the hello is bounded by live and recent runs.
  - The journal deletes an ended run after `journal_retention` (default 30 days, never below the 30-day pin window of
    ADR-0077, at most 1 year) only when central acknowledged its final state, its recording is fully acknowledged and no
    recorder or kept-back records remain, no transcript upload is unfinished and no dream's evidence positions refer to
    it. Live and adoptable runs are never deleted. A run's recording files stay on disk.
  - Not covered: central's apply of a hello still costs one read per reported run, so the hello of a node that was offline
    with many unacknowledged runs is as large as before once, then small.
  - An ended run that central's reconcile lists as active is unacknowledged again (the agent forgets that it sent it) and
    its final state is reported at once, whatever the agent counted before: a central restored from a backup, a
    follow-up report lost with the connection or one central failed to apply would otherwise never be resent, and the
    stale sweeper (ADR-0074) would end the run `lost` two minutes after the reconcile and fence its real final state.
  - Consequences: restoring central from a backup older than the retention loses the runs pruned since: they are swept
    `lost` if central still lists them, and their recordings are not shipped again. Every agent restart resends all
    ended runs once (in the hello, or as follow-up when older than 24 h) (acknowledgements are memory only). The
    reconcile does not report a run of that connection's follow-up a second time. Pruning runs only on the reconcile,
    once per connection, not on a timer. Recording directories of pruned runs are not garbage-collected yet (backlog).

### ADR-0080 — The web terminal's scrollback is a byte limit: 24 MiB, at least 10,000 rows at 160 columns
- **Status:** Accepted, 2026-11-13 (follow-up to ADR-0076's side finding).
- **Context (code, at v0.1.3; measured against both WebAssembly modules):**
  - `createTerminal` set `scrollback: 10_000`, meant as lines. ghostty-web 0.4.0's JavaScript passes the option
    unchanged into the module's configuration as `scrollbackLimit` (`Terminal.buildWasmConfig`, then a `u32` in
    `GhosttyTerminal`'s config block). Both the 0.4.0 module and the 0.4.0-next.21 module the page loads (ADR-0076)
    read it as ghostty's `scrollback-limit`: the most bytes the pages of rows above the screen may hold. Pages are
    dropped whole from the top past the limit; 0 means no limit. The typings and README don't name a unit.
  - With 10,000 bytes a terminal kept a page's worth: about 1,100 rows at 80 columns and 290 to 470 at 160 (the
    node's default width). A viewer scrolling back in a long Claude Code reply lost it after a few screens.
  - A row costs about 13 bytes per column (its cells plus the page's room for styles, graphemes and links), up to
    14.5 when nearly every row has a 24-bit colour of its own. Both modules measure the same.
- **Decision:** the scrollback is `SCROLLBACK_BYTES` = 24 MiB, in one place (`web/src/features/terminal/scrollback.ts`),
  with `scrollbackRows(cols)`, a conservative estimate of the rows kept (15 bytes per cell), for code that needs a
  row count (a catch-up that writes only the tail). 24 MiB rather than 20 MiB, which keeps about 10,100 plain rows at
  160 columns, so that output in per-row colours keeps 10,000 too. Rows kept, measured at the lowest and highest
  point of the page cycle (plain text / per-row 24-bit colours):
  - 160 columns: 12,090-12,380 / 10,900-11,200;
  - 80 columns: 24,100-24,690 / 21,750-22,330;
  - 200 columns: 9,670-9,900 / 8,720-8,960.
- **Memory per terminal (WebAssembly memory, which never shrinks while the terminal is open):**
  - Plain text, or output in a few dozen styles: about 30 MiB with a full scrollback (about 7 MiB before). It grows
    with the output until the scrollback is full, so a short run costs what it did before.
  - Output whose lines each have a style of their own grows the memory by about 3.5 MiB per 1,000 lines at 160
    columns **whatever the limit**: 12,000 such lines of the stub's `/sparse` took 49.1 MiB in Chromium with 10,000
    bytes and with 24 MiB alike. This is the module's style memory, not the scrollback, and is not changed here.
  - The Terminals page and the run page mount one terminal at a time; switching disposes the previous terminal and
    its instance (ADR-0076, `terminal-switch.spec.ts`). N browser tabs with a terminal each hold N times the above,
    e.g. four tabs of full plain-text terminals about 120 MiB.
- **Consequences:** a terminal keeps at least 10,000 rows at 160 columns. The catch-up (ADR-0076) still writes the
  whole recording; rows past the limit are dropped as before, so its cost is unchanged. `scrollback.test.ts` checks
  the unit and the rows kept against the shipped module (and that 0.4.0's JavaScript passes the value through);
  `e2e/terminal-scrollback.spec.ts` checks at least 10,000 rows in a live terminal at 160×48 in Chromium (it fails
  with the old value: 485 rows).
- **Not a security-relevant change:** nothing is relaxed; the browser keeps more of output the viewer may already see.

### ADR-0081 — A terminal shows the end of its recording first: tail catch-up with a mode prelude, earlier output on demand
- **Status:** Accepted, 2026-11-13 (follows ADR-0076 and ADR-0080). No recording format change, no node protocol
  change, no migration.
- **Context (code, at v0.1.3 plus ADR-0080):**
  - A live terminal's catch-up streamed the run's whole stored recording from seq 0, and the page applied it in slices
    (ADR-0076). The tab stayed responsive, but a long run (tens of MB) downloaded and replayed everything before the
    current screen was right: slow on a phone, and wasted bandwidth.
  - Central read the whole recording into memory for each viewer's catch-up (`Recordings.Read`), and once per replay
    page.
  - Terminal output can't be read from the middle without the state before it. So the question was whether
    recordings have natural checkpoints. Five real Claude Code recordings on a node (8 to 16 MB of output each) were
    replayed in a reference emulator (xterm headless), and each final screen was compared with one drawn from only
    the tail, at 25, 50, 75, 90 and 100% of each recording:
    - **No usable clears.** One ED2 at the start, no ED3, no RIS.
    - **Sync frames don't help.** Nearly every record opens a synchronized update (`CSI ? 2026 h`), but the classic
      renderer repaints only its prompt area: a tail of quiet stretches holds the spinner and none of the text above
      it.
    - **The one exact checkpoint is rare.** The repaint after each recorder reattach (herdr-core's first paint, a
      `gap` record followed by a reset of modes and the visible screen).
  - Results of the comparison:
    - **Classic renderer** (which SpaceMan sets with `tui: "default"`, ADR-0064): **1 MiB of tail drew the same 48 rows
      as the whole recording at every point**. 256 KiB was wrong at about a third of them; 64 KiB at nearly all.
    - **Modes matter.** A run that left the alternate screen at its end was drawn wrong from the tail, until the
      DEC private modes in effect before it were restored.
    - **The full-screen renderer** (alternate screen, differential repaint): 43–45 of 48 rows. Rows it never repaints,
      such as the prompt's borders and the status line, are in no tail.
- **Options considered:**
  - (a) Snapshots in the recording (screen and modes, e.g. a periodic herdr-core first paint): exact for any program,
    but a new record kind, a node change and a protocol minor. **Recorded as the follow-up for the full-screen
    renderer; not built.**
  - (b) **Tail catch-up with a mode prelude: chosen.** It needs no format or protocol change, and the measurements show
    it is exact for the renderer SpaceMan runs.
  - (c) Replay seeks use the same tail.
- **Decision:**
  - **Server** (`internal/recording`, `internal/api`):
    - `ScanSegments` reads a recording one record at a time. `TailSegments` keeps only a window of the last N bytes of
      output (at least one record, at most `MaxTailBytes` = 16 MiB). Records leaving the window pass through a
      `ModeTracker`, which follows `CSI ? Pm h/l` (split across records too) and RIS for an allowlist: cursor keys (1),
      origin (6), autowrap (7), cursor visibility (25), the alternate screens (47, 1047, 1049), mouse reporting
      (1000–1006, 1015) and bracketed paste (2004).
    - `GET …/terminal?tail=<bytes>` applies only to a fresh catch-up (no `after`, no `Last-Event-ID`). It first sends
      an `event: tail` with `{from, skipped_bytes, cols, rows, modes[], gaps, truncated}` (what the output before the
      tail left), then the tail's records, then live output. Reconnects resume after the last record, as before.
    - `GET …/recording?tail=<bytes>` returns the same tail as one page, with `tail` set.
    - **A tail starts at a character.** The tracker follows every CSI and string sequence (OSC, DCS, APC, PM, SOS) to
      its end. When the cut falls inside one, the rest of it goes through the tracker (a mode it completes counts)
      and is cut from the tail, and so are UTF-8 continuation bytes of a character that began before it. Replay does
      the same (`ReplayIndex.tail`).
    - Catch-ups without a tail, gap re-reads and plain pages now stream: a page keeps only its own records, and its
      read stops after the page (its `gaps` cover the range read). `httpguard` (ADR-0078) still bounds writes to a
      client that stops reading.
    - **Bounded concurrency.** Every read of a stored recording (a terminal's catch-up or gap re-read, a recording
      page or tail) takes one of `http.catch_up_concurrency` slots (default 8). It waits up to `http.catch_up_wait`
      (default 5 s), then gets 503 with `Retry-After`; it never waits without bound. The live terminal reopens a
      refused stream with back-off (a browser never retries an `EventSource` that got an error status), and replay
      asks again for a refused page.
  - **Live terminal** (`web/src/features/terminal`):
    - Asks for a 1 MiB tail (`TAIL_BYTES`). It applies the `tail` event as records with seq 0 (size, the mode prelude,
      gaps), then the tail, still in #37's slices.
    - **Earlier output:** when the viewer is at the top of the scrollback (or the scrollback is empty) and output was
      left out, it offers **Load earlier output**. That reconnects with 4× the tail: 1, then 4, then 16 MiB, and after
      16 MiB the whole recording through the streamed, untailed path. It redraws on a clean terminal while the old
      picture stays (`holdDrawing`), then returns the viewer to the lines they were reading.
    - It stops offering once the scrollback holds `scrollbackRows(cols)` rows (ADR-0080): the terminal could not keep
      earlier output anyway, and Replay has all of it.
  - **Replay:**
    - Fetches the tail first and draws the run's last screen from it. The full record list then loads page by page for
      play and seeking, and isn't drawn again when it ends in the same record.
    - A seek draws at most 1 MiB of output before its position, after the size and modes there (`ReplayIndex`: mode
      checkpoints every 512 records, indexed a slice at a time), instead of everything from the start.
  - **Compatibility:** only optional fields are added to the API.
    - An older UI sends no `tail` and gets the whole recording as before.
    - This UI against an older central gets no `tail` event or field, and draws the whole recording as before.
    - Existing recordings are read unchanged.
- **Measurements:** see the table below (`e2e/terminal-tail.spec.ts`, `SM_E2E_TAIL_MEASURE=1`).
  The table shows time from navigation until the end of the output is on screen, and bytes received by then. It
  covers a running run (live) and a finished one (replay). Each run is Claude-like output from the stub's `/redraw`:
  about 5 MB and 22 MB, i.e. 7,000 and 31,000 repaints. Each measurement uses a fresh browser context in headless
  Chromium on Linux, with central on the same machine, 2026-11-13. Before is the base of this change (ADR-0080) with
  the shipping fix below applied, so that its central had the whole recording.

  | Output | View | Device | Before: screen, received | After: screen, received |
  |---|---|---|---|---|
  | 5 MB | live | desktop 1× | 1.1 s, 6.7 MB | 0.9 s, 1.4 MB |
  | 5 MB | live | desktop 4× CPU | 5.1 s, 6.7 MB | 3.6 s, 1.4 MB |
  | 5 MB | live | phone 390 px, 4× | 5.2 s, 6.7 MB | 3.4 s, 1.4 MB |
  | 5 MB | replay | desktop 1× | 1.0 s, 6.7 MB | 1.2 s, 8.1 MB¹ |
  | 5 MB | replay | desktop 4× | 5.2 s, 6.7 MB | 4.0 s, 8.1 MB¹ |
  | 5 MB | replay | phone 390 px, 4× | 5.1 s, 6.7 MB | 3.9 s, 8.1 MB¹ |
  | 22 MB | live | desktop 1× | 3.2 s, 29.8 MB | 0.9 s, 1.4 MB |
  | 22 MB | live | desktop 4× | 13.8 s, 29.8 MB | 3.3 s, 1.4 MB |
  | 22 MB | live | phone 390 px, 4× | 13.7 s, 29.8 MB | 3.6 s, 1.4 MB |
  | 22 MB | replay | desktop 1× | 2.8 s, 29.8 MB | 0.9 s, 21.6 MB¹ |
  | 22 MB | replay | desktop 4× | 12.1 s, 29.8 MB | 3.5 s, 21.6 MB¹ |
  | 22 MB | replay | phone 390 px, 4× | 12.0 s, 29.8 MB | 3.4 s, 21.6 MB¹ |

  ¹ A replay draws its last screen from the 1.4 MB tail, but goes on to load the whole recording for play and seeking.
  Over the local connection most of that arrived while the tail was being drawn. Everything was loaded after
  4.9 s at 4×, against 12.2 s before; that is 31.2 MB, i.e. the 1.4 MB tail on top of the recording. A live
  terminal stops at its tail.
  - **What's left doesn't grow with the recording.** After the change, the 5 MB and 22 MB times are the same (3.3 to
    3.6 s at 4×). What remains is the same for any length of output: the page, its chunks and the terminal starting,
    plus drawing 1 MiB.
  - **Found while measuring:** the node shipped a second's records to central as one message. A burst over the
    protocol's 4 MiB message limit closed the connection, and those records never reached central's copy. The 22 MB
    run kept only its last megabyte. Fixed separately: the node splits shipments into messages of at most 1 MiB.
- **Consequences:**
  - The current screen of a long run appears after about 1 MiB of output, whatever the run's length. Central holds
    about one tail per viewer in memory: 3.9 MiB of heap while scanning a 50 MiB recording (`TestTailMemoryBounded`).
  - Each catch-up still decompresses the whole recording on central, which costs CPU (under a second for 50 MiB in the
    test) but not memory. The catch-up slots bound how many run at once. An index of checkpoints per segment would
    remove the cost; it is not needed yet.
  - The full-screen renderer's never-repainted rows can be missing from a tail until the viewer loads earlier output.
    The fix is option (a), a follow-up.
  - Colours are not part of the prelude: a tail that starts inside coloured text draws its first characters
    uncoloured. This was invisible in every comparison.
- **Not a security-relevant change:** nothing is relaxed. The same `terminal:watch` and `recording:read` checks apply,
  and less output reaches the browser.

### ADR-0082 — Rich Markdown rendering: GFM, lazily loaded code highlighting and Mermaid in strict mode (security-relevant change)
- **Status:** Accepted, 2026-11-14 (operator request 2026-11-13: render Mermaid, highlighted code and all Markdown
  features in the inbox, queue and needs-you views).
- **Context:** `web/src/lib/markdown.ts` (marked + DOMPurify) renders every untrusted body: inbox items, task objectives,
  acceptance criteria and results, human-action bodies, details, answers and comments, messages, cross-space requests,
  knowledge answers, dreams, memory files, prompts and the event preview. It already did GFM tables and task lists. It
  forbade `<svg>`, showed fenced code as plain text and had no bound on nesting: a body of 2,000 nested list levels kept
  marked busy for minutes, 8,000 unmatched `*a ` for 15 s.
- **Decision:**
  - The shared renderer adds footnotes (`marked-footnote` 1.4.0), heading anchors (GitHub-style slugs, unique per body)
    and per-view ID prefixes (`user-content-<hash>-`, from an FNV-1a hash of the body so a link to a heading still works
    after a reload or in a new tab; a second view of the same body on the page gets `user-content-<hash>-1-` once
    mounted), so two bodies on a page never share an ID and no ID can clobber a DOM property. A body scrolls to the
    heading or footnote the address names once it renders. In-page links stay in the tab; every other link keeps
    `target="_blank"` and `rel="noopener noreferrer nofollow"`.
  - Sanitizing uses a DOMPurify instance of its own, so its hooks never touch mermaid's sanitizing (the shared
    instance). Images render only when they are attachment content URLs (`/api/v1/spaces/<space>/attachments/att_…/content`,
    exact pattern) or URLs the renderer's attachment resolver produced; any other image becomes a link (http/https) or
    its alt text. Forbidden in addition to before: `frame`, `button`, `textarea`, `select`, `link`, `meta`, `base`, the
    `srcset` and `sizes` attributes, and every `input` except task-list checkboxes. Attachment references are resolved
    in the sanitizer hook (one function, `AttachmentResolver`, so another transport such as the Telegram Mini App can
    supply blob: URLs), no longer by rewriting the source text. DOMPurify's URI allow-list has no `blob:`; a `blob:`
    URL is kept only when it is exactly one the resolver produced for this body, so a `blob:` URL written in a body is
    still removed.
  - Bounds before parsing, outside fenced code: indentation at most 64 columns, at most 16 stacked block markers per
    line, and a paragraph with more than 256 emphasis delimiters has them escaped (shown literally). A parser failure
    renders the body as escaped text.
  - Code: fences with a language are highlighted after mount with **@tanstack/highlight 1.2.12** (MIT; class-based,
    synchronous, about 15 kB for core plus the module, each of its 78 grammars a separate lazy chunk). Tokens are built
    as text nodes, never parsed as HTML. At most 50 blocks of at most 20,000 characters each, one at a time, yielding
    between blocks. Colors are app tokens (`--sm-code-*`, Night Owl / Light Owl like the docs site, each checked at
    4.5:1 in `contrast.test.ts`). Every block gets a copy button (Clipboard API; on an insecure origin the text is
    selected instead), and its `<pre>` is focusable for keyboard scrolling. Compared with Shiki (TextMate grammars plus a
    regex engine, much larger, colors inlined per theme) and highlight.js or Prism (class-based too, but not
    the package the operator asked for), TanStack Highlight is small, emits classes that follow both themes through
    CSS, and is synchronous and SSR-safe.
  - Mermaid: `mermaid` 11.17.2, the version the docs site uses (its configuration there is mermaid's defaults, so only
    the version is shared), loaded only when a body has a diagram and only once the diagram is near the viewport.
    `securityLevel: 'strict'`, `maxTextSize` 10,000 and `maxEdges` 500, at most 20 diagrams per body, renders serialized,
    temporary render elements removed on failure, and a queued render whose view went away (unmounted, or its source or
    theme changed) is skipped before mermaid starts. The returned SVG is sanitized again (DOMPurify SVG and HTML
    profiles with mermaid's own `foreignobject` addition; scripts, `<a>`, `<image>`, `<img>`, `<animate>`, `<set>`,
    `srcset` and handlers removed) before it reaches the DOM: an `<img>` in an HTML label would otherwise load any URL,
    with the session cookie on the same origin, or a tracking pixel where no CSP applies. Theme: mermaid's `base`
    theme with Night Owl or Light Owl colors, following the app's color scheme; `theme`, `themeVariables`, `themeCSS`,
    `darkMode` and the font are added to mermaid's `secure` keys, so a diagram's `%%{init}%%` or front matter can't
    change them.
  - Main-thread work: the size limits alone don't bound it. 4,000 bare node IDs fit in 10,000 characters and took
    7 seconds in one task; 21 such diagrams in one body, 66 seconds. Measured in Chromium (mermaid 11.17.2, node of
    2026-11-14), a render costs about 2.5-5 ms per node for flowcharts, class, state, ER and block diagrams and more for
    mind maps (50 nodes about 0.7 s, 100 about 1.4 s). So: a diagram has at most 500 statements (lines, `;` and `&`
    separated parts) and a body's diagrams at most 25,000 characters of source in all; a diagram over either renders
    as its source with the reason. A diagram of at most 50 statements and 2,500 characters renders on its own when
    near the viewport; a larger one shows a "Render diagram" button and renders only when clicked.
    `e2e/ui-markdown-diagrams.spec.ts` renders the slowest kinds at the automatic limit and checks that no long task
    runs 1 s or more (amended: the product target stays about 1 s per diagram; the e2e bound is 1.2× that, 1.2 s, as load
    margin, see #365 and #369, and the spec renders a small diagram of each costly kind first so that loading a kind's
    chunks (0.1-0.4 s, split over several tasks) is not part of a measured task, and bounds that first use apart;
    renders queue with a yield between them so each long task is one diagram's).
    A failed render shows a one-line message and the source; the source is always available under the
    diagram as its text alternative. `MermaidDiagram` renders one diagram from source on its own (for a future "view
    diagram" page).
  - Bundle: the eager JS stays where it was (+2.0 kB raw, +1.1 kB gzip, from chunk reshuffling and the theme's token
    variables); the MarkdownView chunks grow by 10.9 kB raw (4.7 kB gzip); the lazy highlighter is 14.8 kB (4.9 kB gzip) plus one small chunk per grammar, lazy mermaid 614 kB (148 kB gzip) plus its per-diagram-type chunks. `scripts/check-dist.mjs` fails the build when
    mermaid or the highlighter appears in an eagerly loaded chunk, and prints the sizes.
- **Security-relevant change:** SVG generated by mermaid from untrusted source now reaches the DOM (bodies still cannot
  contain `<svg>`). It is bounded by mermaid's strict mode, a second sanitizing pass and the UI's CSP (`script-src 'self'`,
  `img-src 'self' data: blob:`), which also stops a diagram's style from loading remote content. Everything else in
  this decision tightens the sanitizer. Hostile inputs are tested in `markdown.test.ts` (XSS vectors, pathological
  nesting and delimiters, huge bodies and diagrams, `blob:` URLs), `mermaid.test.ts` (configuration and secure keys,
  SVG sanitizing including label images, statement limit, skipped renders) and `highlight.test.ts` (tokens as text).
- **Consequences:** a body over the bounds still renders, just with less structure; pathological bodies take at most a
  few seconds to render rather than minutes (raw HTML nesting has no separate depth limit). A diagram renders on the
  main thread (mermaid needs the DOM): automatically up to about 1 s each, larger ones only on a click, and none over
  the statement limit or the body's budget.

### ADR-0083 — Telegram bot and Mini App as a person's channel (security-relevant change)
- **Status:** **Proposed**, 2026-11-14 (operator request; design reviewed once and finalized with the operator's answers
  of 2026-11-14 to Q1–Q14, listed at the end; the points they settle are marked **(Qn)**). Nothing is implemented. Work
  packages TG-0…TG-14 in PLAN.md; requirements SM-TG-001…014 (GOAL.md); contract `docs/contracts/telegram.md` (Bot API
  10.4, read 2026-11-14). The Mini App reuses the web Markdown renderer of ADR-0082 (web Markdown renderer, in review).
- **Why it is security-relevant:**
  - It adds an **authentication channel**: a Telegram account linked to a SpaceMan user acts as that user, through a
    link, a Telegram principal and a Mini App session.
  - It adds **public routes outside `api.Handler()`**: the Telegram webhook and the Mini App session exchange.
  - It sends **content to a third-party cloud**: chat messages are stored on Telegram's servers and are not end-to-end
    encrypted.
  - It **relaxes the UI's frame and script policy** for one host: the Mini App host `tg.<central host>` may be framed
    by `https://web.telegram.org` and loads one script from telegram.org.
  - It changes a documented product statement: "SpaceMan sends no e-mail or chat notifications" (ADR-0046,
    `internal/api/prefs.go`) gets a Telegram exception.

  Nothing is relaxed for the main host, for API tokens, for the SpaceMan MCP or for any existing principal.
- **Context (code, at v0.1.4, `9de7f15`):**
  - The UI's headers block a Mini App: `frame-ancestors 'none'` and `script-src 'self' 'wasm-unsafe-eval'` in the CSP
    (`web/handler.go:15-17`) and `X-Frame-Options: DENY` (`:23`). The session cookie is `__Host-sm_session`
    (`sm_session` on plain http), host-only, `SameSite=Lax` (`internal/api/middleware.go:46-51`,
    `internal/api/authn.go:61`), so it doesn't travel into Telegram Web's cross-site iframe.
  - There is no inbound webhook (`internal/events/source.go:18`, SM-EVT-019), and unauthenticated mutating requests fail
    the same-origin check (`internal/api/middleware.go:194`, `sameOrigin` at `:225-234` compares `Origin` with
    `PublicURL`).
  - `InProcessHandler` accepts only an MCP principal with a token ID (`internal/api/api.go:171-175`, ADR-0063).
  - `authorizeOps` refuses Session-but-not-Filtered, UserOnly, Reauth and MFA rules for MCP principals
    (`internal/api/rules.go:122`), checks CSRF for every principal with a `Method` and no token ID (`:152`), and skips
    step-up for principals with a token ID (`:156`).
  - Raw routes (`authorizeRaw`, `internal/api/recordings.go:244-262`) and the change feed `GET /api/v1/watch`
    (`api.go:197`) don't go through `authorizeOps`.
  - `authenticate` ignores an `Authorization` header that isn't `Bearer` and falls back to the session cookie
    (`internal/api/middleware.go:159-193`).
  - `approverStillAuthorized` (`internal/app/central.go:858-895`) treats an unknown `Via` as the user's own subject.
  - `Principal.Subjects()` returns the token subject and the user subject for a token principal
    (`internal/auth/sessions.go:72-90`), and `AllowedAll` requires every subject (`internal/authz`), so a token is never
    wider than its user. SSO-mapped grants live on `user:<id>#sso` and are re-synced only at SSO sign-in
    (`internal/auth/sso.go:12-14`).
  - `NotificationPrefs` (`internal/api/prefs.go:20-33`) has no timezone; the only IANA zone in the code is per schedule
    (`internal/schedule`, embedded `time/tzdata`).
  - Central's public handler mounts `/api/`, `/agent/` and `/` on one mux (`internal/app/central.go:676-692`); nothing
    routes by host.
  - Changes must not fan out (ADR-0078): one read per resource, coalesced windows, no per-user feeds, no per-tick
    writes.
- **Decision:**
  1. **A module inside central, not a separate service.** `internal/telegram` (packages `botapi`, `send`, `updates`,
     `link`, `render`, `cards`, `notify`), wired in `internal/app/central.go` and enabled only when a bot is configured.
     It reuses authorization, the change feed, the eventbus, audit, attachments and the in-process handler, so it needs
     **no new credential** to central. Modes: `webhook` (default) or `polling` (`getUpdates`, outbound only), sharing one
     dispatcher. One bot per central **(Q5)**: "SpaceMan Bot", created by the operator in BotFather.
  2. **Linking: a web-initiated code, confirmed in Telegram and in the web (Q7).**
     1. The web Account page creates a code with `create-telegram-link-code`, rule `{Session, UserOnly, Reauth}` (a fresh
        login; for SSO users an OIDC step-up). The code is 32 random bytes as base64url (43 characters, fits the
        64-character `start` parameter); only its SHA-256 is stored; TTL 10 min (`link_code_ttl_seconds`, 120–1800). The
        page shows `t.me/<bot>?start=<code>` and a QR code.
     2. The user sends `/start <code>` in a **private** chat (refused in groups). The bot redeems the code (hash matches,
        unexpired, unused), records the pending Telegram identity (`from.id`, username, name) and asks: "Link this
        Telegram account to SpaceMan at **central.example.com** as **Jane Doe** (j\*\*\*@example.com)? [Confirm] [This wasn't
        me]" (the host comes from `PublicURL`; the name and masked e-mail are those of the code's user). "This
        wasn't me" cancels the code and is audited.
     3. The web page short-polls `get-telegram-link-code` every 2 s while open, shows "Telegram user *name*
        (@username, id …) wants to link", and `confirm-telegram-link` (`{Session, UserOnly, Reauth}`, same session)
        activates it. The page also shows and saves the user's timezone (decision 12).
     - **Why both sides:** a leaked code can't bind an attacker's Telegram account (the victim must confirm in a fresh
       web session that names the attacker's Telegram account); an attacker's own code sent to a victim can't bind the
       victim's Telegram to the attacker's account unseen (the Telegram step names the host and the attacker's account).
       Every inbox draft card names the current space and account, so a mis-link shows at first use.
     - One active link per Telegram user and, by default, one per SpaceMan user (`links_per_user`, 1–3, default 1); both
       are unique indexes. A link belongs to one bot: rotating the same bot's token keeps links; configuring a bot with a
       different `getMe` ID revokes every link.
     - **Revocation:** `/unlink` or the Account page (`delete-my-telegram-link`, `{Session, UserOnly}`), an admin
       (`delete-telegram-link`, StepUp `user:write`), a disabled user (suspended), a different bot. Every path takes
       effect on the next update and ends Mini App sessions at once; links are cached in memory and invalidated over an
       in-process eventbus topic `telegram.link`.
     - Links are reconfirmed from the web every 90 days (`link_reconfirm_days`, 7–365) **(Q8)**.
  3. **Never wider than the user, checked at request time (Q8).** Every link has its own Casbin subject
     `telegram:<link_id>` holding the link's capped grants, written with the path API tokens use (`insertGrants`,
     validated with `authz.Covers` against the user's grants at confirmation and on a cap change). A Telegram
     principal's `Subjects()` is `[telegram:<link_id>, user:<id>]`, so `AllowedAll` gives the **intersection** of the
     link's cap and the user's current grants: a grant removed from the user applies at once, and the notifier's
     recipient check and the `approval:decide` check in `respond-human-action` (`internal/api/human.go:280-285`) apply
     the cap with no extra code. The default cap is `operator` in every space the user can read
     (`link_default_max_role`: `viewer` or `operator`); "same as my grants" only if `link_allow_admin_cap` is on
     (default off). An optional per-link space allowlist narrows further. The second subject is the **local**
     `user:<id>`; `user:<id>#sso` only when `link_sso_grants` is on (default off), and then only until the absolute
     expiry of the SSO session that confirmed the link (`sso_until`), after which the link falls back to `user:<id>`.
  4. **The Telegram principal and the exact `internal/api` changes (review blocker B2).** A new principal method
     `telegram` with `User`, `TelegramLinkID` and `Channel: telegram`. **`TokenID` and `RootTokenID` are never set.**
     The bot calls operations through `InProcessHandler`, the Mini App over HTTP with its session header (decision 7).
     Each change has its own test:
     1. **`InProcessHandler` guard** (`api.go:171`): from "ViaMCP with a TokenID" to "(ViaMCP and TokenID ≠ "") or
        (ViaTelegram and TokenID = "" and RootTokenID = "")". Root and any other kind are still refused. Test: a
        Telegram principal with a TokenID is refused; a plain session principal is refused.
     2. **Refusal class** (`rules.go:122`): the MCP refusal becomes `p.ViaMCP() || p.ViaTelegram()`, so
        Session-but-not-Filtered, UserOnly, Reauth and MFA rules are refused. The only exceptions are the Telegram
        self-service operations (the user's own link preferences and timezone, own unlink), declared with a new rule
        flag `TelegramSelf`, which are never Reauth or MFA. Test: an exhaustive loop over every rule with Reauth, MFA or
        UserOnly returns 403 for a Telegram principal.
     3. **CSRF** (`rules.go:152`): the condition gains `&& !p.ViaTelegram()`. A Telegram principal carries no cookie
        (in process for the bot; a header for the Mini App), so there is no ambient credential for CSRF to protect.
        Test: a Telegram mutation succeeds without `X-CSRF-Token`; a cookie-session mutation without it still fails.
     4. **Step-up** (`rules.go:156`): **unchanged.** With an empty TokenID this branch would demand recent
        authentication; it is unreachable because change 2 already refused every Reauth/MFA rule. Test (mutation): with
        change 2 reverted, the request fails with "re-authentication required", never succeeds.
     5. **`approverStillAuthorized`** (`app/central.go:858-895`): a branch for `Via` prefix `telegram:` requires the
        link to exist and be `active` and its user to be enabled, builds the subjects of decision 3 and checks
        `AllowedAll(…, approval:decide)`. Test: an approval decided from Telegram fails its execution recheck after the
        link is revoked or capped to viewer.
     - **Audit:** `api.Actor(ctx)` gives `Via: "telegram:<link_id>"` and `Channel: "telegram"` on every mutation's audit
       row. A Telegram actor is a person, so unlike MCP it may respond to human actions.
  5. **Operation classification: an allowlist over every entry kind (review blocker B1).** `internal/telegram/ops.go`
     classifies every OpenAPI operation as `chat`, `miniapp`, `both` or `excluded`, and covers three entry kinds: huma
     operations (in `authorizeOps`: 403 "not available from Telegram"), raw routes (a new `RawRoute.Telegram` class
     checked in `authorizeRaw` after authentication) and the change feed (`watchHandler` refuses a Telegram principal
     unless the class allows it). The MCP endpoint refuses the Telegram scheme outright. A test walks the registered
     huma operations, every `Deps.Raw` pattern and the watch route, as ADR-0063's test does, and **fails on anything
     unclassified**, so every new operation or raw route forces a decision.
     - **Initial allowlist:** list/get spaces, `get-attention`, `list-pending-human-actions`; inbox list/get/create/
       set-status; tasks list/get/set-status/move/`decide-incident` (`create-task` from the Mini App only, for
       operators, **(Q10)**); human actions list/get/respond/assign/comment/clarify/cancel/move and
       `list-space-human-types` (custom schemas come with `get-human-action`'s `type_spec`, so `get-human-type` is not
       needed); `get-action-approval`; attachments upload/get; messages list/get/send/reply/ack/resolve; runs list/get
       and `stop-run` **(Q3)**; the user's own Telegram settings (`TelegramSelf`).
     - **Raw routes:** attachment content `…/attachments/{id}/content` → `miniapp`; the terminal stream
       `…/runs/{run}/terminal` → `miniapp` only when the space's `terminal_watch` is on **(Q3)**; recording download,
       transcript and space export → `excluded`; `GET /api/v1/watch` → `miniapp`.
     - **Never from Telegram** (by classification, not UI hiding): every Reauth, MFA, UserOnly or personal Session
       operation (API tokens, passwords, sessions, identities, recovery codes); terminal takeover, `send-input`, run
       launches, terminal sizes; secrets, accounts, credentials, Git keys, Harbor Pilot, gateway and MCP servers,
       skills, prompts, roles, policies, human type definitions and permissions, event connections, templates and
       subscriptions, cross-space settings; users, grants, OIDC providers, root token, audit verification, backups,
       restore, purge, retention, deletions of recordings and transcripts, nodes, relocation, space state; all Telegram
       configuration; bulk approvals (SM-HUI-005); HallPass approvals (they stay in HallPass, SM-APPR-006); anything in a
       space whose Telegram content level is `off`.
  6. **The Mini App on its own cookieless host `tg.<central host>` (Q14; review blocker B4).**
     - **Why:** with the cookie fallback of `authenticate`, a request carrying `Authorization: Telegram <bad>` and an
       ambient cookie on a shared origin would run as the full web session. A host of its own removes the ambient
       credential instead of relying on every future `authenticate` change to keep a rule: `__Host-sm_session` is
       host-only with no `Domain`, so browsers never send it to `tg.…`, and the `__Host-` prefix stops `tg.…` from
       planting one on the main host.
     - **Routing:** the same central process and listener. `Central.Handler` first compares `hostOf(r.Host)` (lower-cased,
       port stripped) with the stored `miniapp_host`: equal → the Mini App handler; anything else → today's handler,
       unchanged. Only `r.Host` is used; `X-Forwarded-Host` is never trusted for routing (the proxy must preserve
       `Host`). With no bot or an empty `miniapp_host`, the Mini App handler isn't mounted. `miniapp_host` must be a bare
       DNS name (no scheme, port or path), not an IP address and not `PublicURL`'s host; changing it is StepUp
       `system:write` and audited. **Amended (fail closed, 2026-11-15):** central's configuration
       `telegram.miniapp_host` names the Mini App host statically, and a request for a Mini App host never reaches
       today's handler, whatever the bot's state; see "Mini App host fails closed" below.
     - **Served on `tg.<host>`, and nothing else** (anything not listed is a plain 404, no redirect):

       | Path | Served |
       |---|---|
       | `GET /` and the shell's client routes | `tg.html`, SPA fallback, the Mini App headers below, `Cache-Control: no-cache` |
       | `GET /assets/*` | the hashed build assets of the same `//go:embed` (static code only) |
       | `POST /api/v1/telegram/session` | the session exchange (decision 7): public, 8 KiB body, rate-limited |
       | `/api/v1/*`, `GET /api/v1/watch`, allowed raw routes | the **same** API handler in **Telegram mode** |
       | `GET /tg-dl/{id}` | signed downloads (decision 8); the only route with a CORS header |

     - **Never served on `tg.<host>`:** the main web UI (`index.html` and its routes); `/api/v1/auth/*` (sign-in,
       callbacks, step-up, sign-out, CSRF: no cookie is ever set or read there); operations classified `excluded` or
       `chat` (403); `/agent/*` and the MCP endpoint; `POST /telegram/webhook/*` (main host only).
     - **Never served on the main host:** `tg.html` (excluded from the main UI's static and SPA serving);
       `POST /api/v1/telegram/session`, `POST /api/v1/telegram/download-links`, `GET /tg-dl/*`; and the
       `Authorization: Telegram` scheme, which the main host's `authenticate` **rejects with 401 before the cookie is
       looked at**, so a Telegram header never combines with a cookie.
     - **Telegram mode of the API handler** (a host flag on the same `api.Handler()`, not a copy): the `Cookie` header
       is deleted before `authenticate` (defence in depth); only `Authorization: Telegram <token>` authenticates;
       `Bearer` (API, root or internal tokens) → 401; no header → anonymous, which reaches only the session exchange
       (every other `Public` operation answers 401 there); a response-writer wrapper drops any `Set-Cookie` and counts
       it in a metric, and a test asserts it never fires; `sameOrigin` compares `Origin` with `https://<miniapp_host>`;
       the watch revalidation (`watch.go:160`) gains a `telegram` case (session exists, link active, user enabled).
     - **No CORS on the API, by decision.** The Mini App document comes from `https://tg.<host>/` (inside Telegram Web's
       iframe its origin is still `tg.<host>`) and calls only `https://tg.<host>/api/v1/…`: same-origin, no preflight,
       even with the `Authorization` header. The API sends no `Access-Control-*` header on either host, and `OPTIONS`
       preflights get no CORS answer; adding CORS would only widen who can call the API from a browser. The one
       exception is `GET /tg-dl/{id}` (decision 8).
     - **Headers on `tg.<host>` only:** `script-src 'self' 'wasm-unsafe-eval' https://telegram.org/js/telegram-web-app.js`
       (the exact script URL, not the host; CSP path matching is exact for a path not ending in `/`) **(Q11)**;
       `frame-ancestors https://web.telegram.org` and **no** `X-Frame-Options`; `default-src 'self'`,
       `connect-src 'self'`, `img-src 'self' blob: data:`, `style-src 'self' 'unsafe-inline'`, `font-src 'self' data:`,
       `worker-src 'self' blob:`, `base-uri 'none'`, `object-src 'none'`, `form-action 'self'`; kept:
       `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `Cross-Origin-Resource-Policy: same-origin`,
       `Cross-Origin-Opener-Policy: same-origin` (re-checked on Telegram Web in real verification). `'self'` is
       `https://tg.<host>`, so the shell can't call the main host. Bot API 10.2's origin hardening confines Mini App
       methods to that origin; the BotFather opt-out stays off.
     - **The main host is untouched:** `frame-ancestors 'none'`, `X-Frame-Options: DENY` and its `script-src` stay, with
       a test.
     - Development and tests use `http://tg.localhost:<port>/` (Chromium resolves `*.localhost` to loopback) and Go tests
       set `Host` on requests.
  7. **Session exchange (validated `initData`, never the cookie).** `POST /api/v1/telegram/session {init_data}`, Mini App
     host only, 8 KiB body. Validation per the contract: strict query parsing (duplicate keys rejected); the
     data-check-string of every field but `hash`, sorted; `secret_key = HMAC-SHA256("WebAppData", bot_token)`; the hex
     HMAC compared with `hash` by `hmac.Equal`; `auth_date` at most 5 min old (`init_data_max_age_seconds`, 60–3600) and
     at most 30 s in the future; a **single-use replay cache** of accepted initData SHA-256s for the max-age window
     (in memory, capped at 10 000, oldest dropped); `user.id` must have an active link to an enabled user;
     `start_param` is a routing hint only and authorizes nothing. Go standard library only (`crypto/hmac`,
     `crypto/sha256`).
     - **The session** is an opaque `spaceman_tgs_` plus 43 random characters, held **in memory only** as a SHA-256 →
       session map (one central, SM-INV-001); idle 15 min (`miniapp_session_idle_seconds`, 300–3600), absolute 1 h
       (`miniapp_session_absolute_seconds`, 900–43200). It travels only as `Authorization: Telegram <token>`: never a
       bearer token, never a cookie, **never in a URL**. It ends on unlink, cap change, user disable, a grants change
       (`grants.changed`), a bot change or a restart. The client then shows "Session ended — close and reopen the app"
       and never retries in a loop (initData is single-use).
     - **Rate limits:** 20/min per IP and 10/min per Telegram user; failures are audited in aggregate (one row per IP
       per window).
  8. **Transports the existing pages need with a header-only session (review blocker B3).** The change feed and the
     terminal stream use a **fetch-based SSE reader** (same parser, manual `Last-Event-ID` resume, backoff; `watch.ts`
     gets a transport interface and the web keeps `EventSource`; ADR-0078's `live=1` and 250 ms window are unchanged).
     Inline images are fetched with the header into **blob URLs**: only when visible, at most 4 at a time, only the
     allowlisted raster types, capped at 25 MiB, revoked on unmount. Downloads use **signed single-purpose links**:
     `POST /api/v1/telegram/download-links {space_id, attachment_id}` (`attachment:read`) returns
     `https://<miniapp_host>/tg-dl/<id>`, where `<id>` is 32 random bytes (a lookup key held in memory with attachment,
     space, link and expiry); TTL 60 s, at most 3 uses; redemption re-checks that the link is active, that
     `attachment:read` holds with the link subject and that the attachment is still in that space; the answer carries
     `Content-Disposition: attachment`, `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `nosniff` and exactly
     `Access-Control-Allow-Origin: https://web.telegram.org` (needed by `WebApp.downloadFile`), never with
     credentials; logs record `/tg-dl/<redacted>`. Attachments only: recordings, transcripts and exports stay
     excluded.
  9. **Webhook hardening.** `POST /telegram/webhook/<hook-id>` (16 random bytes kept with the bot), on central's
     top-level mux beside `/api/` and `/agent/`, **outside** `api.Handler()`, on the main host only. In order: method
     and `Content-Type: application/json`; body limit 256 KiB (413 above); `X-Telegram-Bot-Api-Secret-Token` compared
     with `subtle.ConstantTimeCompare` **before any parsing** (401, a metric, an audit row at most once a minute); an
     optional source-IP allowlist (`webhook_ip_allowlist`, empty and so off by default, because it is only safe when
     the proxy's client IP is trustworthy); a bounded JSON decode; `update_id` dedupe over the last 4096; a bounded
     worker queue (1024 updates, 4 workers, sharded by chat for ordering); **200 at once**, or 503 when the queue is full
     so Telegram retries. Updates are never handled inside the request, and no method call is returned in the body.
     `setWebhook`: `allowed_updates = [message, callback_query, my_chat_member]` (`chat_member` only in group mode),
     `max_connections = 10`, `drop_pending_updates` on reconfiguration. **Accepted:** an update answered with 200 but
     still queued is lost if central stops; every capture therefore ends with an explicit acknowledgement or card edit,
     so a user who sees none resends. Unlinked users get one linking reply at most once an hour (an LRU of 10 000, and
     1 reply/s across all of them); everything else from them is dropped **without any read**. Groups the bot is added
     to without a binding are left at once. Inbound limits per link (30 actions/min with a burst of 10, 60 inbox items/h,
     50 attachment downloads/h) and globally (20 updates/s).
  10. **The bot token.** It reaches central only through the write-only `bot_token_wo` (+ `bot_token_wo_version`) of
      `spaceman_telegram_bot`, or the equivalent write-only field of `put-telegram-bot`. It is sealed in a singleton
      `telegram_bot` row with `keyring.Seal("credential", FieldAAD("telegram_bot","token",…))`, like the Harbor Pilot
      connection, and never readable: reads show `has_token`, `token_version`, the bot ID and username. The webhook
      `secret_token` (32 random bytes, base64url) is generated by central, sealed the same way and rotated on every token
      set. The token is used only by the outbound client and never appears in logs, metrics or errors (Bot API URLs
      contain it, so the client logs method names only); file URLs contain it too, so files are always fetched
      server-side.
  11. **Every Telegram setting is configurable through the API and terraform-provider-spaceman (operator requirement,
      2026-11-14), with one exception.** Each setting has a StepUp, audited operation with `If-Match` versions
      (`system:write` globally, `space_config:write` per space) and a provider attribute:
      - `spaceman_telegram_bot` (singleton, import ID `telegram-bot`; `get/put/delete-telegram-bot`): `bot_token_wo`,
        `bot_token_wo_version`, `enabled` (default `false`), `mode` (`webhook`|`polling`), `miniapp_host` (empty = Mini
        App off), `webhook_ip_allowlist` (set of CIDRs, empty = off); computed `bot_id`, `username`, `has_token`,
        `token_version`, `webhook_status`. Delete removes the webhook and turns Telegram off; links stay and resume if the
        same bot is configured again.
      - `spaceman_telegram_settings` (singleton, import ID `telegram-settings`; `get/put/delete-telegram-settings`, kept
        apart from the bot row so a policy change never touches the sealed token): `link_default_max_role`
        (`viewer`|`operator`, default `operator`), `link_allow_admin_cap` (`false`), `link_sso_grants` (`false`),
        `link_reconfirm_days` (7–365, `90`), `links_per_user` (1–3, `1`), `link_code_ttl_seconds` (120–1800, `600`),
        `init_data_max_age_seconds` (60–3600, `300`), `miniapp_session_idle_seconds` (300–3600, `900`),
        `miniapp_session_absolute_seconds` (900–43200, `3600`), `send_limits {…}` (each at or below Telegram's FAQ
        limits), `inbound_limits {…}`, `notification_defaults {…}` (the Q9 set), `topics_mode_default` (`false`). Delete
        resets the built-in defaults.
      - `spaceman_space_telegram` (per space, import ID = space ID; `get/put/delete-space-telegram`): `enabled`,
        `content_level` (`full`|`summary`|`off`), `enforced_approvals` (`web_only`|`confirm`), `topics`,
        `terminal_watch`, and later `group_chat_id` (group mode). A space without a row, or disabled, is invisible to
        Telegram.
      - **The exception: the Bot API base URL** (`telegram.api_base_url`, central's YAML config, default
        `https://api.telegram.org`) has **no** API field and no Terraform attribute, with a schema test. An API-settable
        URL would let anyone holding `system:write` point the client at their own server and receive the write-only
        token, defeating `bot_token_wo`. It exists for the fake server in tests and a possible local Bot API server, a
        deployment setting like `PublicURL`.
      - Not in Terraform either, as personal runtime data like web notification preferences: links, link codes and each
        user's own preferences and timezone.
  12. **A per-user timezone (Q9: per user, no global timezone).** `NotificationPrefs` gains `timezone` (an IANA name,
      `""` = unset) in the existing `notification_prefs.prefs_json` (no migration), validated with the embedded zone
      database as `internal/schedule` does, edited on the web Account page, in the Mini App and with `/settings`. The
      link confirmation page pre-fills it from the browser if the user has none, visibly. The digest time and quiet
      hours are local wall-clock times in that zone, DST included (a skipped time fires at the next valid minute, a
      repeated one once). With no timezone the digest and quiet hours are **off** for that user and the bot says why;
      there is no server-wide fallback zone.
  13. **Content leaves for Telegram's cloud only per space and within fixed limits (Q1).** Spaces are opt-in;
      `content_level` `full` (the default once enabled) renders bodies in chat, `summary` keeps bodies in the Mini App
      (phone to central directly, never through Telegram), `off` hides the space. **Never in chat, at any level:**
      terminal output, responses hidden by `response_hidden`, contents of non-allowlisted attachment types (a link
      only), secrets of any kind. `protect_content` is set on every message with a body or attachment (it doesn't stop
      screenshots). Logs and metrics never contain message text, callback arguments or initData; labels are bounded
      (method, result, class). Markdown is rendered to Telegram entities or rich-message blocks from SpaceMan's own
      AST (goldmark), so Telegram's MarkdownV2/HTML parsers never see untrusted text; links are http, https or mailto
      only; Mermaid is a code block plus a Mini App button (no server-side rendering).
  14. **Enforced approvals are web-only by default (Q2).** Advisory approvals can be decided in chat (Approve →
      Confirm; Deny needs a note). Implementation detail (TG-7-2): see "Approvals from Telegram" under the
      implementation notes below. An enforced approval (ADR-0024) shows operation, resource, scope, expiry, uses and the
      argument digest (never arguments or secrets, SM-APPR-005) with "Decide in browser"; a space may set
      `enforced_approvals = confirm` to allow a two-step confirmation in chat. Authorization is rechecked at response
      time either way (SM-APPR-003), with change 5 of decision 4 for Telegram actors. Never in bulk (SM-HUI-005). Every response
      carries the card's version as `If-Match`, so a conflict means someone else won (SM-HUM-007).
  15. **Notifications follow ADR-0078: no fan-out.** One in-process consumer: the eventbus change topic is a doorbell
      only; `changes` are read after an **in-memory** cursor starting at the newest change (no history replay, no cursor
      table, no per-tick writes); 250 ms windows reduced to distinct `(resource_type, resource_id)` of `human_action`,
      `inbox_item`, `task`, `message` and terminal or failed `run`; at most 500 keys per window (then one "many changes"
      message per chat); **one read per distinct resource** as the system principal; recipients computed in memory from
      cached links with `AllowedAll` on the link's subjects, the type's `view_role`, the content level and the
      preferences, with no query per recipient. **Telegram's own state (codes, links, settings) writes no change-feed
      entries** (a change with a NULL space reaches every watch stream and would leak link IDs); caches use the
      `telegram.link` eventbus topic and the confirm page short-polls. One outbound sender with token buckets (25/s
      global, 1/s per chat with a burst of 3, 20/min per group; edits and deletes count as sends), five priority
      classes, coalescing per (chat, resource), bounds (5000 total, 50 per chat, lowest class dropped first), `retry_after`
      honoured (at most 3 retries), and a 403 "blocked" marking the link `blocked` until the user writes again. Sent-card
      mappings (`telegram_messages`) are flushed in batches (at most one transaction a second or per 100 rows) and pruned
      after 30 days. The digest is one `human.Deadline{Name:"telegram.digest"}` waking at the earliest link's due
      instant; its `Due` only enqueues and never returns an error caused by Telegram (that would back off the shared
      human deadline loop). **Measured acceptance:** 1000 `human_action` changes for 50 actions in a second with 5
      linked users give at most 50 reads; no `changes` reads while idle; no writes for windows that send nothing. **Real bound with
      updates (`TestBudgetUpdates`):** per window one `changes` read per 200 changes and one resource read per distinct
      resource; a mapping lookup (`ListTelegramMessagesByResource`) only for a resource whose change is not a creation
      and that at least one link may see, and at most once per resource per process lifetime (a cold process after a
      restart pays one per resource, 50 for 50 resources); `LatestChangeSeq` once per window; the permission loads of
      the reader (`Human.Permissions`) once per space per window. The recipient check is repeated from memory when a
      queued card is sent, so access revoked while a card waits in the sender drops it. A card with a body at the `full`
      content level is sent with `protect_content`. A failed `changes` read re-arms one retry after a second for the
      unread rest.
      **TG-6-2:** reminders, escalation and expiry stay the human service's (they write a change; the notifier reacts
      and has no timer of its own). A reminder or escalation of a pending action whose card exists is a separate
      message (an edit makes no sound), announced once per chat (`escalations`, `reminders` push/digest/off), and an
      assignment to the link's user is announced by `assigned_to_me`, which also lets a low-priority assignment
      create the card; the instants announced are kept in memory and, after a restart, start at the mapping's last
      touch. Quiet hours set `disable_notification` when the message is *sent*, judged in the user's zone
      (`notification_prefs.timezone`, read for all linked users in one query on each link reload); no zone, no
      quiet hours and no digest. Digest-delivered items (inbox, tasks in review, failed runs, digest reminders) collect
      in a bounded in-memory buffer (50 per link, lost on restart, removed when the resource finishes); `NextDigest` and
      `DigestDue` of the `telegram.digest` deadline read memory only, `DigestDue` enqueues and never returns an error,
      and the digest is rechecked (access, mute, space visibility) and rendered with titles only when it is sent;
      a link with nothing collected gets none; a link without a zone or with the digest off collects nothing, and items older than 48 hours are left out. Announcements are at most once, barring a crash before the mapping flush (the announced instants then restart from the mapping's older touch, so one may repeat): after a restart a card's assignee is unknown until its next change, so the first assignment seen on such a card is not announced, and an alert queued when the process stops is lost. A queued alert (reminder, escalation, assignment) is rechecked at send time for the link, the grants and the space's visibility (like a card), but not against the resource's own state: an alert for an action that was resolved while it waited is still sent. `telegram_messages.created_at` is refreshed by every send, edit and
      announcement, and retention prunes rows older than 30 days in batches of 200.
  16. **What SpaceMan uses of Telegram's newer features:** private-chat topics (opt-in per space, M3, **(Q6)**), rich
      messages with an entity fallback **(Q12)**, styled buttons, `copy_text`, `disabled`, and ephemeral messages in group
      mode. **Not used:** guest mode, bot-to-bot, managed and business bots (each lets content or commands arrive from
      something that isn't a linked user), widgets, polls, draft streaming (later). v1 is **private chats only**; group
      mode (a forum supergroup bound to one space by StepUp `space_config:write`, plus `telegram_group:write`, admins only, `summary` by default, every tap
      authorized as the tapping user's own link, group membership granting nothing) is M3 **(Q4)**. Talking to control
      from Telegram (a message to the control run as the user) is in M1 **(Q13)**.
- **Alternatives rejected:**
  - **A separate service:** it would need an API token per user (bearer tokens skip step-up, and they would have to be
    stored) or a super-token wider than any user. A central module needs no new credential.
  - **Bearer tokens for the bot or the Mini App:** a token ID skips step-up (`rules.go:156`) and a bearer token in a
    browser is a stealable credential; the Telegram principal has no token ID and in-memory sessions only.
  - **The same origin under `/tg/`:** it works with a Telegram scheme that never falls back to the cookie and
    `credentials: 'omit'`, but every future `authenticate` change would have to keep those rules, and the main host would
    need a relaxed `frame-ancestors` for one path.
  - **An API-settable Bot API URL:** leaks the write-only token to anyone with `system:write` (decision 11).
  - **Telegram OIDC sign-in** as an `oidc_providers` entry: proves the Telegram identity in the browser but makes Telegram
    a SpaceMan IdP and widens sign-in **(Q7)**.
  - **Server-side Mermaid rendering:** a headless browser on central is new runtime and attack surface.
  - **A local Bot API server:** lifts file limits but needs `api_id`/`api_hash` and another process; the base URL setting
    leaves it possible later.
  - **Vendoring `telegram-web-app.js`:** no third-party script, but manual updates when Telegram changes it **(Q11)**.
- **Consequences:**
  - Central gains an internet-facing Telegram surface, isolated in its own route group with its own metrics; the first
    such route outside `api.Handler()` gets a security review (TG-3a), and so does the security core (TG-4a).
  - A person can act from a phone without the web UI, but never wider than in the web and never on anything that needs
    step-up. Chat content lives on Telegram's servers within the space's content level.
  - Production needs a second DNS name and certificate (`tg.<central host>`), a proxy that preserves `Host`, an IPv4
    TLS route for the webhook and egress to `api.telegram.org`; these are deferred deployment items, not SpaceMan code.
  - In-memory state (sessions, replay cache, conversation steps, download links) is lost on restart: users reopen the
    Mini App or tap again.
  - "SpaceMan sends no e-mail or chat notifications" becomes "no e-mail; chat notifications only through the Telegram
    bot, once configured" (ADR-0046 is otherwise unchanged).
  - Expensive to undo, decided here: one bot per central with per-bot links; the subject set (local grants, SSO only
    bounded); inbox items from Telegram use `source_kind = operator` with `source_label = "Telegram"` (a new kind needs
    a table rebuild); the webhook path shape; the Mini App host; the Terraform resource and attribute names above.
  - Evidence stays honest: everything is built and tested against a fake Bot API server (`internal/telegram/tgtest`)
    and `tg.localhost`; real verification needs an operator-provided test bot (`SPACEMAN_REAL_TELEGRAM=1`, TG-14), and
    until then the status is "tested (simulated)" at most.
- **Operator answers (2026-11-14):**
  - **Q1–Q13:** the proposed defaults, as above: spaces opt-in with `full` bodies once enabled (Q1); enforced approvals
    web-only with a per-space opt-in (Q2); stop runs for operators with a confirmation, no launch, watch-only terminal
    off by default per space (Q3); private chats in M1/M2, groups in M3 (Q4); one bot per central (Q5); topics mode
    opt-in in M3 (Q6); web-initiated code with both-side confirmation, one Telegram account per user, no Telegram sign-in
    (Q7); local grants, `operator` cap, SSO grants only bounded and off by default, reconfirm every 90 days (Q8); the
    proposed notification defaults (Q9); no task creation in chat, "New task" in the Mini App for operators (Q10); the
    official script with an exact-URL CSP (Q11); rich messages with an entity fallback (Q12); talk to control from
    Telegram in M1 (Q13).
  - **Q5 bot name:** "SpaceMan Bot", created by the operator in BotFather.
  - **Q9 timezone:** each user's own timezone, no global timezone; digest and quiet hours are in it (decision 12).
  - **Q14 Mini App origin:** its own cookieless host `tg.<central host>` (decision 6).
  - **New requirement:** every Telegram setting configurable through terraform-provider-spaceman, the token write-only
    (decision 11; the base URL exception follows from it).
  - **Infra:** no deployment requests for Telegram until the operator says so; development and tests don't need any.
- **Implementation notes (TG-3a, 2026-11-14):**
  - **Migration 0051** creates every Telegram table (plan §5.2). It needs 0050 (the usage-limit
    work) to be released first; central refuses a database with a gap below its version. Departures from the plan's
    table list, none weakening anything: `telegram_bot` and `telegram_settings` are keyed by a `singleton = 1` column
    (no ID); `telegram_links` also stores `bot_id` (a link belongs to one bot) and `updated_at`; `telegram_messages`
    has a nullable `space_id` so a space purge removes its rows; link codes store `created_at` and `redeemed_at`. **One
    live link per Telegram user** is a partial unique index (`state <> 'revoked'`); links per SpaceMan user are not a
    unique index, because the `links_per_user` setting allows 1–3, so TG-4b checks it when a link is confirmed.
  - **Webhook order as built:** a configuration and the hook id (404, compared in constant time), POST (405),
    `application/json` (415), then the secret token, hashed with SHA-256 and compared in constant time (so the length
    of a wrong token doesn't show either) **before the body is read**, then the allowlist (403), then the 256 KiB
    limit (413, on `Content-Length` and on the stream). The body limit therefore applies after the secret check rather
    than before it; nothing is read before either. A body read gets a 10 s deadline. Refused secrets are audited as
    `telegram.webhook.refused` (actor `system`, outcome `denied`, the client address and the count since the last row),
    at most once a minute.
  - **Queue:** 4 shards of 256 (1024 in total), sharded by chat. A full **shard** answers 503 even if others have room,
    which keeps one busy chat from taking the whole queue. A refused update isn't remembered, so the retry is accepted.
    The global 20 updates/s bound is applied by the workers; the per-link limits come with TG-3c.
  - **Dispatcher:** private chats only in v1. `my_chat_member` in a group, supergroup or channel makes the bot leave
    it without any read; in a private chat it goes to the linked user's handler (TG-2/TG-4b mark a link `blocked`), and
    for an unlinked user it is dropped without a reply. Unlinked users' `/start <code>` is not handled yet: linking
    (TG-4b) adds that path with its own rate limits.
- **Implementation notes (TG-3b, 2026-11-14):**
  - **Operations:** `get-telegram-bot` (system:read), `put-telegram-bot` and `delete-telegram-bot` (system:write with a
    step-up) on `/api/v1/telegram/bot`, with If-Match versions like the Harbor Pilot connection. A put replaces every
    field; an empty `bot_token` keeps the stored one. Audit actions `telegram.bot.created`, `.updated` and `.deleted`
    record the settings, `token_changed`, `token_version`, the bot ID and username, `bot_changed` and `links_revoked`,
    never the token or the secret. The bot row writes no change-feed entry (the 0051 rule for Telegram state).
  - **Token and secret:** a new token is checked with getMe before anything is stored (401 → field error, other
    failures → unavailable), then sealed with the credential purpose and associated data naming its column, so a sealed
    value opens only where it was written. The webhook secret is 32 random bytes as base64url and rotates with every
    token write. The hook id (the webhook path) is generated once and kept; a new path needs delete and create.
  - **Validation beyond the plan, none weakening anything:** webhook mode with `enabled` needs an https `public_url`
    (Telegram calls only HTTPS webhooks); polling has no such need. `miniapp_host` must already be lower case (it is
    refused, not folded, so a Terraform value never drifts) and have two or more labels (`tg.localhost` works for
    development, `localhost` doesn't). `webhook_ip_allowlist` takes at most 32 CIDRs in canonical form, stored sorted
    (the Terraform attribute is a set).
  - **Different bot:** when a written token's bot ID differs, every live link of any other bot is revoked in the same
    transaction (`revoked_by = telegram:bot_changed`), and `telegram.link` is published after commit for link caches.
    Link-subject grants don't exist yet: TG-4b must drop or ignore a revoked link's `telegram:<link_id>` grants.
  - **Live bot:** brought up at start (Serve) and after every write, outside transactions and serialized with the
    writes: getMe (the stored bot ID must match), setMyCommands for private chats (the plan §2.0 list, although the
    chat surfaces arrive with TG-7/TG-8), setChatMenuButton (the Mini App at `https://<miniapp_host>/` when set,
    otherwise commands), then the local webhook configuration first and `setWebhook` (allowed updates, max_connections
    10, pending updates dropped only for a new token), or `deleteWebhook` and the poller. A failure doesn't fail the
    write; it shows in health, and a failed start is retried from 30 s doubling to 10 min unless Telegram refused the
    token (401). Disabling or deleting calls `deleteWebhook` and turns the route off (404).
  - **Health:** `webhook_status` is `off`, `starting` (polling before central serves), `polling`, `ok`, `error` (a failed
    start, another webhook URL registered for the bot, or a delivery error dated at or after central's setWebhook,
    compared in whole seconds) or `unknown` (getWebhookInfo failed). getWebhookInfo is reused for 30 s and bounded to
    5 s. It is in `get-telegram-bot`, the `telegram` section of `get-system` and a card on the System page; none of them
    carries the token, the secret or the webhook path.
- **Implementation notes (TG-3c, 2026-11-14):**
  - **Operations:** `get/put/delete-telegram-settings` (`/telegram/settings`; read `system:read`, writes
    `StepUp(system:write)`), `get/put/delete-space-telegram` (`/spaces/{space_id}/telegram`; read `space_config:read`,
    writes `space_config:write` in the space plus a step-up) and `list-space-telegram` (`/telegram/spaces`, a filtered
    read: only spaces whose configuration the caller can read). Writes are `If-Match`-checked (create without it, as
    the Harbor Pilot connection does) and audited (`telegram.settings.*`, `telegram.space.*`). Through the SpaceMan MCP
    the reads are read tools and the writes are excluded (a person's decision). Input schemas refuse unknown fields, so
    `api_base_url` (or a token) is a 422, and a schema test checks that no Telegram settings schema has a URL or token
    field.
  - **Only what was set is stored.** A global settings body is a full replacement whose fields are all optional: a
    field left out takes its built-in default, and `settings_json` holds only the fields sent, so a later release's
    default reaches every field nobody set (the provider maps them to Optional + Computed attributes). Responses
    always carry every effective value, `stored` and `version` (0 while nothing is stored). A space's body works the
    same way over its columns. A stored row that no longer validates (bounds tightened later, a hand edit) falls back
    to the defaults with a log line instead of stopping Telegram.
  - **Bounds the plan left open,** chosen here: `inbound_limits` `actions_per_minute` 1–600, `actions_burst` 1–100,
    `inbox_items_per_hour` and `downloads_per_hour` 1–1000, `updates_per_second` 1–100; `send_limits` use the sender's
    bounds (global above 0 and at most 30/s, private chat at most 1/s with a burst of 1–3, group 1–20/min, queues
    1–50000 in total and 1–1000 per chat, the per-chat one at most the total). The Q9 set is `new_actions` and
    `min_priority` (`normal`), `assigned_to_me`, `escalations`, `clarifications`, `operator_messages` (on);
    `reminders` push (Q9 didn't name reminders; the web default is off, but in chat they are replies to the card, plan
    §2.4.3); `inbox_items`, `tasks_in_review`, `failed_runs` digest; `digest` on at `09:00`; `quiet_hours` on,
    `23:00`–`08:00` (start and end must differ). Raising a limit is an administrator's step-up decision, bounded at or
    below Telegram's own limits on the send side.
  - **Cache:** the settings service keeps the effective global settings and every space's row in memory. Each write
    reloads it after commit and publishes `telegram.settings` on the in-process event bus (never the change feed), and
    the service's `Run` reloads on that event. Listeners registered with `OnChange` get every change of the global
    settings in order: central applies `updates_per_second` to the Intake's rate and the per-link limits to the new
    in-memory limiter at once; `BindSender` applies `send_limits` to an outbound sender (central binds it once, through the bot service, which carries the limits to the sender it
    builds with the bot). Content level `off` hides a space like `enabled = false` (decision 13).
  - **Inbound limiter:** per link, in memory, token buckets for actions (every linked update in the dispatcher),
    inbox items and downloads (for the capture and download paths of TG-8a/TG-9a); idle links are forgotten after
    2 h, when their buckets would be full anyway. A throttled update isn't handled; the user is told to slow down once
    until an action is allowed again (a button tap is always answered, with the text only that once). New outcome
    `throttled` on `spaceman_telegram_updates_total`.
  - **Link preferences** (`telegram_links.prefs_json`) use the same optional shape plus `muted_spaces`, stored as the
    user's overrides only; effective preferences are the defaults with them applied (`settings.LinkPrefs`), for TG-4b,
    TG-6 and TG-10.
  - **Timezone:** `NotificationPrefs.timezone` is optional in the schema (older clients still save), trimmed, at most
    64 characters, an IANA name from the embedded zone database (`Local` refused) or empty. The web Account page shows
    it with a "Use (browser zone)" button and never fills it in by itself; the audit row records only whether one is
    set.
- **Implementation notes (TG-4a, 2026-11-14):** the security core as built; nothing here weakens a decision.
  - **Telegram principal.** `auth.Service.TelegramPrincipal(link, {SSOGrants})` is built per update or request: the
    link must be `active` and its user enabled. Subjects `[telegram:<link>, user:<id>]`; `user:<id>#sso` replaces the
    second only when the `link_sso_grants` policy is on (central's `TelegramSSOGrants`, wired by TG-3c; off until
    then), the link was confirmed from SSO and `sso_until` hasn't passed. A Telegram principal never carries a token or
    root token ID; if one ever did (or had no user), `Subjects()` returns none, so every check denies. AuthAt and MFAAt
    stay zero, so `RequireRecentAuth` always refuses it. **Addition:** a user who must still enroll MFA gets a Limited
    Telegram principal, as their web session would be, so Telegram can't bypass the enrollment mandate.
  - **Classification.** `internal/telegram/ops.go` lists every operation not already excluded by its rule
    (`telegram.AutoExcluded`: public, step-up, personal Session/UserOnly without `TelegramSelf`), as the MCP table does.
    Raw routes carry `RawRoute.Telegram` (and `TelegramFeature`, the space setting the terminal stream needs), the feed
    `telegram.Watch`. The API gets them through `Deps.Telegram` (`api.TelegramPolicy`); a nil policy or any nil field
    refuses. **Addition:** a class `exchange` marks the Mini App's session exchange (TG-9a): the only public operation
    served in Telegram mode, and the only one an anonymous request reaches there; it is refused to the bot.
  - **Channels.** The bot's calls are channel `chat` (set by `InProcessHandler` for a Telegram principal), the Mini
    App's `miniapp` (set by `Deps.TelegramHandler`). A Telegram principal off both channels reaches nothing.
  - **Main host.** Only the Telegram scheme is refused with 401 before the cookie (any case, any of several
    Authorization headers). Other non-Bearer schemes keep today's behaviour (ignored, cookie used); refusing them all
    would break deployments whose proxy adds Basic auth.
  - **Telegram mode.** Exactly one Authorization header, scheme `Telegram`, resolved by `TelegramPolicy.Sessions`
    (TG-9a) to a Telegram principal without a token; anything else 401 (rate-limited like bearer failures). Mutations
    are checked against `TelegramPolicy.MiniAppOrigin` (no origin configured: every mutation refused; the origin is exactly `https://<miniapp_host>`, never derived from `public_url`). The MCP endpoint
    isn't mounted. `Set-Cookie` is dropped and logged as a warning; the metric the plan mentions is left to TG-9a, which
    owns the Mini App host's metrics.
  - **Schema.** Link grants are `role_grants` rows with source `telegram`; 0051 (unreleased) rebuilds `role_grants` to
    allow that source, rows copied as they are.
  - **Approver recheck.** A decision with `Via telegram:<link>` is rechecked through `TelegramPrincipal` (same user,
    not Limited) and `AllowedAll(subjects, approval:decide)`.
  - **Approvals fail closed until TG-7** (control's ruling, 2026-11-14): `respond-human-action` refuses a Telegram
    principal on every `approval` action (enforced ones are always that type, ADR-0024), whatever the space's
    `enforced_approvals` setting; questions, todos, messages and custom types stay open. TG-7 relaxes this guard to the
    per-space `confirm` opt-in for enforced approvals.
  - **Approvals from Telegram (TG-7-2, security-relevant change: relaxes the TG-4a guard above).** The rule is the
    server's, in `respond-human-action` (`internal/api/telegram_approvals.go`), and the chat only renders it:
    - *Advisory* approvals (no `approvals` row behind the action) are decided from the bot or the Mini App like on the
      web: `approval:decide` on the link's subjects, and a denial needs a note (the human service). The chat asks
      Approve → `Approve: <action>? [Confirm approve] [Back]`, and Deny → a ForceReply note that it asks for again
      when empty; both act on the form's version (`If-Match`) within the 15 min form TTL.
    - *Enforced* approvals: an action counts as enforced when an `approvals` row points at it or its dedup key starts
      with `approval:` (the approvals package asks before it links its row), and a lookup error refuses. Refused from
      Telegram unless the **action's own space** has `enforced_approvals = confirm` and is visible to Telegram, read
      from the store (not the settings cache) on every request, so turning the opt-in off applies to the next request.
      With the opt-in, the decision must come from the bot in process (never the Mini App over HTTP) and carry a
      confirmation token armed by the chat's first step (Approve, or Deny) for the same link, space, action, outcome
      and version: random 128-bit, single use (any attempt uses it up), 15 min TTL, at most 10 per link and 10 000 in
      all, in memory only (`api.ApprovalConfirmations`; a restart means "tap again"). Only code inside central can arm
      one; a context value never crosses HTTP. The first step answers Approve with the Confirm step and Deny with the
      note prompt, so an enforced approve takes two taps and an enforced deny a tap and a note.
    - The enforced card shows operation, resource, space, uses, request expiry and argument digest, never the action
      body (it carries the redacted arguments) or the arguments (SM-APPR-005); without the opt-in it says it is decided
      in the browser and has only "Decide in browser" (the Mini App link). The chat counts an action with the
      `approval:` dedup key as enforced too, like the server. Notifier cards (TG-6) carry no detail text for an
      enforced approval (same test: a row or the dedup key; a lookup error counts as enforced).
    - *Cancel* stays refused from Telegram for every approval, whatever the setting: it finalizes the action (an
      enforced approval becomes revoked) and the chat has no two-step withdrawal.
    - The approver recheck before an approved operation runs (SM-APPR-003, decision 4 change 5) applies to decisions
      made in chat, and for a `telegram:` decision it also requires the space's opt-in (visible, `confirm`) at
      execution: withdrawing it, or hiding the space, ends approvals already decided in chat.
    - Invariant (documented on `approvals.ask`): an approvals row is only linked to an action created by `ask` with the
      `approval:<id>` dedup key, so an action read as advisory can't become enforced before it is finalized.
    - Known, not changed here: `human.Create` returns any existing action with the same dedup key, so an action planted
      under `approval:<id>` before `ask` runs would be linked; the chat's enforced card shows the approval row's fields,
      not that action's body. Tracked as an open item for the human/approvals owners.
  - **Inbox capture (TG-8a-2).** A linked user's non-command message becomes an inbox item in the link's current space
    (or its only visible one), created as the link's Telegram principal through the in-process API, so the web's
    authorization (`inbox:write`, `attachment:write`), size cap, content sniffing, quota and audit apply; a space hidden
    from Telegram is never a target. Text or caption is the body; a photo (largest size) or a document is downloaded
    server-side (20 MB, the Bot API's limit; a file known to be larger is refused before any download) and uploaded
    through `upload-attachment`; the sender's claimed MIME type is not used. A forward puts `Forwarded from <name>` in
    the body as a quoted line (names stripped of control and markup characters); `source_label` is whatever the API
    sets for the principal, never the origin. An album (`media_group_id`) is collected per link (at most 3 open albums,
    10 parts each, flushed after 1.5 s without a part or 10 s at the latest) and becomes one item. Each item costs the
    link one `inbox_items` unit, each file one `downloads` unit (the same unit is taken for each attachment sent back).
    The item is created with an `Idempotency-Key` naming the first message. Captured text is untrusted data.
  - **Every capture is acked** with one message: the item was added (title only where the content level is full, and
    an Open button) or why not. **Limitation:** a webhook update is acknowledged with 200 before it is handled, so
    Telegram never redelivers it. An update in flight when central restarts (an album still collecting, a download or
    upload under way) is lost, and so is its ack; the user, who gets no ack, sends it again. Polling mode has the same
    gap between a poll's offset advancing and the handler finishing. Nothing durable is kept for capture.
  - **Attachments back to Telegram.** Reading an item in a space with content level `full` also sends its first three
    attachments: the metadata is read through `get-attachment` as the principal (that is the authorization), the stored
    bytes are opened by `chat.Options.Content` (the raw content route stays Mini App only), and the file goes out with
    `protect_content` (a PNG or JPEG raster image as a photo up to 10 MB, anything else as a document up to 20 MB).
    A `summary` space sends no files.

- **Mini App host fails closed (2026-11-15, security-relevant change: tightens decision 6).** Infra's review of the
  exposure found that central routed the Mini App host to the Mini App handler only while a bot ran with that
  `miniapp_host`. With no bot, a disabled bot, a bot that failed to start or an emptied `miniapp_host`, a request for
  that host fell through to the main handler: the full API with Bearer tokens and cookies, sign-in, `openapi.json` and
  the web UI, under the Mini App's name. The edge blocks tokens and cookies on that host, but central must not depend
  on it.
  - **Static setting.** `telegram.miniapp_host` in central's configuration (environment
    `SPACEMAN_TELEGRAM_MINIAPP_HOST`; empty by default) names the Mini App host. It follows the bot's `miniapp_host`
    rules (`internal/telegram/tghost`: a bare lower-case DNS name of two or more labels, not an IP address and not
    `public_url`'s host); central refuses to start otherwise. Operators set it whenever the Mini App's DNS name points
    at central. It is configuration rather than API state for the same reason as `api_base_url`: what is routed where
    must hold before the database is read and whatever a bot write does.
  - **Routing.** A request whose `r.Host` (lower-cased, port and one trailing dot stripped; never `X-Forwarded-Host`)
    equals `telegram.miniapp_host`, or the stored bot's `miniapp_host` whether the bot is enabled or not, goes to the
    Mini App handler and nowhere else. The handler serves its allowlist (the shell and assets, the API in Telegram
    mode, `/tg-dl/`) only while a running bot's effective Mini App host is that host; otherwise every path is a plain
    404 (`not found`, `no-store`, no redirect). So with the setting in place the host answers 404 with no bot, a
    disabled bot, a failed start or a deleted bot. The webhook stays a main-host route.
  - **Config and bot.** The effective Mini App host is `telegram.miniapp_host` when set, otherwise the bot's
    `miniapp_host`. A running bot serves the effective host even when it stores none (menu button, the initData key,
    the Mini App origin). When both are set and differ, the configuration wins: the bot's `miniapp_host` is ignored,
    still routed to the Mini App handler (so it answers 404 for everything rather than becoming another name for the
    main host), logged as a warning when a bot is applied with it, listed in `get-telegram-bot` `warnings`, and shown
    in the bot's health (`miniapp_host`, `miniapp_host_source` `config`|`bot`, `miniapp_host_ignored`) on the System
    page and in `get-system`. Writes of a different `miniapp_host` are not refused: Terraform state and the
    configuration change at different times, and refusing would block unrelated bot changes.
  - **Without the setting (fix round on the review's M-1).** A bot's `miniapp_host` is refused on create and update
    (422 naming `telegram.miniapp_host`), because a host that only the database knows can't be routed safely. A row
    stored before this keeps working as before (served when its bot runs, otherwise a 404 host), and is flagged: a
    warning in the log at start, in the bot's `warnings` and on the System page (`miniapp_host_needs_key`) telling the
    operator to set `telegram.miniapp_host`. Central reads the stored bot row **before it listens**
    (`tgbot.LoadStoredHost`; the bot itself starts later, in the background), so the stored host routes to the Mini App
    handler, and its 404 gate, from the first request; a failed read refuses to start rather than serve without
    knowing the host. Every host the bot row has had since central started (a deleted bot's, an emptied or a changed
    `miniapp_host`) is **retired**, not released: it stays routed to the Mini App handler (404) in memory until central
    restarts. After a restart, a host that no row names is an ordinary main-host name again with no key set (the edge
    still blocks credentials there). The setting stays the recommended deployment and the only one where the host
    never depends on the database.
  - **Tests:** `internal/app` `TestMiniAppHostFailsClosedWithoutBot` (configured host, no bot, a disabled bot with and
    without the same `miniapp_host`, a deleted bot: every path in every host spelling is the Mini App 404, including
    sign-in, `openapi.json`, `/` and admin operations with a valid root Bearer token that answer 200 on the main host)
    and `TestMiniAppHostFailsClosedWithBot` (only Mini App routes answer; Bearer tokens and cookie sessions are 401,
    sign-in and openapi 404; a different stored host is the 404 host and the mismatch is logged and in `get-system`;
    disabling returns everything to 404); `internal/telegram/tgbot` `TestConfiguredMiniAppHostWins`,
    `TestPutRefusesMiniAppHostWithoutKey`, `TestLoadStoredHostWithoutKey`, `TestRetiredMiniAppHostsStayRouted`,
    `TestLoadStoredHostReadError`; `internal/app` `TestMiniAppHostFailsClosedNoKeyDisabledBot`,
    `TestMiniAppHostRoutedBeforeTheBotStarts`, `TestMiniAppHostRetiredNoKey`, `TestServeRefusesWhenTheStoredHostCannotBeRead`;
    `internal/config` `TestTelegramMiniAppHost`; `internal/telegram/tghost`.
    Mutants that restore the fall-through (route only while the running bot serves, ignore the configured host, let
    the 404 gate fall through to the main handler, drop the gate, compare the raw Host, route the ignored stored host
    to the main handler) are each killed.

- **Group mode authorization (TG-13-1, 2026-11-15, security-relevant change: the bot serves a bound group as well as
  private chats).** The security core of group mode (plan §3.7); binding a group, ephemeral replies and the provider's
  `group_chat_id` are TG-13-2 (and TG-12c), which build on the names fixed here.
  - **Data model.** A space is bound to a group by `space_telegram_settings.group_chat_id` (0051, `UNIQUE`, NULL: none);
    no new migration. `settings.Space.GroupChatID` carries it in the cache (not in the API yet: `put-space-telegram`
    gains `group_chat_id` in TG-13-2, StepUp `space_config:write`), and `settings.Service.GroupSpace(chatID)` answers
    from memory which space a group is bound to, only for a group chat ID and only while the space is visible to
    Telegram (enabled, content level not `off`), so disabling the space ends the group's access at once. A settings
    write keeps the binding.
  - **Which updates count.** `updates.DispatcherOptions.Groups` (the settings service). A message or button tap from a
    chat of type `supergroup` with a negative ID that `GroupSpace` maps to a space is a group update; every other group
    update is ignored as before, and the bot still leaves any group it is added to unless it is bound. In a bound group
    only button taps, commands and replies to a message are read; other chatter is dropped before any lookup, and the
    linking steps (`/start <code>`, `/unlink`) are never taken there. An update whose `From` is a bot (an anonymous
    admin posts as one) is ignored.
  - **Per-tapper authorization.** The person is always the update's `From`, never the chat, the binder or the link a
    card was sent to. The dispatcher looks up that person's own active link; without one, or with one overdue for
    re-confirmation, a tap is answered with `GroupUnlinkedText` (a tap's answer is shown only to the tapper) and a
    message gets nothing, so a stranger can't make the bot talk in the group. Otherwise the handler gets the link with
    `Link.Group = {ChatID, SpaceID}` and `Link.ChatID` set to the group (where replies go). The chat handler
    (`chat.handleGroup`) first builds the link's principal and reads the bound space through the in-process API as that
    principal; a link that can't (no grant, a revoked link, a disabled user) is refused (`TextGroupNoAccess`) before
    anything else is read. Every operation after that runs as the tapper's principal, so their grants decide: a link
    capped at `viewer` can read an action but not answer it. The group grants nothing.
  - **One space.** In a group `Handler.space` admits only the bound space and `Handler.target` always returns it (a
    `/command` naming another space is refused); `/spaces`, `/space`, `/control` and the space buttons are refused or
    ignored; capture and control text are never taken; and a group never changes the member's chosen private space.
    A notifier card in a group (TG-13-2) is accepted whatever link it was sent to, because the space check, not that
    link, is the authority.
  - **Summary only, one choke point.** `settings.Full(space, inGroup)` is the only content-level test any Telegram
    renderer makes: bodies only when the level is `full` and the message isn't for a group. `TestContentLevelOnlyThroughFull`
    fails when code outside `internal/telegram/settings` reads `ContentLevel` itself. The chat handler marks every
    space it resolves in a group (`spaceRef.group`, set only by `Handler.space`), and the notifier passes
    `settings.IsGroupChat(chat)` (Telegram gives private chats the person's positive user ID; groups, supergroups and
    channels negative IDs; 0 counts as a group). Backstop below the renderers: the Bot API client refuses every file send
    (`sendDocument`, `sendPhoto`, `sendMediaGroup`) to a non-positive chat ID (`botapi.ErrGroupContent`) before any
    request.
  - **Bound to the tapper.** Forms, withdrawal and stop confirmations (`takeConfirm`), ForceReply prompts and drafts
    are keyed by the message and the link that opened them, so another member's taps on the same message neither
    complete nor spend them. **Enforced approvals are never decided in a group**: a form opened there is marked
    (`form.group`), shows no decision buttons, and `arm` refuses to arm the server's confirmation (ADR-0083 TG-7-2), so
    the server's rule refuses any decision; advisory approvals follow the tapper's own grants.
  - **Left for later:** topics (a topic per space in the group; TG-13-2 keeps replies in the topic of the message they
    answer) and the provider's `group_chat_id` (TG-12c). Binding, ephemeral replies, deep links and the group send limit
    are the TG-13-2 amendment below.
  - **Tests:** `internal/telegram/updates` `TestDispatcherGroupUsesTheTappersOwnLink`,
    `TestDispatcherGroupRefusesUnlinkedTapper`, `TestDispatcherGroupRefusesOverdueLink`, `TestDispatcherGroupScope`;
    `internal/telegram/chat` `TestGroupUnauthorizedTapperRefused`, `TestGroupPinnedToBoundSpace`,
    `TestGroupNothingAboveSummary`, `TestGroupSpaceRefNeverFull`, `TestGroupConfirmationBoundToTapper`,
    `TestGroupEnforcedApprovalNeverDecided`, `TestGroupFormNeverArms`, `TestGroupNoCapture`;
    `internal/telegram/settings` `TestFullNeverInAGroup`, `TestContentLevelOnlyThroughFull`, `TestGroupSpace`;
    `internal/telegram/botapi` `TestFilesNeverGoToAGroup`; `internal/app` `TestTelegramGroupPerTapperAuthorization`
    (real dispatcher, authorization and API: unlinked, no-grant and viewer-capped members refused, another member can't
    complete a form, the operator's own tap answers, no body reaches the group of a `full` space). Each guard's mutant
    is killed (PLAN.md progress log).
- **Amendment TG-10-4: a link's own preferences, and queue-next (2026-11-15, security-relevant change: widens what a
  Telegram principal can reach).** TG-10-2's Mini App settings page was read-only: `get-telegram-settings`,
  `list-telegram-links` and the web's notification preferences stay excluded for Telegram (they are administration or
  another channel's personal settings), and nothing could write `telegram_links.prefs_json`, the link overrides of
  decision 12's notification defaults. This amendment adds the narrowest write that makes the page editable, and
  classifies `queue-next` for the Mini App's "Next" card.
  - **Two operations, Mini App only.** `get-my-telegram-link-prefs` and `set-my-telegram-link-prefs`
    (`GET`/`PUT /api/v1/telegram/link/prefs`), class `miniapp`, rule `{Session, TelegramSelf}` (so the SpaceMan MCP,
    which is refused on personal Session rules, never reaches them). The handler also answers 404 unless the request
    came over the Mini App host from a Telegram principal, like `get-telegram-me`; the bot's chat channel is refused by
    the class. The write is a mutation on the Mini App host, so the Mini App origin check applies.
  - **The link is the session's, never a parameter.** Neither operation has a path, query or body field naming a
    link; the body schema allows no extra properties, so a `link_id` (or `max_role`, `spaces`, `grants`, `user_id`,
    `state`, a global settings field) is a 422. The service (`link.Service.GetPrefs`/`SetPrefs`) takes the link from the
    authenticated principal's `TelegramLinkID` (`ownLinkID`: a Telegram principal with a user and no token or root
    token; anything else is 403) and reads it (`ownLink`): it must exist, belong to the principal's user and be
    `active`, else 404, so a caller can't tell another link exists. The `UPDATE` repeats `user_id` and `state = 'active'`
    in its `WHERE` with the version from `If-Match` (required), so a race with an unlink or a mismatch writes nothing
    (409). A revoked link's Mini App sessions end with the unlink (TG-9a), so its requests are 401 before any of this.
  - **What it can change.** The link's overrides, in the existing `settings.LinkPrefs` shape (the notification
    categories, minimum priority, reminder, inbox, review and failed-run delivery, digest and its time, quiet hours and
    their times, `muted_spaces`), validated as the global defaults are (`LinkPrefs.Validate`); `PUT` replaces them, a
    field left out follows the defaults again. `muted_spaces` must be space IDs (at most 200, de-duplicated); a space
    the link can't read is accepted, since muting only removes notifications and refusing it would reveal which IDs
    exist. And the **user's time zone**: decision 12 (Q9) makes the zone per user and editable in the Mini App, so a
    sent `timezone` sets only the `timezone` field of the user's `notification_prefs` (validated, outside the write
    transaction, against the embedded zone database; empty clears it; left out keeps it); every other field there is
    kept. It is shared by the user's links and the web. Unreadable stored web preferences make the write a 409 rather
    than being overwritten.
  - **What it can't.** Another link (the same user's or anyone's), the link's cap, spaces, topics map, state or
    re-confirmation, any grant, the space or global Telegram settings, and any web preference but the zone. No role or
    grant code runs on this path.
  - **Topics opt-in: a placeholder.** The answer carries `topics: {available: false}`. Topics mode is TG-11; the opt-in
    is not accepted yet (an unknown field, 422) and is added with TG-11 and its own review.
  - **Effects and audit.** The save writes `telegram.link.prefs_saved` (target the link; details record only whether
    overrides, muted spaces and a zone change were saved, no values) and publishes `telegram.link` after commit, so the
    notifier re-reads the links and zones at once. No migration: `prefs_json` exists since 0051; a new query
    `SetTelegramLinkPrefs`.
  - **queue-next is served read-only (class both).** It returns the next eligible task and the skipped ones with their
    titles and waiting reasons: a subset of what `list-tasks` (class both, `queue:read`) already shows a Telegram
    principal, under the same rule. Its `?record=true` stores the decision (a write needing `queue:write`) behind a
    `GET`, which the Mini App host's origin check does not cover, so the handler refuses `record` to any Telegram
    principal or channel (403) and Telegram records nothing. `queue-decisions` stays excluded.
  - **Tests:** `internal/telegram/link` `TestLinkPrefsOwnership` (another user's link, a revoked link, an unknown link,
    a web session, an API token, a root token, no user and nil are refused on read and write; the other links keep
    their preferences and version; the version guards the write), `TestLinkPrefsTimezoneAndValidation`;
    `internal/app` `TestMiniAppLinkPrefsReadAndSave`, `TestMiniAppLinkPrefsOnlyTheSessionsLink` (a `link_id` in the
    body is 422, in the query ignored, under the path 404; the second link's session sees its own),
    `TestMiniAppLinkPrefsCannotEscalate` (cap, spaces, grants, user, state and settings fields are 422; the cap,
    spaces and grants are unchanged and no Telegram settings row appears; the settings, links, web preferences and
    grants operations stay 403/404 from the Mini App), `TestMiniAppLinkPrefsRefusesOtherPrincipals` (web session, API
    token and root token 404, the chat channel 403, a revoked link 401) and `TestMiniAppQueueNextIsReadOnly`. Also
    `TestSetTelegramLinkPrefsQueryGuards` (the `UPDATE` alone writes nothing for another user's or a revoked link).
    Nine mutants are each killed: the ownership check without the user check, without the state check, accepting a
    non-Telegram principal, accepting token principals, skipping the in-transaction read; the `UPDATE` without
    `user_id`/`state`; the handler without the Mini App channel check; `queue-next` without the `record` refusal; the
    write classified `both`.

- **Group mode plumbing (TG-13-2, 2026-11-15, security-relevant change: binding a group is admin-only).** Builds on the
  TG-13-1 names; its authorization logic is unchanged.
  - **Bind and unbind.** `put-space-telegram` and `get-space-telegram` carry `group_chat_id` (the chat ID, negative).
    Left out, a write keeps the current binding (a settings write never unbinds); `0` unbinds; any other value binds.
    Changing it (bind, rebind, unbind) needs the new `telegram_group:write` permission, held by admins only (like
    `retention:write`), on top of the existing step-up `space_config:write`; an operator can still write the space's other
    settings and repeat the current value. Deleting the space's settings ends the binding with them. The write is audited
    with the chat ID.
  - **Checks.** A new binding is checked before the transaction (no network in a write transaction) with `getChat`
    through the live bot: the bot must be a member (Telegram answers 400/403 otherwise: 422 "not a member"), the chat must
    be a `supergroup` with `is_forum` true (422), and the ID must be negative (422). A bot that isn't running can't verify:
    503, nothing bound. A group already bound to another space is 409 (the 0051 `UNIQUE` column; a pre-check isn't needed,
    the constraint is the authority and its message names no other space). Repeating the current value skips the check.
    Nothing re-verifies a binding later: if the bot is removed the group is unreachable anyway, and when topics are
    turned off the binding keeps working (the check guards the act of binding).
  - **Ephemeral replies.** In a group every answer with text to a tap is an alert (`answerCallbackQuery` with
    `show_alert`), visible only to the tapper: the unlinked-member refusal, `TextGroupNoAccess`, `TextGroupFixed`,
    action-specific answers and the slow-down notice. An acknowledgement without text stays silent. A command has no
    callback query, so Telegram has no ephemeral reply for it: a refused command (`/spaces`, `/space`, `/control`, or any
    command of a member whose account can't use the space) gets one short reply to it, in its topic, with a fixed text that
    shows nothing of any space; a message of a member without a link, or a command that isn't one of the bot's, gets
    nothing. The answers of the allowed commands (`/inbox`, `/needsyou`, `/queue`, `/runs`, `/messages`) are the
    summary-only posts of TG-13-1, public to the group.
  - **Mini App links.** Telegram refuses `web_app` buttons outside private chats, so a form in a group gets a URL button
    with the Mini App's direct link, `https://t.me/<bot>?startapp=human-<space>-<action>` (the deep link of
    `web/src/tg/deeplink.ts`; a routing hint that authorizes nothing). It uses the bot's Main Mini App (BotFather) and needs
    the bot's username and the Mini App host; without them the form has no app button but still works. Private chats keep
    the `web_app` button.
  - **Lifecycle of the bot's membership (changes TG-13-1's leave-on-add, no authorization).** Binding verifies that the
    bot is a member, so the bot can't leave a group the moment it is added. It still leaves at once a chat that can never
    be bound (a channel, a basic group, a supergroup without topics: the update carries `is_forum`). It waits in an
    unbound forum supergroup, silent and reading nothing (any message or tap there is dropped before any lookup), for at
    most `updates.DefaultGroupGrace` (15 minutes from the add, `DispatcherOptions.GroupGrace`); `Dispatcher.SweepGroups`
    (every minute and on every update) then leaves it unless it got bound, so nobody can park the bot in groups. The
    wait is in memory: after a restart the first message or tap from any unbound group makes the bot leave at once (a
    restart opens no window that doesn't close). Telegram can't list the bot's groups, so a group that stays completely
    idle across a restart stays until it produces an update; it reads and answers nothing meanwhile. Activity from a chat
    that can't be bound also makes the bot leave. A group that stops acting for a space (unbound, rebound to another
    group, its space disabled, hidden, archived or its settings deleted) is left: `settings.Service.OnGroupLost` reports
    it after the reload that noticed, and central calls `Dispatcher.LeaveGroup`. The dispatcher change is confined to
    `updates/groupwait.go` plus three small hooks in `Dispatch`.
  - **Replies to cards.** `qrReply` (a Telegram reply to a notifier card of a message) takes a group card whatever link
    it was sent to and authorizes the replier's own link, like a tap (`humanCallback`); `Handler.space` still admits only
    the bound space.
  - **Group send limit.** `send_limits.group_per_minute` (1-20, default 20) already existed in the sender but no caller
    set `Message.Group`. The sender now treats every negative chat ID as a group, whatever the caller set, so the
    notifier's and the chat handler's group posts take the per-group bucket.
  - **With topics mode (TG-11; no authorization change).** `Handle` records the thread an update came from for every
    chat, then hands a group update to `handleGroup` before the private chat's topic pin (`SpaceOfThread`) is looked
    up: a group's space comes from its binding only, and its replies stay in the forum topic they answer. `send`
    applies one thread source (an explicit thread or reply target, else the update's thread). `setCurrent` is a no-op
    in a group as well as in a pinned topic, and `cmdSpace` never moves the current space from a group, so nothing done
    in a group changes the member's private chat. Tests: `internal/telegram/chat`
    `TestGroupForumTopicRepliesInTopicAndLeavesPrivateChatAlone`, `TestSendUsesOneThreadSource`,
    `TestCmdSpaceInAGroupContextKeepsPrivateCurrent`.
  - **Tests:** `internal/app` `TestTelegramGroupBindOverHTTP` (admin-only, 403 for an operator, getChat checks against
    the fake, 409 on a duplicate, keep/rebind/unbind, a deleted space), `internal/telegram/chat`
    `TestGroupEphemeralReplies`, `TestGroupFormLinksToAppWithDirectLink`, `internal/telegram/updates` (the refusal alert),
    `internal/telegram/sender` `TestNegativeChatIDGetsTheGroupLimit`, `TestGroupPerMinuteIsTheGroupBucket`,
    `internal/telegram/botapi` `TestGetChat`, `internal/telegram/updates` `TestDispatcherGroupLeavePolicy`, `TestDispatcherUnboundForumGroupWaitIsBounded`,
    `internal/telegram/settings` `TestLostGroups`, `internal/telegram/chat` `TestGroupReplyToMessageCardIsTheRepliersOwn`.

### ADR-0084 — "Message the agent" is typed into the running session at once
- **Status:** Accepted, 2026-11-14 (operator request). No migration, no node protocol change.
- **Context:** The run page's message box sent `run.input` as safe input (`force` unset). The node refuses safe input while
  the program works (`ErrBusy`) and acknowledges it as rejected; central does not retry a rejected `run.input`. A message
  sent while control was busy was therefore lost. The durable message path (Messages page, agent tools) is not affected:
  its terminal notice is refused while busy but the item stays stored and is announced at the next idle report.
- **Decision:** The box sends `force: true`: the text is typed into the session immediately and the harness decides when to
  act on it (the fake runner queues typed input; real Claude Code and Codex are unverified). Safe input stays the rule for automated input (notices). Takeover
  still pauses it (SM-UI-004). No durable message is created, so nothing is delivered twice.
- **Consequences:** The text may sit in the harness's own queue while it works. A harness that reports `blocked` refuses
  the text (hc refuses a blocked program without its own force) and the text is dropped. Central answers 202 when it queues the command, so the box says "Queued for the agent"; when
  the node later rejects the command (blocked program, takeover, ending run), central audits `run.input_rejected` with the
  reason and records a change the run page shows as a "Message not delivered" toast (rejected notices are not reported).
  Operator input with control characters (C0, DEL, C1 except tab and newline) is refused with a 400. The risk that a modal takes
  the text as an answer applies only to modals not reported as blocked (Codex status reporting is unverified,
  `docs/contracts/harnesses.md`). Operators who want a safe, announced message use the Messages page. See LIMITATIONS.md.
- **Not a security-relevant change:** the box already needed the same permission; only the idle gate is dropped for it.

### ADR-0085 — Central bounds request bodies by progress and by a total (security-relevant change)
- **Status:** Accepted, 2026-11-14. **Security-relevant change:** it adds limits to central's public listener, and the
  security review of the first version (`httpguard.ReadProgress`, PR #78) found that version weakened one and bypassed
  another; both are corrected here.
- **Context:** the listener had no `ReadTimeout`: a client that declared a body and sent none, or trickled it, held a
  connection and goroutine (T-43). A whole-request `ReadTimeout` would cut event streams, the agent WebSocket and
  slow uploads. The first version gave every body read `http.read_idle_timeout` (30 s). The review found two defects:
  - **Upgrade bypass (high).** It skipped any request whose headers said `Connection: Upgrade` and `Upgrade:
    websocket`. A client adding those to `POST /api/v1/spaces` or `POST /` with a `Content-Length` and no body held the
    connection indefinitely, on any route. `WriteProgress` had the same header-only skip.
  - **Lost total bound (high).** huma gives every operation `BodyReadTimeout` (5 s total unless set) and applies it
    as a read deadline; the guard reset the deadline to now+30 s on every read and so overrode it. A login body sent
    one byte per 29 s was held for up to 1 MiB × 29 s (`http.max_body_bytes` is 1 MiB), where main answered 408 at
    5.7 s.
- **Decision:**
  - Only a real WebSocket handshake is passed through (`websocketHandshake`): a body-less HTTP/1.1 `GET` with the
    upgrade headers and no `Transfer-Encoding`. `ReadProgress` guards every request that has a body, whatever its
    headers; `WriteProgress` skips only a real handshake on a hijacking route (`/agent/v1/connect`, the node
    WebSocket; the terminal stream is SSE and stays guarded): upgrade headers on a download or an event stream no
    longer exempt it from the write bound (re-review finding C; probe: a stalled 64 MiB download with the headers was
    still blocked after 5× the idle bound before the change).
  - Progress and total are both enforced. The guard's response writer implements `SetReadDeadline`, which huma
    finds by unwrapping: the deadline is recorded as the total cap, and each read waits for the sooner of now+idle and
    the cap. JSON operations keep huma's 5 s. `upload-attachment` sets `BodyReadTimeout` to 10 minutes
    (`api.UploadBodyReadTimeout`): 25 MiB (`http.max_upload_bytes`) at a floor of about 43 KiB/s, with the idle bound still
    applying to every read.
  - A body whose handler sets no deadline (routes outside huma: `/agent/v1/enroll`, unauthenticated, and the MCP endpoint's
    batch check) gets `httpguard.DefaultBodyBound` (5 s, huma's default) from its first read; a handler raises or clears it
    through `SetReadDeadline`. (Round 2 of the review: a 1-byte/400 ms trickle on enrolment was still held after 15 s.)
  - No new setting: the total is the operation's own bound.
- **Consequences (numbers per connection):** a JSON operation, the enrolment endpoint or the MCP endpoint: at most 5 s, ≤ 1 MiB buffered. An upload (it requires an
  authenticated caller; the body is read after authentication): at most 10 min, ≤ 25 MiB. A stalled client is cut at
  30 s regardless. There is **no per-IP or global connection cap**: N connections hold N goroutines for up to those
  bounds, which is the residual in T-43. A client slower than 43 KiB/s can't upload 25 MiB, and gets a 408; a slower link
  needs smaller files.
- **Evidence:** `TestSlowOrEmptyBodyCannotHoldConnection` (upgrade-header rows), `TestTrickledBodyMeetsTotalBound` (408 at
  about 5 s), `TestBodyGuardKeepsStreamsAndUploads`, and in `internal/httpguard` `TestUpgradeHeadersWithBodyAreStillGuarded`,
  `TestHandlerDeadlineIsATotalBound`, `TestDefaultBodyBoundApplies`, `TestOnlyWebSocketUpgradesPassThrough`, and `TestTrickledEnrollBodyMeetsDefaultBound`. The bypass and trickle probes fail on 80a7f5f.

### ADR-0086 — Central ignores a run report that is behind the recorded state
- **Status:** Accepted, 2026-11-14. No migration, no node protocol change. Not a security-relevant change: no check,
  limit or default is relaxed; central applies fewer reports.
- **Context:** central re-sends an unacknowledged launch on every kick. The node acknowledges the repeat as a duplicate
  and reports the run's journal row from its session goroutine (`agent.command`), while the launch goroutine moves the
  row to `running` and reports that. The two reports are not ordered. A duplicate's `starting` report, read before the
  launch finished, could reach central after `running`. `applyRunReport` only refused live reports for an ended run, so
  it applied the stale one: the run went back to `starting` and `UpdateRunObserved` cleared its `terminal_id` while the
  terminal was live (seen in CI as a HarborPilot node e2e flake). Two places could fix it: the node could order its
  reports per run (re-read under the run's lock, or a sequence number), or central could refuse a report that goes
  backwards.
- **Decision:** central refuses it (`staleReport` in `internal/fleet/runs.go`). Within one run row the node's state
  only moves forward: `pending`, `starting`, `running`, `stopping`, then an ended state, and a row's generation never
  changes (a relaunch is a new run row). A live report whose state ranks below the recorded live state is ignored. So is
  a live report without a terminal when central already has one, because no node path clears a live run's terminal.
  Central's own `unknown` (node disconnected) ranks below every live state, so a reconnecting node's re-reported journal
  replaces it. An ignored report is not fenced, since fencing sends a kill and the run is live. If central wants the run
  stopped, the stop command is still queued, as for any live report.
- **Why central, not the node:** the guard covers every path that can deliver an old row: the duplicate launch, a
  hello's journal re-report racing a live report, and older agents in the fleet, which need no upgrade. Ordering on the
  node would mean either blocking the session goroutine on the run's lock (held while the runner starts the program,
  which stalls every other command for that node) or adding a per-run sequence to the protocol and the journal (a
  protocol minor and a migration). Neither is minimal.
- **Transitions checked:** the forward path, including a managed launch reporting `starting` twice; stopped before
  start (`starting` to `exited` with no terminal); a reconnect after `unknown`; adoption after a node restart (`unknown`
  to `running` with a new terminal); relaunch, which gets a new run and generation, so the existing generation fence
  applies; the stale-run sweeper and node `exited`/`failed`/`lost`, which are ended states and keep their own guards
  (ADR-0074).
- **Consequences:** if a node ever needs a run to move backwards within a generation (for example, restarting a program
  in place), that needs a new generation or an explicit protocol change, not a plain report.
- **Evidence:** `TestStaleStartingReportDoesNotOverwriteRunning` (failed on main), `TestRunReportOrderGuard` and
  `TestStaleReportStillStopsUnwantedRun` in `internal/fleet/run_report_order_test.go`.

### ADR-0087 — SpaceMan's own dedup namespaces are reserved
- **Status:** Accepted, 2026-11-15. No migration, no API schema change. A tightening, not a relaxation: callers lose
  the use of a few key prefixes.
- **Context:** human actions and tasks are deduplicated per space on `(space_id, dedup_key)`, whatever the type or
  requester, and `human.Create` / `queue.Create` return an existing row with the key. Several services rely on that
  to repair a crash between two writes, and trust the row they get back: `approvals.ask` links the action under
  `approval:<approval id>` to an enforced approval (ADR-0024), control raises its supervisor and usage-limit notices
  under `control-failing:`, `control-autostart-*:` and `usage-limit-human:` keys, an accepted cross-space request
  creates its task under `xspace:<request id>`, and a schedule creates each occurrence's task under
  `schedule:<id>:<unix>`. The same keys could be supplied by any caller allowed to create in the space (the human
  actions and tasks API, `spaceman_human_ask`, `spaceman_task_create`). A row created first under such a key would be
  reused by the service: an enforced approval could be linked to an action whose title and body the service never
  wrote, and the surfaces that render the action's body (the web, notifications) would show that text to the person
  deciding. Surfaces that read the approval row (the Telegram card) were not affected. A supervisor notice or a
  delegated task could be replaced the same way.
- **Decision:**
  - Each package keeps the list of its reserved prefixes (`human.ReservedDedup`, `queue.ReservedDedup`): human actions
    `approval:`, `usage-limit-human:`, `control-failing:`, `control-autostart-limit:`, `control-autostart-refused:`;
    tasks `xspace:`, `schedule:`.
  - `CreateInput.Internal` marks a row a SpaceMan service creates. It is set only in code, never from request input.
    `Create` refuses a reserved key without it (`validation_failed` on `dedup_key`), so an outside caller can neither
    plant a row under a service's key nor be handed back the service's row. The reverse is refused too: an internal
    key outside the list is an error, so a service that adds a key must reserve its prefix. The default is safe: a new
    API or tool that passes a caller's key through can't reach a reserved namespace.
  - `approvals.ask` also checks what it gets back: an action that isn't of type `approval` or whose title or body
    differ from what it writes (one stored before this change) is never linked. The approval is revoked ("its human
    action did not match the approval") and the call fails with `conflict`; the next call asks again under a new
    approval ID.
- **Alternatives:** requiring the same type and requester for reuse doesn't help: the requester of an enforced
  approval's action is the run that asked, the same run that could plant it, and a system notice would still be
  blocked by a planted row (the unique index refuses the second insert). Scoping every caller's key to its requester
  would change what `spaceman_human_ask` dedup returns to agents and needs a data migration; kept out of this fix.
- **Checked, not affected:** inbox items are deduplicated per `(space, source_kind)` (`response:`, `undeliverable:`,
  `xspace:` items have their own source kinds), messages per sender, cross-space requests per requesting run.
- **Consequences:** a caller that used a key starting with one of these prefixes for its own rows now gets
  `validation_failed`. Rows stored before this change under a reserved key are only checked on the approval path,
  which refuses them. Elsewhere they are still reused: a supervisor or usage-limit notice is suppressed once (for that
  window or hold), a schedule occurrence is skipped, and accepting a cross-space request links the existing task. A
  token requester's display name changing between a crash and the repair also makes the approval's own action differ;
  it is revoked and asked again, which is harmless.
- **Evidence:** `internal/approvals` `TestApprovalActionCannotBePlanted` (failed on main: the person deciding saw the
  planted body), `TestApprovalRefusesForeignActionUnderItsKey`; `internal/human` `TestReservedDedupNamespaces`;
  `internal/queue` `TestReservedTaskDedupNamespaces`; `internal/agenttools` `TestAttachmentsAndHuman`.

### ADR-0088 — Worker inbox dedup keys are scoped to the role; accepting a cross-space request checks the task's origin
- **Status:** Accepted, 2026-11-15. No migration, no API schema change. Follow-ups from the review of ADR-0087.
- **Context:** inbox items are deduplicated on `(space, source_kind, dedup_key)`. Every worker run reports source kind
  `worker`, so two roles (or two unrelated workers) using the same `dedup_key` in `spaceman_inbox_add` were handed each
  other's item instead of creating their own. Separately, ADR-0087 left rows stored before it under `xspace:<request id>`
  reusable: accepting a cross-space request with a task linked whatever task `queue.Create` returned for that key.
- **Decision:**
  - `spaceman_inbox_add` stores a worker's key as `role:<role>:<key>`. The same role keeps deduplicating across runs and
    restarts, a different role no longer collides. Dreamer and KB items already have their own source kinds and one role
    each, so their keys are unchanged. Items without a key are unaffected. The stored key is 256 bytes at most. The
    `role:<role>:` prefix takes 7–54 bytes (role names are at most 48 bytes), so a worker key longer than 202–249 bytes,
    depending on the role, now fails validation; the error states the limit for that role.
  - `xspace.Accept` links the task only if its origin is `xspace_request` with this request's ID. Otherwise it fails with
    `conflict` and the request stays pending. It does not create a second task: the unique key is taken.
- **Alternatives:** a new source kind per role needs a schema change; a hash of the role would hide the key in the UI.
- **Consequences:** `spaceman_inbox_add` dedup now means "per role" for workers. Worker items stored before this change
  keep their bare key; a retry of one after the upgrade creates a new item once. A planted legacy task blocks accepting
  that request with a task until an operator removes or re-keys the row.
- **Evidence:** `internal/agenttools` `TestWorkerInboxDedupScopedToRole`, `TestWorkerInboxDedupKeyEffectiveLimit`;
  `internal/xspace` `TestAcceptRefusesPlantedLegacyTask`, `TestAcceptRetryLinksOwnTask`; `internal/app` `TestHumanActionsOverHTTP` (HTTP 422 for a reserved `dedup_key`).

### ADR-0089 — Telegram chat threads per link: a thread per space, cards edited in place, a home summary
- **Status:** Accepted, 2026-11-15. The operator accepted every planner default, Q1–Q10 below, on 2026-11-15 (the epic;
  plan `docs/plans/2026-11-15-telegram-chat-ux.md` on `plan/telegram-chat-ux`). Amends
  ADR-0083 decision 16 and its topics answer (Q6): the per-space topics opt-in becomes a per-link mode. The work is in
  T1–T9 on `feat/tg-chat-threads`; T6 (Mini App home) goes straight to `next/v0.1.6`. Not security-relevant (see below).
  Requirement IDs are unchanged: SM-TG-008 and SM-TG-009 keep their wording.
- **Security label:** not security-relevant. **Authorization is unchanged.** A topic only chooses where a message is
  shown. `may()`/`stillMay()` run at send time, a tap is authorized as the tapping link, `SpaceOf` is taken only from
  bot-created threads, enforced approvals follow ADR-0083 decision 14, and content levels are unchanged (a `summary`
  space never shows a body, a group is always `summary`). The one new path that acts on a person's tap is the card's
  Approve/Deny button (Q6); its callback handling is the security review point in T4, before T4 merges.
- **Context:**
  - Topics mode (TG-11, #107) puts a space's messages into a topic of the private chat, chosen by one per-space flag.
    Cards stay new messages forever, resolved cards keep their buttons, and the chat without a topic mixes everything.
  - What Telegram allows, and what is undocumented, is in `docs/contracts/telegram.md` § Topics (sources and the list of
    open points). The design uses only documented calls; each undocumented point has a fallback.
- **Decision:**
  1. **Thread mode per link (Q1).** `threads` is `auto`, `on` or `off`, default `auto` (on when the bot has topics
     enabled). It is stored with the link's preferences (T3). The space `topics` flag and `topics_mode_default` are
     deprecated and have no effect; they are removed later.
  2. **Home is the chat without a topic (Q2).** A bot-created "🏠 Home" topic is the switch when the real-bot check
     shows that untargeted messages are awkward.
  3. **The legacy "Needs you" topic is left alone (Q3).** It gets a note and is no longer used. It is never deleted,
     because deleting a topic deletes all its messages.
  4. **A resolved card is edited to one compact line with no buttons (Q4).** It is never deleted: deletion is possible
     only within 48 h and would lose the history.
  5. **The pinned home summary is edited in place, at most once per 30 s (Q5).**
  6. **Approve/Deny on the card (Q6).** For approvals that are not enforced, with the existing two-step confirm. Enforced
     approvals follow the space's `enforced_approvals` setting (`web_only` by default).
  7. **The Mini App's "Needs you" lists human actions only (Q7),** like the web's `/human`. Operator messages, tasks in
     review and failed runs stay in `/attention` and on the space pages. Another kind needs a new API operation and a
     security review.
  8. **BotFather (Q8).** The operator enables private-chat topics and turns off user topic creation and deletion. The
     bot status shows both flags from getMe: `has_topics_enabled` and `allows_users_to_create_topics`.
  9. **Reminders and escalations are replies to the card (Q9).** The previous alert is deleted, and the card gets a
     "reminded 2×" line. A silent card edit was rejected: it sends no alert.
  10. **No new run notices (Q10).** Failed or lost runs only, as today.
- **Alternatives rejected:**
  - Keeping the per-space flag: one setting for every linked user, and it can't show a user's own choice.
  - A Home topic by default (Q2): it creates a topic the user didn't ask for, and untargeted messages are not known to
    be a problem.
  - Deleting resolved cards (Q4) or using silent edits for reminders (Q9): see decisions 4 and 9.
- **Consequences:** Topic creation becomes a per-link action, and a user can have no topic at all. The Bot API surface
  grows by `editForumTopic`, `pinChatMessage`, `unpinChatMessage` and `deleteMessages` (T1, no behaviour change). The
  facts the design relies on are recorded in the contract with a source; the new rows were checked against the Bot API
  page on 2026-11-15. Nothing has been observed against a real bot yet.
  T7 known limitation: a space renamed while the bot is off is not replayed; its topics keep the old title until the
  space is renamed again or a topic is created again. A rename edits only the topics of links that may read the space
  (checked when queued and when sent, in memory), and a relink reuses only the topics of the same user's link on the
  same bot.
- **Evidence:** T1: `internal/telegram/botapi` `TestGetMeTopicFlags`, `TestEditForumTopic`, `TestMessagesInRecordsThread`,
  `TestPinAndUnpin`, `TestDeleteMessages`; `internal/telegram/tgbot` `TestStatusExposesGetMeTopicFlags` and `TestTopicFlagsResetAndRefresh` (the flags reset on a disable and on a failed getMe, and follow a token for another bot). T2 (routing): `notification_defaults.threads` (`auto`/`on`/`off`, default `auto`) with
  the link override; `topics.Manager.Route(link, space)` and `Enabled(link, chat)` read the link's effective mode from
  the notifier's in-memory link list and getMe's `has_topics_enabled` at send time; the digest and the "many changes"
  notice go home (`Route(link, "")`); the legacy `needs` key gets one note and is dropped (never deleted); one home
  announcement per link, kept as a `telegram_messages` row of kind `notice` (retention keeps it). Topic creation is
  bounded to 5/s over every chat, and a link's lookups no longer wait for its topic create. Tests:
  `internal/telegram/topics` `TestRoutePerLink`, `TestEnabledFollowsRefusal`, `TestLegacyNeedsRetiredOnceUnderConcurrentSends`,
  `TestCreatesAreRateLimited`; `internal/telegram/notify` `TestThreadsEveryKindLandsInItsSpaceTopic`,
  `TestThreadsDigestAndOverflowGoHome`, `TestThreadsFallbacks`, `TestThreadsModeReadAtSendTime`,
  `TestThreadsAnnouncedOncePerLink`; `internal/app` `TestTelegramThreadsRouteEachSpaceToItsTopic`,
  `TestTelegramThreadsFallbacks`, `TestTelegramThreadsRetireTheLegacyNeedsTopic`; `internal/retention`
  `TestPassKeepsTelegramNotices`. T3 (link prefs and the Mini App): `GET/PUT /telegram/link/prefs` return `topics`
  (`available`, `mode`, `override`, `active`, `spaces`, `refused`); the override is saved through the `threads` field with
  If-Match, and `active` comes from `topics.Manager.EnabledFor(mode, chat)` (the layout just saved, which the notifier's
  own view only learns of once the change commits; `Enabled(link, chat)` is the same check for a link the notifier
  already knows). `spaces` are the readable spaces that have a thread in the link's `topics_json`. The Mini App's
  "Chat layout" control offers "A topic per space", "One chat" and "Automatic". All of it is simulated
  (`internal/telegram/tgtest`); the real-bot run is TG-14 (plan §6.3).
  T4 (cards edited in place): a pure renderer, `internal/telegram/card`, draws every card (header with the space's name
  outside its topic, bold title, meta line, body only at `full` and never for an enforced approval, the keyboard), for
  the notifier and for the chat's redraw of a card. Quick actions by type use explicit `h<verb>:<space>:<action>` data;
  More… (`hn`) shows the form on the card's own message and Back (`hz`) draws the card again; a settled card is one
  compact line with an empty keyboard; a link that loses access, mutes the space or a hidden space gets its card edited
  to "No longer available here." with nothing of the item and its continuations deleted; reminders, escalations and
  assignments reply to the card, the newer deleting the older and the settled card deleting the last. Security review:
  a card tap adopts the card message only when the notifier's record of it (memory first, then the row) names the
  tapping link and the button's space and action and shows the server's version; the action is then read and answered
  as the tapping link through the in-process API with that version as If-Match, so a hidden button protects nothing and
  a shown one permits nothing; the second step of an approval never adopts a card; an enforced approval in a
  `web_only` space has no callback on its card and a forged one is refused as before (server rule unchanged); the
  retraction renders no content and needs no recipient check. Ordering: notifier and chat edits of a card take one
  lock per chat; a chat edit loses to a newer version shown or queued and to a settled or retracted card, and the
  notifier's settled state replaces the chat's form. T4 follow-ups: the chat's form lock is per chat (a rate-limit
  pause in one chat no longer delays another chat's taps); the last alert of a card is a `telegram_messages` row of
  kind `alert` (no migration), so a restart still deletes it; a sweep over the cards in memory retracts a card when the
  link's grants, mute or the space's visibility change (on the bus events, after a link reload, and every 10 s as the
  backstop), using the same recipient check as a send and removing content only. Known limits: a card loaded from its
  row after a restart is not swept until its item next changes or a queued send re-checks it; the card's final line
  names no responder (the only responder stored is the actor's ID, which the API exposes to readers but which is not a
  name; showing a name would need a user read and would expose a display name that a reader of the action does not get
  today). Tests: TRACEABILITY SM-TG-006. Simulated only.
  T5 (home): `/needs` with no pinned space and no argument lists the pending actions of every space from
  `GET /human-actions`, grouped by space, with a "See all" web_app button for the Mini App's `/human`; the API leaves out
  spaces the link's principal can't read, and the chat drops spaces Telegram may not show and spaces the link muted
  before it counts or lists anything. In a space's topic, or with a space named, it lists that space only, as before.
  `/spaces` rows get a "Go to topic" URL button (`t.me/<bot>/<thread>`) when the link has that topic. The notifier keeps
  one pinned "Needs you" summary per link in home: one read of the pending counts per rebuild (not per recipient), each
  link's view filtered in memory by the card rule (link usable, space read and human-action read held, visible to
  Telegram, not muted) and checked again when it is sent, edited at most once per 30 s per chat, sent and pinned once,
  and stored as a `telegram_messages` row of kind `home` (resource version 1 once the pin worked) that retention keeps
  like a notice, so a restart edits the message instead of sending and pinning another. Per-space lines link to the
  topic, or to `startapp=space-<id>` with the layout off; without the Mini App host the button is the `startapp=needs`
  link. The counts are read per space and action type, and a link's view counts only the types whose view role (the
  space's type permissions, loaded once per space per rebuild) the link holds, as a card and the API's counts do; a
  space left with nothing to show for it isn't listed, and one whose permissions can't be read is left out. `/needs`
  at home takes its items and counts from `GET /human-actions`, which applies the same type permissions. A rebuild reads
  the counts only when a link's summary is due; a link that moves chats mid-send leaves no row and the message it sent
  in the old chat is dropped from the record. Known limit: a mute or grant change shows on the next human-action
  window, not at once. Simulated only.
- **Integration into v0.1.8 (2026-11-16):**
  - The migration is `0059_telegram_message_thread`, after account switching's 0054–0058 (ADR-0090). Evidence:
    `internal/store` `TestTelegramThreadMigrationFrom0058` (a database at 0058 upgrades to 0059, and a fresh one applies
    every migration).
  - v0.1.7's topic-creation charge (#161) is kept on top of this ADR's two link locks. A topic create, the legacy note
    and the title fix after a create are each charged to the sender's rate limits (`sender.Take` after the dispatch's
    free call). That wait holds only `create`, never `mu`, so `SpaceOf`, `ThreadOf` and sends to an existing topic don't
    wait for it. The 5/s create limiter stays.
  - v0.1.7's Open-in-app link on long cards (#162) is this ADR's per-item `ItemURL`: a human action's Mini App page, and
    no button on other cards. The notifier keeps one link option (`ItemURL`, central's `cardAppURL`) instead of v0.1.7's
    `AppURL func(Resource)`.
- **Follow-up (2026-11-16): the notifier's start position (not security-relevant).** The notifier used to start at the
  newest change when `Run` began, with the position in memory only. A change made while central was starting (agents
  reconnecting, the recover passes, the deadline loop) or around a restart never got a card or alert; the web UI still
  showed it.
  - `Serve` calls `Notifier.Prime` before the listener and the recover passes. It reads the start position there, and
    `Run` follows from it and processes what changed in between. A failed `Prime` keeps the old lazy start.
  - The position is saved in the `settings` table (`telegram.notifier_cursor`, value `<seq>:<saved at>`; no migration),
    on the mapping flush when it moved, once a minute when it did not (the save time is what measures an outage), and
    at shutdown. A start resumes from it when it is not beyond the newest change (a restore from backup) and was
    saved at most **5 minutes** ago (`DefaultMaxReplay`); otherwise it starts at the newest change, so a long outage does
    not flood a chat. A burst above `MaxKeys` is still one "many changes" notice per chat.
  - Shutdown does not process the window being collected: the sender drops its queue when the same context ends, so
    those sends would be lost with the position already advanced. The position is saved behind that window and the next
    start delivers it, within the bound. Delivery stays at most once per change for what was already queued: a card
    queued but not sent at a crash is lost, as before.
  - The window waits for the bot's sender. `Serve` starts the bot and the notifier side by side, and the sender is
    nil until the bot's start has run (or for good after a failed start). While it is nil the notifier neither reads
    nor advances the position and looks again every `RetryAfter`; after the replay bound it gives the window up and
    follows the newest change. The position is not saved meanwhile, so a restart can't take a stale position for a
    fresh one.
  - A replayed window loads the stored card mappings even for items it saw created, so a crash can't send a second
    card for one that was sent in the last seconds before it.
  - `Central.Close` waits (at most 5 s) for the notifier's shutdown writes (mappings first, position second) before it
    closes the store.

### ADR-0090 — A usage limit moves a run to another account of its pool; usage is logged per run, account, role and space (security-relevant change)
- **Status:** Accepted, 2026-11-15, with the operator's answers to the plan's Q1–Q12 (Q4 and Q5 changed from the
  recommended defaults; see decisions 2 and 4). Tasks T2–T11 of the plan in `docs/plans/2026-11-15-account-switching.md`.
  T3 (the switch core, decisions 1, 2, 5 and 7 for Claude Code) is implemented and tested with simulated evidence only
  (fleet tests and a scripted-node app e2e); the pool-exhausted resume time (decision 8, T10), the headroom gate
  (decision 4, T9) and the API, CLI and UI listings (T7, T8) are not. Real two-account evidence is open as K-17.
- **T3 implementation notes (2026-11-15):**
  - The switch decision runs in the report transaction that opens the run's limit window, before control is told
    about the limit; a run with an armed switch gets no "kept alive" message. A run that ends at its limit by itself is
    decided in its end report.
  - A switch row is written only when a switch is decided: armed (`pending`) or `fell_back` (`no_eligible_account`,
    `budget_spent`). A reset within `usage_limit_wait_if_reset_within`, failover off, a gateway run, a run kind that
    isn't parked, or a run with no session to resume write no row: they are ADR-0079's ordinary wait. An armed switch
    whose limit is re-read with a near reset falls back (`reset_near`); one whose limit clears, or whose run is stopped
    or replaced, is `cancelled`.
  - The daily budget counts the instance's switches created in the last 24 hours in any state but `fell_back` and
    `cancelled`. A budget of 0 never switches.
  - The resume re-resolves the target in its claim transaction: still eligible, it stays; held, gone, unbound or
    disabled, the pool's next eligible account takes its place (the wait and the switch follow); none left, or
    failover turned off, the switch falls back, the wait loses its target and its resume time becomes ADR-0079's (the
    hold's reset), and control gets ADR-0079's "parked" message.
  - A switch's park and resume carry the switch on the limit-wait event; control gets one message per switch at its
    resume (`account-switch:` plus the switch ID, a control message, not a human action or task, so no reserved
    dedup prefix is involved), naming both runs and both accounts by name.
  - The target is resolved from the limited account (bound, so a space without a default still resolves; avoided,
    so the pool's order decides). A preferred target stays only while it is an eligible member of the run's pool (the
    role's pool when it has one); a re-targeted switch is audited (`account.switch_retargeted`).
  - An armed switch that ends without moving the run while it is still alive at its limit (a near reset re-read,
    failover turned off before the idle point, the run already parked) lets control's held-back "kept alive" notice
    go out, so control never loses the ADR-0079 message.
  - A resumed run that hits a limit before its first turn keeps the session it was resumed with: its next switch
    resumes it again (a plain ADR-0079 re-park is unchanged).
  - A switch's failed resume gets ADR-0079's fresh retry on the account it moved to (`limit_waits.switch_to_account_id`
    on the retry wait). With no limited account to anchor on, the role's pool still decides the retry's target
    (never widened); only a role without a pool of its own falls back to the account the switch moved to (it is bound),
    so a space without a default account keeps it. A resumed run an operator stops before its first turn
    cancels its switch (`run_stopped`); it is not a failed resume.
  - A limit that clears while the switch is parked still moves the run to the target: the run is already stopped, and
    the resume uses the target account either way.
  - New space limits are named as in decision 5, without a unit suffix: `usage_limit_wait_if_reset_within` (minutes)
    and `usage_limit_switch_max_per_day`. Metric `spaceman_account_switches_total{result}`.
- **T10 implementation notes (2026-11-16):**
  - With failover on, a pool is exhausted when every account of the run's pool (the role's pool when it has one, never
    widened; otherwise the space's enabled accounts for the harness) has an open hold that hasn't reset. A wait parked
    then, or a switch's wait that finds no eligible account at its resume, resumes at the pool's earliest reset (plus
    ADR-0079's slack) instead of its own account's. An account frees up when its last hold resets; an account whose
    hold has no known reset counts as limited and is left out of the earliest. When no reset in the pool is known the
    wait keeps ADR-0079's time. No new state is stored: exhaustion is read when the wait is parked.
  - The resume re-resolves through the launch path. With failover on and a role pool, a resume that is not a switch and whose
    parked account has left the pool no longer names it: the role's pool picks, so an account outside the pool is never used.
    The window of the people notice is the pool's earliest reset (rounded down to ten minutes, so a few seconds of
    restating the same reset stay in one window), so a reset that moves later across a window raises another notice.
  - Control gets its park message with the pool's accounts and the resume time. The people get one informational human
    action per space, harness, role and window (the pool's earliest reset; the day when none is known) under the reserved
    dedup prefix `account-pool-exhausted:`, and so Telegram, through the generic notifier. A single limited account,
    or a pool with a free account, raises none. The park's transaction records the notice (table
    `pool_exhausted_notices`) and the action is created after it commits; the row is deleted once the action exists. A
    crash in between or a space at its open-action cap (rate limited) leaves the row, and the deadline
    loop raises it on a later round (at the latest within the hour, or at the next limit report), so the notice is late,
    never lost, until its window is over: the row's `expires_at` (the end of the reset's 10-minute window, or the end of
    the UTC day when none is known) drops it undelivered, so stale rows never pile up or announce a reset in the past. A
    row of an archived space is dropped, and a row that keeps failing is logged and skipped so the rows after it are
    still raised. While a space is at its cap the notice waits until a person answers an action.
- **T8 implementation notes (2026-11-16):**
  - The web gets an **Accounts** and a **Usage** section per space. The pool order (priorities 10, 20, ... written from the
    shown order; a space's accounts keep their priority when the accounts are chosen again), the role pools and the
    failover, wait-if-reset-within, switches-per-day and headroom settings are the existing APIs and the space's limit
    overrides; nothing new is stored. Windows are shown as observations with their age: older than an hour, or past
    their reset, they say they may be out of date.
  - The plan's `GET /spaces/{id}/account-switches` did not exist after T3 and T7, so T8 adds it (read-only, run:read, the
    fleet service method T3 wrote), with `spaceman limits switches`. A run's page links to the switch away from it and
    the one into it from that list; `GET /runs/{id}` gains no switch fields.
  - The Usage page puts tokens first and shows cost only as "≈ $" with the API's list-price note, never as a bill; unknown
    usage is missing, not zero. The chart is inline SVG in the validated categorical palette (a fixed slot order by group
    name, at most seven groups and Other), with a legend, a hover and focus tooltip and a table of the same numbers.
- **Launch-time pool check (2026-11-16):**
  - A resume or switch decides on its account in a claim transaction and launches in another, so an operator who took the
    account out of the role's pool in between could still get it launched. The launch transaction now enforces the pool for
    launches SpaceMan makes itself: `LaunchInput.RequirePoolMember` (not part of the API) is set by the limit-wait resume
    (a switch, a pool-exhausted resume and ADR-0079's resume alike) and by the control supervisor's and autostart's
    relaunch. Role pools apply only while failover is on (decision 3) or the launch-time headroom gate is on (decision 4),
    so the check runs only then: with the gate on, the role's pool governs launches and SpaceMan's resumes even with
    failover off, and a ref outside the pool is dropped so the gate picks within it. When the role has a
    pool of its own for the harness and the named account is not in it, the ref is dropped and the pool picks (priority,
    holds), or refuses the launch when nothing in it is usable (the wait defers). A role without a pool of its own keeps
    the named account. With failover off, role pools don't apply and the ref is kept: a run launched on the space's
    default, outside the pool, stays on it across a resume or restart, so there is nothing to widen. A gate refusal's wait
    is capped at one hour from now (the age after which the usage ledger stops counting a window), so a distant reset
    (seven days) does not defer autostart or a limit-wait resume for days.
  - Launches that an operator or the API make with a named account do not set the flag and keep today's behaviour: an
    explicit ref names any enabled account bound to the space, inside the role's pool or not. `accounts.Resolve` itself is
    unchanged. The claim-time check of T10 stays as an early decision; this one closes the window after it.
  - Evidence: simulated (`internal/fleet/launchpool_test.go`), with a mutation check: removing the check fails the tests.
- **Amendment (2026-11-30, v0.1.21): a wider pool re-evaluates limited runs and waits at once (security-relevant change).**
  - **Problem (operator report, 2026-11-30).** A switch was decided only in the report transaction that opened the run's
    limit window. With no eligible account it fell back (`no_eligible_account`) and the run waited: a parked wait until
    its account's reset, the pool's earliest reset, or the probe backoff (1 h, 2 h, 4 h …) when the reset is unknown.
    Only a node's hello and a space's resume brought a wait forward. So an account bound to the space afterwards was used
    only when that time came, possibly hours later, and a live run kept alive at its limit was never re-armed.
  - **Decision.** Every change that can widen a pool re-evaluates the affected spaces right after its commit: the
    space's bindings or their priorities (`accounts.SetBindings`), a role's pool (`SetRolePool`), an account enabled
    (every space it is bound to), and an operator clearing a hold (space or account clear; every space the account is
    bound to). The re-evaluation (`fleet.PoolChanged`) runs only with `usage_limit_failover` on, in one transaction per
    space, at most 50 waits and 50 runs a space, and reads first: nothing is written when nothing can move.
    - A **waiting limit wait** of an account limit (a direct launch, not a gateway's; cause usage limit, not an agent
      restart or a switch-back; not yet due; waiting for its limit, not put off as `node_offline`, `space_paused` and
      the like) is made due now when its pool has an eligible account other than the limited one, by the switch's own
      rules: bound, enabled, in the role's pool when it has one (never widened), no open hold in any space (a probe-due
      account is not a new member), and through the headroom gate, and only when the limit's reset is not within
      `usage_limit_wait_if_reset_within` (a near reset is waited for) and the instance still has daily switch budget
      (`usage_limit_switch_max_per_day`). Waits that can't qualify (another cause, put off, no limit, already due) are
      left out by the selection's SQL, so they don't use the 50-wait batch. The wait job's claim and launch transactions then
      resolve the account as they always do (the launch's failover and `RequirePoolMember`), so the resume runs on the
      new account with its session.
    - A **live run at its account limit** (control, worker, diagnostic; still wanted) whose instance has no active
      switch is decided again exactly as its report decided it (`decideSwitchTx`: failover, a reset within
      `usage_limit_wait_if_reset_within`, a session to resume, the daily budget, the pool and role pool), and a switch
      is armed only when that names an eligible account with no open hold. A run at an idle point (its last status idle,
      done or error) is parked for the switch at once; a busy one at its next idle point or after 10 minutes, as any
      armed switch. A switch that fell back for any reason doesn't block this; one that is armed, parked or resuming is
      left alone.
    - Gateway (Harbor Pilot) runs and waits are never touched: they have no account to move from.
    - **Runs that hit a limit while failover was off** have no switch record and no wait, only the run's own limit
      (`limit_kind` stays set, and a switch that fell back never clears it: the run is kept alive at it), so the same
      selection finds them, as it does runs whose switch fell back for `no_eligible_account`.
  - **Trigger from the space's limits.** Saving a space's limits that turn `usage_limit_failover` on, lower the headroom
    gate (or turn it off), raise the daily switch budget or narrow the near-reset window re-evaluates the space the same
    way (cause `limits`), after the commit: an operator who bound an account while failover was off, then turned it on,
    gets the move at that point.
  - **Audit and control.** A re-evaluation that moved something writes one audit event `account.pool_widened` (actor
    `account-switch`, target the space, the cause from a fixed set, the wait and switch IDs), and control gets one
    message in the same transaction, deduplicated by the first wait or switch it names (`account-pool-widened:` plus
    the ID, a wait with its version), so the same work is never announced twice and a wait woken again later is
    announced again. Each switch is still audited and announced as before
    (`account.switch_*`, one message per switch at its resume). A repeated bind finds nothing left to move, writes
    nothing and says nothing.
  - **Security-relevant because** an operator's configuration change (bindings, pools, enabling an account, clearing a
    hold) now stops and resumes runs on another credential at once, where it used to take effect at the next reset.
    Every guard of the switch applies unchanged (failover, the daily budget, the role pool, `RequirePoolMember` at
    launch, the headroom gate), nothing moves with failover off, and the credential still reaches a run only through
    the launch path. Not covered: a hold that resets on its own (its time passing) is still found by the wait's own
    resume time, not by this re-evaluation.
  - **Evidence:** simulated only (fake clock, scripted node), mutation-checked: `internal/fleet` `TestPoolWidened*`
    (an unknown-reset wait resumes on the bound account in the same job round; kept-alive runs armed, parked when idle;
    failover off, an account outside the role's pool, a spent budget and a gateway run move nothing; an operator's hold
    clear; the wait guards (budget, near reset), each filter of the wait selection, the headroom gate on waits, a held
    target, runs being stopped, the account scope of cleared holds, isolation between spaces; failover turned on after
    runs limited with it off), `internal/accounts` `TestPoolChangeHook`, `internal/limits` `TestSwitchLoosenedHook`,
    `internal/control` `TestPoolWidenedNotice*`, `internal/app` `TestUsageLimitPoolWidenedSwitches` and
    `TestUsageLimitFailoverTurnedOnSwitches` (central's wiring). Real evidence is K-17.
- **Known limitation (T6 usage ledger):** a run's growth is booked when its report arrives, to the account the run was launched with. If the final report of run A is lost or arrives late, A's last tokens are booked with a later report of the session, which is the next run's (the account after a switch). The tokens are misattributed to that account, never counted twice: the per-session high-water marks (`usage_ledger_marks`) guarantee each token is booked once.
- **Security-relevant because:**
  - it amends SM-ACCT-003 ("No automatic rotation or budget arbitration");
  - a run's own transcript (untrusted data) and its status-line and hook reports (typed fields only, decision 6) can now
    move the run to another credential;
  - SpaceMan takes ownership of two more Claude Code settings keys that run commands (`statusLine`, a `StopFailure` hook).
- **Context:**
  - ADR-0079 keeps a limited run alive or parks it until its reset. Its failover (`usage_limit_failover`, off by default)
    applies only when a run is launched or resumed, and a resume names its old account, so in practice a limited run waits.
  - The operator wants a limited run to continue at once on another subscription account of its pool, without a proxy or
    gateway (no Harbor Pilot, no `claude -p` behind a proxy). This applies to subscription traffic; Harbor Pilot routing (ADR-0060) stays for 3rd-party/gateway models and is unchanged.
  - Claude Code fixes `CLAUDE_CODE_OAUTH_TOKEN` for the life of the process ("To replace an expired token, generate a new
    one and restart", official env-vars docs). Codex refuses to adopt a different account's `auth.json` in a running
    process (`codex-rs/login/src/auth/manager.rs`: reload skipped on an account-id mismatch).
  - Sessions belong to the instance's config folder, not the credential. `--resume` under another token works against a
    fake API (2.1.323); with two real claude.ai accounts it is not verified (K-16, K-17).
  - Claude Code 2.1.325 has a `StopFailure` hook (fire-and-forget; `error` enum includes `rate_limit`,
    `authentication_failed`, `billing_error` …). Its status line receives `rate_limits.{five_hour,seven_day}.
    {used_percentage,resets_at}` for subscription accounts, plus cost and token fields (official statusline docs).
- **Decision:**
  1. **A switch is a park with an immediate resume on another account.** When a run's limit opens, failover is on, the run
     had a turn, the limited account's reset is more than `usage_limit_wait_if_reset_within` away (an unknown reset counts
     as more), and the pool has an eligible account other than the run's, central arms a switch. At the run's next idle
     point (at most 10 min) it parks the run as ADR-0079 does, with `resume_at = now` and the target account. The resume
     launches a new run of the same instance with `--resume <session>` under that account and a fixed prompt. Nothing is
     sent to a running process; no credential is written to the instance folder.
  2. **Near reset: wait.** When the limited account resets within `usage_limit_wait_if_reset_within` (default 15 min), the
     run does not switch. It waits as ADR-0079 does: kept alive, then parked until the reset.
  3. **Pools.** The space's bindings for the harness, ordered by `space_accounts.priority`. An optional role pool
     (`space_role_accounts`) replaces it for that role. Eligible: enabled, bound, compatible, with no open hold in any space
     (probe-due holds included). Order: priority, lowest known utilisation of the window that limited the run, fewest live runs, binding order. The
     same order applies to launches and resumes whenever failover is on.
  4. **Launch-time headroom gate, no pre-emptive switch.** `usage_limit_min_headroom_percent` (0–100, default 0 = off). A
     new run (a launch, a fresh resume, or a switch's resume) starts on an account only if every window with known usage
     keeps at least that percentage free (`100 − used_pct`). An account with no known usage is not refused by the gate. When
     no eligible account passes, the start waits, as an exhausted account does today (refused with the reset time, SM-RUN-005).
     Running agents are never switched before they reach a limit.
  5. **Settings.** `usage_limit_failover` (existing, default off) enables live switching too. `usage_limit_switch_max_per_day`
     (default 6 per instance) bounds switches; beyond it ADR-0079's wait applies. `usage_limit_wait_if_reset_within`
     (default 15 min) and `usage_limit_min_headroom_percent` as in decisions 2 and 4.
  6. **Detection.** ADR-0079's typed transcript scan stays the only thing that opens a hold or sets a limit. A
     SpaceMan-owned `StopFailure` hook and status-line wrapper report allowlisted typed fields over the run's authenticated
     bridge socket. The hook kicks the scan and records the failure class. The status line supplies window utilisation and
     resets (filling the wrap-up path's missing reset, clamped as before), the cost estimate and tokens. A profile's own
     status line is wrapped (run with the same input; its output is shown). No display text is read or forwarded.
  7. **History and notices.** `account_switches` records every switch (states pending → parked → resumed → succeeded |
     failed | fell_back | cancelled), with audit (`account.switch_*`), outbox events (`fleet.account_switch.*`) and the change
     feed. Control gets one message per switch (`account-switch:<id>`), replacing the park and resume messages of that wait.
     People are told only when the whole pool is exhausted (one human action per space and window).
  8. **All accounts exhausted.** ADR-0079 unchanged, except that the wait's resume time is the earliest reset in the pool,
     and the resume re-resolves.
  9. **Usage ledger.** `run_usage` gains account, role and harness. `usage_buckets` (hourly, rolled up to daily) holds token
     sums and the cost estimate per space, account, role, harness and model, written from cumulative deltas in the
     usage-report transaction. `account_windows` holds each account's latest window snapshot, with 10-minute samples.
     Retention: hourly 90 days, daily 730 days, samples 30 days; closed holds, waits and switches 180 days.
  10. **Codex** follows in stages after a spike with real ChatGPT logins: typed `token_count.rate_limits` detection, then the
      same switch with `codex resume` and the login links swapped. If a resume under another account is refused, Codex
      switching stays off.
  11. **Numbers and GOAL.** Protocol minor 13 (`MinorAccountUsage`: usage windows, cost estimate, limit source, failure
      class; all optional). One central migration (pools, switches, ledger). SM-ACCT-003 amended; SM-ACCT-007, SM-RUN-007 and
      SM-OBS-007 added, with TRACEABILITY rows marked `todo` (not implemented).
- **Alternatives:**
  - **Route through a gateway that holds several accounts** (Harbor Pilot). Rejected by the operator: usage, caching and
    behaviour differ from the real interactive client.
  - **In-place swap through a stored `.credentials.json`** (the binary re-reads it on an mtime change). Keeps background
    shells, but leaves a long-lived token in the instance folder between runs, relies on undocumented behaviour and needs a
    stored-login shape for `setup-token` tokens. Deferred to an optional spike.
  - **`apiKeyHelper`** printing the current token. A 429 does not re-run it, whether a subscription token works through it is
    unverified, and it outranks the env token for every run.
  - **Switch on the status line alone** (utilisation at 100 %). Rejected as the only signal: it is display-adjacent data from
    a command SpaceMan runs, not a typed transcript record. It is used only to fill resets and for the headroom gate.
  - **Always switch, however close the reset** (the draft's default for Q4). Replaced by the wait window (decision 2).
  - **A pre-emptive switch at a utilisation threshold** (the draft's `usage_limit_switch_at_percent`). Rejected by the
    operator (plan Q5); the headroom gate applies only when a new run starts.
- **Consequences:**
  - A forged transcript record can now also move a run to another account. This is bounded by the 8-day hold clamp, the
    daily switch budget, and the fact that the target is always an operator-bound account of the same pool.
  - A switch ends the process: background shells and subagents end, and the prompt cache starts cold under the new
    organization (an extra uncached request).
  - A run whose reset is near waits rather than switching, so it can be stopped for up to the reset, as today.
  - The headroom gate only changes behaviour when set above 0; the default leaves launches unchanged.
  - Until two real accounts are tested (K-17, plan T1), the switch is implemented and simulated only.
- **Implementation notes (T6, the usage ledger):**
  - Buckets take the growth of a run's cumulative counters, not the counters. The counters already counted are kept per
    harness session (`usage_ledger_marks`), not per run, because a resumed run (a switch) continues the same native
    transcript and so starts at the earlier run's totals; each account is booked only with what its own run added. A
    repeat, a stale report that arrives late and the report after the final one add nothing; unknown counters count as zero.
    A session idle for more than 180 days that reports again counts its whole history once more (its mark was pruned).
  - The estimated cost of a report is one figure for the run; its growth is booked under the model whose tokens grew most.
  - Windows are the account's latest `five_hour` and `seven_day` observation (newest wins), sampled at most once per 10
    minutes, taken from the status line's snapshot in `UsageReport.windows` (minor 13) and validated again at central. The
    status line's own cost figure (`cost.total_usd_estimate`) is not on the wire yet: buckets carry the transcript
    estimate.
  - Retention periods are the fixed ones of Q9 (not per-space limits): hourly buckets 90 days, then rolled into daily buckets
    by whole UTC days, daily 730 days, window samples 30 days, closed holds, finished waits and finished switches 180 days.

### ADR-0091 — Backups and verifications are bounded by a progress watchdog
- **Status:** Accepted, 2026-11-16. No migration. New configuration keys `backups.stall_timeout` and
  `backups.max_duration`; the backup status API gains `current` and `items[].stage`.
- **Context:** a manual backup stayed `running` with `busy` set for almost an hour, at 1–2 % CPU and almost no disk I/O,
  with nothing logged, and blocked every later backup until a restart. The backup goroutine ran under the service
  context, which has no deadline, and only the role-memory flush bounded its own wait (one minute plus grace). Every other
  stage relied on a context to bound it: `VACUUM INTO`, `git bundle`, and above all the S3 transfers (artifact-store
  objects are streamed into the backup, the backup is uploaded object by object). The S3 transport bounds the dial, the
  TLS handshake and the response headers only, and with `ForceAttemptHTTP2` and no health pings a silently dead
  connection can block a body read or write indefinitely. Idle CPU and disk fit a goroutine waiting on the network; the
  exact call could not be confirmed after the fact because the process was restarted without a goroutine dump.
- **Decision:**
  - Each backup and verification runs under a watchdog. It fails the run when its current stage makes **no progress for
    10 minutes** (`backups.stall_timeout`, 1m to 24h), or when the run takes **more than 1 hour** in total
    (`backups.max_duration`, 10m to 72h). Progress is a new stage, a file sealed, uploaded, fetched, checked or pruned,
    or bytes read from or written to object storage, so a large transfer that is slow but moving is never stopped by the
    stall limit; the stall limit is the main protection and the total is a backstop.
  - The cause names the stage (`backup stopped in stage upload: no progress for 10m0s: …`). The outcome is recorded
    under its own two-minute context derived from the service context, so a stopped run is still recorded as failed (a
    shutdown still leaves it to `Recover`, which marks it interrupted), and `busy` is released when the goroutine ends.
  - Each stage's start and end are logged at Info with the file count and duration; the status shows the current stage,
    its start, its file count and the last progress.
  - The S3 client sends HTTP/2 pings (`SendPingTimeout` = the client timeout, `PingTimeout` at most 15 s). They are set
    through the standard library's `http.Transport.HTTP2` (`http.HTTP2Config`, Go 1.24+): one field, no
    `golang.org/x/net/http2.ConfigureTransports` dependency, and HTTP/2 stays on (disabling `ForceAttemptHTTP2` would
    also have removed the stall, but changes every artifact-store connection).
- **Alternatives:** a fixed deadline per stage fails large but healthy installations (a bucket of recordings can take a
  long time) or is too loose to help. A 10-minute stall is well above any pause a healthy stage has (the memory flush is
  bounded at about 70 s, `VACUUM INTO` of a SpaceMan database takes seconds), and 1 hour is far above the longest healthy
  backup seen (106 s); an installation copying a large S3 artifact store into its backups raises
  `backups.max_duration`.
- **Consequences:** a hung backup now fails within 10 minutes (at most 1 hour in total) and the next scheduled one is retried 15 minutes later.
  `VACUUM INTO` reports no progress of its own, so a database whose snapshot takes more than 10 minutes would fail; that
  is far beyond current sizes and would show up as a clear `stage snapshot` error. A blocked local file read (a hung
  filesystem) cannot be interrupted by a context; the run is then still stuck, but the status and logs show the stage.
- **Evidence:** `internal/backup` `TestServiceStalledStageFailsAndReleasesBusy` (a target whose upload blocks: the run
  fails naming `upload`, the row is `failed`, `busy` clears, the next backup succeeds; the status shows the stage while
  stuck), `TestServiceMaxDurationFailsBackup`, `TestWatchProgressAndStall`, `TestWatchStopIsNotAStall`.
- **Amendment (2026-11-20): the memory flush is outside the watchdog and can never fail the backup.** Manual backups
  failed with `backup stopped in stage memory_flush: no progress for 10m0s: open database …: context canceled` while a
  busy node was connected, and a scheduled one spent 448 s in `memory_flush` against a one-minute wait. Cause: the flush
  queued its request on each node's connection with the hub's unbounded `send`, one node after another, and started its
  deadline only after that. A node whose outbound queue stayed full (a busy node reading slowly) blocked the flush
  without a bound, and the other nodes were not even asked. The flush ran under the watchdog's context, so when the
  watchdog fired, the same context also stopped the snapshot. Decision:
  - `fleet.FlushMemory` is bounded end to end by the wait plus its grace from its start: the reads, the requests and
    the answers. Requests are queued concurrently with a context-aware send (`session.sendCtx`; `send` is unchanged for
    its other callers). A node whose request could not be queued in time is `timed_out` with the detail "the node's
    outbound queue is full". An answer that arrived counts even when the deadline passed while an earlier node was
    being waited for. Each node's outcome is logged (Info when flushed, Warn otherwise).
  - The backup service runs the `memory_flush` stage under its own context, bounded by `MemoryFlushTimeout` (central
    sets the wait plus 30 s; default 2 minutes), and at most half of `stall_timeout` and of `max_duration`. The watchdog
    starts after the flush, with the overall limit reduced by the time the flush took (at least half of it remains). A
    flush hook that does not return within 5 s of its bound is abandoned, and the manifest records that the flush did
    not finish. Each node's answer or timeout is reported as progress on the backup's status.
  - Consequence: `TestServiceMaxDurationFailsBackup` now hits the overall limit in the upload stage; a flush that never
    returns is stopped at its own bound and does not fail the backup.
  - Evidence: `internal/fleet` `TestFlushMemoryBusyNodeFullQueue` (a session whose queue is never drained: before the
    fix FlushMemory was still blocked after 15 s; after it, it returns within the wait plus grace, the busy node's space
    is `timed_out` with the queue detail and the other node's space is flushed); `internal/backup`
    `TestServiceMemoryFlushStallDoesNotFailBackup` (before the fix it failed with the production error; after it the
    backup succeeds, verifies and records the space as stale), `TestServiceMemoryFlushHookStuck`, `TestReportProgress`.

### ADR-0092 — Memory conflicts close when reconciled: a tool for control and the dreamer, and automatically when the folder is removed
- **Status:** Accepted, 2026-11-16. Migration `0060_memory_conflict_folder` (one column; the node's own journal gets
  `0009_memory_conflict_folders`). The node's memory status gains an optional `preserved_folders` list (additive, no
  protocol minor bump: an older agent omits it and its conflicts are recorded without a folder, as before). No HTTP API
  change.
- **Context:** a memory conflict closed only through `resolve-memory-conflict` (API, `spaceman memory resolve`, the web UI),
  "a person reconciled it". The conflict's README tells the role to merge what matters and delete the `conflicts/<name>/`
  folder, but the record stayed open. Control and the dreamer had no tool to close it, so a space showed conflicts that
  had long been reconciled (2 for control, 18 for the implementor and 6 for the reviewer on one installation).
- **Decision:**
  - **Tools.** `spaceman_memory_conflict_list` and `spaceman_memory_conflict_resolve`, for runs of kind control and dreamer
    only (other kinds neither see nor may call them). Both are scoped to the caller's own space. Control reaches every
    role's memory of the space; a dreamer only the roles of its dream configuration (`*` covers all) minus the dream's
    own exclusion (the dreamer's own space role, unless `include_own`), found through the dream run, so a dreamer that
    is not running a dream reaches nothing. Resolving goes through the existing
    `ResolveConflict` service path, so the audit event `memory.conflict_resolved` carries the run as the actor, and a
    conflict that is already resolved, or belongs to another role or space, is refused as before. The preserved history
    stays.
  - **Which folder a conflict holds.** The node says so itself and central never infers it. When the node preserves a
    conflict it creates `conflicts/<instance>-<stamp>/` and journals that name next to its conflict counter; its status
    reports `preserved_folders`: the names of its most recent preserved conflicts (at most 50), oldest first, one per
    increment of the counter. When a report announces n new conflicts, the last n entries are those conflicts' folders,
    in order, and each is stored on its row (`folder`, and `ref` `refs/conflicts/<name>`). A conflict the list has no
    entry for (an older agent, a list shorter than n), a name that is not a valid folder name, a name already tied to
    another conflict, central's own non-fast-forward conflicts and rows from before the migration have no folder.
    An earlier draft tied the folders of the node's whole `conflicts/` listing to new rows by name order; that order is
    by instance ID, not time, so a new conflict could take a legacy folder and removing that folder closed the wrong
    conflict.
  - **Auto-resolve.** When central accepts a checkpoint, it compares the folders under `conflicts/` of the previous head and
    the new head. A conflict tied to a folder the previous head had and the new head no longer has is marked resolved in
    the same transaction as the head update, by the system actor `memory-reconcile`, with its own audit event
    (`memory.conflict_resolved`, details name the folder and the head). The ref is kept. It is idempotent (only open
    rows of that collection are touched; an already accepted head changes nothing), and a folder that was never in an
    accepted head (a conflict still unsynced, or one created and removed between two checkpoints) resolves nothing. If
    central cannot read the `conflicts/` tree of either head (a git error), nothing is resolved, the checkpoint is still
    accepted and the failure is logged: an unreadable head is never taken as "every folder is gone".
  - Both ways produce the same `memory.conflict_resolved` event; the actor tells them apart.
- **Proposal, not implemented (item 3): fast-forward idle instance folders to the collection head.** An instance folder
  only pulls the shared history when it checkpoints, so a later edit in a folder that is behind a newer head (a dream's
  checkpoint, another instance's) can become a conflict even when the content is identical. A node could fast-forward an
  instance folder before it is written again, but a wrong step loses memory, so it needs its own task. The safe form:
  - only when the instance has no run (so nothing is writing), the folder has no uncheckpointed changes and no merge or
    rebase state, its `HEAD` is an ancestor of the shared `refs/heads/main` (a plain fast-forward, `merge --ff-only`),
    and the shared head has been published by the node's own checkpoint (not a half-written state);
  - never `reset --hard`, never when the folder has local commits the shared history lacks (those go through the existing
    merge or preserve path), and every skipped case is logged with its reason;
  - at idle points and before a run starts, under the same per-collection lock the checkpoint uses, so it cannot
    interleave with a checkpoint or a sync. It does not touch what is offered to central: the fast-forward only moves
    the instance onto history the shared repository already has, so the node's sync and acknowledged head are unaffected.
- **Alternatives:** matching conflicts to folders by name inside the README text (fragile, content is untrusted); resolving
  every open conflict of a role whenever its `conflicts/` is empty (would also close conflicts whose folder never reached
  central, and legacy ones nobody reviewed); letting any worker close conflicts (a role could hide its own).
- **Consequences:** open conflicts recorded before this change have no folder: they close through the tool, the CLI or the
  web UI, and only conflicts from agents of this release close by themselves. The dreamer can close only what its
  dream covers, so a dream that consolidates a role's memory can also close that role's reconciled conflicts.
- **Evidence:** `internal/memory` `TestRemovingConflictFolderResolves` (adding does not resolve, removing resolves with the
  system actor and keeps the ref, a repeat and a later checkpoint change nothing, a folder that never existed and a
  folderless conflict stay open), `TestConflictTools` (control, dreamer scope, `*`, an excluded role, other kinds refused and not in
  their catalog, other space, other role's id, actor recorded, twice refused), `TestConflictFolderTieIsExact` (a legacy
  folder and a new conflict from a lower-sorting instance ID), `TestNodeConflictsTieOrderAndCap`, `TestReFolder`,
  `TestRemovedFolderResolvesOnlyItsCollection`, `TestRepeatResolveChangesNothing`, `TestUnreadableHeadResolvesNothing`;
  `internal/agent` `TestMemoryInstancesShareAndPreserve` (the status reports the folder the node created); `internal/app`
  `TestDreamConsolidates` (the real `MemoryRolesOfRun`, with and without `include_own`); `internal/store`
  `TestMemoryConflictFolderMigrationFrom0059`.

### ADR-0079 — Usage limits pause runs, keep their sessions and hold the account until reset (security-relevant change)
- **Status:** Accepted, 2026-11-14: implemented, not yet released. The operator answered the design's questions Q1–Q9
  on 2026-11-13 by accepting every proposed default (decision 10, K-15). Implemented in UL-2..UL-10 for Claude Code
  runs, direct and through Harbor Pilot; Codex runs are not covered, and the Terraform attributes (UL-11) remain.
  Tested with simulated evidence only: no live subscription limit has been observed on a SpaceMan run (K-16); the
  gateway side also ran against a real Harbor Pilot demo with a scripted node (TRACEABILITY SM-RUN-004..006). Labelled
  security-relevant not because it relaxes a requirement but because **content of a run's own transcript (untrusted)
  now drives central scheduling**: it can park the run and hold an account.
- **Context:**
  - A claude.ai subscription has a 5-hour and a weekly window. When one is exhausted, Claude Code ends the turn and,
    for waits under 24 h, arms its own timer and continues about a minute after the reset (contract
    `docs/contracts/harnesses.md`, "Claude Code usage limits", 2.1.317–2.1.323). On SpaceMan runs that works only while
    nothing ends the process: control's idle stop, control replacing a worker that looks stuck, a node restart (run
    `lost`, ADR-0074) or control relaunching into the same limit. Of 21 armed waits in the examined transcripts, 16
    fired; weekly waits (more than 24 h out) never arm at all.
  - **The signal is in typed transcript fields, never the screen** (SM-RUN-002):
    - **Error path:** an assistant record with `apiError: "usage_limit_reached"`, `quotaLimits.resetsAt` (epoch
      seconds) and `rateLimitType` (`five_hour`, `seven_day`, …).
    - **Wrap-up path:** a meta user record `usageLimitNote: "wrap_up"`, then the auto-continue arm record; **no reset
      time and no kind** anywhere. Twelve of the 21 waits came this way.
    - **Cleared:** the "reset" informational record and the `auto-continuation` turn, or any later assistant message
      with usage.
  - Gateway runs (Harbor Pilot, `ANTHROPIC_AUTH_TOKEN`) never arm auto-continue. When every candidate account is
    exhausted, HP answers 429 `rate_limit_error` "no eligible account is available for model …" **without
    `Retry-After`**, and Claude Code records it as a plain API-error message with that text and no typed kind or reset
    (contracts `harbor-pilot.md`, "Quota board and the all-exhausted 429", and `harnesses.md`, "Gateway runs"). A
    blocking budget's 429 differs only by its message. The reset can be estimated from HP's `GET /api/v1/quota/board`
    `account_health[].until`, which has no project filter.
  - A typed SpaceMan nudge while armed does not cancel the timer, but its request is refused at once and the nudge is
    not acted on until the reset (contract, 4 cases). A process that exits or is relaunched loses the timer; a session
    resumed with `--resume` needs a prompt to continue.
  - `--resume` of a session under a different token works (live, fake API, 2.1.323); with two real claude.ai accounts
    it is **not verified** (K-16).
- **Decision:**
  1. **Detection on the node.** On the OSC 7501 status turning `idle` or `error`, once at run end, and (amended
     2026-11-19) while a run with an open limit is `working` (when it starts working, or when the agent adopts it
     already working after a restart, then every 30 s), the node agent tail-scans the run's transcript from a persisted offset and reads only typed fields: `type`, `subtype`, `error`,
     `apiError`, `apiErrorStatus`, `quotaLimits.{resetsAt,rateLimitType,status}` (falling back to
     `apiErrorParams.rate_limit_info`), `usageLimitNote`, `origin.kind` and `timestamp`.
     - **Limit set** by a `usage_limit_reached` record, or an auto-continue arm record (wrap-up path), newer than the
       last typed user turn.
     - **Gateway limit set** by an API-error record with `apiErrorStatus: 429` whose text, after the fixed
       `API Error: Request rejected (429) · ` prefix, starts with HP's `no eligible account is available for model `
       (`gateway_quota`) or matches `budget <name> is exhausted ` (`gateway_budget`). Patterns are anchored and come
       from the HP contract; anything else is not a limit.
     - **Limit cleared** by the reset informational record, an `auto-continuation` turn, or a later assistant message
       with non-zero usage.
     - No screen text and no display wording is ever parsed for status or time (SM-RUN-002); the arm record counts by
       its record type, not its text.
     - **Amended 2026-11-13 (UL-3):** the arm and the reset informational records share their `type`, `subtype` and
       `level` and differ only in wording, so neither is used. The wrap-up path is keyed on the typed meta record
       `usageLimitNote: "wrap_up"`, which comes first in the same turn; the replies the turn finishes with on its grace
       allowance don't clear it, and a later turn's reply with usage or an `auto-continuation` turn does. A typed turn
       alone doesn't clear a limit (a nudge while armed is refused at once). While the limit stays open, `since` stays
       that of the first record; kind and reset follow the newest.
  2. **The reported limit.** `RunReport.limit {kind, resets_at, since, cleared}` (protocol minor 12,
     `MinorUsageLimit`). `kind` is from an allowlist (`five_hour`, `seven_day`, `seven_day_opus`, `seven_day_sonnet`,
     `seven_day_overage_included`, `overage`, `gateway_quota`, `gateway_budget`, otherwise `unknown`; the wrap-up path
     reports `unknown`). `since` is bounded to `[now − 8 days, now + 5 min]` (missing, or further ahead: now; the 5 min allow a node clock slightly ahead, so repeats compare equal); `resets_at` is kept when it lies in
     `(since, since + 8 days]`, even if it has already passed, otherwise null; a report with neither a kind nor
     `cleared` is not a limit (`proto.RunLimit.Normalized`). **No transcript text crosses the wire or reaches a log.**
     A node below minor 12 never reports limits, and central drops a limit on any report from a session negotiated
     below 12 (`RunReport.ForMinor`), so everything behaves as before.
  3. **Keep-alive for short waits.** When the reset is known and within `keep_alive_max` (default 6 h), or unknown on
     a subscription run, the process stays up and Claude Code continues by itself. Meanwhile the run is
     *limit-waiting*: it is excluded from the **space** limit but still counts against the **node** limit (Q4);
     SpaceMan's idle-gated notices are held (the Notifier skips it and `QueueNotice` refuses idle-gated input; operator
     force-input still works) and delivered after the clear; control's idle stop is not armed for a limit-waiting
     control run.
  4. **Park for long waits.** A wait beyond `keep_alive_max`, an unknown subscription reset still open after
     `keep_alive_max`, an unknown gateway reset after 30 min, or a process that ends or is lost while limit-waiting,
     ends the run with `end_reason = 'usage_limit'` and writes a durable **limit wait** in the same transaction. Its
     resume is a **new run** of the same instance under the current lease generation with `--resume <session>`
     (when the old run had a turn) and a fixed prompt telling the agent the limit reset and to continue. Ended runs are
     never reopened, so fencing, the sweeper and the single-control index are unchanged.
     Since UL-4, central records `end_reason = 'usage_limit'` (also on `run_ended` and in the end-reason metric) for a
     run that ends while its limit is open, unless central had asked it to stop (`desired = stopped`) or the stale-run
     sweeper ended it; a later `cleared` report doesn't change it. The `run_ended` event keeps the node's own reason as
     `node_reason`. The limit wait itself comes with parking (UL-7).
     - **Amended 2026-11-14 (UL-7).**
       - **When.** A live run at its limit is parked when its known reset is more than `keep_alive_max` after its
         `since` (at once), when a gateway limit has no reset after 30 min, and otherwise when the limit is still open
         `keep_alive_max` after its `since`.
       - **Amended 2026-11-30 (idle after the reset).** A live run whose known reset is within `keep_alive_max` is
         parked 10 minutes after that reset (a fixed grace, not a setting) when its limit is still open, if that is
         earlier than `since` + `keep_alive_max`. Claude Code's auto-continue timer can stop (login changed,
         continuation blocked, repeated limit hits, auto-continue off, a relaunch during the wait) and leave the
         process idle at an empty prompt; nothing cleared the limit and the run sat for up to 6 h. The park is the
         ordinary one: the wait is due at the reset plus slack, so it resumes at once with the session. Every guard
         is unchanged (armed switch, only the run as read, parkable kinds). A run whose limit cleared in the meantime
         is not parked, and an unknown reset keeps `keep_alive_max`. SpaceMan does not type "continue" into the run:
         it cannot tell the empty prompt from a dialog (a dialog was seen about 10 s after a limit), and typing into a
         dialog is never safe. The audit records the park's `why` as `reset_passed` instead of `keep_alive_max`
         where it names one.
       - **How.** The limit-wait job stops the run (interrupt, `desired = stopped`) and writes its wait in the same
         transaction. The run's later end is recorded as `usage_limit`, because the run has a wait.
       - **Ended, lost or swept runs.** A run that ends, is lost or is swept while at its limit, and that nobody asked to
         stop, gets its wait in the report (or sweep) transaction. A swept run keeps the sweeper's end reason.
       - **Kinds.** Only control, worker and diagnostic runs are parked (control's decision, 2026-11-14). KB support and
         dreamer runs are short-lived and started on demand by their schedulers, which start them again when needed,
         so they are neither stopped at the keep-alive nor resumed.
       - **What the wait records.** The session (only when the run finished a turn), the task (only while it is assigned
         to the run and running, blocked or in review), the space's open hold, and the run's launch.
       - **Re-park.** When a resumed run parks again, the new wait carries its predecessor's `release_at`, `attempts`
         and original prompt forward, so the maximum wait and the backoff don't start again. An active wait another run
         of the same instance left is superseded (cancelled).
  5. **Resume job.** A deadline-timer job resumes due waits at `resets_at` + 2 min (unknown: retried with backoff from
     1 h, each attempt re-detected and re-parked without new notices). A paused space, a still-open account limit, a
     node with no lease or a full space keeps the wait waiting; node hello kicks it. An open hold with an **unknown
     reset** does not block its own retry: it is **probed** at the hold's `usage_limits.check_at` (decision 7), and
     the retry that the probe lets through is that attempt. Resumes go through `Admit`; when
     several are due, control first, then the oldest task, and a resume never pre-empts a launch already admitted
     (Q6). A space that relocated resumes without a session, and control is told.
     - **Amended 2026-11-14 (UL-7).** The job is the `limit_waits` deadline on central's shared timer, batched and
       bounded after the 2026-11-13 incident.
       - **A round.** It recovers stuck resumes, releases waits past their maximum wait, parks runs that are due, and
         resumes due waits: control first, then the oldest, at most 5 per round. When more are due, the next round
         waits 10 s.
       - **No writes when nothing is due.** A round with nothing due only reads (indexed). A wait put off again for the
         same reason at the same time writes nothing.
       - **Resume time.** The reset plus 2 min. With an unknown reset, the hold's `check_at` (the T6 probe, which the
         resume claims in its launch transaction, like any launch). With no hold, back off from 1 h, doubling with each
         attempt, capped at `keep_alive_max`.
       - **Checks.** Each resume claims the wait (`waiting` → `resuming`) after reading:
         - the parked run must have ended; until then the wait retries in 2 min (`run_not_ended`);
         - the space: archived gives the wait up; paused retries in 1 h; relocating retries in 2 min;
         - the task must still be the run's and `running`; otherwise the wait is cancelled (`task_moved`). An agent-restart
           wait (ADR-0098) also continues a `blocked` task, because the agent only restarted it; a task in review, done or
           ready has nothing for a resumed session to do.
         - no other live run of the instance may exist (`superseded`);
         - the lease: no valid lease retries in 15 min (`node_offline`).
       - **Amended 2026-11-22 (#413 review).**
         - **The task check is narrower.** It is the rule above: the run's task must be `running` (or `blocked` for an
           agent-restart wait), not merely assigned to the run. Any other status cancels the wait with `task_moved`.
         - **A stop cancels the wait.** `StopRun` on a run whose limit wait is still `waiting`, or `resuming` (claimed,
           launch not committed), cancels that wait, and the switch that waits with it, in the stop's transaction, with
           `run_stopped`. A resume's launch then finds the wait changed and rolls back. Neither the reset nor the switch
           then resumes a run somebody stopped.
       - **Launch refusals.** A held account defers the wait to the hold's free time. A full space retries in 2 min; a
         resume never pre-empts another run. A control conflict cancels the wait. Any other refusal retries in 10 min.
         All of these are fixed reasons, never raw text.
       - **One transaction.** The launch inserts the new run (same instance, current lease generation,
         `LaunchPayload.Resume` with the session) and marks the wait `resumed`. It re-points the task through the
         queue, and tells control. So a wait still `resuming` never started a run: the first round of a process, and
         later rounds for rows resuming longer than 10 min, return such waits to `waiting` (UL-2 review follow-up).
       - **Relocation.** It is detected by the space's node differing from the wait's. The run then starts a fresh
         session with its original prompt and a fixed note; control's message says so, or a resumed control's own
         prompt does.
       - **Brought forward.** The node's hello (after its leases are granted) and a space's resume bring waits put off
         for that reason forward; they read first and write only when such a wait exists. With failover on, a change
         that widens the wait's account pool brings it forward too (ADR-0090 amendment of 2026-11-30, pool widening).
       - **The parked run** is set to `desired = stopped` in the claim, so a parked control releases the single-control
         slot even if the supervisor didn't settle it.
       - **Auto-start** leaves a space whose control has an active wait alone; the wait brings control back.
       - **Not done.** The probe isn't reserved for a resume over a plain launch: the first launch at `check_at` takes
         it, as in UL-6. The deadline job doesn't clear holds whose reset passed: such holds no longer refuse anything.
       - **PR #59 review.**
         - **A hold that clears wakes its waits.** Clear-now, an account clear, evidence, or a probe that made progress
           sets `resume_at = now`, in the clear's transaction, for two kinds of waiting wait: those parked under the hold
           (`usage_limit_id`), and those put off as `account_held` whose launch uses the hold's account (or gateway). The
           job resumes them on its next round; the clear launches nothing.
         - **The launch transaction re-checks** that the instance has no other live run. One started between the claim and
           the launch supersedes the wait (`superseded`).
         - **A failed `--resume`.** A resumed run that ends `failed`, or `exited`, before its first turn (the resume
           didn't work) gets a new wait due at once. It carries no session and the original prompt (the fresh-session
           path), and control is told once (`limit-wait-resume-failed:<wait id>`). Only a resume that used a session gets
           this, so a wait has at most one fresh retry. No retry is written for a run whose task is done, failed or
           cancelled, and control is told nothing.
         - **The supervisor** neither restarts nor counts a control that has a limit wait (swept at its limit, or a failed
           resume).
  6. **Release.** A worker's wait is released after `max_wait` (default 7 days, Q2): the task returns to `ready`
     with its assignee cleared and control is told. A control wait is never released.
     - **Amended 2026-11-14 (UL-7).**
       - **The setting.** `max_wait` is the space limit `usage_limit_max_wait_hours` (1–720, default 168), following
         UL-6's settings. It applies to worker and diagnostic waits parked after it changes. Control's wait has no
         `release_at`.
       - **The release.** One transaction marks the wait `released` (`max_wait`). The queue sets the task `ready` and
         clears `assignee_run`, only while it is still the parked run's, with its outbox event and audit. Control is
         told once (dedup `limit-wait-released:<wait id>`); the queue's own "task ready" notice isn't sent.
       - **A task in review** (PR #59 review) stays in review on a release, with only its assignee cleared; control's
         message says it still waits for acceptance. The message says "back in the queue" only when the task really
         went back to ready.
       - **Task changes** (UL-2 review follow-up). A task that becomes done, failed, cancelled, ready or backlog, or
         is assigned to another run, cancels its waiting waits (`task_moved`) in the same queue transaction, through
         the `limit_waits(task_id)` index. An incident's preemption, which returns running tasks to ready, does the same.
       - **Operator actions.** `POST /spaces/{id}/limit-waits/{wait_id}/resume` resumes a wait now, whatever its resume
         time. The usual checks apply; a refusal returns the reason and leaves the wait as it was.
         `POST /spaces/{id}/limit-waits/{wait_id}/release` gives a wait up now; control's too, after which only
         auto-start brings control back. Both need `run:control` in the space, like clear-now, are audited
         (`limit_wait.resumed`, `limit_wait.released`), and have CLI commands (`spaceman limits resume`,
         `spaceman limits release`).
  7. **Account hold.** A limit report opens a `usage_limits` row for the run's resolved account (or gateway
     reference). While it is open, a launch or resume on that account is refused in the launch transaction (a DB read
     only) with `CodeRateLimited` and the reset time in UTC. The hold applies **to every space bound to that account**;
     control is notified per space (Q8). Control autostart is deferred silently to the reset, and the supervisor
     neither restarts nor counts a control run that ended `usage_limit`. The hold clears when `resets_at` passes, a
     node reports `cleared` on any run of the account, any other run on the account makes progress (an assistant
     message with usage), the quota board shows a gateway account available, or an operator clears it.
     - **Unknown resets are probed, so a hold never deadlocks** (amended 2026-11-13, UL-2 review). A hold without
       `resets_at` refuses everything except a **probe**: at the hold's `usage_limits.check_at`, exactly one resume
       (or, with none waiting, one launch) on the account is let through. A probe that makes progress clears the
       hold; one that hits the limit again moves `check_at` on with backoff (from 1 h, doubling, capped at
       `keep_alive_max`). The gateway re-check of decision 9 uses the same column.
     - **Scope of a hold** (amended 2026-11-13, UL-4). A direct run holds its resolved account (`scope = 'account'`).
       A Harbor Pilot run holds a gateway reference whose granularity follows the cause: a quota exhaustion (`gateway_quota`,
       or any kind other than a budget) is connection-wide, `gateway_ref = 'harbor-pilot'`, because no account behind the
       one connection is eligible; a blocking budget (`gateway_budget`) belongs to one project,
       `gateway_ref = 'harbor-pilot:project:<project id>'`, and holds only the spaces charged to it. A report opens a
       row in the reporting space only. Every other space that binds the account (or routes through the same connection or
       project) sees it as a **shared** hold, without the other space's identifiers. An unknown reset gets
       `check_at = now + 1 h`; a later known reset fills the row in and drops the probe.
     - **Model-specific weekly limits hold the whole account** (control's conservative default, 2026-11-13):
       `seven_day_opus` and `seven_day_sonnet` hold the account for every model, not only the exhausted one.
     - **Clearing a hold across spaces** (control's decision, 2026-11-13). Accounts are global objects, so "clear
       now" on an account hold clears **every open row for that account and kind in all spaces**, and needs
       **account-level permission** (the same as managing accounts). An operator with only space-level permission
       clears **their space's row only**: that does not lift the hold in other spaces (the hold is read across
       spaces), and the UI says so. Every clear is audited; each other space whose row was cleared has its control
       told once.
     - **Evidence clears** (UL-4, PR #55 review). A node's `cleared` report is evidence that the account works again.
       It is separate from the operator's "clear now" above, whose permission rule it doesn't change.
       - The clear names the `since` of the limit it ends. A clear of an older `since` than the run's stored limit is
         late (the node repeats it on every later report) and changes nothing. A newer limit (another `since`) also
         ends the stored one.
       - Only rows of that kind first seen no later than the ended limit's `since` count. So a new window always gets
         a row of its own: an open row whose reset passed before the new limit was seen is cleared, never reused.
       - The same limit reclassified (the same `since`, a newer record of another kind, such as the wrap-up path's
         `unknown` then a typed kind) supersedes the hold the run opened for the old kind.
     - **Trust decision: nodes are trusted for their own runs; cross-space effects are limited to scheduling a probe.**
       - The run's own space's rows are cleared, with `cleared_by = run:<id>`.
       - Another space's row is cleared only when its reset has passed (within 2 min) or is unknown. It gets
         `cleared_by = evidence` and is correlated on the hold, so that space never sees this space's run.
       - A row whose reset is still ahead gets `check_at = now`: one probe launch decides.
       - **Evidence cascade.** When an account hold clears this way with its reset observed (passed, within 2 min), the
         account's other open holds of kind `unknown` with no reset, first seen no later than that reset, clear with it,
         as `cleared_by = evidence` with the same event. A limit whose kind was never known has no reset of its own:
         the window that ended is the one it was seen in. An `unknown` hold seen after the reset stays. The expiry
         sweep that closes a hold whose reset passed (`cleared_by = reset`) cascades the same way.
     - **Events and visibility.**
       - Each cleared row publishes one `fleet.usage_limit.cleared` event in its own space, and each opened row one
         `fleet.usage_limit.reached` event.
       - A report that changes nothing writes nothing.
       - A space's listing shows other spaces' open holds as one shared row per account (or gateway reference) and
         kind, so it doesn't reveal how many spaces hit the limit.
     - **At launch** (amended 2026-11-13, UL-6). A hold whose reset has passed no longer refuses, whether or not the
       deadline job has cleared it yet. A hold due for its probe lets the launch through and is claimed in the same
       transaction: an unknown reset's `check_at` moves on by the time since the hold was seen, at least 1 h and at most
       `keep_alive_max` (so 1 h, 2 h, 4 h … from the first probe); a known reset's `check_at` is set to none (one probe,
       then the reset decides). Any hold that is neither refuses, and the refusal writes nothing. Its text names the
       account (or the Harbor Pilot connection or project) and the time the last hold lets a launch through, never
       another space. Until UL-7 adds resumes, the probe goes to the first launch.
     - **Control** (UL-6). A control restart or auto-start refused by a hold defers auto-start until that time; later
       sweeps only read the hold, so a clear (operator or evidence) lets control start at the next sweep. Nobody is asked
       to look.
     - **Clear now** (UL-6). The space-level clear needs `run:control` in the space (the permission that launches runs
       there; operators and admins) and returns `held_elsewhere`; the account-level clear needs `account:write` and takes
       an optional kind (none: every kind, as the opus/sonnet holds hold the whole account). Control is told with dedup
       key `usage-limit-cleared:<usage_limits id>`, the key decision 11's clear message uses, so one hold is announced
       once.
  8. **Failover is opt-in.** With the space setting `usage_limit.failover = true` (default **false**), `Resolve` picks
     the next bound account for the same harness without an open limit, for launches and resumes. SpaceMan never falls
     back from a gateway binding to a direct account (Q1). (UL-6: the settings `failover` and `keep_alive_max` are the
     space limits `usage_limit_failover`, a switch, and `usage_limit_keep_alive_max_minutes`, 1–1,440, default 360, so
     they get installation defaults, per-space overrides, audit and the limits API with no new table. Failover avoids an
     account with any open hold whose reset hasn't passed, a probe-due one included; the default comes first, then
     binding order; with every account held the usual choice stands and is refused.)
  9. **Gateway waits.** The reset is an **estimate**: the earliest `until` among the quota board's unavailable
     accounts (quota), or the covering blocking budget's `period_end` (budget). The board is re-read every 15 min,
     cached for 60 s, never inside a transaction; HP's `quota.window.recovered` event may kick the job early (Q9). The
     re-check is scheduled by the hold's `usage_limits.check_at`, as is the probe of decision 7.
     - **Amended 2026-11-14 (UL-8).**
       - **The job.** `gateway_waits` runs on central's shared deadline timer. It reads every open gateway hold of every
         space (indexed, at most 200). A hold without an estimate yet is read at once; an estimated one at its
         `check_at`. One board read serves the quota hold of every space, and one budget read serves each project.
         Reads use the connection's service-principal token outside any transaction. The board is cached for 60 s;
         budget status keeps its own 30 s cache, shared with the launch check.
       - **The estimate.** Quota: the earliest future `until` among the board's unavailable accounts. Budget: the
         latest `period_end` among the covering blocking budgets. It is stored as the hold's `resets_at`, with
         `source` `quota_board` or `budget_status` and `check_at = now + 15 min`. Waits parked under the hold are
         re-timed to the estimate plus the 2-minute slack. A gateway wait put off as `account_held` is moved only
         earlier. An estimate the hold already has writes nothing (no version, `check_at` or change event); the job
         keeps the next re-read in memory.
       - **An estimated hold's `check_at` is the re-read, never a probe.** The hold refuses launches until its
         reset, and the refusal says "until about `<time>` (estimated from Harbor Pilot's quota board …)" or "until
         `<time>`, when the budget's period ends". The probe of decision 7 stays in charge while Harbor Pilot names no
         reset: the board lists no account at all (an empty, missing or renamed `account_health` is no evidence, never
         a recovery), every unavailable account has a null or past `until`, a blocking one-time budget has no end, a
         blocking budget's `period_end` has passed (Harbor Pilot hasn't rolled the period yet), or Harbor Pilot can't
         be read. Such a hold is read again after 15 minutes, or after 2 minutes when a read failed or a period end
         has passed. A
         node's evidence from another space sets `check_at = now` as before. On an estimated hold that means "read
         again now".
       - **Recovery.** The board lists every account of the installation, including ones the space's plan never
         routes to. For example, the demo's local model has no monitor and is always available. So "any account
         available" is no signal. With each board estimate the job remembers the accounts behind it (those whose
         `until` is the estimate), in memory, for the hold's id and version. A quota hold clears when no account is
         unavailable any more, or when one of those accounts is available again. An account behind the estimate that
         is still out with a moved `until` re-times the hold to the new earliest `until`; it never clears it. When the
         job doesn't know the accounts (after a restart, or the hold changed meanwhile), it only re-estimates. A newly
         exhausted account with an earlier `until` moves the estimate earlier. A budget hold clears when no covering
         budget blocks any more. The clear has `cleared_by` `quota_board` or `budget_status` and wakes the waits, as
         other clears do.
       - **Kick.** `events.Options.OnAccepted` is called after an event becomes a new item. When the subscription
         uses the built-in `harbor-pilot-quota` template and the subject is
         `evt.harborpilot.quota.window.recovered`, central drops the cached board and makes every quota hold due.
         A board read already in flight when the kick arrives is neither cached nor used: it is read again. The
         event is untrusted and only brings the read forward. Without such a subscription the 15-minute re-check
         alone applies.
       - **A gateway run parked after its hold cleared** resumes at once, not after the 1-hour backoff. The gateway hold
         opens with the limit, so a missing hold means Harbor Pilot recovered, or the hold was cleared. A run still
         kept alive when the hold clears is parked only at its 30-minute keep-alive (not changed here).
       - **No migration.** `usage_limits.source` already allowed both sources (0050). The protocol is unchanged.
  10. **Operator answers (2026-11-13, all proposed defaults accepted).**
      - **Q1 failover:** off by default, a per-space setting; no gateway → direct fallback.
      - **Q2 maximum wait:** 7 days for a worker's task, then released to the queue; control is never released.
      - **Q3 keep-alive versus park:** keep alive up to 6 h, park longer waits.
      - **Q4 node capacity:** a kept-alive run counts against the node limit, not the space limit.
      - **Q5 people:** one human action (type `message`, priority `normal`) to the affected space's operators, once per
        account window, only for waits over 12 h.
      - **Q6 priority:** control first, then the oldest task; a resume never pre-empts a launch already running.
      - **Q7 early stop:** a later, optional step (T13, a separate amendment): stop new launches on an account at
        ≥ 95 % of a window, from a SpaceMan-owned statusline. Not part of this decision.
      - **Q8 cross-space:** the hold applies to every space bound to the account.
      - **Q9 gateway estimate:** accepted (earliest reset, re-checked every 15 min); no per-project board view requested.
  11. **Telling control and people once.** Control gets one durable message per space and account window when a
      limit opens and one when it clears or resumes (dedup keys from the `usage_limits` id); worker `run-ended` notices
      for `usage_limit` ends are folded in. People get the single action of Q5.
      - **Amended 2026-11-13 (UL-5, control's decision):** the keep-alive messages are per **run and limit window**:
        one "at its usage limit" and one "usage limit cleared" per (run, `since`), written inside the report
        transaction that changes the run's limit window, never per report. A "cleared" message goes out only for a
        window control was told about. Control isn't told about its own limit, and a run that ends at its limit is
        reported by its run-ended notice. The per-account-window message with the parked runs and the folding of
        run-ended notices come with parking (UL-7).
      - **Amended 2026-11-14 (UL-7):** parked runs are announced **per wait**, written in the transaction of the change:
        one "parked" message (`limit-wait:<wait id>`) with the resume and release times, one "resumed" message
        (`limit-wait-resumed:<wait id>`), and one "given up" message (`limit-wait-released:<wait id>`). They replace
        the run-ended notice of a parked run. A re-park, and later resumes of the same chain (an unknown reset probed
        again), aren't announced again; a fresh-session resume always is. Control's own wait isn't announced to it. A
        per-account-window summary isn't sent.
      - **Amended 2026-11-14 (UL-9):** the people notice of Q5 is one human action (type `message`, priority `normal`,
        not blocking, requester `system` "Usage limits") per **hold row**: per space and account (or gateway reference)
        window, deduplicated on `usage-limit-human:<usage_limits id>`, and recorded in `usage_limits.notified_humans_at`.
        It is raised for an open hold whose known reset is further away than the space's
        `usage_limit_notify_after_hours` (default 12), by a job on the shared deadline timer (a limit report wakes it);
        not for an unknown reset, and not in an archived space. A hold whose reset later moves past the threshold is
        announced then. The action is created first and the hold marked after, so a crash in between raises it once.
        "The space's operators" are the people who see the space's human actions; no message to the operators' inbox is
        sent in addition. A space that has too many open human actions gets it on a later round.
  12. **Numbers.** Protocol minor 12 (`MinorUsageLimit`); central migration 0050 (`runs.limit_kind` without a CHECK,
      so a new kind never needs a runs-table rebuild, `limit_resets_at`, `limit_since`; tables `usage_limits`, with
      `check_at` and the kind CHECK, and `limit_waits`); agent
      migration 0008 (`runs.limit_kind`, `limit_resets_at`, `limit_since`, `limit_offset`; `limit_since` added in UL-2
      so a restarted agent re-reports the same `since`). Space setting
      `usage_limit {failover, keep_alive_max, max_wait, notify_humans_after}`.
      **Amended 2026-11-14 (UL-6, UL-7):** these are space limits, not a settings object: `usage_limit_failover`
      (switch, default off), `usage_limit_keep_alive_max_minutes` (1–1,440, default 360) and
      `usage_limit_max_wait_hours` (1–720, default 168: Q2's 7 days). `notify_humans_after` comes with UL-9.
      **Amended 2026-11-14 (UL-9):** `notify_humans_after` is the space limit `usage_limit_notify_after_hours` (0–720,
      default 12; 0: never). These four keys are the names the Terraform provider uses (T11).
- **Alternatives:**
  - **Parse the TUI's "You've hit your … limit · resets …" text.** Rejected: forbidden by SM-RUN-002, local-zone and
    dateless under 24 h, and server-overridable wording.
  - **Always park.** Simpler and frees memory, but discards in-memory state (background shells) and Claude Code's own
    timer, which already handles the common 5-hour case (Q3).
  - **A new `observed`/`waiting` run state.** Rejected: it would touch every literal live-state list, the sweeper and
    the single-control index; columns plus two tables avoid that.
  - **`StopFailure` hook or statusline `rate_limits`.** The hook carries no reset time and the statusline needs an
    unsafe settings key; kept for T13 as accelerators, not the source.
  - **Trust `Retry-After` for gateway runs.** HP doesn't send it in this case.
- **Consequences:**
  - A run's transcript can now park that run and hold its account. A forged record can block an account for at most
    8 days (the clamp); only typed fields are read, no free text is stored, the kind is allowlisted, progress by any
    other run on the account clears the hold, and an operator can clear it. THREAT_MODEL gains a row when the
    detector lands.
  - Claude Code's record format is undocumented; a rename silently stops detection and falls back to today's
    behaviour. The contract records the versions, ADR-0077's managed versions let a fixture test follow the pinned
    version, and a bounded metric counts unclassified 429 records.
  - The wrap-up path gives no reset time, so more than half the subscription waits seen run with an unknown reset:
    keep-alive covers them while the process lives, and a parked one is resumed by backoff.
  - A gateway reset is an estimate and may resume early (re-detected, re-parked, no new notice) or up to 15 min late.
  - A real subscription limit can't be forced in tests; until one is observed on a SpaceMan run, real evidence stays
    empty (K-16).
- **Amendment (holds always end):** an account hold with an unknown reset (the wrap-up path, or a status line that
  missed) had only a probe time, which a launch may claim, and nothing that closed the row: it stayed "limited" for
  good when the run that reported the limit was gone, hours after the real reset. Now:
  - **Bound.** The limit-wait job's sweep clears an open account hold whose reset is unknown once its window has passed
    since it was seen: 5 hours for the five-hour kind, 7 days for the weekly kinds, and the default keep-alive (6 h) for
    unknown and overage kinds, so a run still waiting out the limit is never freed before it is parked.
    `cleared_by` is `expired`. If the account is still limited, the next launch hits the limit again and opens a new
    hold with its own window, so the bound can cost one failed turn, never a stuck account. Gateway holds keep their
    own estimate and re-read (decision 9). A hold with a known reset is untouched (it ends with its reset, as before).
  - **Probe-due holds don't block failover.** A hold with no reset whose probe time passed refuses nothing
    (`holdState`), so failover agrees: the switch target, the pool-exhausted test and the switch-back readiness count only
    the holds that still refuse a launch. A switch first prefers an account with no open hold, and when every account
    is avoided, tries again counting only blocking holds, so an account whose probe is due is the last resort and the
    resumed run is its probe. A probe of a hold with no reset is never put off beyond the account's next known reset.
  - **No status-line evidence clear.** A status-line `rate_limits` snapshot does not end a hold. Its observed time is
    when the line was drawn on the node (every 60 s, even while a run is idle), not when the API data was read, and a
    hold with an unknown reset often exists because the limited run's own status line showed the window under 100 %: its
    next report would clear a real limit, and parked waits would resume, fail and clear in a loop until the real reset.
    The status line stays a source of resets and of the headroom gate (ADR-0090 decision 6) only.
  - **Operator.** Unchanged: a space operator clears their own space's hold and `account:write` clears every space's.

### ADR-0093 — A space role can be renamed in place; live references follow, history stays

- **Status:** Proposed, 2026-11-16. Central migrations 0061 (`space_role_renames`) and 0062 (the `failed` node state),
  agent migration 0010 (rename results), protocol minor 14 (`memory.rename`, `memory.renamed`, `memory.renamed.ack`). Requirements SM-PROMPT-009 and SM-MEM-007. New API ops `rename-space-role` and `list-space-role-renames`.
- **Context:** a space role's name is its identity: the primary key of `space_roles`. It is also copied as text into
  grants, pools, KB and dream configuration, schedules, human policies and permissions, open tasks, messages and
  requests, memory collections (including the directory names of the central and node Git repositories) and the history
  of every run. No foreign key ties these copies to the role. Deleting and recreating a role under a new name keeps the
  stale copies: grants, pools and routes silently stop matching, and the role's memory stays under the old name. The
  Terraform provider replaces the role on a name change, which does exactly that.
- **Decision:**
  1. A rename is one write transaction. It changes the role row and every **live** reference: configuration, plus open
     tasks, pending messages, open KB requests and pending notifications. It records a `space_role_renames` row. Records
     of what happened keep the name they were written with: runs and their manifests, usage, approvals, cross-space and
     KB requester history, human actions, inbox items, audit and outbox.
  2. The rename is refused while the role is busy: an unfinished run, an open limit wait or account switch, a queued
     launch, an unfinished dream run in the space, or a relocation. A live run carries the name in its token,
     environment, prompt and memory path, so renaming under it would split its routes and memory. The error lists what
     to stop.
  3. The target name must be unused by a role and by a memory collection. Existing memory is never merged.
  4. Memory moves on both sides without copying or rewriting history:
     - central renames its repository after commit, and finishes an interrupted move on the next access or at start;
     - the space's node renames its role directory on a durable, idempotent `memory.rename` command and reports
       `memory.renamed`;
     - until the node has reported, launches of the role and dream runs in the space are held;
     - central never creates a collection under a name that was renamed away and has not been reused;
     - a node below the new protocol minor makes the rename fail rather than risk unsynced memory.
  5. Old names resolve to the current name only where SpaceMan relaunches from a history row (control restart and
     autostart) and for the dream transcript filter. A name that is a live role is never redirected.
     Every resume restates the memory note (Claude Code does not keep the appended system text in a session; a Codex resume puts it before the first input), and a resume after a finished rename adds that the old folder is gone and names the new one.
  6. The rename is exposed as `POST /spaces/{space_id}/roles/{name}/rename` with the same permission as saving a role.
     It is also in the CLI (`spaceman role rename`) and the admin MCP (classified dangerous). The Terraform provider
     treats a name change as an in-place update that calls it, never as a replace.
- **Alternatives:**
  - *Allow renaming a live role and update the runs:* every live run's token, environment, system prompt, memory path
    and node timers would have to change under a running agent. Rejected.
  - *Key memory repositories by collection id instead of role name:* this removes the directory moves but needs a disk
    layout migration on central, every node and in backups. Rejected as larger and riskier than one atomic rename per
    side.
  - *`ON UPDATE CASCADE` foreign keys:* half the references are JSON arrays or conditional (open rows only), and SQLite
    would need table rebuilds. Rejected.
  - *Terraform `MoveState`:* only needed across resource types. A name change is an update, and renaming the address is
    covered by core `moved`.
- **Consequences:**
  - Renaming needs a quiet role.
  - With the node offline, the role cannot launch until the node reconnects.
  - Former names remain in history and in the rename table.
  - An MCP grant on the role is revoked and re-added by Terraform, because grants cannot be edited.
  - A leftover directory under the target name is moved aside to `.retained`, never deleted.
  - Deleting a role still leaves its memory collection, and that blocks reusing the name as a rename target: pick
    another name. Deleting or archiving a role's memory is a follow-up.
  - A node that never comes back keeps the renamed role held. There is no "abandon the node move" action yet; it is a
    follow-up.
  - A test classifies every role-name column as live or history, so a new column cannot be missed.
- **Not security-relevant:** no requirement, guarantee or default is relaxed. The operation uses the existing role
  write permission, and every rename is audited.
- **Implementation notes (T-H1, 2026-11-16):** `catalog.RenameSpaceRole` and `catalog.CurrentRoleName` live in
  `internal/catalog/rename.go`. Where the code differs from the plan, or adds to it:
  - A **live run** is one whose `observed` is `pending`, `starting`, `running`, `stopping` or `unknown`. The plan
    also counted `desired = 'running'`, but a run that ends on its own keeps that value
    (`ListActiveRunsBySpace`), so that test would block a rename forever after any crash.
  - **An extra blocker:** a rename whose node move is still pending and that involves either name. A second rename of
    the same names waits until the node has moved the first one, so the node never receives two moves of one
    directory out of order.
  - **`name_taken` also covers leftovers of a deleted role with the target name that would collide**: an MCP grant on
    the same server or a pool entry for the same account. Leftovers that don't collide are adopted, as they would be
    by creating a role with that name.
  - The **reasons** (`role_busy`, `name_taken`) travel as a `*catalog.RenameRefused` cause:
    - `role_busy` uses `apperr.CodePrecondition`;
    - `name_taken` uses `CodeAlreadyExists`;
    - an `If-Match` revision mismatch uses `CodePrecondition`, like every other `If-Match` in the service (HTTP 409
      today). T-M1 maps these codes to the HTTP statuses in §3.4.
  - The **launch hold** is `fleet.RenamePendingError` under `CodePrecondition` (`role_rename_pending`). It also holds
    launches of the **old** name: otherwise a new role with that name would start in the node directory that is still
    to move. The control supervisor treats a held restart or autostart as a quiet deferral. It logs and asks no one,
    and the next sweep for waiting work starts control once the node has reported.
  - **`CurrentRoleName` follows the chain in time order.** It takes the latest rename away from the name, then each
    later rename of the name it reached. So `a→b`, `b→c` and then a new role `b` still resolves `a` to `c`.
    `FormerRoleNames` walks through a reused name rather than stopping at it.
  - **`cross-space` is reserved.** Knowledge-base requests from other spaces carry it as their requester role.
    Renaming to it is refused, and the rewrite skips open requests that came from another space.
  - Migration 0061 adds **`node_message`** for the node's last deferral or error message, which T-H2 writes.
  - The **dream's excluded own role** also gets its former names, as its transcript roles do.
  - The **change feed** also records the rewritten messages and the memory collection.
  - The control supervisor gets the resolver through a hook, `Supervisor.RoleName`, which central wires to
    `Catalog.CurrentRoleName`. This follows the existing `ControlRole` hook.
- **Implementation notes (T-H2, 2026-11-16):** central's memory move and the central half of protocol minor 14
  (`internal/memory/rename.go`, `internal/proto/rolerename.go`, `internal/fleet/rolerename.go`). Where the code differs
  from the plan, or adds to it:
  - **The node move's state machine.** Central migration **0062** adds `failed` to `node_state`. The node's
    `memory.renamed` report moves an open rename: `ok` → `done` (sets `node_done_at`; final), `error` → `failed`,
    `deferred` → `pending`; each stores the node's message. A failed rename becomes done on a later `ok` (the node
    retries at its next start, T-H3). A report on a done rename changes nothing. Pending and failed renames are **open**:
    both hold launches of either name and dream launches in the space, block another rename of either name, refuse a
    clean relocation of the space, and make central refuse memory under both names. A `source_unavailable` relocation is
    not refused: its finalize transaction closes the space's open renames as `not_needed` ("node lost; relocated from
    central"), which ends the hold and the re-queue; central's copy already moved, so the memory carries over under the
    new name. `node_too_old` is not a state: it is
    refused at rename time, before anything is written, for a node whose stored `protocol_minor` is below 14 (also one
    that never connected).
  - **`memory.renamed.ack`** carries `error` for a rename that is unknown or not this node's, so the node stops sending
    it. A report central could not store (a database error) gets no ack, so the node sends it again.
  - **The command's generation.** `memory.rename` needs the space's lease like every non-stop command, but a rename can
    commit while the node is away, and a lease granted after a revocation has a newer generation. So the hub sends it at
    the space's **current** lease generation, and only on a connection that negotiated minor 14 and holds the lease;
    otherwise it stays undelivered. A command the node refuses (`rejected`) is noted on the rename (`node_message`) and
    queued again, with key `role-rename:<id>:<n>`, in the node's next connect transaction.
  - **The resurrection guard also covers a reused name while the move is open.** The plan accepted the old name again
    once `space_roles` had it. But while the node has not moved its folder, a sync under that name is still the renamed
    role's history and would start the new role's collection with it. So memory under a former name is refused while
    any rename away from it is open, and afterwards only while no role has the name. **The new name is refused too while
    the move is open**: until the node has moved its folders, a folder of the new name on the node is a leftover it will
    set aside, and its history must not reach the renamed collection. The hub records `memory.renamed` in the read loop,
    in order, so the node's sync under the new name right after its `ok` finds the rename done.
  - **Backups hold the moves** (`memory.Service.HoldMoves`, wired as `backup.Sources.HoldMemory`) from before the
    database snapshot until the memory is bundled, so each bundle sits under the name its snapshot gives the collection.
    The backup walks the disk, not the database, so without the hold a move between the listing and the bundling would
    fail the backup or carry the repository under the wrong name. A rename that commits meanwhile records no
    `central_moved_at`: the move runs when the backup releases the hold (or on the next access to the space's memory,
    which waits for the release). A backup with the rename but not the move restores consistently, because the
    start-up reconciler finishes the move on the restored disk. A memory sync (or any `ensureMoved` caller) in a space
    whose rename committed during a backup can stall until the backup has bundled and released the hold.
  - **`ensureMoved` is per space**, not per role: it finishes the space's unmoved renames in time order, so a chain
    `a→b→c` interrupted before both moves ends with `c`. It runs before `Apply`, `Report`, `Files`, `File`, `History`
    and `ExportBundles`; the start-up reconciler (`FinishAllRenames`) runs while central is built, before it serves
    nodes. An error leaves the space's memory untouched by the caller.
  - **`.retained` repositories are not in backups** (the bundler takes only `<space>/<role>.git`). They are leftovers
    without a collection, kept on central's disk for an operator to look at.
  - **The agent advertised minor 13 until T-H3**: a node that claimed 14 without moving its folder would hold a renamed
    role forever, while one at 13 makes central refuse the rename. T-H3 raised it to 14.
- **Implementation notes (T-H3, 2026-11-16):** the node's move (`internal/agent/rolerename.go`, node journal migration
  **0010** `role_renames`). Where the code differs from the plan, or adds to it:
  - **Journal states.** A rename is `pending`, then `moving` (journaled before the folder is renamed), then `done` (in the
    same journal transaction that moves the `memory_sync` row, drops one the new name had, and resets retries and the
    last error). A `moving` rename found at start is finished: the old folder is renamed if it is still there, otherwise
    the rename happened before the crash. Because of that marker a folder under the new name is set aside only while the
    rename has not started moving, so a crash after `os.Rename` never sets the moved folder aside. `dropped` is a rename
    central answered with an ack error (unknown, or not this node's) before it moved: it is never tried again.
  - **The busy check** covers an active run of **either** name in the space (central holds launches of both) and an active
    dream run in the space. It reads the node's journal, so a run central no longer counts as live still defers the move.
    A pending dream commit does not defer it: central's blockers cover it, and a commit whose run is gone would otherwise
    defer the move forever.
  - **Retries.** A deferred move is tried again when a run of the space ends (after that run's memory flush); every open
    rename (deferred, failed or interrupted) is tried again at agent start, after the runner reconcile. A failed move is
    not retried at a run's end. An unchanged outcome central already acknowledged is not reported again.
  - **Unsynced edits.** Before the move every instance checkout of the old name is checkpointed, so edits a run left in
    a checkout become history that syncs under the new name; a checkout that cannot be checkpointed keeps its changes in
    its files, which move with the folder. A checkpoint of the old name that was waiting for the collection's lock during
    the move finds no checkout and writes nothing.
  - **Sync after the ack.** The node sends no `memory.sync` for either name from the rename until
    central has acknowledged its `ok`, then syncs the new name at once. The sync bundles from the moved `acked`, so
    central applies the node's newer history as a fast-forward of the renamed collection.
  - **A repeat.** A `memory.rename` the journal already holds (a repeated delivery, or central's re-queued command with a
    new key) is acknowledged and answered from the journal: `ok` again for a done rename, another attempt for an open
    one. A rename ID reused for other names is refused. A first delivery without a valid lease at the command's
    generation is refused and journals nothing, so central's re-queue retries it.
- **Addendum: retry and close a stuck rename (T-H4, 2026-11-17, Proposed; operator chose to build both).** A rename stays
  open while its node state is `pending` or `failed`, which holds the role's launches and every dream launch in the space.
  A node that keeps answering `error`, or was downgraded below minor 14 after the rename was accepted (a rename is refused unless the node last spoke minor 14 or higher), never ends it. Two admin-only operations end the
  wait. Neither deletes anything.
  1. **API.** `POST /spaces/{space_id}/role-renames/{rename_id}/retry` and `.../close` (`retry-space-role-rename`,
     `close-space-role-rename`), body `{reason?}` (close: optional, up to 500 characters, stored as the node message).
     A rename has no revision, so there is no `If-Match`: the state check inside the write transaction is the guard, so a
     double click gets the second call a 409. Errors: rename not open (`done`, `not_needed`, `abandoned`) → 409
     `rename_not_open`; unknown id or other space → 404; not an admin → 403. The permission is a new
     `space_role_rename:admin`, which only the admin role holds (through `*`); the operator role, which may rename, may
     not retry or close. Also `spaceman role retry-rename|close-rename <rename-id>` (a `rename` leaf cannot also have
     subcommands; close needs `--yes`) and two admin MCP tools (classified dangerous). Not in Telegram. Both audit
     (`role_rename.retried`, `role_rename.closed`, with the actor,
     rename id, names, previous state, the reason) and record a change-feed update of the space.
  2. **Retry** is accepted in `pending` and `failed`. It queues a new `memory.rename` with the next key
     (`role-rename:<id>:<n>`, as the connect-time re-queue does) unless a command is still pending or sent (not yet acknowledged by the node; an
     accepted one is exactly the failed case: the node holds it and retries only at its start), in which case it only wakes delivery. A `failed` rename becomes `pending` with the old message kept until the node
     reports. It never ends the hold itself. For a node whose stored minor is below 14 the command is queued anyway and
     waits for a connection at 14 or more (the hub already leaves it undelivered); the response says
     `node_too_old: true` so the operator knows to upgrade the node or close. It is idempotent and safe: the node answers a
     repeated command from its journal.
  3. **Close** is accepted in `pending` and `failed`. It sets a new terminal state **`abandoned`**, with `node_done_at`
     as the close time and the reason as `node_message`. A new state, not `not_needed` with a reason, because
     `not_needed` means "no node holds memory", which is false here (an old-name folder is left on the node), and tools
     that read the table (the UI, the list API, the backup of an old name) should be able to tell the two apart. It costs
     migration **0063** (rebuild of `space_role_renames` to widen the CHECK, the same shape as 0062); no data change. The
     open-rename indexes already filter on `pending`/`failed`, so `abandoned` is closed everywhere without a code path
     change: holds lift at once, another rename of either name and a clean relocation are no longer refused. Central's
     memory stays under the new name (its move is independent of the node state and already happened or is finished by
     `ensureMoved`); the former name stays resolvable by history lookups. A close leaves the rename's undelivered
     commands queued (review of #230): a node that was offline (or downgraded below minor 14) has no journal row, so cancelling would leave
     its old-name folder unmarked and a later role of that name would inherit the renamed role's memory. The node journals the
     command when it connects at 14 or more, moves the folder, and its `ok` is answered `closed` (harmless, see 4); a
     rename that stays unmoved is reported and dropped. The node's old-name folder is **orphaned**: reported in the response and in `node_message`
     (`orphaned: <from> on node <id>`), never deleted and never synced again.
     **Ordering (review of #230, round 3).** Lifting the either-name blocker at close would let central accept `b→c`, or a
     new `a` then `a→x`, while the closed `a→b` is still undelivered, and the node could then run them in any order
     (`a→x` first hands the old role's memory to `x`; `b→c` first strands it under `b`). So a closed rename **keeps
     blocking renames of either name while its newest move command is `pending`, `sent` or `rejected`** (not yet journaled
     by the node; a rejected one is queued again at the node's next connect, like an open rename's). `renameBlockers` adds
     those (`ListUndeliveredClosedRoleRenames`, refusal `role_busy` naming "closed rename … not yet delivered"). Once the
     node has accepted it, the node orders the moves itself (see 4). Launch holds still lift at close.
     **Escape: `forget_node`.** A node that never returns must not block the names forever. Close takes
     `{"forget_node": true}` (CLI `close-rename --forget-node`; same op, same admin-only `space_role_rename:admin`, so the
     MCP tool and its classification are unchanged), accepted on an open rename (which it also closes) and on a closed one
     the node has not journaled yet (a second forget, or one of a rename the node holds, is 409 `rename_not_open`). It
     cancels the rename's `pending`, `sent` and `rejected` move commands (`CancelRoleRenameCommands`), which releases both
     names, and, while the space is still on that node, queues a **closed notice** in their place: a `memory.rename` with
     `closed: true` under its own key `role-rename-closed:<id>` (outside the move keys' range, so it never counts as a move
     command or blocks anything). Audited as `role_rename.forgotten` with the number of cancelled commands. The warning
     (API description, CLI help and note, guide): the node's old folder becomes an orphan, and whatever it holds that
     central never received stays only on the node.
  4. **The node side** (the closed notice and the ordering below were added in round 3; the rest needs no protocol change). The node learns of a plain close only through the existing
     `memory.renamed.ack`: central sends it with `error: "closed"` (a new reason value in the existing field) at the
     node's next report, and also at once to a connected node (an unsolicited ack for the close). The node's handler is
     widened: an ack with an error now drops an open (`pending`, not yet `moving`) journal rename whatever result it
     carried; today it requires a matching result and only before the move. A dropped rename lifts the node's own hold
     on syncs of both names, never retries, and is the node-side marker: **orphaned = a `dropped` journal rename whose
     old folder still exists**. A `moving` rename the node finishes anyway; its later `ok` is answered with a plain ack
     (the state is `abandoned`, nothing changes), and it syncs the new name, which matches central's moved copy: an unlucky
     close does no harm. An old-name folder is never synced under the old name (central refuses it while no role has the
     name). If a role with the old name is created later, the node's prepare sets the orphaned folder aside to
     `.retained`, as it does for a leftover under a target name; it is never merged into the new role. A node that never
     reconnects keeps its journal rename until it does; central stays closed regardless.
     **The closed notice** (forget): a `memory.rename` with `closed` is never a move. A rename the journal does not hold is
     journaled `dropped` with result `closed` (the orphan marker) and nothing to report; a `pending` one is dropped; a
     `moving` or `done` one is left. It needs no lease (nothing on disk changes), is acknowledged like any command, and is
     not reported. Central delivers a node's commands in creation order and only with the space's lease, and the node
     journals each `memory.rename` synchronously in its read loop, so the notice is journaled before any later rename of
     those names.
     **Every plain close queues the notice too** (round 4), while the space is on the rename's node, because the ack
     is not enough: a node that journaled a rename that fails the same way each time never reports again, so it would
     never learn of the close and would defer a later rename behind it forever (central releases the names once the move
     command is `accepted`). The notice is idempotent on the node (a rename the node holds is answered from its journal)
     and keeps its own key, so forget on the same rename queues no second one. A closed rename whose newest command was
     `rejected` stops blocking the names once the space has left its node (the relocation cancels only `pending` and
     `sent` commands, and nothing is delivered to the old node again).
     **Ordering on the node (defence in depth).** Moves run on their own goroutines, so before moving a `pending` rename
     the node defers it (`deferred`, naming the earlier one) while a rename of the same space journaled before it is still
     `pending` or `moving` and shares a name with it (either old or new name). Journal order is central's order: central
     queues a rename of either name only after the earlier one is done, or closed and journaled by the node, or forgotten.
     When a rename ends `done`, or is dropped (closed ack or notice), the space's deferred renames are tried again at once.
     **The orphan is never inherited by a rename either.** Before moving a `pending` rename whose old name is an unsettled
     orphan (a closed rename dropped it and no role of that name has run here since), the node sets the orphan aside to
     `.retained` and moves nothing: the reused name's role had no folder here, so `a→x` after a forgotten `a→b` gives `x`
     nothing of the old role.
  5. **With T-H3's retry at start and #220's ack wait.** After a close, a restarting node retries its journaled `pending`
     rename, reports, and receives the `closed` ack, which drops it. If it moves the folder first (fault fixed, rename
     still `pending` in its journal), its `ok` is harmless as in 4: the folder ends under the new name, where central's
     copy is. #220's ack
     wait covers only a done rename's `ok`, so it does not wait for a closed one. A retry that arrives after the close is a
     409 for the operator, and a late `memory.rename` command for a closed rename is still delivered (see 3), before any
     later rename of its names, which central refuses until the node has journaled it. After a forget, a returning node
     gets the closed notice instead, again before any later command of the space; a rename deferred behind a dropped one
     moves as soon as it is dropped.
  6. **Migration and protocol.** Migration **0063** only. The `closed` ack reason is a string in an existing field (an
     older node already ends a not-yet-moved rename on an ack error, but only when the result matches, so the widened
     handler ships with this change). Round 3 adds the optional `closed` field to the `memory.rename` payload inside minor
     14: minor 14 has not been released, so no node speaks it without this change, and no new minor is needed.
  7. **Alternatives.** *Close as `not_needed` + reason:* no migration, but conflates two meanings. *Close that deletes or
     moves the node folder:* needs a new command and risks lost edits; rejected, nothing is deleted. *Merging retry into
     close:* a retry that just works is the common case and is cheap; close is the give-up. *Retry in `error` only:*
     a downgraded node's `pending` rename is exactly where retry after the upgrade helps.
  8. **Implementation notes (T-H4):** the CLI commands are `role retry-rename` and `role close-rename` (close needs `--yes`)
     and the audit actions are `role_rename.retried`, `role_rename.closed` and (round 3) `role_rename.forgotten`. The only proto addition besides round 3's `MemoryRename.Closed` is the constant
     `MemoryRenameClosed` (the ack's `error` value). On the node, `abandoned` is a journal `dropped` rename with result
     `closed` (no agent migration); prepare of the old name sets the orphan aside and marks it `retained` (a rename finishing onto the old name marks it `retained`
     too: the moved role owns that folder), and
     `collections()` and `sync` skip an orphaned folder. A node that never connected a second time after the close is told
     at its next report. Retry is refused with `rename_not_open` when the space has moved off the rename's node.
  9. **Not security-relevant:** no guarantee is relaxed; the actions are admin-only and audited, and neither deletes data.
     A close can leave unsynced edits in the node's old-name folder out of central's memory: they are kept on the node,
     and listed as orphaned. A forget does the same for a node that has not received the rename; it releases names, never
     data. Residual: a clean relocation is not blocked by a closed rename the node has not received (it was not before
     either); the source node is connected for a clean relocation, so the command is normally delivered first.

### ADR-0094 — The node fast-forwards idle instance checkouts to the collection head

- **Status:** Accepted by control, 2026-11-17 ("live idle runs", with a kill switch). Node agent only: one node
  configuration key, `memory.fast_forward` (default `true`). No central migration, no agent journal migration, no
  protocol change (minor stays as it is) and no HTTP API change. If a later step needs numbers, it takes central migration
  0063+, agent migration 0011+ and protocol minor 15 (0061/0062, 0010 and 14 are ADR-0093's). Implements ADR-0092's
  "item 3" proposal, with one deliberate change to it (see *Which instances*). Refines SM-MEM-006 ("instances refresh
  at safe boundaries").
- **Context:** an instance's checkout (`<data>/memory/<space>/<role>/instances/<instance>`) moves onto the collection
  head (the node's shared `refs/heads/main`) only at its own checkpoint and when a run starts (`prepare`). A run that
  stays alive between turns keeps the head of its last idle checkpoint while other instances and the dreamer publish.
  Its next edit is then made on an old base, and when another instance changed the same place (two notes appended at
  the end of one file is the common case) the checkpoint merge conflicts and the instance's version is preserved under
  `conflicts/`, although the agent had nothing against the newer text: it never saw it. The preserved conflicts examined on
  one installation were of this kind.
- **Decision:**
  1. **Who does it.** The node only. It never changes the shared repository: it moves an instance checkout onto history
     the shared repository already has, so what the node offers central, its acknowledged head, its sync and central's
     acceptance rules are unchanged. Central does nothing new.
  2. **When.** Right after a checkpoint moved the shared head (any instance's checkpoint, a dream's checkpoint, a
     preserved conflict), for the other instances of that collection; and, as before, when a run starts (`prepare`),
     which now uses the same checks.
  3. **Which instances ("idle").** An instance is idle when all of these hold, read under the locks of 5:
     - it has a run on the node that has not ended, and **every** such run of the instance (of any role: a dreamer's
       checkout of another role counts) is `running` with the harness status `idle` or `done` (its turn ended).
       `pending`, `starting`, `stopping`, and the statuses `working`, `blocked`, `error` or none are not idle;
     - no idle checkpoint is pending for it (its own debounced checkpoint already ran since the turn ended; the timer
       of each run is keyed by that run's own role, so a dreamer run's counts too);
     - no operator has taken over the terminal of any of its runs;
     - no input the node delivered to one of its runs is still waiting for its turn: after a `run.input` was sent, the
       instance stays busy until that run reports a later turn, because its status can still say `idle` while the
       turn the input started begins.
     An instance with **no** live run is not touched here: its next run's `prepare` fast-forwards it with the same
     checks, so touching it earlier gains nothing. (ADR-0092 proposed the opposite, "only when the instance has no
     run"; that is what `prepare` already does, and it does not remove the conflicts above, which come from live runs
     between turns.)
  4. **Content and ancestry checks** (all required; each refusal is logged with a fixed reason and leaves the folder
     exactly as it was):
     - the checkout exists (`.git` is a directory), its git configuration is safe (the existing `UnsafeConfig`
       guard), and git works on the checkout folder itself and on no other repository (the checkout guard below);
     - no merge, rebase, cherry-pick, revert or bisect in progress, and no `index.lock`;
     - `git status --porcelain --untracked-files=all --ignored=matching` is empty: no modified, staged, deleted, untracked or
       ignored file (an ignored file is local-only data that a fast-forward could overwrite);
     - the shared head exists, differs from the instance's `HEAD`, and the instance's `HEAD` is an ancestor of it
       (`merge-base --is-ancestor`). An instance with commits the shared head lacks (diverged) is left to its next
       checkpoint, which merges or preserves as before;
     - then `git merge --ff-only --no-overwrite-ignore <shared head>`. Never `reset --hard`, never a merge commit,
       never a force. Git itself refuses the merge if a tracked file it would update changed after the status check,
       or if an untracked or (with `--no-overwrite-ignore`) ignored file appeared at a path the new history adds.
     - At run start, the checkout is left alone while the instance has another live run besides the one starting
       (`other_live_run`): that run may be writing in it.
  5. **Locks and the start of a run or a turn.**
     - Everything runs under the collection lock that checkpoints, `prepare` and (ADR-0093) renames take, so it never
       interleaves with them. A sync only reads the shared repository.
     - **A run that starts during a fast-forward:** the launch journals the run (`pending`) before `prepare`, and
       `prepare` takes the collection lock before the harness starts. Either the fast-forward finishes first and
       `prepare` finds nothing to do, or the run is journaled first and the instance is not idle, so it is skipped.
     - **A turn that starts during a fast-forward:** input the node delivers (`run.input`: messages, nudges) waits on a
       per-instance gate that the fast-forward holds from its final idle check to the end of the merge, and a
       fast-forward skips an instance whose input is being delivered or whose delivered input has not had its turn
       reported (3). A takeover that starts is registered first and then waits for the gate, so an operator never types
       during a merge. Not fenced: a turn the harness starts on its own (a background task finishing). For those, the idle check is repeated immediately before the merge, git
       refuses to overwrite a file that changed since the status check, and the remaining window is git's own, between
       its per-file check and its write, only for files the fast-forward changes.
       The input gate covers only input the node delivers. For the other turns (a queued message the harness starts,
       a turn it starts on its own), what mostly covers them is the checkpoint-debounce condition of (3) together with
       the harness status: a turn that has started is reported `working`, which is not idle, and an instance whose turn
       just ended stays out of the merge until its own checkpoint has run. The repeated idle check and git's refusals
       cover what is left.
  6. **No change to what an agent sees mid-turn.** Only between turns. A Claude Code agent whose context holds an
     older version of a file is refused by its own Edit and Write tools until it reads the file again.
  7. **Kill switch.** The node setting `memory.fast_forward` (`SPACEMAN_AGENT_MEMORY_FAST_FORWARD`, default `true`).
     Off, the node fast-forwards no idle checkout and run start refreshes exactly as before this decision (a clean
     checkout whose `HEAD` is an ancestor of the shared head is fast-forwarded, ignored files are not checked).
  8. **Logs.** Every fast-forward that moves a checkout is logged at info ("memory checkout fast-forwarded": space,
     role, instance, old and new head, number of files changed, and whether at run start or between turns), so each
     can be audited. Every refusal is logged with its fixed reason: at debug when the instance is busy or already up
     to date, at info when the checkout itself is in the way (local content, an unfinished operation, a configuration,
     divergence, a failed merge), since that keeps the instance from following the head until someone looks. The
     reasons: `unsafe_config`, `merge_in_progress`,
     `rebase_in_progress`, `cherry_pick_in_progress`, `revert_in_progress`, `bisect_in_progress`, `index_locked`,
     `status_failed`, `staged_changes`, `modified_files`, `untracked_files`, `ignored_files`, `no_head`,
     `no_shared_head`, `up_to_date`, `diverged`, `merge_failed`, `no_live_run`, `run_not_running`, `turn_not_ended`,
     `checkpoint_pending`, `taken_over`, `input_in_delivery`, `input_pending`, `other_live_run`, `journal_failed`. No file name or content is logged.
- **Alternatives:**
  - ADR-0092's "no live run only": safe, but adds nothing over `prepare` (3).
  - `reset --hard` to the head when the content looks equal: rejected, it discards whatever was written since the
    check.
  - A union merge driver for notes appended at the end of a file: it would hide real conflicts and needs a configured
    driver, which the git guard forbids.
  - Fast-forward at every idle report: the instance's own idle checkpoint already does it; the head moving is what
    makes another instance stale.
- **Consequences:**
  - A role's live instances see other instances' and the dreamer's notes at their next turn instead of at their next
    run; same-place edits made between turns stop conflicting.
  - Edits made during a turn while another instance publishes still merge or conflict as before.
  - Residual risks (5), each needing a write the node did not start, in a file the fast-forward changes:
    - a write the harness makes on its own between git's per-file check and its write of that file is replaced by the
      head's version;
    - git replaces an updated file by a new one, so a background process that kept such a file open across turns
      keeps writing into the old, unlinked file after the fast-forward, and those writes are lost. The status check
      cannot see it when the idle checkpoint had already committed the earlier writes.
  - One lasting ignored or untracked file in a checkout keeps that instance from fast-forwarding, at run start too
    (logged at info).
  - **Checkout guard.** The checkout, `.git` included, is writable by the agent, and the node runs git in it
    (checkpoint `add -A` and `commit`, preserve `reset --hard`, this fast-forward). Those commands must read and write
    only that checkout's own `.git` and run no code the agent chose. `memory.Git` checks before every command that
    works in an existing repository (`Git.RunInput`; the fast-forward calls the same checks and refuses with
    `unsafe_config`):
    - configuration: `UnsafeConfig` (programs, transports, includes, `core.worktree`); `core.bare` and a git dir,
      common dir or work tree that is not the checkout's own (a symlinked `.git`, a `gitdir:` file, `.git/commondir`)
      are refused by `CheckoutIdentity`;
    - inside `.git` (`ownGitDir`, a walk that does not list the loose-object fan-out folders): any symlink (git follows
      it and its lockfiles, so a symlinked `refs`, `objects`, `index` or `packed-refs` moves another repository); a
      FIFO or device; a regular file with more than one hard link outside the object store (git rewrites
      `COMMIT_EDITMSG`, `FETCH_HEAD` and `MERGE_MSG` in place and appends to reflogs, so a hard link to another
      checkout's ref, which an agent running as the same user as the daemon can make, would be overwritten);
      `objects/info/alternates` (a push would copy borrowed objects into the shared history) and `info/grafts`
      (replace refs are off: `GIT_NO_REPLACE_OBJECTS`);
    - gitlinks (`Gitlinks`): an index entry for a submodule or embedded repository is refused before any command that
      reads the work tree. Git runs a child git in such a folder, with that repository's own configuration, so its
      filter drivers would run as the daemon, and in whatever git dir its `.git` names. `add` does so whatever
      `diff.ignoreSubmodules` says; `submodule.recurse`, `diff.ignoreSubmodules`, `fetch`/`push.recurseSubmodules`
      are also forced off on the command line. Commands that never read the work tree (the KB acceptance's, in
      project repositories that may have submodules) are not checked for gitlinks;
    - `GIT_CEILING_DIRECTORIES` is the checkout's parent, so a checkout without `.git` is not a repository rather than
      part of one found above it.
  - **Residual risk (time of check to time of use).** The checks run before git starts; the agent can write the
    checkout while git runs, so a link planted in that window is followed. A live agent process can race the node's
    git command; hitting the window needs no more than a loop that replaces `.git/refs` with a symlink. Not built,
    proposed as structural fixes: (1) run the checkpoint and the fast-forward only when no process of the instance
    is alive (at run end and at `prepare`), which this ADR's live fast-forward and the idle checkpoint give up; or
    (2) let the node work in a daemon-owned copy (its own git dir, `GIT_DIR` and `GIT_WORK_TREE` set explicitly,
    with the agent's work tree read into it by `git add` and written back by plain file copies that refuse links),
    so no agent-writable file decides where git writes. Option 2 keeps the live behaviour and is the one recommended.
  - The per-instance input gates live in memory for the life of the agent process: one small lock per instance seen.
  - A stale-context overwrite by a shell command (not Claude Code's file tools) after a fast-forward now replaces the
    head's text in a plain fast-forward publish, where before it could have become a preserved conflict. History keeps
    both versions.
- **Evidence:** `internal/agent` (`memff.go`): `TestFastForwardIdleCheckout` (only the idle instance moves; the shared
  history is untouched), `TestFastForwardRefusals` (one case per refusal: unsafe configuration, each unfinished git
  operation, `index.lock`, staged, modified, deleted, untracked, ignored, diverged, no live run, starting, stopping, a
  second run pending, working, blocked, no status, the instance's dreamer run in a turn, checkpoint pending, taken over,
  input in delivery, input sent whose turn is not reported, `core.worktree`, `core.bare`, a dreamer run's pending
  checkpoint; each leaves the checkout as it was), `TestFastForwardUpToDateAndDisabled` (the kill switch, and
  run start as before with it off), `TestRefreshAtStartChecks`, `TestDreamThenIdenticalEditDoesNotConflict` (the
  original symptom: no preserved conflict; the same test with the switch off, the earlier behaviour, conflicts, and its
  base variant fails on the base branch), `TestIdleAppendAfterOtherAppendMerges`, `TestInputWaitsForFastForward`
  (`run.input` through the command handler waits for the merge), `TestRunStartDuringFastForward` (both orders),
  `TestTurnStartBetweenChecks` (a turn or a file between the first checks and the merge), `TestBusyInstanceNotTouched`
  (no git command, not even a fetch, in a busy checkout), `TestInputPendingUntilTurnReported`,
  `TestIgnoredFileAfterChecksNotOverwritten`, `TestRefreshAtStartWithAnotherLiveRun`, `TestTakeoverWaitsForFastForward`, `TestStartTakeoverWaitsForGate`,
  `TestStatusReason`, `TestFastForwardRefusesRedirectedGitDir`; `internal/memory`: `TestRunRefusesRedirectedGitDir`
  (each redirection outside and inside `.git`, the other repository's files unchanged), `TestRunRefusesGitlinks` (the
  embedded repository's filter does not run), `TestRunStopsAtTheCheckout`. Each
  guard was mutated (removed) and its test failed. Simulated only: no real Claude Code run was observed with it.

### ADR-0095 — Role descriptions: prompt metadata edited in place, a per-space description, and a role list for control

- **Status:** Proposed, 2026-11-17 (an operator feature request, items 1–3, from rolling out more worker roles of different
  sizes). Central migration 0065 (`space_roles.description`). No node protocol change. New API op `update-prompt`, new
  agent tool `spaceman_roles_list`. Extends ADR-0051 (starter roles) and ADR-0063 (admin MCP).
- **Context:** surveyed on next/v0.1.11 and the Terraform provider's main branch.
  1. **Descriptions.**
     - A role template's name and description can already be changed in place: `PUT /role-templates/{id}`,
       `spaceman template update --description`, and the provider's `spaceman_role_template.description`. The change
       bumps the template's `revision`, which only run manifests record. It creates no prompt version.
     - A prompt's name and description cannot be changed at all. The store has an `UpdatePrompt` query (name and
       description, guarded by `prompts.version`), but no API operation or CLI command calls it. So the provider marks
       both attributes "fixed after creation" and refuses a change. The only way to change a prompt's description is to
       create a new prompt and re-point every template at it. Skills have the same gap.
  2. **Control can't see what a role is for.** The control tools (`spaceman_queue_next`, `spaceman_worker_launch`,
     `spaceman_runs_list`) say nothing about the space's roles. `spaceman_worker_launch` describes `role` as "e.g.
     implementor-backend or reviewer". Only the opt-in admin MCP (ADR-0063) can list space roles and templates. Even
     there a space role has no description, only a template ID, so control has to join the two lists itself. As a
     result, every space repeats its routing guidance ("Opus for hard work, medium/light for smaller work, the reviewer
     checks them") in its control instructions.
  3. **Starter templates are global.** ADR-0051 seeds them once per installation as ordinary catalog entries, so
     editing `starter-implementor` changes it for every space, demo spaces included. A space role can already override
     a template per space: profile, prompt and pin, model, settings, skills and appended instructions. It can't
     override the description. The operator guide doesn't say the templates are shared.
- **Decision:**
  1. **Prompt metadata in place.**
     - A new operation `update-prompt`, `PATCH /prompts/{prompt_id}`, takes an ID or slug and a body
       `{name?, description?}`. If-Match is required and is the prompt's `version`. The response is the prompt.
     - Rule: `Global(authz.PromptWrite)`, the same rule as `create-prompt`. Admin MCP class: `Write` (rDraft). Audit
       action: `prompt.updated`, with the names of the fields that changed, never their text.
     - Validation matches `create-prompt`: a non-empty name of at most 120 characters, a description of at most 2000
       characters. A field left out keeps its value.
     - Slug and kind stay fixed. The slug is the prompt's identity in Terraform and in configuration. Changing the kind
       would change which roles may use the prompt.
     - It never touches `prompt_versions`, so no new version is created, and runs that follow the latest version see
       no change.
     - CLI: `spaceman prompt update <prompt> [--name] [--description]`, built with the `merge` helper like
       `template update`.
     - Web: the prompt page gets an **Edit details** dialog for the name and description.
  2. **Role templates: no API change.** The way they work today already meets the request. The guide says it outright:
     changing a template's name or description creates no prompt version, and a run picks it up at its next launch.
  3. **A space role's own description.**
     - Migration 0065: `ALTER TABLE space_roles ADD COLUMN description TEXT NOT NULL DEFAULT ''`. Existing rows stay
       empty, so they fall back to their template's description.
     - `catalog.SpaceRole` gets `description` (at most 2000 characters), with the same rule as the other override
       fields: empty means "use the template's".
     - The field is carried by `save-space-role`, `list-space-roles`, `get-space-role` and the role preview (as an
       effective value with its origin).
     - CLI `role set --description`. Web: a field on the space role form, with the template's description shown as
       the placeholder.
     - The description is not part of the launched agent's prompt and doesn't change run manifests. It is routing
       guidance for whoever chooses a role.
     - Role rename (ADR-0093) keeps it: the description is a column on the `space_roles` row, which a rename updates in
       place.
  4. **`spaceman_roles_list` for control.**
     - A read-only agent tool, given to control runs only, like `spaceman_queue_next`.
     - It returns the run's own space's roles, sorted by name. For each role: `name`, `kind` (from the template),
       `description` (the space role's own if set, else the template's), `description_origin` (`space_role` or
       `template`), `template` (slug), and the effective `harness` and `model` (the space role's override, else the
       profile's).
     - It shows no prompt text, settings, skills or account references. The descriptions are configuration operators
       wrote, and they grant nothing (SM-SEC-001).
     - `spaceman_worker_launch`'s `role` argument and `spaceman_queue_next`'s description point to the tool ("choose
       the role with spaceman_roles_list"). Existing control prompts don't need to change.
     - The starter control prompt (`builtin/starter/control.md`) mentions the tool. As ADR-0051 says, already-seeded
       prompts are not rewritten.
  5. **Starter templates stay global, documented.**
     - The guide's "Starter roles" section says the starter templates, prompts and profiles are shared by every space
       of the installation.
     - To change a role in one space, override it on the space role: profile, model, prompt, instructions, skills and
       now description.
     - To change it for a group of spaces, copy the template (`spaceman template create` from `template get`), or fork
       the prompt and point those spaces' roles at the copy.
     - There is no per-space template layer and no automatic fork.
  6. **Terraform provider (terraform-provider-spaceman).**
     - `spaceman_prompt`:
       - `name` and `description` lose `fixedAfterCreate` and become ordinary in-place attributes.
       - `Update` calls `update-prompt` when only they changed. It saves a draft and publishes only when `body`,
         `extends` or `notes` changed. A metadata-only change no longer publishes a version.
       - `slug` and `kind` stay fixed.
       - The client gets `UpdatePrompt(ctx, id, version, in)`.
     - `spaceman_space_role`: a new optional attribute, `description` (Optional+Computed, default `""`, updated in
       place).
     - `spaceman_role_template`: no schema change. Its `description` documentation says a change creates no prompt
       version.
     - Against a central without `update-prompt` (a 404 or 405 on the PATCH), the provider reports "requires SpaceMan
       0.1.11 or later" instead of a raw error.
- **Alternatives:**
  - *Store the description on the prompt version:* a description would then need a new version, which is what the
    request asks to avoid. Rejected.
  - *Put the role list in control's built-in orientation (system prompt):* it would be stale as soon as an operator
    changed a role, and it would grow every control prompt. A tool is current on every call. Rejected.
  - *Add the role descriptions to `spaceman_queue_next`'s result:* this mixes queue state with configuration and
    repeats the list on every poll. A pointer to one tool is enough. Rejected.
  - *Per-space role templates (`space_id` on `role_templates`) or a "fork template into space" operation:* this adds a
    second layer of templates that every resolver, UI page and the provider would need to understand. Space-role
    overrides already cover everything except the description, which this ADR adds. Rejected for now; it can be
    revisited if overrides are not enough in practice.
  - *Per-space memory conventions override:* not part of the request. Left as a follow-up.
- **Consequences:**
  - Operators can fix a prompt's or template's description from Terraform without creating versions or new prompts.
    An existing prompt resource that tried to change its description gets an in-place update instead of an error.
  - Routing guidance lives in the role descriptions, which control reads with one call. Control instructions only need
    to say "pick the role whose description fits".
  - The descriptions are visible to the control agent, so they must not contain secrets. They are already visible to
    every operator who can read the catalog.
  - Skills: follow-up F1 (RD-F1) is implemented as `update-skill` (`PATCH /skills/{skill_id}`, see the table below). Skills
    are installation-wide, so a rename shows in every space that uses the skill. The provider's `spaceman_skill` metadata
    (name and description in place) remains a follow-up.
- **Requirements:** the implementation adds SM-PROMPT-010 (prompt name and description edited in place without a new
  version), SM-PROMPT-011 (a space role's own description) and SM-CTRL-007 (control lists the space's roles with their
  effective descriptions) to GOAL.md and TRACEABILITY.md, as `todo` until their tests land.
- **Implementation split** (tiers suggested for control, each a separate draft PR into next/v0.1.11 unless noted):

  | # | Task | Depends on | Tier |
  |---|---|---|---|
  | T1 | `update-prompt`: `catalog.UpdatePromptMeta` (existing `UpdatePrompt` query, audit `prompt.updated`), the API op and rule, the admin MCP class, the Telegram entry (`TelegramExcluded`, like `create-prompt`), `make api`, `prompt update` CLI and `make cli-docs`, tests in `internal/catalog` (no version is created, If-Match, validation) and over HTTP in `internal/app`. | — | Sonnet |
  | T2 | Migration 0065 and `space_roles.description`: sqlc queries, `catalog.SpaceRole`, save, list and get, preview origin, CLI `role set --description`, `make api`, an upgrade test (`embeddedUpTo(t, "0063")`), tests. Coordinate the number with memory fast-forward (0063). | — | Sonnet |
  | T3 | `spaceman_roles_list` in `internal/control/tools.go` (control only, read-only), effective description, harness and model, the pointer in `spaceman_worker_launch` and `spaceman_queue_next`, tests: effective values and origins, another space's roles never visible, only for control. | T2 | Sonnet |
  | T4 | Web: an **Edit details** dialog on the prompt page and a description on the space role form, `make web-check`, screenshots if they change. | T1, T2 | Sonnet |
  | T5 | Docs: the guide's "Starter roles" section says the templates are global and explains per-space overrides, plus template description edits, `spaceman_roles_list` in the control docs, the starter `control.md` line, and GOAL, TRACEABILITY and PLAN entries. `make site-check`. | T1–T3 | Haiku |
  | P1 | Provider: in-place `spaceman_prompt` `name` and `description` through `UpdatePrompt`, publishing only on content changes, `spaceman_space_role.description`, a clear error from an older central, unit and acceptance tests, regenerated docs. A PR into the provider's main. | T1, T2 merged | Sonnet |
  | F1 | Follow-up: `update-skill` (the same pattern for skills), implemented (RD-F1; skills are installation-wide, so a rename shows in every space). The provider's `spaceman_skill` metadata remains a follow-up. | — | Haiku |

- **Not security-relevant:** no requirement, guarantee or default is relaxed. `update-prompt` uses the existing prompt
  write permission and is audited. `spaceman_roles_list` is read-only, limited to the run's own space and returns no
  prompt text, settings or credentials.

### ADR-0096 — The node reclaims unjournaled recordings only when central confirms it holds them

- **Status:** Proposed, 2026-11-17, revised the same day after its Opus review (holes in central's copy, a
  streaming local proof, the documentation T3 owes, a global limit on central's scans; design only; the
  implementation is tasks T1–T3 at the end). Follows up the review of
  PR #190 (recording directories removed with their pruned run, and the segment-less orphan sweep). Needs **protocol
  minor 15**: 14 is ADR-0093's (role rename). ADR-0094 mentioned 15 only in case it needed a number, and it did not
  take one. If 15 is taken when T1 lands, this ADR takes the next free minor; every "minor 15" below means that minor,
  and code names it only as `proto.MinorRecordingStatus`.
  No central migration, no agent journal migration, no HTTP API change, no configuration key. Refines SM-REC-002/003
  (node-side recording retention); SM-NODE-003 (versioned protocol).
- **Context:** since PR #190 the node removes a run's recording directory in the same pass that prunes the run from its
  journal, and only once central has acknowledged every record (`recordingPending`). Directories that earlier releases
  left behind when they pruned a run are swept only when they hold **no segments** (`sweepOrphanRecordings`). A
  directory with segments and no journal row is always kept. The node cannot tell a run an earlier release pruned
  after central stored everything from a run whose journal row was lost: a reset or restored journal makes every run
  look orphaned, and the node's in-memory acknowledgements (`acked`) do not survive a restart in the releases that left these directories (ADR-0097 persists them in `recording-acked`, but legacy directories have no such file, and a value saved from a central before #242 can be overstated; this ADR does not rely on it). Those recordings stay on
  disk indefinitely, up to the recording quota per run (512 MiB by default).

  Facts this design relies on (checked on `next/v0.1.11` at f57e828d; re-checked against #242 at 7e5c39b3):
  - Central stores a recording's records in strictly increasing sequence order. `recording.Writer.Append` drops any
    record whose sequence is at or below the highest one it accepted. Once central's stored sequence is at or above
    every record the node can decode locally, re-shipping the local copy can add nothing central would accept. The
    journaled path already relies on this: it removes a directory when `recording.Read(dir, acked)` returns no records.
  - A high stored sequence does **not** prove central holds every record below it. Central's copy can have holes: on
    f57e828d a failed flush made `failLocked` drop the buffered records and advance the sequence, and `recording.ack`
    carried that overstated `Seq()`, so the node stopped re-shipping records central never stored; a central restore
    can lose some segments but not others; a torn or corrupt frame in a middle segment hides the rest of that segment.
    Records arriving later at or below the stored maximum are dropped by `Append`, so such a hole is never filled.
    PR #242 (`Writer.Stored()`: central acks only what it synced to disk, and a failed writer is closed and reopened
    from what is stored, so the node re-ships the lost records; on a connection whose chunk failed, nothing is stored past the hole until the node re-ships) removes the main cause; the other two remain. Holes in
    the **numbering** are also legitimate on both sides: a writer that fails advances its sequence for its `trunc`
    record, and a recorder restarted after a local disk loss `SkipTo`s above central's ack (since ADR-0097's addendum, before it numbers anything). A hole the node's copy
    shares holds no record anywhere.
  - `recording.ScanSegments(names, open, after, fn)` decodes segments one record at a time and stops at the first
    error `fn` returns, so a reader holds one record, not the recording (`Read` and `ReadSegments` wrap it and collect
    every record). It returns an error when a segment cannot be opened or its zstd stream cannot be started. A torn or
    corrupt frame sets `Truncated` and skips the rest of that segment; later segments are still read. What it decodes
    is exactly what the node's catch-up could still ship.
  - Central has no database column for a recording's sequence or its holes. Both live in the stored segments: the
    open writer's buffer flushed to its segment, then every segment, spool and artifact store merged by segment name
    (as `Recordings.Segments` and `stored` do; `Recordings.Scan` streams over them).
  - `runs.recording_deleted_at` is set when central's copy was deleted, by retention or by an operator
    (`recording:delete`). Run rows are deleted only by `PurgeSpace`. A run row keeps the `node_id` it ran on, also after
    a relocation.
  - Central logs a message type it does not know (`handle` returns an `invalid` error, the read loop logs it) and
    sends nothing back, and it does no per-minor gating of node → central types today. A node therefore must not send
    a new message type to a central that did not negotiate the minor that introduced it: it would wait for an answer
    that never comes.

- **Decision:**
  1. **Protocol (minor 15).** One node → central query and one central → node answer, in `internal/proto`:

     ```go
     TypeRecordingStatusQuery = "recording.status.query" // node → central, minor ≥ 15
     TypeRecordingStatus      = "recording.status"       // central → node, minor ≥ 15

     // RecordingStatusQuery asks central what it holds of some of the node's recordings.
     type RecordingStatusQuery struct {
         QueryID string   `json:"query_id"` // chosen by the node; echoed in the answer
         RunIDs  []string `json:"run_ids"`  // at most RecordingStatusMaxRuns
     }

     // RecordingStatus answers a RecordingStatusQuery.
     type RecordingStatus struct {
         QueryID string               `json:"query_id"`
         Runs    []RecordingRunStatus `json:"runs"`
     }

     type RecordingRunStatus struct {
         RunID   string     `json:"run_id"`
         Status  string     `json:"status"`            // RecordingComplete, RecordingIncomplete, RecordingDeleted, RecordingUnknown
         Seq     uint64     `json:"seq,omitempty"`     // central's highest stored sequence; set with RecordingComplete
         Missing []SeqRange `json:"missing,omitempty"` // with RecordingComplete: the sequences in 1..Seq central does not hold
     }

     // SeqRange is an inclusive range of record sequences, From ≤ To.
     type SeqRange struct {
         From uint64 `json:"from"`
         To   uint64 `json:"to"`
     }

     // MinorRecordingStatus is the first minor version that carries recording.status.query and recording.status
     // (ADR-0096).
     const MinorRecordingStatus = 15

     const (
         RecordingComplete   = "complete"   // the run ended; central holds every sequence in 1..Seq except Missing
         RecordingIncomplete = "incomplete" // the run has not ended in central's records
         RecordingDeleted    = "deleted"    // the run ended and central deleted its copy (retention or an operator)
         RecordingUnknown    = "unknown"    // anything else: central cannot or will not vouch for the recording
         RecordingStatusMaxRuns   = 100
         RecordingStatusMaxRanges = 32 // more holes than this is answered RecordingUnknown
     )
     ```

     `MaxMinor` becomes `MinorRecordingStatus`, and the minor comment names this ADR. Code on both sides names the
     gate `proto.MinorRecordingStatus`, never the literal. The node sends the query only on a connection whose
     negotiated minor (the welcome's `Minor`) is at least `MinorRecordingStatus`. T1 adds an explicit check on
     central: a query from a session below `MinorRecordingStatus` is logged and not answered (no per-minor gating of
     node → central types exists today). An answer whose `QueryID` the node is not waiting for is ignored.

  2. **What central answers** (`internal/fleet`, per run ID, in this order; the first match wins). Central considers
     the first `RecordingStatusMaxRuns` entries of `RunIDs`; a repeated ID among them is answered once, at its first
     occurrence, and the repeats are ignored (they still count toward the 100):
     - `unknown` when the ID is malformed (`ids.Valid(ids.Run, …)`), has no run row, or its row's `node_id` is not the
       asking node. Central answers the same for "not yours" as for "no such run", so a node learns nothing about
       other nodes' runs. Also `unknown` when central keeps no recordings (`RecordingsDir == ""`: the node's copy is
       the only one), when listing or opening the stored segments fails, while the run has a failed writer whose unsynced tail is not cut yet (`r.unsynced`; Status first tries `DropUnsynced`, as `writer()` does, and answers `unknown` if that fails), when the scan below finds more than `RecordingStatusMaxRanges` holes or a sequence out of
       order, and when the query's budgets (decision 4) ran out before the run's scan finished.
     - `incomplete` when the run's observed state is not ended (`exited`, `failed`, `lost`). No storage is read.
     - `deleted` when the run ended and `recording_deleted_at` is set. No storage is read.
     - `complete` with `Seq` and `Missing` otherwise, from a new `Recordings.Status(ctx, runID)`:
       - It never uses the writer's `Seq()` (see Context). Under the same archive wait `Delete` uses, it flushes an
         open writer (central's `apply` flushes after every chunk, so an open writer has nothing buffered; a writer that failed has already been closed and dropped, and its synced prefix is what is on disk) and notes the writer's `Stored()` (PR #242). Under `r.mu` (and the archive wait), Status notes the open writer's `Stored()`, if there is one, and the highest local segment number. The scan skips local segments numbered above it (a writer opened later always starts a new one) and stops at the first record above the noted `Stored()`.
       - It then streams over **every** stored segment, spool and store merged, with `recording.ScanSegments` and a
         callback that keeps only the next expected sequence (starting at 1) and the holes so far: a record above the
         expected sequence adds the hole `[expected, record−1]`; a record at or below the previous one is `unknown`
         (central never stores that, so the copy is not what this ADR assumes). With an open writer, the scan stops at
         the first record above `Stored()`: only durably stored records count. A 33rd hole stops the scan with a sentinel error and answers `unknown`. `Stored()` is used only as an upper bound that excludes unsynced records; it is never taken as proof that the copy below it has no holes (after a reopen it is just the last decoded sequence).
       - `Seq` is the last sequence the scan accepted, and `Missing` the holes in `1..Seq`, ascending and disjoint.
         A torn or corrupt frame in central's copy can only hide records: they show as a hole, or as a lower `Seq`,
         both of which keep more on the node.
       - `Seq` may be 0 (central stored nothing; `Missing` is empty). The node then deletes only a directory with no
         decodable record.

     **Holes are reported, not refused.** The alternative, answering `complete` only when the copy has no holes (and
     `unknown` otherwise), is simpler but never reclaims a recording whose numbering has a legitimate hole that the
     node's copy shares (a failed writer's `trunc` sequence, a `SkipTo` after a node disk loss; see Context). Those
     holes hold no record anywhere, and the legacy directories this ADR targets come from exactly the releases that
     produced them. With ranges the node decides record by record: it deletes only when none of its records falls in a
     hole or above `Seq` (decision 3), which is the same proof in both cases and strictly no weaker. The cost is up to
     32 ranges per run in the answer (decision 4) and one comparison per local record. The cap bounds the answer; a
     copy with more holes than that is damaged enough that central should not vouch for it.

     Central decides from its own store only, never from anything the node says about the run, and it changes nothing:
     the query is read-only on central.

  3. **What the node deletes.** The orphan sweep (`sweepOrphanRecordings`) keeps its segment-less pass unchanged and
     adds a confirmed pass for directories **with** segments. A candidate is a directory that passes every existing
     check: a well-formed run ID; a real directory, not a symlink; no journal row; no live recorder, unshipped mark or
     kept-back records; nothing in it modified for `orphanRecordingAge` (24 h). It must also hold at least one segment.
     After central answers:
     - `deleted`: removed.
     - `complete` with `Seq = S` and `Missing`: the node first checks the answer's shape: at most
       `RecordingStatusMaxRanges` ranges, each `From ≤ To ≤ S`, ascending and disjoint. A malformed answer keeps the
       directory, logged as `unknown`. The node then streams over its copy with `recording.ScanSegments` (the
       directory's `recording.Segments`, opened through the read budget of decision 4, `after` 0) and a callback that
       returns a sentinel error at the **first** record whose sequence is above `S` (`errLocalNewer`) or inside a
       missing range (`errLocalMissing`; a binary search over at most 32 ranges). The scan holds one record at a time,
       never the recording. The directory is removed only when the scan ends without an error: every locally
       decodable record has a sequence central holds (decision 7). The outcomes:
       - `errLocalNewer`: kept, logged as `local_newer`.
       - `errLocalMissing`: kept, logged as `local_missing`. Central's `Append` will never accept those records (they
         are below its maximum), so this directory stays until an operator removes it (decision 8).
       - Any other error (a segment that cannot be listed or opened, a zstd stream that cannot start): kept, logged as
         `unreadable`.
       - A torn or corrupt frame (`Truncated`) does not by itself keep the directory: the bytes after it cannot be
         decoded by any SpaceMan reader, so the catch-up could never ship them either. This matches the journaled
         path, which also ignores `Truncated`. (The stricter alternative, keeping every `Truncated` directory, would
         keep most recordings of runs whose node agent was killed mid-write, which are the bulk of the legacy
         directories.) Such removals are counted in the log line: as `torn` when only the last segment is truncated
         (a writer killed mid-write), and as `torn_mid` when an earlier segment is (corruption, which should be rare
         and is worth seeing). To tell them apart, the node scans one segment per `ScanSegments` call, in order, and
         notes which one returned `Truncated`.
     - `incomplete`, `unknown`, any other status string, an ID missing from the answer, no answer before the timeout
       (60 s), or a connection that ended or changed before the answer arrived: kept, and nothing is cached for the
       next sweep (apart from the ordering hint of decision 4, which never decides a deletion).

     Right before each removal the node checks the candidate again: still no journal row, no live recorder or pending
     marks, nothing modified for 24 h. It then removes the directory with the existing `removeRecording`, which also removes the quota and acknowledgement files (`recording-acked` and its `.tmp`) and the empty run directory. Each sweep logs one line with the number of directories removed,
     the bytes freed, and a count of kept candidates per reason (`unknown`, `incomplete`, `local_newer`,
     `local_missing`, `unreadable`, `no_answer`, `budget`) and of removed ones that were `torn` or `torn_mid`. It logs
     no run IDs.

     **Answer plumbing (T2).** The agent's read loop has no request/answer pairing for node-initiated messages today.
     T2 adds a waiter registry keyed by `query_id` (a fresh random ID per query): the sweep registers a waiter, sends
     the query and waits for its answer, the timeout, or the end of the connection. The read loop hands a
     `recording.status` message to the waiter registered under its `query_id`, and drops it when there is none. Every
     connection gets a generation number, incremented on each welcome; a waiter records the generation it sent on, and
     when that connection ends (or a new welcome arrives) every waiter of the old generation is released as
     `no_answer`. An answer is accepted only on the connection generation its query was sent on, so a late answer
     arriving after a reconnect is dropped.

  4. **Batching and bounds.**
     - At most `RecordingStatusMaxRuns` (100) run IDs per query, and one query in flight per connection. The node
       sends the next query only after the previous one is answered or timed out, with the existing `followUpPause`
       between queries.
     - At most 5 queries (500 candidates) per sweep, oldest directory first (by its newest modification time). The
       sweep runs every `pruneEvery` (1 h), so a node with many legacy directories drains them over several hours
       instead of in one burst.
     - The node's local reads are bounded too: a sweep stops starting new local scans once it has read 2 GiB of
       segment files (counted by the opener it passes to `ScanSegments`). A scan the budget cuts short keeps its
       directory (`budget`); the remaining candidates wait for the next sweep and are not deleted. The scan's memory
       is constant (one decoded record and the answer's at most 32 ranges), whatever the recording's size.
     - **Ordering hint.** The node keeps, in memory only, the run IDs whose last answer in this process was anything
       but `complete` or `deleted`, and sorts them after the candidates it has not asked about yet. Otherwise a block
       of 100 runs central always answers `unknown` (for example recordings larger than central's read budget) would
       hold the head of the queue forever. The hint changes only the order; it never makes a directory deletable.
     - Central answers a query in a spawned goroutine (`h.spawn`, like `relocation.fetch`) with a 30 s budget. IDs it
       has not reached when the budget ends are answered `unknown`. IDs beyond the first 100 are not answered (so the
       node treats them as unknown). A second query from the same session while one is being answered is answered
       `unknown` for every ID. Neither case closes the connection.
     - **Cost of the full scan on central.** A `complete` answer reads every stored segment of the run, not just the
       last one: up to the run's recording quota (512 MiB by default, compressed) per run, and for an archived
       recording that is a download from the artifact store. Decompressing and decoding runs at roughly 100–300 MB/s
       of decompressed output per core, so a full-quota run can take tens of seconds. Central bounds it three ways:
       - **A global limit across sessions:** at most 2 run scans at once on central (`recordingStatusScans`, a
         semaphore shared by every node session; a package variable so tests can set it). A scan waits for a slot
         under the query's 30 s budget, so a busy central answers `unknown` instead of queueing without end, and a
         fleet of nodes sweeping at the same hour cannot saturate central's disk, CPU or store bandwidth.
       - **A read budget per query:** 1 GiB of stored segment bytes (counted by the opener). A scan the budget cuts
         short is `unknown`, and so is every ID not reached.
       - **Cancellation:** the scan's callback checks the query's context every 1,000 records, so the 30 s budget
         ends a long scan promptly; the slot is released on every path.
       `incomplete`, `deleted` and `unknown` for a foreign or missing run read no storage, so only ended runs with a
       copy cost a scan. A recording larger than the per-query budget is never confirmed and stays on the node
       (counted `unknown`); with the default quota that cannot happen.
     - Message sizes: 100 IDs come to about 3 KiB. The answer with no holes is under 10 KiB; with 32 ranges for each of
       100 runs (about 40 bytes per range) it is under 150 KiB, far below `MaxMessage` (4 MiB).

  5. **An old central, or an old node.** A central below `MinorRecordingStatus` negotiates a lower minor. The node
     then never sends the query, and the confirmed pass does nothing: only segment-less directories are removed,
     exactly as today. A central at `MinorRecordingStatus` that does not answer (a bug, overload, a dropped connection)
     leads to the timeout, and nothing is deleted. A node below `MinorRecordingStatus` never asks, and central behaves
     as today. Neither side needs the other to upgrade first.

  6. **When central has deleted its copy (retention or an operator): delete.** Recommended over keeping, because:
     - Central is the only place a recording is replayed, downloaded or shown. A node-local copy of an unjournaled run is
       reachable by nobody through SpaceMan, so keeping it serves no reader.
     - Recordings may contain secrets (SM-REC-004). Retention (SM-REC-003) is the operator's statement that recordings
       older than the period should no longer exist. Keeping the last copy on the node indefinitely works against that
       policy, and a recording an operator deleted by hand was deleted on purpose.
     - It is still a positive confirmation from central, not a guess. `deleted` is answered only for a run row that
       exists, belongs to this node and has ended, so the journal-reset argument (decision 7) holds unchanged.
     - The cost is that records central never received are deleted too (a tail the node had not shipped when central
       deleted its copy). They belong to a recording the operator's policy, or the operator, already chose to delete:
       retention deletes only runs that ended before its cutoff, and it never touches a live run.

     Not reclaimed: directories of runs whose space was **purged** (their run rows are gone, so the answer is
     `unknown`). That matches `PurgeSpace`'s documented behaviour, under which the node's folder is retained per the
     node's recovery policy. An operator removes those by hand.

  7. **Why a lost or reset journal cannot lose data.** The node's journal is no longer consulted to decide that a
     recording is safe to delete, only to exclude runs the journaled path owns. Every deletion rests on central's
     answer and, for `complete`, on the node's own read:
     - **Journal reset or restored on the node:** every run looks unjournaled. A live run has a live recorder (skipped)
       or wrote within 24 h (skipped), and central reports it `incomplete`. An ended run whose records central lacks
       has local records above central's `Seq` or inside one of its holes, and is kept. An ended run central holds
       completely is removed: central already has every record the node has.
     - **The process restarted without a journal while a harness program kept running:** without the agent there is
       no recorder, so nothing is written. The stale sweeper ends the run `lost` in central, and records written before
       the restart that central never received are above its `Seq`, so the directory is kept.
     - **Central restored from an older backup:** a run missing from the restored database is `unknown`. A run the
       restored database still shows as live is `incomplete`. If the restore lost recording files, central answers
       from what is actually stored: a lost **last** segment lowers `Seq`, and a lost **earlier** segment (or one whose
       middle is corrupt) shows as a hole in `Missing`. Either way the node's records in the lost part are above `Seq`
       or inside a hole, and the node keeps its copy. Central never answers from a remembered number, and a high `Seq`
       alone is never taken to mean "everything below it".
     - **Central acked records it then lost (before PR #242):** a failed flush dropped buffered records and advanced
       the writer's sequence, and the ack let the node stop re-shipping them. Central's stored segments do not contain
       them, so the full scan reports them as a hole, and the node keeps its copy (`local_missing`). PR #242 stops new
       such holes; the scan covers the ones already on disk.
     - **The node enrolled with another installation, or under a new node ID:** every ID is `unknown` (no row, or the
       row names another node). Nothing is deleted.
     - **How the node proves central holds every record it has:** it does not trust a remembered or partial number. It
       streams every local segment through `recording.ScanSegments` and requires that no decodable record has a
       sequence above `S` or inside a range of `Missing`, stopping at the first one that does. A segment it cannot list
       or open keeps the directory. The scan sees exactly the records the catch-up would ship, so a clean scan means
       "every record the catch-up could ship, central already holds". That is stronger than the journaled path's
       condition (nothing above the ack), which does not look for holes. (Releases before ADR-0097's addendum could number records at or below sequences central already held, after a local disk loss and a restart; central dropped them as repeats. Legacy directories may still hold such records under numbers central holds with other content. The sweep removes them, as the journaled path does. Current nodes wait for central's sequence before numbering.) The proof holds only for the answer it
       was checked against, and answers are not reused across sweeps or connections.

  8. **Not in scope.** The node does not ship the missing tail of an `incomplete` or `local_newer` unjournaled
     recording: the catch-up covers journaled runs only, and an unjournaled run's chunk needs its space ID, which only
     the journal holds. Nor does anything fill a hole in central's copy (`local_missing`): `Append` drops records below
     its maximum, so the node's copy is the only one of those records. Those directories are kept and counted in the
     sweep's log line. A later ADR can add shipping or hole repair if the counts show it matters. The journaled path's
     own condition (nothing above the ack) is unchanged here; PR #242 makes its ack truthful. No configuration key: an operator who wants to keep everything runs a node below this
     release or keeps central below `MinorRecordingStatus`.

- **Alternatives considered:**
  - *Keep every directory with segments* (today): safe, but the disk is never reclaimed.
  - *Delete on age alone:* a reset journal would make every recording deletable, including ones central never
    received in full.
  - *Answer `complete` only for a copy without holes* (`unknown` otherwise): rejected in decision 2. It never
    reclaims a recording whose numbering has a hole both copies share, which the releases that left these
    directories produced, and it proves nothing the range check does not.
  - *Central answers only the last segment's last sequence* (the first draft of this ADR): cheap, but a hole below it
    (a flush that failed before PR #242, a partly restored or corrupt copy) would let the node delete the only copy of
    the records in it.
  - *Central answers from a database column of the stored sequence:* it would need a migration and a write per chunk
    (or at close), and after a restore it could claim records whose files were lost. Reading the stored segments is
    slower, but it is what central actually holds.
  - *Keep recordings central deleted:* this keeps sensitive data past the operator's retention, for no reader
    (decision 6).
  - *A new HTTP endpoint instead of a protocol message:* the WebSocket session already authenticates the node and
    scopes it to its runs, and the protocol minor already says whether central can answer. An endpoint would need
    its own authentication and version check.

- **Test plan** (the implementor follows it. "Kept" means the directory and its files are byte-identical afterwards):
  - Proto (`internal/proto`): JSON round trip of both messages, with and without `Missing`; `MaxMinor` equals
    `MinorRecordingStatus`; the status constants, `RecordingStatusMaxRuns` and `RecordingStatusMaxRanges` are as above.
  - Central (`internal/fleet`, unit tests on the handler and on `Recordings.Status`):
    - C1 an ID whose run belongs to another node is `unknown`; C2 a nonexistent and a malformed ID are `unknown`
      (and the answers are indistinguishable from C1's);
    - C3 a live run (`running`, `stopping`, `unknown` observed) is `incomplete`;
    - C4 an ended run with a spooled recording is `complete` with the highest stored sequence; C5 the same with the
      recording archived to a fake artifact store, and with records continued in a new local segment after the
      archive (the merged maximum); C6 an ended run with no stored segment is `complete` with `Seq` 0; C4–C6 have an
      empty `Missing`;
    - C7 `recording_deleted_at` set on an ended run is `deleted`, and on a live run is `incomplete`;
    - C8 `RecordingsDir == ""` is `unknown` for every ID; C9 a failure to list or open the stored segments is
      `unknown`, and the failed-writer cases are: (a) a writer that failed and whose tail cut failed (`r.unsynced`, with the `os.Truncate`/`Remove` failure injected) → `unknown`; (b) a writer that failed and whose tail was cut → `complete` from the synced prefix, with the dropped records above `Seq` or in `Missing`; (c) a writer opened, or a frame written and not yet synced, after the snapshot → not counted;
    - C10 more than 100 IDs: only the first 100 are answered; C11 a budget exhausted midway (fake clock or a
      blocking fake store) answers the rest `unknown`; C12 a second concurrent query from the same session is all
      `unknown`;
    - C13 a query from a session that negotiated a minor below `MinorRecordingStatus` is not answered (the new
      explicit check);
    - **holes:** C14 a stored copy with a middle segment removed answers `complete` with the top `Seq` and that
      segment's sequences as one range; C15 a middle segment with a corrupt frame answers the records after the tear
      in that segment as a range; C16 a copy whose first records are missing has the range `[1, first−1]`; C17 the failed-writer cases of C9 apply, and a stored copy shaped like a
      pre-#242 failed flush (a hole below records stored after it) shows the dropped records as a range, never as
      held; C18 exactly 32 holes answer `complete` with 32 ranges, and 33
      holes answer `unknown`; C19 a stored sequence out of order (a hand-built segment) is `unknown`;
    - C20 duplicate IDs in a query are answered once each, and the repeats count toward the 100;
    - C21 **global scan limit:** with the semaphore set to 1 and a blocking fake store, a query from a second session
      waits for the slot and, when the first holds it past the 30 s budget (fake clock), answers `unknown`; the slot is
      released after a completed, a failed and a cancelled scan (a third query then gets it);
    - C22 the per-query read budget (a small test value) answers the run it cuts short and every later ID `unknown`;
    - C23 `Recordings.Status` holds constant memory: scanning a 50 MiB stored recording stays within a small heap
      bound, like `TestTailMemoryBounded`.
  - Node (`internal/agent`, with the existing fake central of `prune_test.go`/`prune_review_test.go`; each case uses an
    aged directory with segments and no journal row unless it says otherwise):
    - A1 **old central:** welcome minor 14, so no query is sent and the directory is kept
      (`TestSweepKeepsSegmentedRecordingWithoutJournalRow` keeps passing unchanged);
    - A2 **no answer:** minor 15, central never answers: kept after the timeout; A3 the connection drops before the
      answer: kept; A4 an answer with another `query_id`: ignored, kept;
    - A5 `complete` with `Seq` equal to the local maximum: removed, along with the quota and acknowledgement files and the empty run directory; A6 `Seq` above the local maximum: removed; A7 `Seq` one below the local maximum: kept
      (`local_newer`);
    - A7b **holes:** `complete` with a top `Seq` above every local record and a `Missing` range containing one local
      record: kept (`local_missing`); a range that contains no local record (the node's copy shares the hole): removed;
      a range ending exactly at a local record and one starting exactly at it: kept (inclusive bounds); a malformed
      `Missing` (more than 32 ranges, `To` above `Seq`, unsorted or overlapping): kept (`unknown`);
    - A8 `incomplete`, `unknown`, an unrecognized status string, and an ID missing from the answer: each kept;
    - A9 `deleted`: removed;
    - A10 a segment file that cannot be opened (mode 000), with `complete` and a high `Seq`: kept (`unreadable`); a
      segment with a corrupt frame in the middle and decodable records after `S` in a later segment: kept
      (`local_newer`); a torn final frame and every decodable record at or below `S`: removed and counted `torn`; a
      torn earlier segment and every decodable record held: removed and counted `torn_mid`, not `torn`;
    - A11 never queried: a journaled run, a live recorder, an unshipped or held mark, a directory modified within
      24 h, a symlink, a malformed ID, a directory without segments (that one is still handled by the segment-less
      pass);
    - A12 **journal reset:** a node with several runs (live, ended and fully stored, ended with an unshipped tail,
      deleted by retention) and an emptied journal, against a fake central that answers each run's truth: only the
      fully stored and the deleted ones are removed;
    - A13 a re-check race: a journal row appears for a candidate (or a file in it is touched) between the answer and
      the removal: kept;
    - A14 **batching and bounds:** 250 candidates make three queries of at most 100 IDs, sent one after another,
      oldest first; more than 500 candidates are spread over several sweeps; the 2 GiB read budget stops new scans and
      keeps the directory it cut short (`budget`; a small test budget through a package variable); the local scan stops
      at the first offending record (an opener that fails the test if a segment after it is opened) and holds constant
      memory on a 50 MiB local recording; runs answered `unknown` in an earlier sweep are asked after unasked ones;
    - A16 **waiter registry:** two queries' answers arriving out of order each reach their waiter; an answer arriving
      after a reconnect for a query sent on the previous connection is dropped and the waiter is released as
      `no_answer` when the old connection ends;
    - A15 the sweep's log line has the counts per reason (including `local_missing`, `budget`, `torn` and
      `torn_mid` separately) and no run IDs.
  - End to end (`internal/app`, one test): a real central and agent, a run that ended with its recording fully
    stored, its journal row deleted and its directory aged: the sweep removes it. A second run whose central copy is
    missing its last records is kept. A third run whose central copy lost a middle segment (removed from the spool
    after the run ended) is kept, and a fourth whose central copy retention deleted is removed.
  - Mutation check (recorded in the PR): each of these mutants must fail at least one test: treat `unknown` as
    `complete`; skip the local scan; use `<` instead of "no record above `S`" (off by one); **ignore `Missing` on the
    node**; **answer the last segment's last sequence without scanning for holes on central**; treat a range's bounds
    as exclusive; send the query below `MinorRecordingStatus`; answer `complete` for a run of another node; answer from
    the writer's `Seq()` instead of `Stored()` and the stored segments; skip the global scan semaphore; drop the re-check before removal; ignore `r.unsynced`; list segments after releasing `r.mu`.

- **Implementation tasks** (T1 and T2 can run in parallel once T1's proto types are pushed):

  | Task | Tier | Scope | Acceptance criteria | Depends on |
  |---|---|---|---|---|
  | T1 | medium | **Proto and central.** The `internal/proto` types and constants (decision 1, including `MinorRecordingStatus` and `SeqRange`), `MaxMinor` = `MinorRecordingStatus`, the hub handler with the minor check and duplicate handling (decision 2), `Recordings.Status` (the streaming scan with holes, on PR #242's `Stored()`), and the bounds of decision 4 on central (the 30 s budget, the per-query read budget, the global scan semaphore). | Tests P and C1–C23 pass. The query is read-only on central (no write transaction). `make check` passes. A draft PR into the release branch. | ADR-0093's minor 14 merged into the target branch (still open), and PR #242 |
  | T2 | medium | **Node.** The confirmed pass of `sweepOrphanRecordings` (decisions 3–5 and 7): candidate selection and the ordering hint, gating on `proto.MinorRecordingStatus`, the waiter registry keyed by `query_id` with connection-generation tracking in the agent's read loop (decision 3), the timeout, the streaming local proof with its sentinel errors and the `Missing` check, the re-check, the batch and read budgets, and the log line. (The agent's hello advertises `proto.MaxMinor`, so T1's bump already makes the node offer the new minor; until T2 lands the node just never sends the query.) | Tests A1–A16 pass. Nothing is removed without a `complete` (with the local proof) or `deleted` answer. A central below `MinorRecordingStatus` removes nothing. `make check` passes. | T1's proto types |
  | T3 | medium, plus an Opus review | **End to end, mutation check and docs.** The `internal/app` test; the mutation run of the test plan; the node operations docs (what is reclaimed and what is kept); PLAN. **TRACEABILITY SM-REC-003:** add the new evidence and replace "retention deletes central's copy only" in its notes. **LIMITATIONS, Recordings:** the bullet "Retention deletes central's copy only" becomes what is now true: once retention or an operator deleted central's copy, the node's sweep also removes the node's copy of that ended run (after the 24 h quiet period and only when unjournaled); state what is still kept (`incomplete`, `unknown`, `local_newer`, `local_missing`, purged spaces, a central below the new minor). The release manager writes the CHANGELOG line, and it must call out that retention now removes the node's copy too, not only central's. | The e2e test passes. Every listed mutant fails a test (the run is recorded in the PR). `make site-check` passes. An Opus review of T1–T3, with its findings resolved. | T1, T2 |

- **Not security-relevant:** no requirement, guarantee or default is relaxed. The node deletes only on central's
  positive answer, about its own runs. The new message is authenticated and scoped by the existing node session.
  Central answers `unknown` for other nodes' runs, the same as for runs that do not exist, so the query discloses
  nothing new. Central changes nothing in response to a query.

### ADR-0097 — Live output never waits for another run's recording catch-up; acknowledgements survive an agent restart; a full disk no longer stops the live view

- **Status:** Accepted by control, 2026-11-17 (incident follow-up). Node agent and the recording writer only. No central
  migration, no agent journal migration, no protocol change (minor stays as it is), no HTTP API change. Refines
  SM-REC-003/004 and ADR-0010; replaces the "disk" trunc record of SM-REC-004's disk-exhaustion behaviour.
- **Context:** after a node's disk filled up, the agent's recording writer latched the write error: it dropped every
  later output record, also for central's copy, so every terminal froze, and it never tried the disk again. The agent
  was restarted once space was freed, and then *every* live terminal (the runs adopted across the restart and the ones
  launched after it) stayed empty: central's terminal stream answered with an empty `tail` event and nothing else. Two
  causes in the node's catch-up pass (`internal/agent/record.go`): (1) acknowledgements (`recording.ack`) were kept in
  memory only, so a restarted agent treated every journaled run, ended ones included (over a thousand on that node),
  as possibly behind and re-read and re-shipped each whole local recording from sequence 1; (2) the pass caught runs up
  one at a time in run-ID order while `shipLive` kept back the live output of every run it had not reached yet, so the
  newest runs, the ones people watch, came last, after gigabytes of history. Nothing failed, so nothing was logged.
- **Decision:**
  1. **No run's live output waits for another run's backlog.** A sweep catches up live runs before ended ones, and
     before each run and between every batch of a run's catch-up it first serves the runs whose live output is waiting
     (marked or kept back by `shipLive`), each once per sweep. A waiting run waits at most for the batch on its way.
     Ordering guarantees per run are unchanged (a run's live records still never overtake its own catch-up).
  2. **Ended runs' history is paced**: their re-shipment is bounded at 8 MiB/s of output (`endedCatchUpRate`). Live
     runs are never paced.
  3. **Acknowledgements are persisted on the node**, in the run's directory (`recording-acked`, next to
     `recording-quota`; replaced whole by rename, written when an acknowledgement advances). A restarted agent reads it
     when its pass reaches the run; the run is compared with the local recording (the last segment's last sequence, no
     full decode) and only records above the acknowledgement are sent. A failed write only leaves an older value, which
     re-ships a little more. The value has the semantics of central's `recording.ack`, so it improves with central's
     fix that acknowledges only the durably stored sequence. Prune removes the file with the run directory. A file
     rather than a journal column: it needs no journal migration (0010 is ADR-0093's) and lives and dies with the
     recording it describes.
  4. **The writer recovers from a write failure.** While the disk fails, every record still gets its sequence number
     and is handed back to the caller, which ships it to central's copy: the live view continues, and no trunc record
     ends the recording. The writer tries a new segment after a backoff (5 s, doubling up to a minute; an attempt that
     wrote nothing leaves no file), and the local recording resumes once the disk has space. Records not stored
     meanwhile are a gap in the local copy only (in central's too if they could not be shipped either). The agent logs
     a warning when a run's local recording starts failing and an info line when it is written again. The retry applies
     to records the node numbers (`AddRecord`). Central's copy (`Append`) never retries in the writer: a failed
     `Append` is final, and central drops the writer and reopens the recording from disk (ADR-0010 addendum). Both
     share one failure path in `recording.Writer`, so no writer option tells them apart: a failure cuts the segment
     back to its last sync (removed, and its number used again, when nothing of it was synced), adds no trunc record,
     and `Stored()` never moves past the hole it leaves, even after the node's writer recovered.
- **Consequences:** a restart costs a pass over the journal that reads one small file and at most one segment per run
  instead of re-shipping every recording; the first restart after upgrading still re-ships once (no file yet), paced
  and behind live output. A central restored from an older backup is told nothing new: as before, the node trusts
  the acknowledgements it has, now also across its own restarts. The `disk` trunc reason is no longer produced by
  current nodes; readers keep accepting it.
- **Evidence:** `TestDiskFullRecovers`, `TestDiskFullBacksOff` (recording); `TestCatchUpServesLiveRunsBeforeTheEndedBacklog`,
  `TestCatchUpAfterRestartSkipsAcknowledged`, `TestCatchUpPacesEndedRuns` (agent); `test/fault`
  `TestFaultRecordingDiskFull` (a full disk, then space freed). Each fails without its part of the change.

#### ADR-0097 addendum — a restarted agent learns central's sequence before it numbers a run's records (2026-11-17)

- **Problem (review of decision 4):** while the disk is full, the writer numbers and ships records it cannot store,
  so central can hold up to 200 while the local recording ends at 100. The acknowledgement file is written to the
  same full disk, so it can also stay near 100. A restarted agent resumed numbering from the local recording (101…).
  Central drops records at or below what it holds as repeats, so the output after the restart was lost until
  central's first acknowledgement arrived, and the two copies held different content under the same numbers. An idle
  run that stores nothing locally between the disk recovering and the restart keeps the stale state.
- **Decision:**
  1. **Records wait for central's sequence.** A run's sequence at central counts as *known* to an agent process
     once central acknowledged any recording message of the run in that process, or once the process launched the
     run itself with no recording on disk and no acknowledgement file. Until then the recorder numbers nothing and
     stores nothing locally. It keeps the records back in memory, with their output time: output up to 4 MiB
     (counting a per-record overhead), and every other record (sizes, the close). Output past the bound is dropped
     and one `gap` record (`why: sequence-unknown`) marks where. Once the sequence is known, the writer moves above
     it (`SkipTo`) and the kept records are numbered there. A kept `open` record becomes a `size` record when central
     already holds records. A recorder whose program ended keeps waiting for the answer. If it is stopped first (the
     agent shuts down), the kept records are dropped, never numbered without central's sequence.
  2. **Asking for it.** The waiting recorder sends an empty `recording` message at most every 2 s while connected.
     Central applies it like any chunk, stores nothing and acknowledges what it holds. There is no new message type
     and no protocol minor: every central version answers. A probe or answer lost with a connection is asked again.
  3. **Central does not acknowledge a message it could not apply at all.** If the run's recording could not even be
     opened, the acknowledgement is skipped when it would be 0, which a probing node would take for "nothing
     stored". A store failure that still knows a stored sequence is acknowledged as before.
  4. **Finding 2 (an acknowledgement below the saved one).** The first acknowledgement a process receives for a run
     is authoritative. When it is below the value restored from the run directory, central lost records it had
     acknowledged (a restored central or disk), or an older central acknowledged more than it stored. The node then
     lowers its acknowledgement and rewrites the file. It marks the run for a catch-up, which re-ships the local
     records above the lowered value; live records wait behind that catch-up as usual. New records are still numbered
     above the old, higher value. A jump is a gap, but numbering below it could reuse a number central once
     acknowledged and may still hold. Later acknowledgements only ever raise the value, as before.
- **Interplay with #242 (central acknowledges `Stored()`):** after #242, an acknowledgement is the contiguous
  durable prefix: every record up to N is stored, apart from jumps the node made itself. The answer to an empty probe
  is that prefix, so the node never reuses a number central holds. It never skips a record central lacks: the
  catch-up still sends every local record above the acknowledgement. #242 accepts a jump on a new connection as the
  node's own, which is exactly why the node must learn the prefix before it numbers anything (decision 1). #242's hub
  acknowledges before it closes a connection after a store failure. Decision 3 keeps that acknowledgement from being a
  bogus 0. The merged hub keeps both changes: the guarded acknowledgement, then the close (`Recordings.refused`).
- **A run without a usable acknowledgement file is compared too (review fix).** The recorder of a run this process
  did not launch marks the run as not compared with central's acknowledgement at its start, whether or not a file was
  restored. Without that, for a run with no file (an older agent, a failed first save), a stored 0, an unreadable
  file or one `ackMargin` rejected, the probe's answer became the run's first acknowledgement and the sweep took the
  run for clean, so the local records above central's sequence were never re-shipped. The run's catch-up compares
  with the local recording and clears the mark. `TestSweepReshipsWithoutASavedAck*` (agent).
- **A lowering during the run's own catch-up (race fix, v0.1.13).** The recorder's probe and the catch-up sweep run
  independently, so the lowered answer (decision 4) could arrive after the run's catch-up had started from the restored
  value. That catch-up found nothing above it, then cleared the run's catch-up mark that the lowering had set and the
  "not compared" mark. The sweep the lowering asked for then took the run for clean, because nothing it had sent was
  above the lowered value. The local records between the two values never reached central, while new records above
  the restored value did: a silent hole. The race showed up about once in 150 runs of
  `TestRestartedRecorderBelowTheSavedAcknowledgement`. Now the catch-up reads its starting point together with a
  per-run count of lowerings. It checks that count before every send and before it marks the run caught up. When the
  count changed, it starts again from the lowered value, before anything above that value goes out (kept-back live
  records included). `TestLoweredAckDuringTheRunsCatchUp` (agent) holds the catch-up until the lowered answer is
  applied.
- **Open: records shipped above a restored value before the lowered answer arrives.** A catch-up that starts from a
  restored value can still ship local records above that value before the first answer arrives. This happens when the
  previous process stored records it never had acknowledged. If central then turns out to hold less, it has already
  stored those records, so it drops the re-shipped records between the lowered and the restored value as repeats. Two
  things must coincide for this: central losing acknowledged records, and the agent stopping with unacknowledged
  records on disk. It is not fixed here.
- **Limitation of `ackMargin`.** The margin is measured against the local recording's last sequence, which after a
  long ship-through on a full disk can be far below what central stores, and is 0 for an empty recording directory.
  A believable file can then be rejected. The cost is only a catch-up that compares with the local recording and
  re-ships what central already holds (dropped there as repeats); numbering is unaffected, because it waits for
  central's answer (decision 1).
- **With close-on-error (after the merge):** a probe for a run whose recording central cannot open, with nothing
  stored before, is logged and leaves the connection open, as #242 handles any open failure, and gets no
  acknowledgement (decision 3); the node probes again. Only a store failure that knows a stored sequence is acked with
  it, and then closes the connection once per run and connection. `TestHubRecordingAckOnlyWhenApplied` (fleet).
- **Consequences:** after an agent restart, an adopted run's output reaches central one round trip later, and is
  written locally only from then on. If central stays out of reach across the restart, at most 4 MiB of output per run
  survives in memory until it answers. A run launched by the restarted process never waits. A central older than
  decision 3 that cannot open a run's recording still answers 0: the node then numbers above the larger of its
  local recording and its saved acknowledgement, and can reuse numbers only if that central later recovers more than
  both. Centrals without a recordings directory never answer, and adopted runs then record nothing locally (central
  stores no recording there either).
- **Evidence:** `TestRestartedRecorderNumbersAboveCentral` (central holds 200, the disk and the file 100: the output
  after the restart is numbered above 200, and nothing is dropped as a repeat),
  `TestRestartedRecorderBelowTheSavedAcknowledgement` (finding 2),
  `TestRestartedRecorderKeepsTheCloseUntilCentralAnswers`, `TestSeqGateBound` (agent); `test/fault`
  `TestFaultRecordingDiskFullRestart`. Without the gate, the first test fails with records dropped as repeats.
- **Residual closed (v0.1.12): a catch-up ships nothing before central's sequence is known.** Decision 4 lowered the
  acknowledgement when the first answer was below the restored one, but a catch-up that started from the restored
  value S shipped the local records above S before that answer arrived. Central stores any `Seq` above what it holds,
  so it jumped from L to S+1, and the re-shipped L+1..S were then dropped as repeats: a silent hole. A run that
  ended has no recorder, so nothing probed it, and central's loss below S was never detected at all (nothing local
  above S, nothing shipped). `catchUpRun` now first checks `seqKnown` for the run; if it is not set it sends an empty
  `recording` message itself (every central version answers it, as for the recorder's probe; every `seqProbeEvery`,
  serving other runs' waiting live output meanwhile) and ships only once the answer arrived. It then reads the run's
  acknowledgement again, so a lowered value is the starting point. Before the first probe the run is marked as not compared with central (`restored`), so a late answer cannot make a
  sweep take it for clean. After `seqKnownWait` (10 s) without an answer that run is skipped: it is marked unshipped
  (and stays `restored`), its kept-back records are untouched, the sweep goes on with the other runs, and the sweep
  then ends with an error, so the pass retries after its backoff (1 s, doubling to 30 s) instead of looping. The
  wait is per run, so a central that never answers for one run (decision 3's open failure, a Forbidden `GetRun`, no
  recordings directory) neither numbers nor ships anything of that run and does not hold the later runs back within a sweep: it
  delays only that run's own catch-up, once per retry, by up to `seqKnownWait`, and the sweep serves others' waiting live output
  meanwhile. Across the backoff the pass would hold them (a live run marked not caught up by a new request, a
  relocation or a lowered acknowledgement, kept its output back until the sleep ended, up to 30 s), so the sleep ends
  early on such a request (`catchUpAgain`) and on the first answer central gives for a run (`catchUpWake`). Evidence: `TestEndedRunCatchUpProbesBeforeShipping`
  (an ended run, central muted: no record leaves the node, then 151..250 arrive contiguously and nothing jumps),
  `TestLoweredAckWithQueuedRecordsShipsTheGapFirst`, and `TestRestartedRecorderBelowTheSavedAcknowledgement` (live
  records numbered above 300 are queued behind the catch-up; central never receives a record above 250 before
  151..250). Cost: a repeat of 151..250 may follow (the lowering asks for a second sweep); central drops repeats.
  **Relation to the restart on lowering (#254):** the catch-up's wait comes before it reads its starting point, and
  the lowering is counted under the same lock that sets `seqKnown`, so the first answer of a run can no longer lower
  the acknowledgement after a catch-up began. #254's restart (`lowers`, `errLowered`) therefore guards only a lowering
  that reaches a run whose sequence counted as known, which no current path produces (a reconnect does not: `seqKnown` and `acked` are set, never cleared, except when a run is pruned from the journal, which has no catch-up left); it is kept as a guard and
  exercised by forcing the state (`TestLoweringAfterTheCatchUpBeganRestartsIt`; `TestLoweredAckDuringTheRunsCatchUp`
  now asserts that the catch-up begins from the lowered value). Only the final `loweredLocked` check of the guard is
  covered by those tests; the per-batch check (a lowering forced between two batches) is not exercised by a test
  (removing it changes no test result).
  Evidence for the skip: `TestLateProbeAnswerStillShipsTheRun`, `TestUnansweredRunDoesNotBlockTheSweep`,
  `TestUnansweredRunBacksOff` (they set `seqKnownWait` to a short value). The late-answer case is closed twice (the
  `restored` mark and the unshipped mark); the test fails only when both are removed.

### ADR-0098 — A run an agent restart stopped is resumed, within a cap

- **Status:** Accepted by control (task request of 2026-11-17). Central migration `0064_limit_wait_cause` (one column;
  0061/0062 are ADR-0093's), a read-only `cause` field on limit waits in the HTTP API. No protocol change and no node
  change: herdr-core already ends a process the agent's restart stopped with the reason `stopped_by_restart`, which the
  node reports as an ordinary exit. Not security-relevant: no requirement, guarantee or default is relaxed; the resume is
  a launch through `LaunchRun` and so goes through every check of one (lease, space state, slots, budgets, accounts).
- **Context:** after a node agent restart, six worker runs ended `stopped_by_restart` while their desired state was
  `running`. Nothing brought them back: their tasks stayed `running` (or moved to `review` if the worker had already
  finished) with no live run, and control had to notice and relaunch each one by hand.
- **Decision:**
  1. **Reuse the limit-wait machinery (ADR-0079), not a parallel one.** A worker or diagnostic run that ends with the
     node reason `stopped_by_restart`, with desired `running`, gets a limit wait with `cause = agent_restart` in the report
     transaction that records its end. The wait's job resumes it the way a usage-limit wait is resumed: a new run of the
     same instance under the current lease, `--resume` of its session (Claude Code and Codex both support it), the same
     worktree, the same account, the task pointed at the new run, the claim, deferral (node away, space paused or full)
     and batching rules unchanged. The launch applies the same slot and budget limits as a normal launch. Only the
     resume time differs: 15 s after the end, doubling per attempt (30 s, 60 s), so the agent is up again first.
  2. **Session.** A run that finished no turn has no session worth resuming: it starts fresh with its original prompt, as
     in ADR-0079. A resumed run is told, with the restart prompt, that the agent restarted and to continue from where it
     left off.
  3. **Restart loops: capped.** Each resume counts against `attempts`, and a run resumed because of a restart that is
     stopped by one again carries the count forward. At most **3** automatic resumes are made per chain. The next end
     writes the wait already `released` with the reason `restart_cap`, gives the task back (`ready` and unassigned) and
     tells control: *"run X of task Y was stopped by an agent restart; relaunch"*. A resumed run that lived at least 30
     minutes starts the count again, so an occasional restart never exhausts the cap. The chain also keeps the
     `release_at` of ADR-0079 (the maximum wait, 7 days by default) after which a still-waiting task is released.
  4. **Tasks in review.** A worker whose task is already in `review` has finished: its work waits for acceptance. It is
     not resumed (that would restart an idle agent and burn budget for nothing); the task stays in `review` and the
     ordinary run-ended notice tells control. A reviewer's feedback relaunches a worker as usual. A run without a task
     (an ad hoc worker, a diagnostic) likewise gets only the run-ended notice.
  5. **Not resumed, and why.** Runs somebody asked to stop (desired `stopped`: a stop, a lease revocation, a space
     pause) are not wanted and are left ended. Control runs are not touched: the supervisor already relaunches them within
     its own bounds. A usage limit wins over the restart: a run ended at its limit is parked by ADR-0079 as before.
  6. **Control hears once.** One message when the run is resumed (the new run and the task now pointing at it), or the
     relaunch notice above when SpaceMan gives up. No "parked" message is sent for a restart wait.
  7. **Outages long enough for the stale-run sweeper are not resumed.** The stale-run sweeper ends a run whose node has
     been silent too long with its own reason, not `stopped_by_restart`. A node that was away for that long (not a
     quick agent restart) therefore leaves its runs ended without a restart wait; control hears the ordinary run-ended
     notice and relaunches. The resume covers the quick restart, where the node reports the exit itself.
- **Consequences:** a wait row exists per restart, visible with its cause among the space's limit waits; `limit_waits.cause` is `''`
  for usage limits. Resumes after an agent restart now happen without control. A run whose resume itself fails before its
  first turn is handled by ADR-0079's one fresh retry. Simulated evidence only (scripted node, fake clock): not verified
  with a real agent restart.
- **Evidence:** `internal/fleet` `TestRestartStoppedRunResumes`, `TestRestartResumeIsCapped`,
  `TestRestartStableRunResetsCap`, `TestRestartNotResumed`.

### ADR-0099 — A control watchdog nudges a stalled control and escalates when the nudges go unanswered

- **Status:** Accepted, 2026-11-17 (operator request for v0.1.11, after an incident); implemented in #247 and #249. New requirement SM-CTRL-008. No
  migration, no node protocol change, no new API operation in this step (the read-only state follows as
  `get-space-watchdog`, `spaceman space watchdog` and a badge on the control row): the settings are three new space
  limits, and watchdog state is kept in central's memory. Extends ADR-0056 (control auto-start and idle stop) and SM-COMM-003
  (terminal notices).
- **Context:** in a space with several workers, four workers finished and sent their results. Their messages and the
  "task moved to review" notifications sat unacknowledged for about 90 minutes, and one worker launch had failed.
  Control was alive and idle and never picked them up. Only the harness's own reminder, or the operator, woke it.
  Nothing in SpaceMan noticed, by design of the parts it has today:
  - The notifier (SM-COMM-003) types a one-line notice into an idle run's terminal for each *stored* item. Once the
    node accepts the notice, the items become *available*. An available item is never noticed again: the notice was
    typed, and from then on reading and acknowledging is the agent's job. If the agent's turn ends without acting on it
    (it was interrupted, it misread the notice, the harness dropped the line, the model decided to wait), nothing
    reminds it.
  - Auto-start (ADR-0056) reacts only to items no control has seen (stored messages, unwoken human responses), and only
    when no control run is live. A live, idle control is outside its scope.
  - Idle stop (ADR-0056) keeps a control running while something waits for it, and stops one that is idle with nothing
    waiting. Available but unacknowledged items do not count as waiting, so idle stop either stops control (and the next
    control is told about them once) or, as in the incident, a newer stored item keeps control alive without anyone
    acting on the older ones.
  - Ended workers and tasks moved to review become notifications to control (SM-CTRL-002): the same messages, with the
    same gap.
- **Decision:**
  1. **A watchdog per central, in the control package.** One loop in central (one minute tick, plus a kick when a
     control run turns idle) looks at every active space that has a live control run. Its state (nudges sent, the
     backoff, whether it escalated) lives in memory and starts over when central restarts, which can only delay a
     nudge, never send an early one.
  2. **What counts as backlog.** All of it is derived from existing state, per space. An item counts once it is older
     than the space's threshold `N` (`control_watchdog_minutes`):
     - **Unacknowledged messages:** messages to control (to control, to its role, or to its run) that are stored or
       available, are due (a scheduled message counts only from its delivery time), were not sent by control itself,
       and have been waiting for more than `N` minutes since they became available (or since they were created, for one
       that was never noticed).
     - **Reviews waiting:** tasks in `review` whose assigned run has ended or reports `done`, that nobody has changed
       for `N` minutes, and that entered review (their last change) after control's last activity (below). Like an
       ended run, a review is a notice to control, not a debt: once control has acted after it, a review may rightly
       wait for hours (for a person to merge a pull request, say) without being backlog.
     - **Ended runs:** worker and diagnostic runs of the space that ended on their own, with nobody asking them to stop
       (`failed`, `exited` or `lost`; a failed launch is a `failed` run), more than `N` minutes ago, after the control run started, and after control's last activity
       (below). A run parked at a usage limit is not counted: it comes back through its limit wait (ADR-0079).
     - **Idle slots:** the space has fewer live worker and diagnostic runs than `max_concurrent_runs` while at least one
       ready task is eligible now (no dependency, exclusion or policy holds it), has been ready for more than `N`
       minutes, and some account would launch it: a task whose role's pool (ADR-0090; the harness from the role's
       profile, or every harness the space has accounts for when that is unknown) has only accounts with an open usage
       limit that has not reset waits for the reset, not for control. A pool with no usable account, or a space without
       accounts, is not judged.
  3. **When control counts as stalled.** Control is stalled when there is backlog *and* its last activity is older than
     `N` minutes. Its activity is the latest of:
     - its last SpaceMan or gateway tool call (every agent tool call passes through central's tool dispatcher, which
       records the time per run; acknowledging a message is a tool call);
     - the moment its turn counter last advanced, as the watchdog saw it;
     - when the run started, and when this central started (so a restart never makes a quiet control look stalled
       sooner than `N` minutes).
  4. **False-positive guards.** No nudge is sent, and the backoff does not advance, while:
     - **control is busy:** its program reports `working` (since ADR-0110, not when the kind is `background`, nor for
       a Claude Code control working with no kind while `notice_while_working` is on), or one of its tool calls is
       still running (a call waiting
       for an approval included); the notice would be refused by the node anyway (safe input is idle-gated);
     - **control is at a usage limit:** the run has an open limit, a limit wait, or the space's control is parked
       (ADR-0079). It is waiting for the reset, and typing into it would start a turn that fails at once;
     - **control is waiting on a person:** its program reports `blocked` (a harness permission prompt), or a human
       action its run asked is still open and control has taken no turn since asking: the turn that called
       `spaceman_human_ask` may have gone on to other tool calls (telling a worker, setting a task's status) and
       finished, but no later turn has. The dispatcher records the run's finished turns when the question is asked.
       After a central restart, which loses that record, any open human action that control asked counts until
       the watchdog sees a turn of control finish (a turn without tool calls ends it too);
     - **the space is not active** (paused or archived), or an operator has taken over control's terminal;
     - **the run is not control's live run:** no control run, or it is starting, stopping or ended (auto-start and
       recovery own those cases).
  5. **The nudge.** A one-line notice typed into control's terminal through the same idle-gated safe input as the
     notifier's notices (`fleet.QueueNotice`), prefixed `SpaceMan watchdog:`, naming only counts of the backlog, for example:
     "SpaceMan watchdog: 3 unacknowledged messages, 2 tasks in review with finished workers, 1 failed run are waiting
     for you. Check spaceman_messages, the queue and spaceman_runs_list, acknowledge what you have handled, then act
     on the rest." It carries no message content, titles or IDs: content is read through the tools as data, never as a
     prompt. Each nudge writes an audit event `control.watchdog_nudged` (actor `system:control-watchdog`, target the
     control run) with the counts and the nudge's number in the episode.
  6. **Episodes and backoff.** An episode is the same backlog left waiting by one control run, and it is keyed on the
     backlog, not on control's activity: a nudge typed into an idle program always starts a turn, so "control did
     something" says nothing about whether the backlog was handled. The first nudge goes out when control is first
     found stalled. The next one is due 5 minutes later, then the gap doubles (10, 20, 40) up to a 60-minute cap; a
     nudge also waits until control has again been quiet for `N` minutes, so activity delays it but neither resets the
     count nor the gap. The episode ends, and the count and the backoff start over, when:
     - the backlog empties, whoever emptied it (control, or an operator acknowledging the messages), whether or not a
       guard holds at the time;
     - the backlog shrinks: fewer unacknowledged messages or startable tasks than the last pass saw, or the oldest of
       them was handled (the oldest waiting item's time advanced). Reviews and ended runs count only until control's
       next activity (decision 2), so their dropping out is not judged; when they were all that waited, the backlog
       empties;
     - control's live run is another run, or the watchdog is turned off for the space.

     More backlog (a new message, another ready task) keeps the episode. A guard pauses an episode without advancing
     it.
  7. **Escalation.** When `control_watchdog_nudges` nudges of one episode left the backlog in place (the next one is
     due, whether or not control took turns in between), the watchdog:
     - raises one high-priority human action for the space's people, "Control is not responding in" followed by the
       space name, naming the backlog counts and how long control has been quiet. It is deduplicated per episode and
       reaches people the way every human action does: the space's inbox of human actions and, where the space has
       Telegram linked, Telegram. Nudges continue at the capped interval;
     - when `control_watchdog_restart` is on, also restarts control once per episode: it stops the run (interrupt,
       then kill after the grace) as `system:control-watchdog`, and when the run has ended relaunches it the way
       recovery does (same role, harness, instance, model, settings, account and workspace, resuming the session when it
       finished a turn; *amended by ADR-0125: the model and settings are the role's and profile's current ones, except
       what a launch chose over them*), with a prompt that says why. Restarts count against the supervisor's restart budget
       (`MaxRestarts` per hour, SM-CTRL-002); past the budget the human action is all that happens.
       The restart count lives in central's memory: if central restarts between the stop and the run ending, it is lost
       and control stays stopped until the next autostart.

     **Restart is off by default.** The incident's control was healthy and woke as soon as something typed into it, so a
     nudge is the fix for that failure; a restart interrupts work in flight, loses the turn's context when the session
     cannot be resumed, and costs a new run. An operator who prefers it turns it on per space or per installation.
  8. **Settings.** Three space limits in the one limits model (ADR-0036), so they get installation defaults, per-space
     overrides, audit, the API, the CLI, the Limits page and Terraform without a new resource:
     - `control_watchdog_minutes` (minutes, default 15, 0 turns the watchdog off, at most 1,440): the threshold `N`;
     - `control_watchdog_nudges` (count, default 3, 0 never escalates, at most 20): unanswered nudges before escalating;
     - `control_watchdog_restart` (switch, default off): also restart control on escalation.

     The in-process test environment defaults the watchdog to off so existing tests see no extra terminal input.
- **Consequences:**
  - A live control that stops acting on its backlog is reminded within `N` minutes of the oldest item being due, and
    people are told after a bounded number of reminders, instead of the backlog waiting for someone to look.
  - The watchdog adds no new terminal input to a busy, limited, paused, taken-over or human-waiting control. Its only
    input is the one-line, content-free notice that the notifier already uses.
  - The watchdog only reads state that already exists, plus one in-memory timestamp per run's tool calls (and the run's
    turn when it asks a person). Its cost is one pass over the active spaces with a live control each minute, with
    one read of the account holds per role of the eligible ready tasks.
  - Watchdog state is not persisted. After a central restart an episode starts over: the first nudge comes `N` minutes
    after the restart at the earliest, and an escalation already raised is not raised again for the same episode
    (its human action is deduplicated).
  - A notice the node refuses because control turned busy in the meantime still counts as sent; control is active then,
    and the episode goes on only if the backlog is still there once control is quiet again.
  - A control that answers every nudge with a turn but leaves the backlog is reminded at a growing interval and its
    people are told after `control_watchdog_nudges` reminders; a control that handles any part of the backlog starts
    a new episode, so steady progress is never escalated.
  - A backlog made only of reviews and ended runs gets a single nudge: they count only until control's next activity,
    and the nudge's own turn is that activity, so they drop out and the episode ends. The same happens at a central
    restart, which also forgets control's last activity.
  - Fetching messages without acknowledging them (`spaceman_messages`) is a tool call, so each gives control a fresh `N`
    minute window; the episode and its count carry on.
- **Not security-relevant:** no requirement, guarantee or default is relaxed. The nudge is safe input with no untrusted
  content, refused during takeovers and limits like every notice. The restart is off by default, goes through the same
  launch resolution, admission and audit as recovery, and is bounded by the same restart budget.
- **Implementation split:**

  | ID | Work | Depends on | Size |
  |---|---|---|---|
  | W1 | This ADR; the detector (`internal/control/watchdog.go`), the loop in central, tool-call activity tracking, the nudge with its audit event, backoff, escalation (human action, optional restart), the three limits and their config, unit tests for every signal and false-positive guard. | — | Opus |
  | W2 | API and CLI: a read-only `get-space-watchdog` per space (state, counts, last nudge, next nudge, escalated) and `spaceman space watchdog`. | W1 | Sonnet |
  | W3 | Terraform provider: nothing new for the three limits beyond the generic space limits resource; check and document them. | W1 | Haiku |
  | W4 | Web: a badge on the space's control card when control is being nudged or was escalated, from W2's state. | W2 | Sonnet |
  | W5 | Docs site: a "Watchdog" section in the control guide, the three limits in the limits guide, TRACEABILITY evidence for SM-CTRL-008. | W1 | Haiku |

#### ADR-0099 addendum — worker start check (`worker_start_watchdog_minutes`)

- **What.** A fourth limit, `worker_start_watchdog_minutes` (default 10, 0 off, at most 1,440), makes the watchdog tell
  control, once per run, about a worker run that is `running` on a connected node, at turn 0, and whose program has not
  connected to SpaceMan that long after the run started. The notice asks control to check the run's terminal; it does
  not tell control to stop the run.
- **Connected, not turn or activity.** `Run.Turn` counts finished turns, and a worker gets its whole task as one
  prompt, so a healthy worker can stay at turn 0 for an hour, and often makes its first SpaceMan tool call only at the
  end. The program's MCP bridge fetches the run's tool catalog (`_catalog`) when the program starts it, and central ties
  that fetch to the run by its token; so the check flags a run only when neither that fetch nor any SpaceMan tool call
  was seen. Once either is seen the run is never flagged.
- **Usage limits.** A run that reported a usage limit shows its program began: while its limit is open the watchdog
  records that, so the run is not flagged when it resumes after the limit clears, however long it waited.
- **Restarts of central.** The catalog is fetched once per program, so after a restart of central it is unknown whether
  a run that started earlier connected. Such a run is never flagged; the check covers runs started after central did.
- **Not flagged either.** A run whose node is not connected (`observed` is not `running`), and control.
- **`spaceman_runs_list`** shows `turn` only; the earlier `not_started` flag used turn 0 alone and is dropped.
- **Not a security-relevant change.**

#### ADR-0099 addendum — a control left at its usage limit past the reset

- **Why.** The watchdog leaves a limited control alone (the guard of decision 4), so a control idling at an open limit
  long after its known reset, with nothing scheduled to bring it back, was reported by nothing. Complements ADR-0079
  (park a live run a grace after its known reset: `fleet.LimitResetGrace`).
- **What.** Every pass, for a space's live control run (desired and observed `running`) whose limit has a known reset
  that passed by `fleet.LimitResetGrace` plus 5 minutes, and with no limit wait for the run, no active control wait in
  the space and no armed account switch, the space's people get one informational human action naming the space, the
  account and the limit kind (an unknown kind reads "a usage limit"). It does not depend on `control_watchdog_nudges`.
- **Restarts.** Dedup is durable per run and limit window (`control-limited:<run>:<limit since>`), so a restart of
  central raises nothing twice. Also, the notice waits until 5 minutes after central started (as the worker checks do),
  so a run the limit-wait job parks on its first round after downtime is not reported.
- **Not covered.** A limit with no known reset (the keep-alive and probes own it).

#### ADR-0099 addendum — worker hand-back check (`worker_idle_watchdog_minutes`)

- **Why.** Workers, smaller models especially, end their turn without calling `spaceman_task_set_status` or messaging
  control. The run then sits idle with its task still `running` until a person notices and types a reminder.
- **What.** A fifth limit, `worker_idle_watchdog_minutes` (`N`; default 10, 0 off, at most 1,440). A worker run is in
  an *idle stretch* while all of these hold:
  - the run is wanted and observed `running`, with no open usage limit;
  - its program is `idle` or `done` (its turn ended) and none of its SpaceMan tool calls is in flight;
  - the task assigned to it is `running` (not `review`, `blocked`, `done` or anything else);
  - the run has no open human action it asked (`spaceman_human_ask`), and no operator has taken over its terminal.

  When a stretch is `N` old, the watchdog types one idle-gated reminder into the worker's terminal through
  `fleet.NudgeRun` (the same safe-input path as control's reminder, refused under a takeover or a usage limit and then
  retried at the next pass), audited as `worker.watchdog_nudged` by `system:control-watchdog`. It names the task and
  asks the worker to set it to review with a short result and message control, or to message control what it needs.
  If the reminder's own turn ends with the task unchanged and no new message, control gets one notification `N` after
  the reminder, naming the run and the task, deduplicated per stretch. Nothing more happens in that stretch.
- **When a stretch ends.** The task changes (its status or any other edit: its version moves); the run sends control a
  message; the run's turn counter advances, except for the one turn the reminder itself starts; the run stops being a
  candidate before the reminder (it works again, asks a person, hits a usage limit, is taken over or ends); or the
  check is turned off. A new stretch starts its clock at the first pass that sees it. While the reminder's turn runs,
  the stretch is only paused.
- **Waiting for control's answer.** A worker that asked control something and waits for the reply is not reminded:
  control is told at `N` instead, that the worker probably waits for it. The worker counts as waiting when
  - one of its messages to control (to `control`, or to a control run, as a reply to control's request is) is still
    open: control has not acknowledged it, or it is a request control has not resolved (read durably from the messages
    table, so it survives restarts); or
  - it messaged control after the last pass that saw it working (its turn ended with that message), or a stretch
    ended because it messaged control (it answered the reminder with a message).

  The task suggested "the run's last message to control is newer than its last turn end". `Run.Turn` advances only
  when a turn finishes and a worker usually does its whole task in one turn, so every message of that turn, including
  the "started" line most workers send first, is newer than the previous turn end: the rule would never remind the
  workers this check is for. The rules above keep the intent with what central can observe. A turn shorter than one
  pass is never seen working, so a message in it counts as the last act: control is told instead of the worker being
  reminded, the cautious side.
- **Restarts of central.** Stretches live in memory only. After a restart nothing is known, so the clock starts at the
  first pass that sees a stretch: the earliest reminder is `N` after the restart, the earliest notice `2N`. A notice
  already sent before the restart can be sent once more for the same idle worker, with a new dedup key.
- **Preemption.** An incident's preemption returns the task to `ready`, so its paused or finishing workers are never in
  a stretch. A resumed task is `running` again and its worker is told to continue, which starts a turn.
- **A worker that waits long.** A worker waiting for an answer that takes long (control asking a person or another
  space) can see the cycle "reminder, its message to control, notice to control" once per new turn control gives it.
  It stops when the task is set to `blocked`, which control or the worker can do.
- **Background work.** A run reporting working with `status_kind` `background` (turn finished, shells or monitors still
  running, ADR-0100) is busy, never a candidate. A running sub-agent reports plain `working`, which is busy too. Where Claude Code reports plain `idle` while
  background work runs, the check cannot tell: that worker can get a reminder and control a notice that are false. The
  reminder text says so, so the worker answers by messaging control.
- **After a restart** the watchdog has no working time for a run: a message to control then counts as the run's last
  act, so the run waits for control (a notice) instead of being reminded.
- **Replies to an ended control.** A reply addressed to a control run that has since ended still counts as open until it
  is acknowledged or resolved; control starting again reads it through its inbox, so the worker is not reminded in the
  meantime. Not changed.
- The query for a run's messages to control uses `ix_messages_from` (migration 0066).
- **Stuck runs (limited past the reset, or idle with an account failure).** The same limit also drives a second check,
  with the same `N` and the same pass. A live worker run whose open usage limit has a known reset that passed `N` minutes plus the park grace (10 minutes, `fleet.LimitResetGrace`, after which SpaceMan parks the run itself, so the two never race)
  ago, or that is idle for `N` minutes with an account-level failure class (`authentication_failed`,
  `oauth_org_not_allowed`, `account_on_hold`, `billing_error`, `cloud_credential_error`, `verification_required`) and no
  running task, gets control one notice naming the run, its task, the class and the time. The hand-back check skips a run
  with an open limit, so nothing else covers it. A run whose task is running is the hand-back check's: its second-stage
  notice now names the run's failure class, and the stuck check stays out, so control gets one message for one failure. The
  transient classes (`overloaded`, `server_error`, `max_output_tokens`, `unknown`) and the request-shaped ones never flag a
  run; a limit with no known reset never does. A run already parked in a limit wait or with an armed account switch is
  left to SpaceMan. Dedup keys are built from the run's durable data (the limit's first sighting; the failure class and the
  run's finished turns), so a restart of central repeats nothing; the in-memory episode only times the failure's `N`
  minutes, which start again after a restart. A new finished turn that fails again is a new failure and a new notice.
- **Not a security-relevant change:** no requirement, guarantee or default is relaxed. The reminder is safe input with
  only the task's ID, refused during takeovers and usage limits like every notice.

### ADR-0100 — A program waiting at its prompt on background tasks takes notices

- **Status:** Accepted, 2026-11-19 (bug fix for v0.1.12). Extends SM-COMM-003 and ADR-0052 (a `done` program is sent to
  ungated). No migration and no new API operation; the node reports a new value of the existing `status_kind`, which
  an older central stores like any other kind.
- **Context:** messages and task-review notifications to control waited for up to 45 minutes while control sat at its
  prompt. They became available only when control called `spaceman_messages` on its own; a later "run ended"
  notification was typed within seconds. Control's run reported `working` the whole time, with only background
  shells running. The cause is Claude Code's own status report (`docs/contracts/harnesses.md`, read from the 2.1.328
  binary): after a turn has completed, while background shells or monitors the session started still run, it reports
  OSC 7501 `state=working` with the message "… still running" (for example "1 shell still running") instead of
  `done`. SpaceMan treated that as a turn in progress in both places that gate a notice: the notifier only considered
  runs reporting `idle` or `done`, and the node's idle-gated send (`hc.Runner.Send`) typed ungated only for `done`. The program was at its prompt and would have taken the line, but the notice waited until the background
  tasks ended. A control that keeps a background shell or monitor running was never woken. herdr-core keeps
  Claude Code's per-task reports separate from the terminal's status (verified on hc 0.1.17), so the terminal's
  status itself is `working`.
- **Decision:**
  1. **The node classifies the report.** `runner.Classify` gives a program status the kind `background`
     (`proto.StatusKindBackground`) when it is `working`, has no kind, comes from `claude-code`, and its message is
     exactly the count wording `^\d+ (shell|monitor)s?(, \d+ (shell|monitor)s?)* still running$`. The `msg` of a turn
     in progress is free text (a task summary) that can end in " still running" too ("fork still running"), so a
     suffix match would type an ungated notice into a running turn (review of PR #299); only the count wording, which
     Claude Code generates from its task counts, is trusted. It reads only the program's own report, never screen text (SM-RUN-002). The hc runner
     applies it to every terminal it reads, so the run's `status_kind` reaches central with the status.
  2. **Such a program takes a notice.** `runner.Status.TakesNotice` is true for `idle`, `done` and
     `working`/`background`. When herdr-core's `if: idle` gate refuses a send and a fresh read shows `done` or
     `working`/`background`, the text is typed ungated, as for `done` (ADR-0052). The core still waits for a pause in
     human typing before pressing Enter.
  3. **The notifier picks it.** Notice candidates are live runs reporting `idle`, `done`, or `working` with kind
     `background`. A run that starts waiting on background tasks wakes the notifier at once (fleet
     `OnRunTakesNotice`); the one-minute sweep stays the fallback.
  4. **Everything else still sees a working run.** Control's idle stop (ADR-0056), account switches at an idle point
     (ADR-0090), the usage-limit scan, memory checkpoints and the control watchdog (ADR-0099) are unchanged: the turn
     counter does not advance and the status stays `working`. Stopping or switching a run whose background work is
     still running would cut that work off.
- **Consequences:**
  - A message, notification or human response to a run waiting on background tasks is noticed as soon as it arrives.
    The notice starts a new turn while the background tasks keep running, which is what typing at the prompt does.
  - The match depends on the wording of Claude Code's message. If a later version words it differently, its runs fall
    back to the earlier behavior (no notice until the background work ends); `TestClassifyBackground` records the
    known wordings, and a harness bump should check the contract note.
  - The watchdog still counts control as busy while it waits on background tasks, so it does not nudge it then. With
    notices delivered, new items reach control; nudging for older backlog in that state is left as a follow-up.
    *(Changed by ADR-0110: the watchdog nudges a control waiting on background tasks, and with `notice_while_working`
    on, a Claude Code control in the middle of a turn.)*
  - A running background **agent** (a subagent, fork or workflow) makes Claude Code report plain `working`, the same
    as a turn in progress, with no "still running" message. A run waiting at its prompt on one still gets no notice
    until the agent finishes (it then starts a turn by itself, and reports `done` after it). Telling the two apart
    would need another signal, such as Claude Code's `Stop` hook; that is left open.
  - Codex is unaffected: no such report is known for it.
- **Not a security-relevant change:** notices carry no content, and the input stays idle-gated: a program in the
  middle of a turn is still refused.

#### ADR-0099 addendum — free slots count the node's capacity

- **Why.** A node's capacity is shared by every space on it. The "idle slots" signal (decision 2) looked only at
  `max_concurrent_runs`, so a control was reminded every few minutes of ready tasks whose launch was refused because
  other spaces filled the node.
- **What.** Free slots are the smaller of the space's and the node's (`limits.NodeFree`, the same live runs
  `limits.Admit` counts, those waiting for a usage limit included). With none on the node, ready tasks are not backlog:
  no reminder, and the state's guard is `node_full` when nothing else waits. A node filling up is not control handling
  its ready tasks, so it does not end an episode that has other backlog. A backlog of ready tasks only empties, which
  ends the episode only if control finished a turn since its last reminder; the first pass that finds room then starts
  a new one. A control that finished no turn keeps its count, backoff and escalation, so it is escalated on a node that
  keeps filling and freeing too. Either way the first pass that finds room reminds, without waiting out the backoff.
- **Limits of it.** Several spaces may be reminded of the same free slot; the ones that launch later are refused and
  their watchdogs then see a full node. A control that finishes a turn after each reminder but leaves ready-only work
  starts over each time the node fills, so it may not be escalated. Because the first pass with room reminds, a flapping
  node can draw reminders closer together than the backoff. On a node that keeps flipping, escalation and the optional
  restart can also come sooner than the backoff implies (6 minutes at worst, against 35 on a steady node). A worker that handed its task back, as failed or cancelled
  too, still holds its slot while its run is live, until `worker_stop_after_handback_minutes` stops it (ADR-0120).
  Nothing reserves a slot (no launch queue).

### ADR-0101 — A person's plain comment on a pending action notifies the agent that asked

- **Status:** Accepted, 2026-11-19 (bug fix for v0.1.12). Amends ADR-0046, which left a plain comment out of the notices.
  Migration 0067; the existing `kind` of a human-action notification (API schema and the `spaceman_messages` notice)
  gains the value `comment`.
- **Context:** an operator wrote "done" in a human action's thread with **Comment**. The agent that asked never saw it
  and acted only when the operator used **Ask the requester**. Only `RequestClarification` created a notification;
  `Service.Comment` (`internal/human/ops.go`) stored the comment and nothing else.
- **Decision:** a plain comment on a pending action whose requester is an agent creates a `comment` notification
  through `notify`, so it takes the routing, hold and wake of a response and of a clarification (see the routing order
  below). Nothing is notified when the actor is an agent, when the actor acts for the requester's
  own run (no echo), when the requester is an operator, or when the action is already final. A comment is never a
  response; the action stays pending; the text is read with `spaceman_human_get` (comments were already included).
  **Ask the requester** stays the explicit clarification, answered with `spaceman_human_reply`.
- **Routing order** (the same for a comment, a clarification and a response). While the requester's run is live, the
  notice goes to that run. A run that is missing, in another space, or ended counts as ended, and then: (1) when the
  policy is `next_launch` and the requester has a valid agent-instance ID, the next run of that instance, within the
  hold; (2) else a live run (running, starting or pending) of the policy's successor role; (3) else control, when one
  is wanted or can be started; (4) else the operators, who get a message that it could not be delivered. The default
  `reroute` policy skips step (1).
- **Consequences:** migration 0067 rebuilds `human_notifications` to allow the kind; `internal/human`
  `TestPlainCommentNotifiesRequester`, `TestCommentNotifiesARequesterWithoutARun` and
  `TestCommentOnAnEndedRequesterRoutesLikeAClarification`. An agent requester gets one notice per comment.

### ADR-0102 — Interactive dialogs on a run's terminal: known ones are answered, unknown ones flag the run (security-relevant change)

- **Status:** Accepted, 2026-11-19 (v0.1.12). **Security-relevant change:** it narrows SM-RUN-002 ("never screen-text
  heuristics for agent status") and lets the node type keys into a program on its own. Protocol minor 15 (`run.dialog`),
  migration 0068 (`run_dialogs`). Builds on ADR-0021 (the `.claude.json` seed) and ADR-0046 (takeover).
- **Context:** a new Claude Code prompt ("Code Mode (experimental)", seen on 2.1.328) stopped every new run at turn 0,
  waiting for an answer nobody gave. The run looked idle: its status comes from the program's own OSC 7501 report and
  hooks, and Claude Code reports no status at all before its main screen (verified on 2.1.328 in an isolated core: theme
  picker, login choice and the add-dir dialog all have `reported: false`). SpaceMan avoids the prompts it knows up front
  (the onboarding, theme and trust seed, `--add-dir` trust, the terminal-prompt tool deny of ADR-0066, permission hooks),
  but nothing noticed a new one.
- **Decision:**
  1. **Where and when.** The node agent watches each run it records. Every output chunk re-arms a per-run quiet timer
     (10 s); there is no polling. When the output has been quiet that long, the run is `running` and not being
     stopped, the program does not report `working` (other than ADR-0100's `background`), and no operator has the
     terminal taken over, the node reads the visible screen once (herdr-core `terminal.read`, no history) and classifies
     it (`internal/dialog`, pure).
  2. **Signals,** recorded with every event: `screen_known` (a registry match), `screen_prompt` (the heuristic below),
     `never_list`, `answer_declined` (a registry dialog whose answer is not safe for this run), `answer_failed` (answered
     and still there), `answer_withheld` (a registry dialog while the program reports a status, decision 6). Structured first: a program that reports OSC 7501 `blocked` with a kind (`permission`,
     `question`, `auth`) is not read at all; it is already shown as blocked and belongs to the approval path. Claude Code
     has no hook or notification type for its startup dialogs (they come before the session; `Notification` covers
     permission, idle and elicitation prompts), so the screen is the fallback.
  3. **What a dialog is.** A selection cursor (`❯`, Codex `›`) in front of option text, with a confirm footer ("Enter
     to confirm", "Esc to cancel", "(y/n)", …) or a numbered option list. **The dialog is the bottom of the screen:**
     below its options there may be only blank lines, its footer, and the theme picker's preview (a box of `╌` rules
     and its "Syntax theme:" hint). Options with a cursor higher up, above the program's prompt box (dialog text in the
     transcript, a tool's output, a quoted file, typed text in the prompt box), are not a dialog: nothing is answered
     or flagged. The block of options is the lines indented at
     least as far as the cursor's option; the dialog's own lines start below the nearest rule above them, so a banner or
     notice above (for example "Auto mode lets Claude handle permission prompts") is not part of it. A cursor block of
     two or more options without a footer or numbers (Claude Code's theme picker) counts only when a registry entry
     matches it, because several lines of typed text at the plain prompt look the same. The plain prompt (`❯` with
     nothing after it) is never a dialog.
  4. **Never-answer list,** checked before the registry over the dialog's own lines: permission and tool approval ("Do
     you want to proceed / make this edit / allow …", "don't ask again", "permission", "approve", "Allow once/always",
     "Bash command", "tool use"), login and credentials ("login", "sign in", "API key", "password", "token",
     "credential", "OAuth", "authenticate"), and trust in MCP servers or hooks. Such a dialog is flagged, never answered,
     whatever an entry says.
  5. **The registry** (`dialog.Registry`): each entry has an ID, a harness, a version range (the oldest version it was
     seen or read in; open above unless a version changes it), stable text that must all be on the dialog's lines, its
     exact option set where it has a fixed one, and an answer function that returns named keys and a fixed answer word, or declines. Keys select an option by its text
     relative to the cursor (`down`/`up`, then `enter`), so the answer does not depend on the default. Initial entries:
     - `claude.theme_picker` (≥ 2.1.316): selects "Auto (match terminal)", the default style, by name. Only the picker's
       own layout (no footer, no numbers) offering "Dark mode" and "Light mode" matches; a numbered or footed dialog
       that quotes its sentence is declined.
     - `claude.add_dir_trust` (≥ 2.1.326): "Yes, add it" only when the path the dialog shows (joined across wrapped
       lines, `~/` expanded with the run's home) equals a directory SpaceMan provisioned for the run (its working
       directory, memory folder and a dream's linked memories, as given and as resolved). Any other path is flagged, and
       so is a path that is not already clean (`..`, `.`, doubled separators), since the program may resolve it
       differently.
     - `claude.code_mode_optin` (≥ 2.1.325): "Yes, turn on Code Mode" only when the run's own profile settings env sets
       `CLAUDE_CODE_EXPERIMENTAL_CODE_MODE`; otherwise "No, start without it".
     The launch facts these depend on are saved in the run's directory at launch (`dialog.json`), so an agent restart
     keeps them; without them nothing that depends on them is answered.
  6. **Keystrokes** go through herdr-core `terminal.keys` only: named keys, never free text, and the core holds them while
     a person types. **A dialog is answered only while the program has reported no status:** startup dialogs come
     before any status (Claude Code reports none until its main screen, see the context above), so a program that
     reports one (`idle`, `blocked` without a kind, …) is past them, and what looks like a registry dialog on its
     screen is more likely text in the transcript than a question waiting for an answer. It is then flagged
     (`answer_withheld`) instead. A dialog is answered once. If the same registry dialog is still there at the next
     quiet read, it is flagged (`answer_failed`) instead of answered again. Nothing is read or typed during a takeover.
  7. **Unknown dialogs flag the run.** The node reports the run with status `blocked` and status kind `dialog`
     (`proto.StatusKindDialog`, sent on every minor; an older central stores it like any kind). The API keeps the two
     fields; `spaceman_runs_list` and the UI name it **`blocked_on_dialog`** (`fleet.StatusLabel`). Nothing that waits for
     `idle`/`done` fires: notices, control's idle stop, account switches at idle, the control watchdog (it treats
     `blocked` as waiting on a person). Safe (idle-gated) input is refused on the node while the flag is up, since it
     would answer the dialog; an operator's forced input and takeover still work. The flag clears when a quiet read
     finds no dialog, the program reports `working`, its turn counter moves, or the run ends. While the flag is up the
     screen is read again even if it stays quiet, on a backoff (10 s doubling up to 5 min), so a flag whose dialog went
     away without output still ends.
  8. **Events.** Each occurrence has a node-made ID (`dlg_…`) and is sent once as `run.dialog` (minor 15), again after a
     reconnect while open or unsent; central records it once (`run_dialogs`, `ON CONFLICT DO NOTHING`). An open
     occurrence is also saved in the run's directory, so an agent restart that finds the same dialog keeps its ID, and
     one gone since the restart is cleared:
     - `answered`: an audit event `run.dialog_answered` on the run (dialog, signal, answer). Not published.
     - `blocked`: audit `run.dialog_detected`; the outbox event `evt.spaceman.fleet.run.dialog_detected`
       (`spaceman.fleet.run_dialog_detected.v1`) with the run fields, `dialog_id`, `dialog`, `signal`, `harness_version`
       and `detected_at`; and, after the commit, a notification to the operators and to control (not to control about
       its own run) with the excerpt, deduplicated per occurrence. The event carries no screen text: a subscriber
       looks the occurrence up by `dialog_id` (the notice and the run's `run_dialogs` row; an API list is a follow-up).
     - `cleared`: audit `run.dialog_cleared`, `run_dialogs.cleared_at`, and `evt.spaceman.fleet.run.dialog_cleared`.
  9. **The excerpt** is the dialog's last 20 lines, at most 2 KiB, with the run's secret values (its secret env and run
     token, known to the agent process that launched it) and token-shaped strings masked. The secret values are kept in
     memory only, so after an agent restart they are unknown and an occurrence flagged then carries **no excerpt** (fail
     closed): token patterns alone miss short or prefix-less values such as the run token. It is terminal output, so it
     is never published (publishing-events rules) and never logged; it is stored with the occurrence and shown in the
     notice. Recordings already hold the full screen.
  10. **The seeds stay.** The registry is the safety net behind ADR-0021's seed and the `--add-dir` trust, not a
      replacement.
- **SM-RUN-002, amended:** screen text still never sets a program's status. It may only (a) flag a run
  `blocked_on_dialog`, which only ever withholds automation, and (b) answer an exact registry match that is not on the
  never-answer list, with named keys.
- **Consequences:**
  - A new prompt no longer stalls unattended runs silently: the run shows `blocked_on_dialog`, control and the operators
    get the screen, and Infra can subscribe to `run.dialog_detected`.
  - Risk: a registry entry answers a dialog that only looks like the one it was written for. Mitigations: stable text
    from the harness, a minimum version, the never-answer list first, answers limited to what SpaceMan already
    provisions or the operator configured, one try, and every answer on the run's audit log.
  - Risk: the heuristic misses a dialog with an unusual layout (no cursor glyph, no footer, no numbers). The run then
    behaves as before; the registry and the heuristic grow from the flagged excerpts.
  - Risk: a false flag (something at the bottom of the screen that looks like a dialog). It only withholds safe input
    until a re-read finds it gone (the backoff of decision 7), and an operator sees the excerpt.
  - A secret that wraps across screen lines is not masked by value (values and patterns are matched on the joined
    lines, not across a wrap); known limit.
  - The first answer waits for 10 s of quiet, so a startup dialog costs a run about that much.
  - Not covered yet (follow-ups): a `Notification` hook as a structured signal while a session runs, Codex entries,
    clearing open occurrences when a run ends, an API list of a run's dialogs and the UI badge.

### ADR-0103 — Operator UI: a cross-space Usage page, an itemised Attention list, and settings hubs

- **Status:** Accepted, 2026-11-20 (v0.1.16). Not a security-relevant change: the two new operations are read-only and
  filtered per space by the existing `run:read` rule, no write path, permission or default changes, and nothing
  unreadable is revealed. Builds on the usage ledger (`usage_buckets`), the account windows and the token-first display
  of ADR-0090. Plan: `docs/plans/2026-11-20-usage-overview-settings-ui.md` (§6 draft, §8 decisions). Requirements:
  SM-UI-008, SM-UI-009, SM-UI-010 (addition), and SM-UI-003's evidence changes.
- **Context:**
  - The usage ledger books only Claude Code usage. Codex reports no usage, and Harbor Pilot read-back fills `run_usage`
    but not the buckets. The only usage view is per space (`/spaces/{id}/usage`). There is no cross-space series and no
    cross-account window list, and the Overview shows no usage.
  - `/attention` gives per-space counts and cards but names no item. It largely repeats Needs you, and it does not cover
    runs parked at a usage limit, open account limits, failed account switches or incoming cross-space requests.
  - The sidebar has 24 entries in five groups. Configuration, Integrations and Access are headings, not pages.
- **Decision:**
  1. **Usage page.** `/usage`, in the Work group, named **Usage** (not Spend or Cost: tokens come first and cost appears
     only as "≈ $", ADR-0090). Anyone with `run:read` in at least one space sees it. Rows and totals cover only those
     spaces, and account names show only for accounts bound to them. Ranges are 24 h, 7 d, 30 d and 90 d (90 d on daily
     buckets). Group by space, account, model, role or harness, with filter chips. The state lives in URL search params.
     An Accounts section shows each account's 5-hour and 7-day windows and open limits. A **not counted** note gives,
     per harness, the runs whose usage the ledger does not book (Codex, Harbor Pilot read-back). It is a count, never a
     zero, so unknown is not shown as nothing (SM-REC-005).
  2. **API.** Two read-only operations, both `FilteredRead()` with per-space filtering:
     - `get-usage-series` (`GET /usage/series`): `group_by` is space, account, model, role or harness. Filters are
       optional, repeatable and bounded (at most 50 values each). The aggregation runs in SQL over `usage_buckets`, not
       as a Go fold, because a global range reads every space's rows. It returns `labels` for spaces and accounts the
       caller reads, and `not_counted`.
     - `list-account-windows` (`GET /account-windows`): the latest windows and open usage limits of every account bound to
       a readable space.
     - CLI `spaceman usage all` and `spaceman usage windows`. No migration is planned. A covering index would be migration
       **0069**, and only if the UI-T1 benchmark shows it is needed.
       *Cost, as built (migration 0069):* `ix_usage_buckets_time_cover` holds every column of the WITHOUT ROWID ledger table,
       so it roughly doubles the ledger's size on disk. Its counters are index columns, so every `AddUsageBucket` upsert
       now rewrites one index entry (before, only an insert did). That is fine at ledger volumes (at most one row per
       space, account, role, harness, model and hour, rolled up to days after the hourly retention); a ledger far larger than
       the benchmarked 200k rows would need the index weighed again.
  3. **Overview.** From top to bottom: the top five Attention items, linking to `/attention` with "See all (N)"; a usage
     summary (tokens today and in 7 days, a 14-day sparkline, the top five spaces and models, and a delta against the
     previous period of the same length, tokens only, §8 Q7); an Accounts strip, hidden without accounts; then the
     existing Active runs, Spaces and Nodes. It adds at most three cached requests. The Mini App home is unchanged.
  4. **Attention.** `/attention` stays a route and becomes the full itemised list. It leaves the sidebar, and Overview
     shows its top items. `GET /attention` gains an additive `items[]`: `kind`, `severity` (`act` or `watch`), `space_id`,
     `title`, `since` and a `target`. The server stores no URLs; the web maps a target to a route. There are at most 20
     items per kind, beside the full counts, and the existing counts stay for the Mini App. The new categories are runs
     parked at a usage limit, open account usage limits, failed account switches in the last 24 h, and incoming
     cross-space requests. Each sits behind its existing read permission. Harbor Pilot budget items come only from cached
     status, or are left out. Titles written by agents are untrusted: rendered as plain text and truncated. Pending human
     actions collapse into one row that links to Needs you.
  5. **Settings hubs.** The sidebar becomes:
     - **Work:** Overview, Needs you, Usage, Terminals, Spaces.
     - Then **Configuration**, **Integrations** and **Access**. Each is shown when at least one of its tabs is visible to
       the user. Nodes move under Configuration and API tokens under Access (§8, Q4). That replaces the "Fleet: Nodes"
       line of plan §2.4. Account leaves the sidebar and stays in the user menu.
     - Each hub page shows a `HubTabs` bar of links, with `aria-current` on the active one.
     - **URLs, option A:** every existing page keeps its URL. `/configuration`, `/integrations` and `/access` are entry
       routes that redirect to the first tab the user may see. Nested URLs (option B) are not taken, so UI-T7b is not
       needed. `/settings` is not used, because the Mini App owns it.
  6. **Operator messages (accepted addition, SM-UI-010).** Needs you gets a **Messages** tab (UI-M2): the messages
     addressed to operators across the spaces the caller can read, newest first, open ones by default. It reads the
     cross-space operator inbox `GET /messages` (`list-operator-messages`, `FilteredRead()`, only spaces where the caller
     holds `message:read`, only messages to operators), which its own change adds; it is not one of this ADR's two
     operations. Acknowledge, reply and resolve go through the existing per-space operations. Message bodies are
     agent-written and rendered as untrusted text (SM-UI-005).
- **Alternatives:**
  - Naming the page Spend or Consumption: rejected, a cost-like name, which ADR-0090 avoids.
  - Usage for admins only: rejected. The rule is the one `get-account-usage` already uses (per space, `run:read`).
  - Folding Attention into Overview and redirecting `/attention` to `/`, or keeping it in the sidebar with a count badge:
    rejected. The itemised list stays a route and leaves the sidebar (Q2 a).
  - Nested `/configuration/<tab>` URLs with redirects from the old paths: rejected. It costs redirects for 18 paths and
    the detail routes, with no visible gain over option A.
  - Booking Codex and Harbor Pilot usage into the ledger now: deferred. It needs its own ADR, and the page shows them as
    not counted in the meantime (Q5).
- **Consequences:**
  - Two read operations and two CLI commands. No new permission, and no change to what a person can see beyond the
    per-space rules above. Nothing is relaxed.
  - Usage totals leave out Codex and Harbor Pilot runs until a follow-up ADR books them, and the page says so.
  - Attention items carry agent-written text. It is untrusted and rendered as text (SM-UI-005).
  - Existing URLs, Mini App deep links (`attention`, `needs`), banners and Go redirects (`oidc.go`) keep working.
    Nav-pinning tests (`upgrade-navigation`, `ui-overflow`, `smoke`, `ui-request-budget`) change with the sidebar.
    The hub work (UI-T7) lands before the pages that also edit `nav.ts`, or they are rebased onto it.
  - Migration 0069 is reserved, not used. Requirement rows SM-UI-008, SM-UI-009 and SM-UI-010 stay `todo` until their
    tasks land. SM-UI-003's evidence changes: Attention lists items, not only counts.

### ADR-0104 — A subscription may ingest this installation's own run dialog events (ingest_own) (security-relevant change)

- **Status:** Accepted, 2026-11-20 (v0.1.16). **Security-relevant change:** it relaxes the SM-EVT-016 loop guard "an
  installation never ingests its own events" (ADR-0015, ADR-0049) for one narrow, opt-in case. Migration 0070
  (`event_subscriptions.ingest_own`). Builds on ADR-0049 (automation depth) and ADR-0102 (run dialog events).
  Decision 3's same-space condition is amended by ADR-0106 (fleet scope for an operator-granted space).
- **Context:** ingestion drops every event whose `spaceman-origin` is this installation's `source`
  (`ownEvent`, recorded as `filtered`). So an installation cannot subscribe to its own
  `evt.spaceman.fleet.run.dialog_detected` to raise an inbox item when one of its runs is stopped at a dialog, though
  that is the event's main use. The guard exists because ingestion publishes events of its own (the item's
  `inbox.item.created`, the events of tasks made from it): ingesting those would feed itself.
- **Decision:**
  1. **A per-subscription boolean `ingest_own`** (default false) in the API, the OpenAPI spec (and so the MCP
     catalog, which is built from it) and the CLI (`--ingest-own`). An installation-level allow-list was the
     alternative. The flag was chosen because it is explicit where it acts: the operator turns it on for one
     subscription, it shows on that subscription and its audit records, and every other subscription keeps the old
     behaviour, including one on the same subject.
  2. **A hard-coded subject allow-list.** Create and update accept `ingest_own` only when the subscription's effective
     subject is exactly one of `evt.spaceman.fleet.run.dialog_detected` and `evt.spaceman.fleet.run.dialog_cleared`
     (`events.OwnIngestSubjects`, built from the outbox catalog names). NATS wildcards cannot say `dialog_*`, and
     `evt.spaceman.fleet.run.*` would also cover the run lifecycle, so wildcards are refused. Anything else, such as
     `inbox.*` and `task.*`, is refused with `validation_failed` (HTTP 422): "ingest_own is not allowed for subject
     S: a subscription may ingest this SpaceMan's own events only when its subject is exactly one of
     evt.spaceman.fleet.run.dialog_detected, evt.spaceman.fleet.run.dialog_cleared; events that ingestion can itself
     cause, such as inbox and task events, are never ingested as own". An update is checked against the subject it
     leaves, so a subject change cannot carry the flag off the list. SpaceMan's own dialog answers
     (`run.dialog_answered`) are audit records, not published, so they are not on the list.
  3. **Ingestion checks again, per event.** An own event is admitted only when the subscription's current row has
     `ingest_own`, the event's subject is on the allow-list (whatever the subscription's filter), its `data.space_id`
     equals the subscription's own space (a missing or unreadable one means filtered, so one space never ingests
     another space's dialogs), and its
     `spaceman-depth` is absent or 0. Everything an ingestion causes (the item, tasks made from it, their events)
     carries depth 1 or more (ADR-0049), so an own event about something an ingestion caused is never ingested again,
     even on a subscription forced past the API check. Such an event is recorded as `filtered` with its own detail. Durable and
     core NATS subscriptions use the same check (`admitOwn`).
  4. **Template followers keep the flag.** A subscription that follows a template's latest version moves to a new
     version only when its subject stays the same, and keeps `ingest_own` when it moves.
  5. **Every other guard still applies.** An admitted event goes through the rate limit, `event_depth`, the
     template's filters, deduplication (subscription and event ID) and quarantine like any other. Its item has depth 1.
- **Alternatives considered:**
  - An installation-level allow-list in the configuration: rejected. It is invisible on the subscription, applies to
    every space at once, and needs a restart to change.
  - Allowing `evt.spaceman.fleet.run.*` and filtering per event: rejected. The flag would then sit on a subscription
    whose filter covers subjects it must not ingest.
  - No depth condition, relying on the subject list alone: rejected as a single layer. The depth condition holds even
    if the list is widened by mistake.
- **Consequences:**
  - An operator can turn a run stopped at a dialog into an inbox item in the same installation.
  - Residual: a run carries no automation depth (ADR-0049, LIMITATIONS), so a dialog event of a run working on an
    ingested item still has depth 0. A chain item → control → run → dialog → item is possible. It is not a loop of
    ingestion alone: each step needs a real dialog on a real terminal, each occurrence is published once
    (`dialog_id`) and becomes one item per subscription, and the run, tool-call and budget limits bound control.
  - Evidence (simulated, in-process NATS): `internal/events` `TestOwnDialogEventIngestedOnlyWithOptIn`,
    `TestOwnDialogEventIngestedOnCore`, `TestIngestOwnRefusedOffTheAllowList`, `TestIngestOwnCannotLoop` (the
    item's own event, relayed by the real outbox code, is filtered), `TestIngestOwnSurvivesTemplateFollow`; `internal/app`
    `TestIngestOwnOverHTTP`;
    `internal/store` `TestSubscriptionIngestOwnMigrationFrom0069`. Not yet seen against a real pulsed.
  - The Terraform provider's `ingest_own` attribute is a separate change.

### ADR-0105 — A run moved at a usage limit goes back to its original account when that account has reset (security-relevant change)

- **Status:** Accepted, 2026-11-20 (v0.1.16), the operator's choice "switch back when idle" (option 1). Amends ADR-0090.
  Decision 1 is amended by ADR-0118 (a stand-in chosen by failover at launch also qualifies; restarts go home).
  The core is implemented and tested with simulated evidence only (fleet tests): the decision, the park and resume,
  the setting, the store and the control message. The API, OpenAPI, CLI, web, guide and CHANGELOG are a follow-up
  task. Real two-account evidence stays open as K-17.
- **Security-relevant because:** SpaceMan moves a live run to another credential on a new trigger: time (the original
  account's reset), not the run's own limit report. The target is never chosen by the run: only the account the
  instance was moved away from, while it is an eligible member of the run's pool. The setting is on by default.
- **Context:**
  - ADR-0090 moves a run away from an account that hit its usage limit, by parking it and resuming the same session on
    another account of its pool. Nothing brings it back. The run stays on the stand-in account after the original has
    reset, so it uses up that account too, and the pool's order (the operator's preference) stops applying to it.
  - A move is a restart (Claude Code fixes its token for the life of the process), so going back costs what any switch
    costs: a stop, a `--resume` and an uncached first request. It must never cut into a turn.
- **Decision:**
  1. **Which runs.** Only a run whose current account came from a usage-limit switch: the instance's newest switch
     (rows that `fell_back` or were `cancelled` aside, since they moved nothing) has cause `usage_limit`, is
     `succeeded` or `failed` (the run on the new account exists; a `failed` one was resumed fresh there or waited
     there), and its `to_account_id` is the account the run is launched on now. A run moved by an operator (cause
     `operator`), a run that a switch-back already brought home, a run relaunched on another account since, and a
     gateway-routed (Harbor Pilot) run are never switched back. Run kinds as ADR-0079 parks them (control, worker,
     diagnostic).
  2. **Target: the chain's origin, in one move.** A run moved A to B, then B to C, goes back from C straight to A, never
     to B. The origin is stored on each usage-limit switch (`account_switches.origin_account_id`): the `from` account
     of the first switch of an unbroken chain (the previous switch of the instance is a usage-limit switch whose target is
     this switch's `from`), so no history walk is needed. Why not one hop at a time: the origin is the account the
     operator's configuration chose (the launch's account: the default, the role pool's first, or a named one); the
     intermediate accounts were stand-ins. Going home through them costs two restarts instead of one and two chances to
     flap. A chain that existed before this change gets its last switch's `from` as its origin (one hop), because
     the migration has nothing else to go by.
  3. **When the origin is ready.** The origin has no open usage-limit hold (in any space) whose reset, plus ADR-0079's
     resume slack (2 minutes), is still ahead; a hold with no known reset blocks until it is cleared (evidence, a probe
     or an operator). It must also pass the switch target's own eligibility (`switchTargetTx` with the origin as the
     preferred account, so nothing is duplicated): bound to the space for the harness, enabled, in the role's pool when it
     has one, not held, and through the launch headroom gate when that is on. The pool's other accounts never stand in:
     when the origin isn't eligible the run stays where it is.
  4. **Only between turns.** The run must be live (`running`, wanted running), at an idle point (status `idle` or
     `done`: its turn ended; never `working`, including a program waiting on background tasks, ADR-0100), at no limit
     of its own (then ADR-0090's switch away applies), with a session to resume, no open blocked terminal dialog
     (ADR-0102), no terminal takeover by a person, and no active switch or limit wait of its instance; its space active,
     not relocating, and its node holding the space's lease. Nothing is armed and nothing waits for an idle point: the
     decision and the park happen in the same transaction that sees the idle point, so a busy run is never interrupted
     for it. It is checked at each idle report, by the limit-wait job when the origin's reset plus slack passes, and by
     that job at most every 10 minutes while a run qualifies otherwise (a cleared hold, a pool or headroom change).
  5. **How.** A switch row with cause `switch_back` (from the current account to the origin, `origin_account_id` the
     origin, no limit kind), parked at once with a limit wait of cause `switch_back` due now on the origin, and the run
     stopped. The limit-wait job resumes it as ADR-0090 does: a new run of the same instance, `--resume` of its session,
     the task re-pointed, and a fixed note: SpaceMan moved the session back to its original account, whose usage limit
     has reset; continue, or keep waiting if it was waiting. The claim transaction checks the origin again: if it is no
     longer eligible (limited meanwhile, taken out of the pool, failover or switch-back turned off), the switch falls back
     and the run resumes at once on the account it was on, with a note saying it was not moved. The new run's first turn
     marks the switch `succeeded`; a resume that ends before one gets ADR-0079's fresh retry on the origin and the switch
     is `failed`; a limit on the origin at once fails it, and ADR-0090's switch away applies.
  6. **Setting.** Space limit `usage_limit_switch_back` (0 or 1, default 1), next to the other usage-limit limits, with
     installation default, per-space override and audit like them. It applies only while `usage_limit_failover` is on
     (failover off means SpaceMan moves no run between accounts). Turning it off starts no new switch-back; one already
     parked resumes on the account the run was on. No column: limits are key-value.
  7. **No flapping.** At most one switch-back per instance in 6 hours (longer than a five-hour window), counted from its
     newest switch-back that moved or was set to move the run, including one that fell back at the claim (decision 5): it had
     already stopped the run, which restarted where it was. Switch-backs, those included, count toward
     `usage_limit_switch_max_per_day`, and none starts when that budget is spent. If the origin limits again, the
     ordinary ADR-0090 switch away applies and starts a new chain at the origin.
  8. **Recorded like any switch.** The `account_switches` row (cause `switch_back`) with its change records; audit
     `account.switch_started` … `account.switch_succeeded` with `cause` in the details; outbox
     `fleet.account_switch.started` and `fleet.account_switch.completed`, whose payload gains `cause`; metric
     `spaceman_account_switches_total` gains a bounded `cause` label (`usage_limit`, `switch_back`); control gets
     one message per switch-back at its resume (dedup `account-switch:` plus the switch ID). People are not told.
  9. **Store.** Migration 0071 rebuilds `account_switches` (SQLite can't alter a CHECK) to allow the cause
     `switch_back` and add `origin_account_id`, backfilled with `from_account_id` for usage-limit rows. Forward-only.
- **Rejected:**
  - Switching back at once at the reset, interrupting a turn: the operator chose idle only.
  - Switching back along the chain one hop at a time: see decision 2.
  - Letting the pool's order pick (any better-ranked account): that is a pre-emptive switch, which ADR-0090 decision 4
    rules out; only the account a limit moved the run away from comes back.
- **Consequences:** A run that sits idle for long goes home within 10 minutes of its origin becoming eligible, and at
  the reset when that is the last thing missing. Idle control and workers waiting for a reply get one extra turn (the
  note) on the origin. An idle point reported just before the program starts another turn (a notice typed in) can still
  have that turn interrupted by the stop; the session is resumed, as with ADR-0090's idle point.
- **Known inconsistency, left as is:** the takeover check here (`GetActiveTakeover`, which does not look at the expiry)
  and the idle-point code's `activeTakeover(now)` (which ignores an expired takeover) can disagree for a takeover that
  has expired but not been ended: it keeps a switch-back from starting until the takeover is ended. That errs on the
  side of not moving the run; it is not changed here.

### ADR-0106 — One operations space may ingest every space's run dialog events (fleet-scoped ingest_own) (security-relevant change)

- **Status:** Accepted, 2026-11-21 (v0.1.17). Amends ADR-0104 decision 3. **Security-relevant change:** it relaxes
  ADR-0104's "one space never ingests another space's run dialogs" for a space an installation administrator names.
  Migration 0072 (`event_subscriptions.ingest_own_scope`, `event_fleet_scope_grants`). Simulated evidence only.
- **Context:** an installation that runs an operations space (one whose agents look after the other spaces) wants a run
  stopped at a dialog anywhere to become an item in that space. ADR-0104 admits an own dialog event only when its
  `data.space_id` is the subscription's space, so each space would need a subscription of its own, and the operations
  space never sees the others. Letting a subscription say "every space" on its own would let any space operator (or an
  agent holding a space token through the SpaceMan MCP, where `create-subscription` is a write tool) watch every other
  space's runs. The widening must be the installation's decision, not the space's.
- **Decision:**
  1. **An operator-level grant per space.** A new table `event_fleet_scope_grants` (space ID, reason, who, when)
     names the spaces that may use fleet scope. It is managed by four operations, `list-`/`get-event-fleet-scope-grants`
     (`system:read`) and `put-`/`delete-event-fleet-scope-grant` (`PUT`/`DELETE /event-fleet-scope-grants/{space_id}`,
     `system:write` with step-up). `system:write` is a global-only permission, so a space's own roles (admin
     included) never reach it. Step-up keeps the writes out of the SpaceMan MCP and Telegram (AutoExcluded, ADR-0063,
     ADR-0083): no agent and no chat can grant it; a person in a browser with a fresh second factor, or an API token of
     an installation administrator (Terraform), can. `PUT` is idempotent (granting again replaces the reason) and
     `DELETE` of a missing grant is 404: the shape a Terraform resource keyed by space ID needs. Grants and revocations
     are audited (`event_fleet_scope.granted`, `event_fleet_scope.revoked`, the latter with the number of fleet-scoped
     subscriptions left). Purging the space deletes its grant (foreign key, cascade).
  2. **A subscription opts in with `ingest_own_scope`.** `space` (default, every existing subscription) or `fleet`, in
     the API, OpenAPI (and so the MCP catalog) and the CLI (`--ingest-own-scope`). `fleet` is accepted only with
     `ingest_own` on and while the subscription's space holds a grant, checked in the transaction that writes it:
     otherwise create and update are refused (`forbidden`, HTTP 403, "this space holds no fleet-scope grant"; an
     unknown value or fleet without `ingest_own` is `validation_failed`). An update is checked against the state it
     leaves and the grant as it is now, so after a revocation a subscription that keeps `fleet` cannot be updated until
     it goes back to `space`. Turning `ingest_own` off returns the scope to `space`. A template follower keeps its scope
     when it moves to a new version.
  3. **Admission reads the grant per event and fails closed.** For an own event of another space, `admitOwn` admits it
     only when the subscription's current row has `ingest_own` and `ingest_own_scope = fleet` and the space's grant
     exists at that moment. A revoked grant applies to the next event: other spaces' dialog events are filtered with
     their own detail ("ingest_own_scope is fleet but this space holds no fleet-scope grant"), while the space's own
     dialog events are still admitted, as with `space`. Every ADR-0104 condition still holds, unchanged: the subject is
     exactly one of the two dialog subjects (whatever the subscription's filter), `data.space_id` must be readable, and
     `spaceman-depth` must be absent or 0. Durable and core subscriptions share the check.
  4. **No widening of payload.** A run dialog event carries the run's identity (space, run, node, kind, role, harness,
     instance, lease generation), the occurrence (`dialog_id`), the registry entry (`dialog`), the `signal`, the
     harness version and the times; no screen text (ADR-0102). A fleet-scoped subscription ingests the data reduced to
     `space_id`, `run_id`, `dialog_id`, `dialog`, `signal`, `detected_at` and `cleared_at`: what identifies the space,
     the run and the dialog, and when. Node, role, harness, instance, lease generation and harness version describe how
     another space runs and stay out of the operations space's inbox (and of what its agents read). The reduction
     applies to every event such a subscription admits, its own space's too, so its template sees one shape. Nothing
     is added to the published events.
- **Alternatives considered:**
  - A configuration setting (a list of space IDs in the config file): rejected. It needs a restart to change, is
    invisible in the API, and a Terraform provider cannot manage it.
  - A row in the generic `settings` key/value table: rejected. It holds internal markers, has no API, and a JSON list
    in one value has no per-space audit trail, no foreign key (a purged space would leave a stale ID) and no shape for
    one Terraform resource per space.
  - A field on the space (`spaces.fleet_events`), set through the space update: rejected. `update-space` is a space
    write (`space:write`, operators of the space), so the field would need its own global-only check inside a
    space-scoped operation; a separate global resource keeps the authorization rule in the rule table (Casbin), where
    it belongs.
  - Letting a granted space's subscriptions see every space without an opt-in on the subscription: rejected. The
    grant says the space may; each subscription still says it does, which shows on the subscription and its audit
    records.
  - Revoking by flipping the subscriptions back to `space`: rejected. Admission must fail closed on its own (a grant row
    deleted by a restore, a migration or by hand), so the check is per event; leaving the setting visible tells the
    operator what stopped.
- **Consequences:**
  - An installation administrator can let one operations space turn every space's stopped runs into its items, with
    one grant and one subscription, and take it back with one call that applies to the next event.
  - Threat notes. (a) A space cannot grant itself: the grant needs a global-only permission and step-up, and
    subscriptions only read it. (b) An agent cannot widen reach: grant writes are excluded from the SpaceMan MCP; an
    agent with a space token can create a fleet-scoped subscription only in a space an administrator already granted.
    (c) No new loop: the subjects and depth rule are ADR-0104's, and an item in the operations space publishes inbox
    events (depth 1) that are never on the list. A run the operations space starts for an item can stop at a dialog
    of its own: one new item per real dialog, as ADR-0104 notes. (d) Disclosure is limited to the identifying fields
    above; the dialog's screen text stays in the run's own space. (e) A quarantined fleet event that an operator
    reprocesses later is not checked against the grant again: reprocessing is a person's action in the operations
    space on data it already holds, and it holds only the reduced fields. (f) Admission looks at the grant as it is
    when an event is handled, not when it was published: a replay of a granted space's fleet-scoped durable
    subscription delivers other spaces' dialog events from before the grant, as far back as the stream keeps them.
    That is what a replay is for, and it needs `replay:execute` and is audited (SM-EVT-007). (g) Archiving a space
    does not revoke its grant (a grant for an archived space is refused); revoke it explicitly when the operations
    space changes. (h) Anyone allowed to publish the dialog subjects with this installation's origin header can forge
    items that look like they come from any space; that trust is one ADR-0104 implies. Fleet scope does not change that
    trust, but a fleet-scoped subscription lets such a forged item name any space, not only the subscriber's own.
  - The CLI's `subscription update` does not resend the stored `ingest_own_scope` (it is dropped from the merged
    body like `custom` and `start`), so `--ingest-own=false` alone returns a fleet subscription to `space`; after a
    revocation, an update still needs `--ingest-own-scope space` (decision 2).
  - Evidence (simulated, in-process NATS): `internal/events` `TestFleetScopeAdmitsOtherSpaceDialog` (durable and core,
    both subjects, reduced data, depth 0 still enforced, a space-scoped subscription still filters),
    `TestFleetScopeRefusedWithoutGrant`, `TestFleetScopeOtherSubjectsRefused` (a forced wildcard subscription with
    fleet scope still admits only the dialog subjects), `TestFleetScopeRevocationFailsClosed`,
    `TestFleetScopeSurvivesTemplateFollow`, `TestFleetData`; `internal/app` `TestFleetScopeOverHTTP` (a space admin
    can neither grant nor claim fleet scope; step-up rules); `internal/store` `TestFleetScopeMigrationFrom0071`. Not
    yet seen against a real pulsed.
  - The Terraform provider's `ingest_own_scope` attribute and grant resource are a separate change. The web UI does not
    show the scope or the grants yet; the API and CLI do.
### ADR-0107 — Worktree lifecycle: one safe removal path, auto-prune, a control-led cleanup and cheaper repository reports (security-relevant change)

- **Status:** Accepted, 2026-11-21 (v0.1.17). Decisions 1 to 6 and 9 (v0.1.28) are implemented; decisions 7 and 8 are follow-ups.
  Decisions 1, 2 and 6 are implemented and tested against temporary repositories (`internal/agent`:
  `TestRemoveWorktreeSafely*`, `TestLaunchRefusedOntoAClaimedWorktree`,
  `TestLaunchRefusedOntoWorktreeClaimedAfterRecord`, `TestRepoReportWorktreeStatus*`). The node half of decision 4
  (WL-1, protocol minor 16): the `space.worktree.remove` command runs `removeWorktree` and the node answers with a
  `worktree.removed` report carrying the result or the refusal code (`internal/agent` `TestWorktreeRemoveCommand*`,
  `internal/proto` `TestWorktreeRemoveMessages`, `internal/fleet` `TestWorktreeRemovedReport`,
  `TestWorktreeRemoveKeyOnWireOnly`, simulated). Its limit `worktree_retention_days` (WL-3): default 0, 0–36500,
  per-space override, changed with `retention:write` (`TestWorktreeRetentionLimitOverHTTP`,
  `TestWorktreeRetentionLimitNeedsRetentionWrite`; clearing a space's override falls back to the installation default,
  `internal/limits` `TestClearingAnOverrideFallsBackToTheDefault`). Central queues the command for control (WL-2): the
  `internal/worktrees` service queues `space.worktree.remove` after refusing a node below minor 16 or a worktree a
  live run holds, keeps every request and every answer as an audit event of the target `worktree_removal`, and
  surfaces the result or the refusal code verbatim; the control tools are `spaceman_worktrees_list`,
  `spaceman_worktree_remove` and `spaceman_worktrees_prune` (`internal/worktrees` `TestWorktreesList`,
  `TestRemoveHappyPath`, `TestRemoveRefusalCodesPassThrough`, `TestRemoveRefusedForLiveRun`, `TestRemoveRefusals`,
  `TestRemoveRefusedRelocatingAndStaleReport`, `TestOnRemovedIgnoresMismatches`, `TestWorktreeToolsControlOnly`,
  `TestWorktreeRemoveTool`, `TestWorktreesPrune`, `TestWorktreesPruneLimit`, simulated). In WL-2 the listing shows the
  owning run's activity as the last change (the node's report carries no folder times), pushed as of the last fetch
  from the report's branch counts, and a pull request state of always `unknown`. `spaceman_worktrees_prune` is scoped
  to what the node offers: it removes finished work worktree by worktree through `space.worktree.remove` (whose
  removal already prunes stale entries), not a separate stale-only `git worktree prune`; it is control-only, needs an
  explicit `apply`, removes at most 25 per call and ignores `worktree_retention_days`. The tool ignores the limit; the
  daily retention pass reads it (WL-4, implemented): for each space with `worktree_retention_days` above 0,
  `worktrees.Service.PruneSpace` takes the worktrees SpaceMan created whose owning run has ended and whose tasks (a
  run can have several) are all done or cancelled, each with a finish time, at least that many days after the later of
  the run's end and the tasks' latest `finished_at`. It orders them by that time, oldest first, with the ones whose
  last removal was refused at their current HEAD last (the HEAD the node reported, or for a refusal that carries none
  the HEAD the listing showed when the removal was requested, kept in the request's audit event when it is at most 64
  bytes, as the node's answer is validated; only answers of the last max(30, 4 x days) days, newest 5000, are read),
  and calls the same `Request` method for each (so central refuses a live run, the node checks again and nothing is
  forced). Owners that cannot be resolved (older than the listing's 1000-run window), failed or open tasks, unowned
  worktrees and a limit of 0 are never touched. The step is bounded (`retention.WorktreeBatchPerSpace` 10 removals per
  space, `WorktreeBatchPerPass` 50 per pass; the next daily pass continues, and each pass starts at the space after
  the one where the last pass spent the whole batch), waits at most 30 seconds per space for the nodes' answers (an
  unanswered one stays pending in the audit log), skips a space whose node is below minor 16, not connected or
  relocating, and counts the removed worktrees under `worktrees` in the pass's `deleted` counts (`internal/worktrees`
  `TestPruneSpace*`, including `TestPruneSpaceRefusalWindow` (a refusal older than the window counts as fresh) and
  `TestRequestAuditRecordsHeadOnlyWhenShort`; `internal/retention` `TestPassPrunesWorktreesOnlyWhenEnabled`,
  `TestPassBoundsWorktreePrune`, `TestPassWorktreePruneErrorContinues`, simulated). The scheduled message of decision
  5 (WL-5) is implemented as described there (`internal/worktrees` `TestNotifyCleanup*`, `TestCleanupKey`;
  `internal/retention` `TestPassNotifiesWorktreeCleanupUnlessOptedOut`, `TestPassWorktreeCleanupNoticeErrorContinues`;
  `internal/limits` `TestWorktreeCleanupMessageLimit`; `internal/config` `TestWorktreeCleanupMessageLimitConfig`,
  simulated). Decisions 7 and 8 are the design for follow-up tasks.
- **Security-relevant because:** for the first time SpaceMan deletes files a run wrote in the space folder. SM-REPO-006
  ("SpaceMan never silently resets, commits, pushes or deletes source changes") is kept by what may be deleted: only a
  worktree with no change of its own, whose HEAD the remote has (so it can be checked out again from the branch, which
  is kept), and no run uses. A worktree with anything that exists only on the node is refused, whoever asks.
- **Context:**
  - Every worker launched with a repository gets its own worktree (SM-REPO-002, `prepareWorktree`), reused while its
    branch is in use and never removed afterwards (site guide, Repositories, Limitations). On a busy installation most
    worktrees belong to finished tasks; each holds a full checkout (and often build output), so they become the
    largest use of disk on the node.
  - Repository reports (`space.repos.sync`, `inspectRepo`) run `git status` in every worktree of every repository,
    so the report's cost grows with the finished worktrees nobody looks at any more.
  - Worktrees also exist that no run created: made by hand by a person or by an agent's own shell, inside or outside
    the space's `worktrees/` folder.
- **Decision:**
  1. **One removal path.** Every removal of a worktree, whoever asks (an agent tool, the scheduled cleanup, the
     auto-prune), goes through the node's `removeWorktreeSafely` (`internal/agent/worktree_remove.go`). It removes the
     folder `worktrees/<name>` of the space only after all of these hold, and otherwise refuses with a stable code and
     leaves everything as it was:
     - **Place** (`invalid`, `outside`, `not_worktree`, `locked`): the repository is a configured repository's main
       folder (`validRepoPath`, no symlinked parent); the name is one path element; the space's `worktrees` folder and
       the worktree folder are real folders, not symlinks, and the worktree's resolved path is directly inside the
       resolved `worktrees` folder; git lists it as one of that repository's linked worktrees (never the main one) and
       not locked. A worktree outside `worktrees/` is never removed by SpaceMan; it is only reported.
     - **Remote** (`no_remote`, `fetch_failed`): the repository's configured URL (with its SpaceMan key, ADR-0044) is
       fetched (as a sync fetches: tracking refs only, nothing pruned), so the remote's commits are in the repository,
       and then asked for its branches (`git ls-remote --heads`). Only the commits the remote itself lists count:
       refs in the repository (tracking refs, symbolic refs) are agent-writable and never vouch for a commit, and a
       branch deleted on the remote stops counting at once. The URL in the repository's own configuration is never used
       (agents can change it), so an unconfigured repository's worktrees are never removed by this path. A failed
       fetch or listing refuses: whether the remote has the work is then not known.
     - **No run** (`live_run`): no live or launching run of the space works in the worktree, in a folder inside it or
       in a folder that contains it (decision 2). A live run whose work folder is not recorded, or recorded as anything
       but an absolute path, counts as using every worktree.
     - **Clean** (`dirty`, `untracked`): no staged change (`diff-index --cached HEAD`); no tracked file whose content
       differs from HEAD, hashed through a temporary index read from HEAD, so neither the index's cached stat data (an
       edit within the same second) nor repository configuration (`core.trustctime`, `core.checkStat`) can hide an
       edit (the checks also force `core.ignoreCase=false`, `core.fileMode=true` and `core.commitGraph=false`: a
       commit-graph file is agent-writable and can misreport ancestry); no tracked file git was
       told not to look at (assume-unchanged, skip-worktree, sparse checkout: their edits are hidden from `git status`
       and from `git worktree remove`); no untracked file, judged by the tree's `.gitignore` files only (the
       repository's `info/exclude` and `core.excludesFile` are agent-writable and could hide anything, and an
       untracked `.gitignore` is itself untracked work, even when it ignores itself); and no git
       repository anywhere below the top, ignored or not. Files a committed `.gitignore` ignores (build output, but
       also a local `.env`) are not work SpaceMan can judge, and go with the folder: that is stated in the user guide.
     - **Pushed** (`unpushed`): HEAD is a commit and `git rev-list HEAD --not <the remote's branch tips>` is empty.
       History is read without replace refs (`GIT_NO_REPLACE_OBJECTS`), and a repository with `info/grafts` is
       refused: both are agent-writable ways to make a commit look like an ancestor of another. Right before the
       removal HEAD and the folder's resolved path are read again and must not have changed.
     - Any git error refuses (`git_error`): unsure means not removed.

     Then `git worktree remove <path>` (never `--force`; git refuses an unclean or locked worktree by itself, a
     second check) and `git worktree prune` (`git worktree remove` already deletes the worktree's own administrative
     files; the prune only drops stale entries of other worktrees whose folders are gone, which keeps the repository's
     worktree list true, and its failure does not undo the removal). The branch is kept: a removal deletes a checkout, never a ref, so a later
     launch on that branch gets a fresh worktree at the same commit.
  2. **No race with a launch.** A launch takes the space's worktree lock (`worktreeLock`) before it prepares its
     worktree and holds it until it has written its run's work folder (`runs/<run>/workdir`, the resolved path) next to
     the journal; it holds it inside the space's guard lock, so anything that holds the worktree lock for long stalls
     every launch of the space. A removal therefore never holds that lock across its slow work (a clean check reads
     the whole tree and can take minutes). The lock is held only to *claim* the worktree: under it the removal checks
     that no live or launching run uses the worktree and marks its resolved path as being removed (`claimWorktree`),
     then lets go. A launch checks the mark under the same lock, before it prepares its worktree and again before it
     records its folder, and a launch onto a marked worktree, into a folder in it, or into a folder that contains it
     fails clearly ("launch again when that is done") instead of starting or waiting. The launch's work folder and the mark are
     compared in one canonical form (`resolvedWork`, shared with the record: the folder resolved through symlinks, or its
     deepest existing parent resolved with the rest joined on), so a symlink in the space folder cannot name the marked
     folder differently, and the in-use and mark checks also compare the folders themselves (`os.SameFile`, at each
     existing level) so a path that differs only by case on a case-insensitive filesystem is still recognised. That
     case-insensitive path is not exercised by a test (the test node's filesystem is case-sensitive); the symlink
     equivalent is. Launches elsewhere in the space
     are not delayed. The fetch also runs before the claim, without the lock (fresher refs only make the check
     stricter). The clean and pushed checks, the final re-read of the folder and HEAD, and the removal then run under
     the mark, and the mark is released when the removal ends, whatever its outcome. So a launch either finishes looking
     at the worktree before the claim (and the claim sees its run) or starts after the removal (and `prepareWorktree`
     checks the kept branch out again), or is refused for the length of the removal. A run that is journaled but has not
     recorded its folder yet (still launching), or that an older agent launched, blocks every removal in its space
     until it ends. Two removals of one worktree are refused (`locked`). What this cannot cover is a process SpaceMan
     did not start (a person's shell) writing in the worktree during the removal: git's own clean check catches a new
     or changed file, the HEAD re-read catches most commits, and a commit made on the branch moves the kept branch
     ref; only a commit on a detached HEAD in the last instant would be left to git's garbage collection. The mark also
     knows only the folder each run launched in: a run that works in another worktree through its own shell is not
     seen. Only clean, pushed work can be removed under it, so that disrupts the run but loses nothing. Known limit:
     the operating system resolves the folder a run's process starts in when it execs the harness, after the launch's
     last check and record; a symlink in the space folder swapped in that remaining window can still start a process
     in a worktree a removal claims later. The same holds: only clean, pushed work is ever removed, so it disrupts
     that run and loses nothing. Lock order: a
     launch holds the space's guard lock, then the worktree lock; a removal takes the repository lock only around its
     fetch, the worktree lock only inside the claim, and never the guard lock. Callers of the removal must hold
     neither. Alternative considered: a bounded wait for the lock in the launch (fail after a few seconds). It keeps
     the long hold and turns every big removal into failed launches of other branches, so it was not chosen.
  3. **How a worktree is judged.** Central joins the node's report with its own records: the newest run launched with
     that repository and branch is the worktree's owning run, and that run's task (if any) its owning task. A worktree
     with no such run (made by hand, or by an agent's shell) is **unowned**: it is listed with its state, never
     auto-pruned, and removed only when control (or a person) asks for that one worktree, through the same core. What
     is shown per worktree: path, branch, HEAD, owning run and task with their states, the time of the last change
     (the newest of the worktree's index, HEAD and folder times), dirty and untracked counts, and whether HEAD was
     reachable from the remote's branches as the remote listed them at the last check (informational: a removal always
     checks again, and the repository's own refs never vouch, decision 1). A pull request's state is shown only when SpaceMan
     already has it from events it receives; no forge API is called per worktree.
  4. **Auto-prune (follow-up).** A space limit `worktree_retention_days` (0: never, the default; installation default
     and per-space override like the retention limits, ADR-0045). The daily retention pass picks worktrees whose
     owning run has ended and whose tasks are all done or cancelled, at least that many days after the later of the
     run's end and the tasks' latest finish time (a task without one keeps the worktree), with no live run on the
     branch, and queues a node command (`space.worktree.remove`, a protocol minor bump) per worktree, bounded per pass.
     The node answers with the result or the refusal code; a refused worktree is shown in the repository report and
     tried again only on a later pass. Unowned worktrees and worktrees of failed tasks are never auto-pruned.
  5. **Scheduled cleanup through control (implemented, WL-5; the tools by WL-2).** Agent tools for control:
     `spaceman_worktrees_list` (decision 3, from the latest report), `spaceman_worktree_remove` (one worktree, through
     the core, answering with the result or the refusal code and reason) and `spaceman_worktrees_prune`. "Prune" here
     means the control tool that removes up to 25 finished worktrees per call (owning task done or cancelled, owning
     run ended) through the safe path of decision 1, one `space.worktree.remove` per worktree: it is control-only,
     removes nothing without an explicit `apply`, does not read `worktree_retention_days` (only the automatic pass of
     decision 4, WL-4, reads that limit) and the node checks every worktree again. It is not `git worktree prune`; the
     node's removal already drops stale entries.
     **The scheduled message (implemented, WL-5):** the daily retention pass, for each space whose limit
     `worktree_cleanup_message_days` is above 0 (off by default, 0, opt-in: set 7 for a weekly message; the installation default is
     `limits.worktree_cleanup_message_days`; no schema change), asks `worktrees.Service.NotifyCleanup` to send the
     space's control one system notification asking it to tidy its repositories with these tools. The dedup key is
     `worktree-cleanup:<days>d:<n>`, with n the number of whole periods since the Unix epoch, so a second pass, a
     restart or a second central sends one message per period at most (the key is checked with one read before
     the listing is computed, so a space that has its message costs the daily pass one read, and a space whose node
     reported no worktree only the repository report read). It is sent only to active spaces and is skipped when the
     space has no finished worktree (one whose last removal the node refused at its current HEAD, found with the
     same lookup the automatic pass orders by, is not counted) or its report is from an earlier node (nothing to tidy); it is retried on the next
     daily pass in the same period. It is work waiting for control, so with `control_autostart` on it starts the
     space's control when none is running; a space keeps the limit at 0 where that is unwanted.
     The summary comes from one `List` (the node's last report joined with the newest 1000 runs): worktrees in total,
     finished ones (what `spaceman_worktrees_prune` would try), the oldest finished one's age in days, and worktrees
     no run created. It names no worktree, branch or path and does not say what was refused before (that would need
     the audit log). Periods are aligned to the Unix epoch, not to when the limit was set; changing the period starts
     a new key series, so a change can send one message early. Control judges; nothing is removed by the message
     itself.
  6. **Cheaper repository reports (implemented, WL-6).** `inspectRepo` skips `git status` in a worktree whose last change
     (decision 3) is older than a cut-off (7 days by default) when the previous report has counts for it, and reports
     the previous counts with the time they were taken. At most a bounded number of `git status` calls run per report,
     the oldest checked first. Removal never relies on these counts: it checks live (decision 1).
  7. **Merged local branches (follow-up, separate).** Branches stay after their worktree goes. A later tool may list
     local branches with no worktree whose tip the remote's tracking refs contain, and delete one with `git branch -d`
     (which refuses an unmerged branch) only when it is also not checked out anywhere. Not part of any removal above.
  8. **Stale scratch folders (follow-up, separate).** Temporary folders a harness creates per session live outside the
     space folder. A node sweep may remove those it can attribute to a run that ended longer ago than the retention,
     and only those; it never removes a folder it cannot attribute.
  9. **Removals of one repository share a fetch (implemented, v0.1.28).** A space's removals used to run one full fetch
     and one `ls-remote` each, one after another under the space's repository lock, so a batch of about 80 queued
     removals drained at about 10 an hour while the disk filled. Now the fetch is shared: per space, repository folder
     and configured URL, at most one removal fetch runs at a time, and a fetch that succeeded and started at most
     `removalFetchFresh` (60 s) before a removal asked counts for it, whether it is still running (the removal waits for
     it) or done. A failed fetch counts only for the removals that waited on it (they are refused `fetch_failed`); the
     next removal fetches again. The listing is not reused across time: every removal gets a `git ls-remote --heads`
     that started after it asked (removals waiting together share one, which still started after each of them asked),
     so the commits that vouch for the work are as current as before, and a branch deleted or rewritten on the remote
     stops counting at once, as decision 1 says. The listing no longer runs under the repository lock (it does not
     touch the repository). When the listing names a commit the repository lacks (pushed after the shared fetch), the
     removal waits for a fetch that started after its listing did; if that fetch fails the removal is refused
     (`fetch_failed`), and a commit still missing makes the history check fail (`git_error`), as before. This is not a
     relaxation: the fetch only brings objects, and an object never vouches for anything by being in the repository;
     only the remote's own listing does, and it is never older than the removal. Removals that reach the end together
     run the final re-read, `git worktree remove` and `git worktree prune` one at a time per repository, so a prune
     never runs beside another removal of the same repository. The other checks run side by side, as before. Tested
     (simulated, temporary repositories and a git wrapper that counts fetches and listings): `internal/agent`
     `TestRemoveWorktreeBatchSharesOneFetch` (eight concurrent removals, one fetch, the unpushed and dirty ones still
     refused), `TestRemoveWorktreeStaleFetchIsRedone`, `TestRemoveWorktreeSharedFetchFailsClosed` (never pushed, a
     branch deleted after the shared fetch, a commit pushed after it with the second fetch failing, succeeding without
     the commit and bringing it, and a failed fetch not shared), `TestRemoteFlightWaiterContextEnds`.
- **Rejected:**
  - Sharing the remote's branch list for the freshness window too: within it a branch deleted or force-pushed on the
    remote would still vouch for work, which decision 1 rules out. The listing is cheap next to the fetch.
  - `git worktree remove --force` or deleting the folder directly: both lose work git would have refused to drop.
  - Removing by age alone, or because a pull request was merged: a squash or rebase merge leaves the worktree's own
    commits off the remote, which the pushed check correctly refuses; work that matters may exist only there.
  - Trusting the repository's own remote URL: an agent can point it at a repository that "has" any commit.
  - Asking a forge for pull request state per worktree: too slow for hundreds of worktrees and needs credentials.
  - Removing from central: central has no access to the node's files; the node must check and remove in one place.
- **Consequences:** Finished worktrees can be removed without losing anything that exists only on the node. A worktree
  whose last commits were never pushed, or whose branch was deleted on the remote after a squash merge, stays until a
  person or control pushes or discards that work deliberately. Every launch now writes one small file in its run
  directory.

### ADR-0108 — Node connection events: fleet.node.disconnected after a grace, fleet.node.connected on recovery (security-relevant change)

- **Status:** Accepted, 2026-11-28 (v0.1.20). Amends ADR-0104 (the `ingest_own` allow-list) and ADR-0106 (what fleet
  scope admits). **Security-relevant change:** it adds two subjects to the `ingest_own` allow-list, so a subscription
  can ingest them. Migration 0073 (`nodes.offline_reported_at`). Simulated evidence only (fake clock, in-process
  hub over WebSocket).
- **Context:** a node agent that disconnects is visible only in the pull-only `GET /attention` list. A host offline
  for days told nobody. The outbox catalog had no node events, and every catalog payload belonged to exactly one space
  (`Payload.spaceID()`, stored as `event_outbox.space_id`). A node is not a space: several spaces, or none, can be
  pinned to it.
- **Decision:**
  1. **Two catalog events, version 1.** `fleet.node.disconnected` (`evt.spaceman.fleet.node.disconnected`) and
     `fleet.node.connected` (`…connected`). Payload: `node_id`, `name`, `labels`, `spaces` (the spaces pinned to the
     node, archived ones left out, each as `space_id` and `slug`, which are identifiers), `last_seen_at`,
     `disconnected_at`, and for `connected` also `connected_at`. Never the node's address, description, capabilities
     or a space's name. Correlation: the node ID.
  2. **Node events are installation-wide.** `spaceID()` returns `""` for them, the column's default, so
     `event_outbox.space_id` is empty. Nothing reads that column to route or authorize (it is stored only), so the
     contract becomes: a payload names its space, or `""` for an installation-wide event, which says which spaces it
     concerns in its data. Only node events use `""`; the catalog test enforces that.
  3. **A grace before `disconnected`.** It starts in `Hub.onDisconnect` for the node's newest connection only, and lasts
     `nodes.offline_event_grace` (default 2 minutes, 1 s to 24 h). A reconnect within it publishes nothing. The wait
     remembers the connection's sequence number; the report's transaction (`fleet.node_offline`) publishes only if no
     newer connection has begun its `fleet.node_connect` transaction since, the node is `active` and it was not
     reported yet. Write transactions are serialized and `fleet.node_connect` records the newest connection in its own
     transaction, so a report and a reconnect cannot interleave: the reconnect comes first (no report) or the report
     does (the reconnect then publishes the recovery). A connection replaced by a newer one starts no wait.
  4. **`connected` only after a published `disconnected`.** Whether a node was reported is stored
     (`nodes.offline_reported_at`): set in the report's transaction with its outbox row, cleared in
     `fleet.node_connect` with the `connected` row. Routine reconnects publish nothing.
  5. **Central restart.** The first deadline round after a start waits for every `active` node that is not reported, as
     if it had disconnected at the start; one that does not connect within the grace is reported once. A node reported
     before the restart is not reported again; its next connection publishes `connected`. `disconnected_at` is the
     recorded end of its last connection, or its last-seen time when central stopped without recording one.
  6. **No timers of the hub's own.** The waits are in memory (`Hub.offline`) and run as one deadline of central's
     deadline loop (`NextNodeOffline`, `NodeOfflineDue`), driven by the injected clock. `Hub.Shutdown` drops the waits,
     no wait starts and no report runs after it, and a report in progress is connection work that Shutdown waits for.
  7. **`ingest_own` admits them.** Node connection events cannot be caused by ingestion and carry no depth, so they
     join the allow-list. With scope `space`, a node event counts as the subscription's space's when that space is in
     its `spaces` (pinned to the node), and the ingested data keeps only that entry of `spaces`, so the ids and slugs of
     the node's other spaces never reach it; with scope `fleet` and the grant, every node's events are admitted with all
     their fields, since they describe the node, not how other spaces run. Depth 0, the per-event grant check and
     fail-closed revocation are unchanged.
- **Rejected:**
  - Publishing at every disconnect: agent upgrades and network blips would be noise.
  - One event per pinned space: an installation-wide fact would be counted once per space, and a node with no space would
    never be reported.
  - Keeping "reported" in memory: a restart while a node is down would report it again and lose its recovery.
  - A `time.AfterFunc` per node: it needs its own shutdown and leak handling, and fake-clock tests would need a timer
    abstraction that the deadline loop already provides.
- **Consequences:** an outage longer than the grace is published once and its recovery once. An outage shorter than the
  grace, or one that ends while central is down and before its grace after the start, is not published. The per-node
  connected gauge `spaceman_node_connected{node}` builds on the same connect and disconnect points (`Hub.run`,
  `onDisconnect`): set to 1 on connect and 0 when the node's current connection ends (no grace), its series removed
  when the node is revoked or no longer exists. The node ID is its only label, bounded by the enrolled nodes. The
  first start after the upgrade reports every active node that is already down, once its grace has passed.

### ADR-0109 — Agents upload files from their own folders: spaceman_attachment_upload, staged by the node agent (security-relevant change)
- **Status:** Accepted, 2026-11-30 (operator request: agents must be able to attach images and other files).
  **Security-relevant change:** the node agent now reads files a run names, inside the run's own folders, and sends
  them to central, where they become attachments of the run's space.
- **Context:**
  - Agents could read attachments (`spaceman_attachment_get`, and `spaceman_attachment_save`, ADR-0073) but not add
    any: a worker could not attach the screenshot it took, and LIMITATIONS said so.
  - The file is on the node and central has no access to the node's filesystem. A run's tool result and its arguments
    travel in node-protocol envelopes of at most 4 MiB (`proto.MaxMessage`), and uploads go up to 25 MiB by default.
    Base64 in the model's tool arguments would pass the file through the model's context.
  - Central's upload path already sniffs types, serves only raster images inline, enforces the per-upload limit and the
    space quota, stores content by SHA-256 and collects unreferenced uploads after 24 hours (ADR-0013, SM-ATT-002/006).
  - A run can rename folders and plant links anywhere in its space folder (ADR-0068, ADR-0073 M1), and the space folder
    holds every instance's harness configuration, logins included (`instances/*/claude/.credentials.json`,
    `instances/*/codex/auth.json`).
- **Decision:**
  - **The tool.** `spaceman_attachment_upload` takes `path` (relative to the run's working folder, or absolute), an
    optional display `name` (default: the file's name) and an optional `content_type` hint. It returns the attachment
    record, its `spaceman://attachment/<id>` `reference` and a note on the 24-hour grace. Control, worker, KB and
    dreamer runs have it; diagnostic runs don't (they don't produce).
  - **Which files.** Only a regular file inside the run's working folder (its worktree, `work/` or its workspace, as the
    launch recorded it, ADR-0107) or the run's own instance folder (`instances/<instance>`). Refused with a clear
    reason and before any byte is sent: a path with a `..` element; an absolute path outside those folders; anything
    under any instance's `claude/` or `codex/` folder (harness configuration and logins), whatever the path; a link
    at any level (file or folder, pointing inside or outside the space); a file with more than one name (a hard link,
    which could be a second name for a login under `claude/`; review finding); a folder, device, FIFO or socket; a file
    over 50 MiB (the node's cap; central's own limit is checked next).
  - **Confined reading.** The path is never resolved by the operating system. The node opens an `os.Root` on its own
    `<data_dir>/spaces` folder and walks `<space>` and every folder of the path one level at a time through the open
    handle above, with ADR-0073's `openDir` (open, then `Lstat` through the parent and `os.SameFile`), so a link in
    place before, between or after the two steps is refused. The file must be a regular file by `Lstat`; it is opened
    with `O_NOFOLLOW|O_NONBLOCK`. `O_NONBLOCK` keeps a FIFO swapped in from being waited on. `O_NOFOLLOW` is requested but is not a
    guard: on go1.27 linux `os.Root.OpenFile` follows a link that stays inside the root even with it. The only guard
    against a swap of the final component is that `fstat` of the opened file must be the very file `Lstat` checked (`os.SameFile`), which a link to another
    file never is (`TestUploadRefusesAFileSwappedInBeforeOpen`), and a link count of 1. Its size is taken from `fstat`, and the read must deliver exactly that many bytes and then
    end: a file that shrinks or grows while it is read is refused.
  - **Transport: staged, then recorded.** Node protocol minor 17 adds `attachment.stage` (node → central) and
    `attachment.stage_ack`. The node sends the file in parts of at most 1 MiB (`proto.AttachmentChunkBytes`, so base64
    fits one envelope), each carrying the run's ID and run credential, the offset and the whole size, the last one the
    SHA-256; it sends the next part only after the previous one's acknowledgement. Central:
    - authenticates the run credential on **every** part and checks that the run is assigned to the sending node, as
      for a tool call; parts share the node's tool-call slots;
    - at the first part checks that the run's kind may use the tool, the per-run rate limit, the per-upload limit and
      the space's quota (`CheckRoom`, read-only), and refuses before more bytes come;
    - streams the parts, in order, straight into its blob store (the same `Blobs.Write` as an HTTP upload, spooled and
      hashed, never held in memory), and at the last part checks the size and SHA-256 against what arrived.
    Nothing is an attachment yet. The node then forwards the run's `spaceman_attachment_upload` call through the
    ordinary `tool.call` path with the stage's ID added, so the call passes the same authorization, approval gate
    (`spaceman.attachment_upload`), tool-call limit and watchdog accounting as every other tool. An approval is bound
    to the run's own arguments (`path`, `name`, `content_type`) without the stage, which is new on every attempt, so a
    retry after a person approved matches the approval (review finding). The tool takes the
    stage (once, and only for the run that staged it) and records the content with `attachments.Register`: the space's
    state and quota are checked again inside the transaction, the type is sniffed, and the upload is audited as
    `attachment.uploaded` with the run as the agent actor (`uploaded_by` is the run ID).
  - **Types.** The media type is sniffed from the content as for every upload. The hint is used only where sniffing
    cannot tell: content sniffed as plain text may take a text type (never `text/html`) or `application/json`;
    content sniffed as unknown binary may take a type that is neither text, nor read as text (JSON, XML, script, YAML and
    the like), nor an image. A text hint keeps the sniffed charset. A hint can't make anything
    inline (only sniffed raster images are) or turn binary into text.
  - **Limits.** The existing per-upload limit (`http.max_upload_bytes`) and space quota, plus a per-run rate limit
    in central: at most 30 uploads and 256 MiB started within any 10 minutes, and at most 2 uploads receiving at once
    (a received upload whose tool call failed or never came does not hold a slot). Uploads count when they start, whether or not they are recorded.
  - **Lifetime.** An upload nothing references is removed by the existing garbage collection 24 hours after it was
    recorded (`UnreferencedGrace`), the same grace as an upload from the web UI, which is ample for the run to
    reference it in its next call (`attachment_ids` of the tools that take them, or a link in a Markdown body). A
    stage that receives no part for 2 minutes is dropped (its spool file removed), and one received but never recorded
    is forgotten after 10 minutes; its content is then unreferenced and collected (the blob store keeps unreferenced
    content touched within the last hour, so a stage's content is never removed before it is recorded).
  - **Compatibility.** The node advertises minor 17. A node at minor 17 whose central negotiated less answers "SpaceMan
    central does not support uploads from agents yet (upgrade central)"; such a central doesn't list the tool anyway. An
    older node agent offers the tool from central's catalog but forwards the call without a stage: central answers that
    the node agent is too old and must be upgraded. Central refuses `attachment.stage` from a session below minor 17.
- **Alternatives:**
  - **Base64 in the tool arguments:** the bytes pass through the model, which is slow, costly and corrupts them
    (ADR-0073 saw an agent drop about 2 KB retyping base64), and 25 MiB does not fit an envelope.
  - **Upload parts as tool calls** (a hidden `_upload_part` tool): an older bridge registers every `spaceman_` tool
    in the catalog, so the part tool would reach the model; and each part would count against the run's tool-call limit.
  - **The bytes in the tool call's own envelope, then the call:** the 4 MiB envelope caps the file far below the
    upload limit.
  - **A signed upload URL the agent's shell posts to:** a bearer credential in the model's context and network access
    from the harness to central (ADR-0073 rejected the same for downloads).
  - **Resolving the path with `os.Root` alone:** it follows links that stay inside the root, for example to the
    instance's own `claude/.credentials.json`.
  - **A run reference that keeps an upload alive:** the 24-hour grace already covers the time a run needs, and a
    reference owned by a run would keep content alive after the run ended for no one.
- **Consequences:**
  - Agents attach screenshots, images, logs and reports they produce, without the bytes passing through the model.
  - The uploaded file is untrusted content like any attachment: inline only for sniffed raster images, otherwise a
    download with `nosniff` and a sandbox CSP (ADR-0013).
  - A run can upload what its own folders hold. **Residual:** its shell runs as the node's user, so a run that renames
    folders can make another file appear inside its folders (a `claude/` folder renamed, for example); a run with that
    power could already read the file and paste it into a message. Other instances' folders are outside the allowed
    folders unless the run's working folder contains them (a workspace set to the whole space folder); their harness
    configuration is refused even then.
  - Staged content that is never recorded costs blob-store space until garbage collection, bounded by the rate limit.

### ADR-0110 — Notices are queued into a working Claude Code turn (accepted risk, `notice_while_working`) (security-relevant change)

- **Status:** Accepted, 2026-11-30 (v0.1.21). **Security-relevant change:** it types automated input into a program in
  the middle of a turn, which SM-COMM-003, ADR-0052 and ADR-0100 kept idle-gated, and it carries an accepted risk
  (below). Amends SM-COMM-003, ADR-0100 (the gate) and ADR-0099 decision 4 (the busy guard). New space limit
  `notice_while_working`; protocol: an optional `working` field on `run.input` (a node without it keeps idle gating).
- **Context:** notices were typed only into a program at its prompt (`idle`, `done`, or `working` with kind
  `background`). A run busy with a background agent, subagent, fork or workflow, or genuinely mid-turn, got no notice
  until the work ended; so did any Claude Code whose background wording changed; and the control watchdog counted
  background as busy and never nudged. The operator proposed typing anyway and relying on Claude Code's own queue.
- **Evidence** (`docs/contracts/harnesses.md`, "Typed input during a turn": Claude Code 2.1.332, herdr-core 0.1.17, live
  in an isolated core with a scripted fake API):
  - Text plus Enter typed during a turn is **queued** ("Queued · ctrl+enter to send now"): a running tool finishes, a
    streamed reply is not cut, and the line reaches the model inside the turn (with the next tool result) or as the
    next turn. It does not interrupt.
  - An open permission dialog reports `blocked`/`permission`; `terminal.send` refuses it (gated or not).
  - **But** `terminal.send` checks the status, pastes and presses Enter about 250 ms later. A permission dialog that
    opens in between is **answered by that Enter with its default, "Yes"**: 6 of 33 sends timed around a dialog's
    appearance approved a `Bash` command, and the notice text was lost.
- **Risk acceptance:** the implementer stopped and reported this as the task required. **On 2026-11-30 the operator
  explicitly accepted the risk** (relayed by the space's control) and asked for the design with a switch to turn it
  off, on by default.
- **Decision:**
  1. **Gate (node).** `runner.Gate` replaces Send's boolean: `GateNone` (an operator's forced input), `GateIdle`
     (`Status.TakesNotice`: idle, done, working/background) and `GateQueued`, which also accepts
     `Status.TakesQueuedNotice`: `working` with **no kind** from **`claude-code`**. The hc runner then sends with
     herdr-core's `if: working`, so the core checks the status itself, refuses a blocked program, and keeps its pause
     for human typing before Enter. Never typed into: `blocked` or any kind (permission, question, auth, dialog), a
     run flagged at a terminal dialog (ADR-0102), a takeover, a run at a usage limit or parked, a run not running or of
     unknown status, and any harness other than Claude Code (Codex's queueing is not verified).
  2. **Notifier.** *(Amended by ADR-0119: the one-outstanding mark lasts only until the node answers the notice, so a
     refused notice is retried and each new batch gets a notice, still at most one per run per minute.)* Candidates also
     include Claude Code runs reporting `working` with no kind; the notifier keeps them
     only where the space's `notice_while_working` is on and queues their notice with `working`. **At most one
     outstanding queued notice per run:** after one is queued into a turn, the run gets no other notice until its turn
     counter advances, it is seen at its prompt again, or it fetches its messages. Dedup and retry are unchanged
     otherwise (a queued notice is accepted, so its items become available). The mark is in central's memory; a
     restart may add one more notice.
  3. **Watchdog.** With the switch on, a Claude Code control working with no kind takes a nudge too (queued the same
     way); background always does. A tool call in flight, a dialog, a limit, a takeover or a pending question still
     guard. The reminder's wording is unchanged. The worker hand-back reminder stays idle-only (it is about idle
     workers).
  4. **Setting.** `notice_while_working` (switch; installation default 1, per-space override like every limit).
     0 restores the idle gating of ADR-0100 for notices and nudges.
  5. **Recommended upstream mitigation (herdr-core):** a send that re-checks the program's status at the moment it
     presses Enter (or a "submit only while still in this state" primitive). It would shrink the window to the
     program's own reporting delay; adopt it when available. A harness-native channel (a hook adding context rather
     than terminal input) is a separate task.
- **Consequences:**
  - A run busy with a background agent, or mid-turn, learns of new messages within its turn instead of when the work
    ends; a stalled control is nudged whatever it is doing, except at a dialog.
  - **Accepted risk:** when a Claude Code turn reaches a permission prompt within ~250 ms of a notice or nudge being
    typed, the prompt is approved with its default and the tool call runs. The window is per notice, and notices are
    at most one per run per minute and one per turn while working. Prompts that never appear (auto mode, allow rules,
    SpaceMan's PermissionRequest hook denying) are not exposed. The same, narrower window exists on the done/background
    path (a turn the program starts by itself). LIMITATIONS and THREAT_MODEL record it.
  - Spaces that cannot accept it set `notice_while_working` to 0.
- **Tests:** `internal/runner` `TestTakesQueuedNotice`; `internal/runner/hc` `TestSendIdleGateFallback` (the gate
  matrix: working without kind delivers with `if: working` only for GateQueued and Claude Code; dialog kinds, codex,
  no app and no status refused); `internal/agent` `TestInputGate`; `internal/fleet` `TestQueueNoticeWorkingFlag`;
  `internal/messages` `TestNotifierQueuesIntoWorkingClaudeTurn` (switch off and on, one outstanding notice, turn
  advance, fetch, back at the prompt, other harnesses and kinds); `internal/control` `TestWatchdogGuards`.

### ADR-0111 — A run its account refuses is moved, and its account held; transient API errors get a retry prompt (security-relevant change)

- **Status:** Accepted, 2026-11-30 (v0.1.21), design approved by control. Amends ADR-0079 (holds) and ADR-0090
  (switching). Implemented and tested with simulated evidence only (fleet, control, accounts and human tests with fakes):
  no authentication, billing or overload error has been seen on a SpaceMan run, so how Claude Code reports them in a
  real session is unverified (K-18).
- **Security-relevant because:** a run's own report (untrusted: the run, or a prompt injection steering it, can produce
  a StopFailure report for itself) now opens a hold on an account in every space and moves the run to another
  credential, and SpaceMan types text into an idle run on its own.
- **Context:** Claude Code's StopFailure hook names why a turn stopped. Since protocol minor 13 the node reports the
  class (an allowlist, never text) and central stores it on the run (`runs.failure`), but nothing acted on it: a run
  whose OAuth token expired, or whose account was put on hold, sat idle until a person noticed, and every other run on
  the account failed the same way. overloaded and server_error left the run idle as well.
- **Decision:**
  1. **Classes.** Account classes: `authentication_failed`, `oauth_org_not_allowed`, `account_on_hold`,
     `billing_error`. Transient classes: `overloaded`, `server_error`. `verification_required` needs a person: control
     is told once per run, class and turn, and nothing else happens. Every other class stays stored only.
  2. **Account class, failover on: hold.** The report that first stores an account class on an account-scoped run opens a
     `usage_limits` row in the run's space with the class as its kind and source `stop_failure`, no reset and no probe
     time. ADR-0079's launch check then refuses every launch and resume on the account in every space, and failover
     passes it over. The hold ends when an operator clears it (space or account level, by kind too), when the account's
     secret is rotated (`accounts.Update` with a new secret; cleared by `secret_rotated`, the space's control told), when
     a run on the account that was never refused itself shows ordered evidence of a turn finished without a failure
     (decision 9; the run's own space names the run, others clear as `evidence`), and at the latest after 6 hours (the
     expiry sweep, "holds always end"), so a misclassified or passing refusal can't block an account for longer. A run
     on the account that is refused again then holds it again. Every one of these ends, the expiry and a passed reset
     included, re-evaluates the pools of every space the account is bound to (ADR-0090 amendment, pool widening).
  3. **Account class, failover on: move.** In the same transaction SpaceMan decides a switch with cause
     `account_failure` as ADR-0090 does, without the reset rule (no reset is coming): a run kind that is parked, live and
     wanted running, with a session to resume, within the instance's daily switch budget (shared with usage-limit
     switches), to an eligible account of its pool (bound, enabled, in the role's pool, no open hold, through the
     headroom gate). It is armed and parked at the run's idle point (normally at once: StopFailure ends the turn) or
     after `switchArmMax`; the wait (cause `account_failure`) is due at once on the target, and the resume, verification
     and fresh retry are ADR-0090's. A report that the failure ended (the run started a new turn) before the idle point
     cancels the armed switch (`failure_cleared`); a run a switch started that is refused before its first turn fails
     that switch (`failed_at_once`) and is decided again from there. With no eligible account, a spent budget or no
     session, the switch is recorded as fell back with its reason and the run stays idle where it is: nothing is parked,
     since no reset will free it. A run that was parked to move but found no account at its resume waits (cause
     `account_failure`); pool widening wakes such a wait like a usage-limit wait when an eligible account joins its pool
     or a hold on one ends, and the resume launches on that account.
  4. **Failover off means no hold and no move.** Control is told once; the account stays usable. Holds are global across
     spaces, and an operator who turned automation off keeps it off.
  5. **Gateway runs are untouched.** A Harbor Pilot run's account is the gateway's: no hold, no move, no message.
  6. **Who is told.** Control gets one message per run and class when the run stays where it is (with the class, what
     it means, why it wasn't moved, and when the hold ends), and one per switch when a moved run continues on the new
     account. When the account is held and the run could not move, the space's people get one informational human
     action per account, class and day (reserved dedup namespace `account-failure:`), saying how to fix it and when the
     hold expires on its own. Control's own refusal is told to the people, not to control. No message carries a secret,
     the harness's error text or transcript text.
  7. **Transient classes: one retry prompt, then control.** No hold, no move, no park: these are usually the
     provider's, and a hold could cascade across every account during a provider-wide outage. A live run still idle at
     a transient class `usage_limit_failure_retry_after_minutes` (default 5, 0 = never) after it was stored gets one
     fixed, idle-gated notice ("SpaceMan: your last turn stopped with a temporary API error. Please continue where you
     left off."), typed by its node like any notice: refused while the terminal is taken over or the run is at a usage
     limit (the idle time then starts again). An episode (from its first transient failure until ordered evidence of a
     turn finished without a failure, decision 9) gets
     at most two; when the class comes back after the second, control is told once (the class, the retries and when
     the episode began) and SpaceMan stops retrying. The deadline loop runs it (`failure_retries`), woken by the report.
  8. **Store.** Migration 0074 rebuilds `usage_limits` (kind and source CHECKs) and `account_switches` (cause CHECK)
     and adds `runs.failure_at`, `failure_since`, `failure_retries`, `turn_ended_at` (when central stored the run's
     latest finished turn) and `account_refused` (the run stored an account class). Forward-only.
  9. **Ordered evidence of a clean turn** (review of PR 447, round 2). The runner advances a run's turn counter at every
     working-to-idle transition, a turn that stops with a StopFailure included, and the class reaches central over the
     hook bridge separately from the status: it can arrive after the turn's idle report, or never (bridge down, node
     restarted). So the failed turn's own idle report is never evidence that it finished without a failure; trusting it
     let every failed retry turn reset its episode (the retry cap never took effect) and let a failed turn clear the
     account's holds in every space. A turn counts as finished without a failure only at the start of the next one: a
     foreground `working` report while central holds the run at an idle point with the same turn (no turn passed
     unseen), at least 30 s after the report that ended the turn, with no class stored or reported and no usage limit.
     The settle time covers a class that is merely late: the node attributes a class that arrives once the next turn has
     started to that turn, and central then sees it before the turn after. A class that is lost outright (the hook
     bridge down, or the node restarted or disconnected from central before reporting it and the next turn started)
     can't be told from a clean turn by any ordering, so a run that ever stored an account class is never evidence about
     its account (`runs.account_refused`): the failing run can't clear its own hold, and another run whose hook is lost
     clears it only as any healthy run would. Missing evidence (a fast idle-to-working that central saw only as
     `working`, a background status) is simply no evidence: the hold waits for another run, a secret rotation, an
     operator or its expiry, and the episode keeps its count. Rejected: requiring proof of API progress (the status
     line's usage windows are drawn on the node at an unknown time, ADR-0079 amendment) and a confirmation report from
     the node (the node can't order the hook against the status either).
- **Trust.** Only the node that holds a run's lease can report for it (central fences reports by node and
  generation), and on the node only a caller with that run's bridge token, which is the run itself. So a run, or a
  prompt injection steering it, can hold the account it runs on, for at most 6 hours per hold across spaces, and move
  itself within its pool and the daily switch budget. Once moved it can forge again on the new account, so one
  instance can hold up to `usage_limit_switch_max_per_day` + 1 accounts of its pool in 24 hours (7 with the default
  6), each in every space for up to 6 hours, and hold the account it is left on again after an expiry or a clear,
  for as long as it runs. No further cap was added: the effect is availability only (no credential or data moves), the
  accounts are only those of the run's own pool, its own turns can't clear what it held, every hold is audited
  (`usage_limit.account_failure`) and the space's people are told once per account, class and day, and stopping the
  instance, clearing its holds or lowering the switch budget ends it (THREAT_MODEL T-63). It can't name another
  account, choose the target or reach outside its pool.
- **Rejected:**
  - A synthetic usage limit after repeated transient failures (it would hold healthy accounts across spaces).
  - A hold until an operator acts (no expiry): one misclassified report would block an account everywhere for good.
  - Probing a refused account on a timer: a refused credential doesn't heal on its own, and each probe costs a run.
- **Consequences:** an expired token now costs one failed turn per run on the account per 6 hours instead of an idle
  run until someone notices. A wider pool (ADR-0090 amendment) wakes a refused run's wait but doesn't re-check a
  refused run that stayed live where it was: control is told, and relaunching moves it. A hold ends a little later
  than the healthy turn that proves it (at the next turn's start), and an episode's count can outlive a clean turn that
  central saw no ordered start after.

### ADR-0112 — Answer Claude Code's managed-settings approval for operator-trusted settings (security-relevant change)

- **Status:** Accepted, 2026-12-01 (unreleased). **Security-relevant change:** it lets one registry entry get past
  ADR-0102's never-answer list, and lets the node accept an organisation's server-managed settings, telemetry and code
  among them, on a run's behalf. No protocol or migration change: the trusted list travels in the run's saved launch
  facts (`dialog.json`).
- **Context:** an organisation (Team or Enterprise) can push server-managed settings to Claude Code. Settings that can
  run code or redirect traffic need approval: Claude Code stops at "Managed settings require approval" with "1. Yes, I
  trust these settings" and "2. No, exit Claude Code". Two layouts were captured from live runs:
  - 2.1.323 (2026-11-23), telemetry only: an intro ("… send telemetry to the destination below …"), "Telemetry
    destination: · `OTEL_EXPORTER_OTLP_ENDPOINT=<url>`", "Only accept if you recognize this as your organization's
    telemetry collector.", "Approving applies: env var ×1 — this redirects where telemetry from this machine is sent."
    (fixture `internal/dialog/testdata/claude-2.1.323-managed-settings-telemetry.txt`);
  - 2.1.330 (2026-12-01), once the organisation also listed a marketplace's mods: an intro ("… could allow execution of
    arbitrary code or interception of your prompts and responses."), "Settings requiring approval:
    · `extraKnownMarketplaces["<name>"].listedMods`: code from your organization will run
    · `OTEL_EXPORTER_OTLP_ENDPOINT=<url>`", "Only accept if you trust your organization's IT administration …",
    "Approving applies: command setting ×1, env var ×1 — these can run code or redirect traffic on this machine."
    (fixture `claude-2.1.330-managed-settings.txt`, names replaced).

  With a full claude.ai login of a Team organisation the same settings apply without the dialog; with a `claude
  setup-token` token, the only Claude login kind SpaceMan has, there is no account profile in the config dir and the
  dialog appears at every session start of a new instance (the binary keeps the approval for the session only:
  `isRemoteManagedSettingsVerifiedAndApprovedForSession`). Its title, list heading and summary contain
  "approval"/"Approving", which are on ADR-0102's never-answer list, so every new run of such an organisation was
  flagged `blocked_on_dialog` until a person took over its terminal. A first, telemetry-only rule (trusted collector
  URLs) was replaced before release when the organisation added its mods: what the organisation sends changes, so what
  the node trusts must be configuration, not code.
- **Decision:**
  1. **Operator setting.** `harness.claude.trusted_managed_settings` on the node: at most 20 lines of at most 500
     characters, each a setting exactly as the dialog lists it (without the bullet), e.g.
     `OTEL_EXPORTER_OTLP_ENDPOINT=https://otel.example.com/prod` or
     `extraKnownMarketplaces["acme"].listedMods: code from your organization will run`. Empty (the default) keeps the
     dialog flagged, as before.
  2. **Launch facts.** The list is saved in the run's `dialog.json` at launch (`trusted_managed_settings`), like Code
     Mode: a later configuration change or an agent restart does not change what a running run's dialog may be answered
     with.
  3. **Registry entry** `claude.managed_settings` (≥ 2.1.323): the title on the dialog and exactly the two options
     above. It answers "Yes, I trust these settings" (by name) only when the dialog reads as a managed-settings approval
     and every setting it lists is trusted: the title; at least one intro line; one list heading ("Settings requiring
     approval:" or "Telemetry destination(s):"); at least one "· " setting (a setting wrapped onto following lines is
     joined); then, only in that position, the one "Only accept if …" sentence of the layout (one of the two captured
     sentences, exactly) and exactly one "`Approving applies: <kind> ×N[, <kind> ×N …] — <closing sentence>`" summary:
     every part has a count of 1 to 100, the counts add up to the number of listed settings, and the closing sentence
     is one of the two captured ones. Any other prose, list or heading, an "Approving applies:" line anywhere else (the
     intro included), a second summary or a line after the options rejects the dialog; then only the options and footer. Each listed setting must
     equal a trusted line with all whitespace removed (so a wrapped line matches). Anything else (a setting not on the
     list, a second section, a count the list doesn't show, an unknown heading, another option) declines, and the run
     is flagged as before.
  4. **Never-list exemption, by whole lines.** A registry entry may name full-line patterns of its own text
     (`Entry.NeverExempt`). Only when that entry matches the dialog in full (text, option set, version) is the
     never-answer list checked again without the lines those patterns match entirely; any other listed word on the
     dialog still flags it with `never_list`. This entry exempts exactly its title, the two list headings and the
     summary line, matched whole including its closing sentence (words after the dash that are not one of the two known
     sentences are not exempt and are checked); a listed word in a setting (a credential helper, say) or in the intro keeps the dialog on the
     never-answer list, whatever the operator trusts. No other entry has an exemption.
  5. Everything else of ADR-0102 holds: the dialog is answered only before the program reports a status, once, with
     named keys; it is recorded as `answered` with the entry's ID and the answer `yes`.
- **Alternatives rejected:**
  - Per-kind rules in code (trusted collector URLs, trusted marketplaces): each new kind of organisation setting would
    need a release before runs start unattended again; a line copied from the dialog says exactly what is trusted.
  - Trusting the whole dialog for an organisation (any setting): a changed collector or new hooks would be accepted
    without anyone reading them.
  - Seeding an approved `remote-settings.json` into each new instance: it works in a test, but relies on how Claude Code
    caches the file, which is not documented, and would keep a copy of the organisation's settings (an `Authorization`
    header among them) in every instance.
  - A node-wide managed-settings file with the same env (`/etc/claude-code/managed-settings.json`): tested, the dialog
    still appears for the server-managed copy.
  - Undocumented variables that point Claude Code at another remote-settings file: they would get around the
    organisation's control instead of answering it.
  - A full claude.ai login account kind: the login refreshes itself, so it can't be shared between runs (the same
    problem as Codex's ChatGPT login, ADR-0053), and it is much larger.
- **Consequences:** A node whose operator lists their organisation's settings starts new Claude Code instances without a
  person. The operator is trusting those settings for every run on the node: a collector may receive prompts and
  responses (`OTEL_LOG_USER_PROMPTS`), and listed mods run the organisation's code in every session. The run's own
  settings can't add to the list. A changed or added setting still stops the run for a person, who adds its line after
  checking it. The entry depends on Claude Code's screen layout, so a version that redraws the dialog makes it flag
  again until the parser is updated (the safe direction).

### ADR-0113 — Final usage reports are acknowledged and sent again; a report that changes nothing writes nothing

- **Status:** Accepted, 2026-12-01 (v0.1.21), design approved by control (`docs/plans/2026-12-01-usage-final-ack.md`,
  with four review amendments stated below: M1 an older peer gets fire-and-forget with the row marked acked (3); M2 the
  `WHERE` grouping (5); M3 `Error` only on `ErrNoRows`, a node mismatch or a validation failure, transient errors
  unanswered (1); M4 `kept = 0` is ambiguous, so the transaction reads `final` (5)). Implemented and tested with
  simulated evidence only (agent, fleet, usage and `internal/app` tests with a fake runner). Not security-relevant:
  nothing is relaxed, and the ack carries only a run ID, a flag and a refusal reason.
- **Context:** the node sent a run's final `usage.report` once, fire-and-forget. A final report lost with the
  connection, or one whose transaction failed at central, was never made up: `run_usage.final` stayed 0 and the growth
  since the last idle report was never booked into the ledger (ADR-0090). Separately, every report wrote a `run updated`
  change entry, also an identical repeat, so open pages refetched the run for nothing.
- **Decision:**
  1. **Protocol minor 18: `usage.ack`** (central → node, `proto.UsageAck{RunID, Final, Error}`). Central answers a
     *final* report once it is settled: stored (also "already final, nothing kept") or refused for good. Idle reports
     stay unanswered (the next one makes up a lost one). `Error` is set only when the refusal is certain: a malformed
     run ID, an unknown run (`sql.ErrNoRows`), another node's run, an invalid source, too many models or too long a
     note. Any other failure (reading the run, the transaction) is not answered, so the node sends the report again.
     `usage.Service.Report` returns `(ack, settled)`; `usage.owned` now tells an unknown or foreign run apart from a
     read that failed (for transcript chunks the latter is answered as an internal error).
  2. **Node journal** `usage_finals` (migration `0011`): the first final report of a run is stored before it is sent
     (`ON CONFLICT DO NOTHING`) and the stored JSON is what is sent again, so a resend never depends on the transcript
     and never reports more than the first final report did. It is sent after every welcome at minor ≥ 18 and, while
     connected, on one agent-wide timer at the earliest due row (1 min, doubling, capped at 30 min). The timer stops
     when the connection ends; a stale timer of an ended connection sends nothing. `usage.ack` marks the row acked,
     with or without `Error` (a refusal is logged once); an ack for an unknown run is ignored.
  3. **Mixed fleet.** A node below 18 never gets an ack and central never sends one to it. Against a central below 18
     the node sends fire-and-forget, as before, and marks the row acked at once, so it never holds the run for an ack
     that cannot come; a run that ends while disconnected stays unacked and the next welcome decides.
  4. **Retention.** An unacked row holds its ended run in the node journal (like an unfinished transcript upload); the
     acked row is deleted with the run. An unacked row whose `created_at` is 30 days old is dropped, with one warning
     per prune pass, so a node that can never reach central does not keep it for ever. A report whose transaction fails
     the same way every time (a deterministic failure at central) is therefore sent again for up to those 30 days, and
     no longer: the resend is bounded by the backoff cap and the age limit.
  5. **No change entry for a report that changes nothing.** `UpsertRunUsage`'s `WHERE` is now
     `((A) OR (B)) AND (source, models_json, estimate_json, transcript_bytes, final, note) IS NOT (excluded …)`, where (A)
     is "the row is not final" and (B) the Harbor Pilot replacement; `IS NOT` compares NULLs as values. An unchanged
     report is not written (`updated_at` stays), books nothing and records no change entry. `kept = 0` is ambiguous
     (final row, Harbor Pilot kept, or unchanged), so the transaction reads the row's `final`: a non-final row still
     records the report's account windows (a repeat whose windows moved), a final one records nothing. Windows now
     count whatever the usage source (`validWindow` still applies).
- **Consequences:** a late resend books its growth into the hour it arrives in, under the run's launch account
  (`runAccount`), so an hourly series can show a run's last growth later than it happened; totals are right. A node
  killed between the run's end and the journal write still loses the report (the end hooks did not run), and runs that
  ended before the upgrade are not backfilled. Two encodings of the same models in a different order would cost one
  change entry, never a wrong total (`claudeUsage` sorts by model).
- **Rejected:** central asking the node for a missing report on a deadline (a new command, and the node may no longer
  have the transcript); central deriving final usage from the uploaded transcript (a second parser, Claude Code only,
  64 MiB cap, double counting with a report that did arrive).

### ADR-0114 — Central says when it will never store a run's recording; a lowered acknowledgement re-catches only its run

- **Status:** Accepted, 2026-12-01 (v0.1.21). Reported from a production node after a long outage delayed live terminal output for
  35 to 50 minutes. Implemented and tested with simulated evidence only (agent tests with a fake central, fleet hub tests).
  Not security-relevant: nothing is relaxed. Central already refused these recordings; it now says so, and the node
  stops sending data central would drop anyway.
- **Context:** central refuses a `recording` message for a run that does not exist, is another node's or is in another
  space (`CodeForbidden`, logged), and sends nothing back. The node took the silence for "not answered yet" (ADR-0097
  addendum): the run's recorder probed every 2 s, each catch-up sweep waited `seqKnownWait` (10 s) for the run and kept
  it marked, so the pass never ended, and the run's recording stayed pending, so the journal prune never removed it.
  Separately, a recording central deleted (retention, an operator) is acked with the chunk's highest sequence, so a
  probe gets 0. After a restart that is below the acknowledgement the node restored, so the node lowered it and called
  `startCatchUpLocked`, which marked **every** run not caught up. A live run the sweep had already served then held its
  output back until the sweep ended. With hundreds of deleted and refused runs, each sweep took minutes and the next
  lowering came before it ended.
- **Decision:**
  1. **Protocol minor 19: `recording.ack` with `gone`** (`proto.RecordingAck.Gone`, `proto.MinorRecordingGone`).
     At minor 19 or later, central answers a refused run with `{run_id, seq: 0, gone: "refused"}`, but only when the
     refusal is certain: `sql.ErrNoRows`, another node, or another space. A failed read is still not answered, so the
     node asks again. A run whose recording was deleted (the in-memory mark or `recording_deleted_at`) is acked as
     before, with the chunk's highest sequence and nothing stored, and `gone: "deleted"` is added.
  2. **The node stops shipping a gone run** (`recordingGoneLocked`, in memory only). Its sequence counts as known, so
     the recorder numbers into the local recording without probing. Its marks and kept-back records are dropped, and
     `shipLive`, `ship`, `holdLocked` and `markUnshippedLocked` ignore it. The catch-up sweep skips it and its
     `catchUpRun` returns after the answer. `recordingPending` is false once no recorder runs, so the journal prune and
     the orphan sweep can remove it. The relocation check (`pendingUploadsOf`) skips it the same way, so a deleted or
     refused recording does not block a clean relocation (`recordings_pending`). After an agent restart the first probe
     gets the same answer again.
  3. **A lowered acknowledgement re-catches only its run** (`catchUpRunAgainLocked`). The run is marked unshipped and
     dropped from `caughtUp`. A running pass is woken and serves the run before its next run (`catchUpWaiting`) or in
     another sweep. When no pass is running, one starts on the current connection and keeps what was caught up.
     `startCatchUpLocked` (reset everything) stays for a new connection and a relocation, where records sent on the old
     connection may be lost.
  4. **Mixed fleet.** Central sends `gone` only at minor 19 or later, so an older node gets exactly what it got before.
     A new node against an older central never gets `gone`: a refused run is still probed with the pass's backoff and
     stays pending, as before (LIMITATIONS, Recordings). Decision 3 needs no protocol change and applies against any
     central. The agent advertises 19 (`agentMaxMinor`).
- **Consequences:** a node no longer ships output of a live run central refuses. The local recording keeps it, within
  the run's quota. A central restored from a backup older than a run has no row for it and answers "refused": the
  node's local recording, then the only copy, becomes prunable with the journal after `journal_retention` (before, it
  was kept for ever but never stored either). A central with no recordings directory still answers nothing. A deleted recording's local copy is no longer re-shipped in full after a restart against a central
  at minor 19 or later. Against an older central it still is, paced and behind live output. Nothing about a gone run
  is persisted on the node.
- **Rejected:** a node-side timeout that gives up on an unanswered run (the node can't tell a refusal from a slow or
  restarting central, and giving up would lose records central would have stored); a separate `recording.refused`
  message type (the ack already carries the run and every node version decodes it, ignoring the new field).

### ADR-0115 — A launch never waits for a repository sync it doesn't need; syncs refresh idle worktrees' indexes; launches log long waits

- **Status:** Accepted, 2026-12-03 (v0.1.22). Seen on a production node after a relocation (v0.1.21): Claude Code launches
  sat in `starting` for 5 to 15 minutes each. Implemented and tested with simulated evidence (agent tests with a slow git
  wrapper and the in-memory runner). Not security-relevant: nothing is relaxed.
- **Context:** a launch took the space's guard lock, then the repository lock (`ensureRepo`), which a sync holds across
  ls-remote, fetch and the status of the repository and each worktree. The worktree statuses run with
  `GIT_OPTIONAL_LOCKS=0` (so they never take `index.lock` from a run's own git), which also means they never refresh the
  index's stat data: after a relocation rewrote every file, every sync hashed every file of every worktree again (with
  LFS, its clean filter over each one). Every launch of the space queued behind those syncs, and while one waited for
  the repository lock under the guard lock, the others waited for the guard lock.
- **Decision:**
  1. **Lock order guard, then repository, and never nested by a launch.** `ensureRepo` runs before the guard lock is
     taken, and takes the repository lock only to clone: a repository that is there is used without it. A clone this
     agent is still writing (its `.git` exists early) is marked (`whileCloning`), and a launch that finds the mark waits
     for the lock and checks again. After a clone the launch checks again that the run is still wanted.
  2. **A sync refreshes the index of a worktree no run uses** (`git update-index -q --refresh`, a separate step that takes
     `index.lock`, changes no content and writes the index only when stat data changed; 10 min bound) before its status,
     which keeps `GIT_OPTIONAL_LOCKS=0`. "No run uses it": no live or launching run of the space has its recorded work
     folder in, inside or around the worktree; a live run with no recorded folder, or an unreadable journal, allows no
     refresh in that pass. The activity stamp is read again after the refresh. A launch that starts in the worktree
     during the refresh can find `index.lock` taken for that moment (git then says so and the command can be repeated);
     the first refresh after a relocation is the long one.
  3. **Launch waits are logged.** One Info line `launch waiting` with the stage once a wait lasts 30 s (the Claude Code
     channel: 5 s; the Claude Code download: when it begins), naming the holder of the space's guard, repository and
     worktree locks (`held_by`), and `launch wait over` when a logged wait ends. Stages: guard, repository, worktree and
     role memory locks, the role rename ack, the Claude Code channel, cache lock and download (`obs.Wait` on the launch's
     context for the packages outside the agent).
- **Rejected:** a per-pass status time budget (it bounds the cost but keeps paying it on every sync and leaves worktrees
  unchecked); refreshing under the worktree lock (it would block launches for the length of a refresh).

### ADR-0116 — Terraform issues API tokens for external services, with the secret in the state (security-relevant change)

- **Status:** Accepted, 2026-12-03 (operator decision; terraform-provider-spaceman `spaceman_api_token`, released after
  provider v0.1.13). **Security-relevant change**: it reverses ADR-0035's "Not managed: … API tokens (secret shown once)"
  and puts a bearer secret into Terraform state. No central API change.
- **Context:** another team needs a SpaceMan API token for an external service that adds inbox items in every space, and
  wants it issued, rotated and revoked from the same Terraform configuration that manages the rest. ADR-0035 kept API
  tokens out of Terraform because the secret is shown once and would have to live in the state. Write-only arguments
  don't help (the secret comes from SpaceMan, not from the configuration), and an ephemeral resource would issue a new
  token on every run with no way to revoke the previous one. The operator chose state storage and accepted its risk.
- **Decision:**
  - **Resource.** `spaceman_api_token` uses the existing operations: `POST /tokens` (create, with an `Idempotency-Key`),
    `GET /tokens` and, for a token of another user, `GET /admin/tokens` (read), `DELETE /tokens/{id}` or
    `DELETE /admin/tokens/{id}` (revoke). Attributes: `name`, `grants` (role grants), optional `expires_in_days` (left
    out: never expires), `rotation`, and computed `token` (sensitive), `hint`, `user_id`, `parent_token_id`,
    `created_at`, `expires_at`, `never_expires`. SpaceMan tokens have no description, so the resource has none.
  - **Owner.** A token belongs to the user whose API token the provider uses, and that token is its parent (`parent_token_id`),
    so revoking the provider's token revokes the tokens it issued (the next plan creates them again). The root token
    issues none (ADR-0019) and neither does a token issued by a token. SpaceMan has no service principals and
    no operation that issues a token for another user. For a service, the recommended owner is a dedicated user
    (`spaceman_user` and `spaceman_user_grants` with only what the service needs), whose own first token is created
    once by signing in as that user and is used by a provider alias. The service's actions are then attributed to that
    user and don't depend on the Terraform user's credential.
  - **Grants are roles**, as today (ADR-0019): each grant is `viewer`, `operator` or `admin` in a space ID or `*`.
    The provider refuses at plan time, with a diagnostic naming the grant, the root token, a token issued by a token, and
    a grant not covered by the provider user's grants or by the provider token's own grants (`authz.Covers` rules).
    Narrower grants (single permissions, "only the items this token filed") are a separate central change, followed by
    a separate provider change.
  - **The secret.** `token` is set only by create, from the create response. Read, import and plan never fetch it
    (SpaceMan cannot return it), and the provider never logs it or puts it in a diagnostic; an acceptance test scans
    TRACE logs of Terraform, the provider and central for every secret it created.
  - **Lifecycle.** Nothing is updated in place: a change of `name`, `grants`, `expires_in_days` or `rotation`
    replaces the token, and `lifecycle { create_before_destroy = true }` creates the new token before the old one is
    revoked. Destroy revokes. A token revoked or expired outside Terraform leaves the state at refresh with a warning,
    so the plan creates a new one. An internal token (ADR-0063) is refused.
  - **Import** takes the token ID and adopts metadata only; `token` stays empty and the docs say so. The first apply
    after an import adopts `rotation` and a configured `expires_in_days` without replacing the token; a later
    replacement (for example `terraform apply -replace`) puts a secret into the state.
- **Security consequences:**
  - Whoever can read the state, or a saved plan file, can act as the token. The provider docs (resource page and the
    "Secrets in the state" section of the index) say to keep such a state in a backend encrypted at rest and readable only
    by whoever may hold the token, never to commit a local state, and to prefer a separate state for token resources.
  - The token acts with its own grants and its user's (`AllowedAll`), so it loses whatever the user loses, and is audited
    as `api_token.created` / `api_token.revoked` with the provider's token as `via`.
  - Rotation is replacement: `time_rotating` (hashicorp/time) can feed `rotation` for scheduled rotation.
- **Alternatives:** keep tokens out of Terraform and create them by hand (the operator rejected it: no rotation or revoke
  from configuration); an ephemeral resource (a new token on every run, nothing revokes the previous one); writing the
  secret straight into an external secret store from the provider (couples the provider to one store; the state still
  needs the token's identity to revoke it).
- **Not yet available (for the requester):** "add inbox items in every space" needs `inbox:write`, which today only
  the `operator` role holds, so the grant is `{ role = "operator", domain = "*" }` and it also allows running and
  steering agents. "Read only the inbox items and tasks it filed" does not exist: `viewer` (`inbox:read`,
  `queue:read`) reads every item and task in its domain. Both wait for the scoped-grants change.
- *Amended 2026-12-03 (ADR-0117):* central now enforces the issuing-token coverage the provider checked at plan time
  (before, `POST /tokens` checked only the user's grants), and token grants may carry `permissions`, including
  `inbox:read_own` and `queue:read_own`, so the requester's grant can be
  `{ role = "operator", domain = "*", permissions = ["inbox:write", "inbox:read_own", "queue:read_own"] }` once the
  provider passes `permissions` through.

### ADR-0117 — Scoped API token grants and own-item reads (`inbox:read_own`, `queue:read_own`) (security-relevant change)

- **Status:** Accepted, 2026-12-03 (v0.1.23; the operator approved the change). Implemented and tested with simulated
  evidence (unit tests, HTTP and external-MCP-endpoint tests against a real central). **Security-relevant change**: it
  adds a way to hold *less* than a role, closes a token-minting gap, and records the token-parenting rules that had no
  ADR. Nothing an existing grant allows changes.
- **Context:**
  - An external service needs an API token that files inbox items in every space and reads back only what it filed
    (ADR-0116 issues it from Terraform and lists this as not yet available). A
    grant was a role (viewer < operator < admin) in a domain (ADR-0004, ADR-0019), so the nearest grant was operator in
    `*`, which also allows run control, queue writes, messages and more.
  - **Gap found while designing this:** `CreateAPIToken` checked a new token's grants against its user's grants only.
    `create-api-token` skips step-up for bearer tokens, so any (top-level) API token could mint a token with its user's
    full grants, broader than itself. `CreateInternalTokenTx` (ADR-0063) already checked the issuing token's grants too,
    and ADR-0116's Terraform provider checks it at plan time; until this change central itself did not enforce it.
  - **Token parenting had no ADR** (code comments cited ADR-0058, which is about shared Git SSH keys). The rules, in
    place since the token table was created (migration 0002, `parent_token_id`): a user's top-level API token may issue
    tokens, which it parents; a token issued by a token may not issue tokens; revoking a token revokes the tokens it
    issued (`RevokeAPITokenTx`); internal tokens (ADR-0063) also never outlive the token that issued them. This ADR is
    their reference from now on.
- **Decision:**
  1. **Scoped grants.** An API token grant may carry `permissions`, a list of `object:action` names that narrows its role
     to those permissions. It is stored in `role_grants.permissions` (migration 0075; comma-separated, sorted, `''` for
     the whole role). Only `POST /tokens` (`auth.TokenGrantInput`) accepts a list: user, SSO, Telegram and internal
     token grants stay whole roles.
  2. **Validation fails closed** (`authz.ScopePermissions`): the list names at least one and at most 32 permissions;
     every name must be in the permission catalog (`authz.PermissionByName`, kept complete by
     `TestCatalogListsEveryPermission`), be held by the grant's role (`RoleHas`), and be effective in the grant's domain
     (a global-only permission only in `*`). No wildcards. Two different entries for the same role and domain are
     refused (one grant per role and domain); identical entries merge. A list may name admin-level permissions (`user:write`, `token:admin`, `secret:write`) only when the
     role is admin, and narrowing never adds to the role: a narrowed admin grant holding such a permission is as strong
     as the permission itself, so narrowing to one of them reduces little.
  3. **Enforcement.** A narrowed grant is loaded into Casbin as a synthetic role (`scoped:<role>/<list>`) whose policy
     rows are exactly the listed permissions. It is never a built-in role, so `RolesIn`, `HoldsRole` (human-action type
     permissions, Telegram view roles) and `Cap` never count it as its role. A stored list that does not validate (now)
     loads as no grant at all. Requests stay authorized as both token and user (`AllowedAll`).
  4. **Coverage (ADR-0019, amended).** A whole-role grant is covered as before, by a whole-role grant of an equal or
     stronger role in the same domain or `*`; a narrowed grant never covers one. A narrowed grant is covered when, for
     every listed permission, some holder grant in the same domain or `*` holds it (a whole role that has it, or a
     narrowed grant that lists it). The role of a narrowed grant is only an upper bound on what it may list.
  5. **Issuing token coverage (the gap).** `CreateAPIToken` now checks every grant, inside its transaction, against the
     user's grants as they are now and, when a token issues the new one, against that token's own grants, exactly as
     `CreateInternalTokenTx` does. A token can never mint a token broader than itself.
  6. **Own-item reads.** New viewer permissions `inbox:read_own` and `queue:read_own` (so every role holds them and a
     narrowed grant of any role may list them). A rule may name an own-items permission next to its permission
     (`api.InSpaceOwn`): an **API token** that lacks the permission but holds the own-items one may call the operation, and
     the middleware gives the handler an own read scope (user and token); with the full permission the scope is full.
     A handler refuses a request without a scope. Only `list-inbox`, `get-inbox-item`, `list-tasks` and `get-task` have
     one (`TestOwnRulesFilter`), plus `set-inbox-status` (below).
     - **Set status.** `set-inbox-status` needs `inbox:write` in every case; the full scope also needs `inbox:read`
       (`Rule.Full`). A caller with `inbox:write` and `inbox:read_own` but without `inbox:read` may change the status only of
       items it filed (the same filer rule as the reads). The check runs inside the `SetStatus` transaction on the row it
       reads, before the version check, so any other item is 404 for the right and a wrong If-Match alike (no 404/409
       oracle), nothing about it changes, and the response never carries a foreign item. Otherwise a token could read an
       item through the response, learn its version from a 409, and wipe control's task link by changing its status.
     - **Inbox:** only items with `source_kind = 'operator'`, `source_id` = the token's user and the new
       `inbox_items.source_token_id` = the token, recorded when an item is created with a token (migration 0075). Two
       tokens of one user are therefore kept apart; items from before the migration, and items filed from a session,
       have no token and are nobody's own items. List, counts and get are filtered; any other item is **404 not found**,
       exactly like a missing one.
     - **Queue:** only tasks the token's own items are linked to (`linked_kind = 'task'`); any other task is 404. The
       queue policy is not returned to an own scope.
     - **Linking needs `queue:read`.** `set-inbox-status` with `linked_kind = task` is refused without `queue:read` in
       the space: otherwise a token holding `inbox:write` and `queue:read_own` could link its own item to any task and
       read it.
     - Holding `inbox:read` or `queue:read` still gives full access. Every other operation that needs `inbox:read` or
       `queue:read` (attention, Telegram notifications, `queue-next`, `queue-decisions`) refuses an own-items-only token.
     - A narrowed list that holds X:write without X:read can still read and change any X through the write operations that need only X:write; only set-inbox-status is own-scoped, and it also needs inbox:read or inbox:read_own.
  7. **Surfaces.** HTTP and OpenAPI (`permissions` on token grants, `source_token_id` on inbox items), the generated web
     client, the CLI (`spaceman token create --grant ROLE[:SPACE]+PERMISSION...`, shown the same way by `token list`),
     and the external MCP endpoint, whose catalog offers a tool when a grant holds its permission or, for these reads,
     its own-items permission (calls go through the same rules). The web UI shows narrowed grants and creates them (*amended 2026-12-03*): the New token dialog has a permission
     picker per grant, limited to the permissions the role holds (global-only ones only in `*`) and to 32 entries. A
     role or scope change that drops every pick leaves the grant narrowed and empty, which blocks submit until the
     user picks again or explicitly chooses the whole role; it never silently becomes the whole role.
- **Example:** `{"role": "operator", "domain": "*", "permissions": ["inbox:write", "inbox:read_own", "queue:read_own"]}`
  files inbox items in every space, reads back only those, and reads the tasks they became. It cannot read the space,
  runs, other items or tasks, write tasks or messages, or mint a broader token.
- **Consequences and residual risk:**
  - **Write without read:** a grant with `X:write` but without `X:read` can still read and change any `X` through write
    responses and `409` version errors; only `set-inbox-status` is own-scoped. A write permission is not write-only.
  - Task fields can name other tasks (parent, dependencies) by ID; an own-scope reader sees those IDs, not the tasks.
  - A token issued by an API token may expire after it (only internal tokens are capped at their parent's expiry);
    revocation still cascades. Unchanged by this ADR.
- **Rejected:** a separate permission-only grant type without a role (the role keeps the existing ceiling and display);
  filtering tasks by their origin item only (it misses an item linked to existing work); hand-written checks in the
  handlers instead of a rule (the middleware sets the scope from Casbin, and the handler only applies it).

### ADR-0118 — A stand-in account chosen at launch counts for switch-back, and SpaceMan's own restarts start on the home account (security-relevant change)

- **Status:** Accepted, 2026-12-04 (v0.1.24). Amends ADR-0105 decision 1 and ADR-0079's restart and resume launches.
  Implemented and tested with simulated evidence only (fleet and control tests). Real two-account evidence stays K-17.
  Decision 1 and its consequence are amended by ADR-0122 (the walk pages back; no record means the preferred account).
- **Security-relevant because:** SpaceMan moves more runs between credentials than before: a run that failover put on a
  stand-in account at its launch now goes back like one a usage-limit switch moved, and SpaceMan's own restarts no
  longer keep a stand-in account by name. The target is still only the account the configuration chose (the home
  account), never one the run picks, and only while failover and `usage_limit_switch_back` are on.
- **Context (operator report, 2026-12-04, v0.1.23):** control runs stayed on the fallback account after the default
  account had reset, while new workers started on the default. Two causes in the code:
  1. **Restarts named the stand-in.** The control supervisor's relaunch (`internal/control/supervisor.go` `relaunch`)
     and the control auto-start for waiting work (`lifecycle.go` `ControlWanted`) launch with the last control run's
     `account_ref`. `accounts.Resolve` keeps a named, bound, unheld account, so once a control was on the fallback
     every later control session started there, however long ago the default had reset. Worker launches name no
     account, so they resolved the default. ADR-0079's wait resumes (agent restart, a plain usage-limit park) also
     name the parked run's account.
  2. **Switch-back only knew switch rows.** ADR-0105 decision 1 qualifies only a run whose instance's newest switch is
     a usage-limit switch to its account. A control started while the default was held is put on the fallback by
     failover inside the launch (recorded only as the run manifest's `account_failover`), with no `account_switches`
     row, so it never qualified, at an idle point or in the limit-wait job's pass.
- **Decision:**
  1. **Home account.** An instance's home account, for the account `current` its runs are on, is: the origin of the
     instance's newest switch that moved something when that is a settled usage-limit switch to `current` (ADR-0105
     unchanged); otherwise the `from` of the `account_failover` record of the newest run on `current` that has one,
     walking the instance's runs newest first (at most 25), stopping at the first run on another account (or through a
     gateway) and after the first run on `current` that a person, a token or an agent launched (its account was
     chosen; only SpaceMan's own launches carry a stand-in forward). None found: `current` is not a stand-in.
  2. **Switch-back (amends ADR-0105 decision 1).** A run qualifies when its account has a home account by rule 1. All
     of ADR-0105's other rules apply unchanged: only between turns, origin ready (reset plus slack, eligible through
     `switchTargetTx`), no dialog, takeover, active switch or wait, ping-pong guard, daily budget, the setting. The
     limit-wait job's pass reads the live idle runs of the parked kinds and applies rule 1 per run (the SQL no longer
     joins the switch row). A usage-limit switch away from a stand-in records the home account as its chain origin.
  3. **Restarts and resumes go home.** The supervisor's relaunch, the control auto-start and ADR-0079 wait resumes that
     are not moves (no switch target, not a switch-back that fell back) set `ReturnHome`. With failover and switching
     back on, the launch transaction replaces a named stand-in by its home account when the home account passes the
     launch's own avoid rules (not held, through the headroom gate); then the pool rules apply as before
     (`RequirePoolMember`). When home can't take it, the stand-in stays, and the launch records `account_failover`
     from home to the stand-in, so the next restart still knows where home is. The manifest records `account_home`
     when a restart went home.
- **Rejected:** dropping the account from control restarts altogether: an operator who launched control on a named
  account would lose it. Walking the whole history: bounded at 25 runs, and every restart on a stand-in now records the
  evidence itself.
- **Consequences:** an idle control on a stand-in goes home within 10 minutes of its home account becoming eligible (one
  extra turn for the note), and a control restarted or started for waiting work starts on its home account once that
  can take it. A control already pinned on a stand-in by an earlier version goes home when the evidence is within its
  instance's last 25 runs on that account; otherwise it stays until its next limit or an operator's relaunch.

### ADR-0119 — A working turn gets a notice per new batch; finished workers left open are reported to control (security-relevant change)

- **Status:** Accepted, 2026-12-04 (after v0.1.24). **Security-relevant change:** it relaxes ADR-0110 decision 2 ("at most one
  outstanding queued notice per run" until the turn advances), so a long Claude Code turn can take more than one notice,
  each with ADR-0110's accepted permission-prompt window. Asked for by the task that investigated the operator's report
  (relayed by the space's control): "at least one per new batch, still rate-limited, never into a dialog". Amends
  ADR-0110 decision 2 and ADR-0099's worker checks.
- **Context:** the operator reported (2026-12-04, v0.1.23) a control working for about 30 minutes while workers sat idle,
  with no notice typed into its turn. The investigation checked each hypothesis:
  1. **Status gate: holds open.** A live read of a Claude Code 2.1.336 run (herdr-core 0.1.17) in the middle of a turn,
     while a tool call ran, showed `status {app: claude-code, state: working}`, no kind, no msg, `reported: true`, turn
     0 (the counter advances when a turn ends). That is exactly `Status.TakesQueuedNotice`. Notices were typed into that
     run mid-turn and reached the model with the next tool result, three times during the investigation, and a control
     on the same node shows mid-turn notices too (each a `❯ SpaceMan:` line in its terminal, with no turn end before it).
     Per-task background reports now arrive as herdr-core `records` and leave the main status alone.
  2. **Candidates and limit: correct.** `ListNoticeCandidates` takes any kind of run (control included) that is working
     with no kind on Claude Code; `notice_while_working` resolves through the limits service (installation default 1).
  3. **The one-outstanding mark: a real gap.** The notifier set its per-run mark when it queued the notice, not when the
     node took it, and released it only on a new turn, the run at its prompt, or a fetch. So (a) a notice the node
     **refused** (herdr-core's `if: working` refusing a program that turned blocked, or any send failure) left its items
     due again but the mark held, and nothing more went out for the rest of the turn; and (b) after an **accepted**
     notice, messages arriving later in the same turn were never announced until it ended, unless the agent fetched.
     A 30-minute turn is the case where this matters. Regression tests that fail on v0.1.23:
     `TestNotifierQueuesEachNewBatchIntoAWorkingTurn` (refused) and `TestNotifierNoticesANewBatchAfterAnAcceptedNotice`.
  4. **Watchdog: not the cause.** Its "tool call in flight" guard counts SpaceMan tool calls only (the MCP dispatcher),
     not Bash or other local tools, and a control making tool calls is not stalled; it nudges once per working turn.
  5. **Node: honours `working`.** `inputGate` maps it to `GateQueued`; a refusal is acknowledged as rejected with a
     reason, which central treated as "due again" for the items but (3) kept the run's mark.
  That space's central rows (read for the investigation) then showed: notices to its control were typed and accepted at
  the turn's start (16:10Z) and mid-turn (16:21Z); **no message to control was created** from 16:21Z until after the
  turn; later messages became available 52–77 s after they were created, which fits the one-per-turn mark and the
  minute. The reported waste was the workers: they had **finished** between 15:10Z and 15:55Z (tasks control set to
  done) and sat idle with their runs open until control stopped them at 16:34Z, and nothing told control about them.
  The hand-back check (ADR-0099 addendum) covers only a task still `running`. No log line recorded queued, held or
  refused notices, so refusals could not be confirmed either way.
- **Decision:**
  1. **The mark lasts only while the notice is in flight.** The notifier records the notice's command with the mark and
     releases it when the node answers (`OnCommandAck`, after commit), as well as on a new turn, the run at its prompt,
     or a fetch. A refused notice is retried at the next sweep; after an accepted one, the next **new** batch is noticed.
     Items an accepted notice announced are available and are not noticed again, so a turn gets one notice per new batch.
     The mark is set inside the queueing transaction, so a node ack cannot land before it. **Accepted exposure
     (operator's explicit decision, 2026-12-04, "accept one per minute"):** the cadence stays at most one typed notice per
     run per minute, so up to 60 typed sends in a 60-minute working turn (ADR-0110: at most 1 per turn), each with a
     race window of about 250 ms (6 of 33 timed sends in the live test) onto a permission prompt (THREAT_MODEL T-62,
     LIMITATIONS). It does not apply where prompts cannot appear (auto mode, allow rules, SpaceMan's PermissionRequest
     hook denying). `notice_while_working: 0` is the off switch.
     Unchanged: at most one notice per run per minute, never while one is unanswered, and every ADR-0110 guard (Claude
     Code only, `working` with no kind, herdr-core `if: working`, never blocked, a dialog kind or flag, a takeover, a
     usage-limit wait, a run not running; the switch `notice_while_working`).
  2. **The watchdog's nudges are unchanged** (one per working turn, released by a SpaceMan tool call).
  3. **Finished workers left open.** The watchdog tells control when a live worker run has sat idle for
     `worker_idle_watchdog_minutes` while its task is done, failed or cancelled, asking it to stop the run with
     `spaceman_worker_stop` or give it its next step, and reminds it once more when the run is still open and idle as
     long again (message keys per run, task and status). The notices are messages, so they reach a working control as
     queued notices too. A task in review is left out: it is already backlog for control, and its worker may be needed
     for changes. Nothing is typed into the worker. Where a run has several tasks, a running one wins, then any other open
     one, then a finished one, for every worker check. A run idle with an account-level failure class gets the stuck notice
     only, not this one. The notice is not yet gated on `worker_stop_after_handback_minutes` (feat/worker-autostop must add that).
  4. **Diagnosable notices.** Central logs each queued notice (run, command, working flag, counts; Info), each input
     the node refused with the node's fixed reason (Info), and, at Debug, why a candidate was held (rate limit, in
     flight, mid-turn with the switch off). The node logs each refused `run.input` with its reason. Never the text.
     The node's "accepted" means herdr-core pasted the line and pressed Enter, not that the model read it: Claude Code
     shows a line taken mid-turn as a `❯ SpaceMan:` prompt line and hands it to the model with the next tool result.
- **Alternatives:** keeping one notice per turn and only releasing the mark on a refusal: messages arriving later in a
  long turn would still wait for its end. Stopping finished workers automatically: control may still want them, so it
  is told instead. *(Amended by ADR-0120: auto-stop is added, on by default; the notice remains for the statuses auto-stop
  does not stop, and for every finished worker when `worker_stop_after_handback_minutes` is 0.)*
- **Consequences:** a long working turn learns of each new batch within about a minute of it arriving (once the running
  tool returns). The accepted risk of ADR-0110 now applies per new batch rather than per turn, still at most once a
  minute per run; `notice_while_working: 0` turns it off. Control hears of idle finished workers once per task status.
  The mark is still in central's memory: a restart may add one more notice.
- **Tests:** `internal/messages` `TestNotifierQueuesEachNewBatchIntoAWorkingTurn`,
  `TestNotifierNoticesANewBatchAfterAnAcceptedNotice`, `TestNotifierQueuesIntoWorkingClaudeTurn` (unchanged: one notice
  while unanswered); `internal/control` `TestFinishedWorkerToldOnce`, `TestFinishedWorkerGuards`. Simulated only.

## 2. Open items and unresolved contracts

| ID | Item | Blocks | Plan |
|---|---|---|---|
| K-1 | ~~hc framed protocol byte layout.~~ **Resolved 2026-11-02:** `ch u32 LE · kind u8 · len u32 LE`; DATA=0, CREDIT=1, CLOSE=2, RESIZE=3 (spike S-3). | — | done |
| K-2 | ~~Whether hc persists `env`.~~ **Resolved 2026-11-02:** yes, plaintext `restart_env` → ADR-0009 shim required. | — | done |
| K-3 | ~~hc parent semantics.~~ **Resolved 2026-11-02:** children killed when the parent program exits or is killed, unless `outlive_parent` → ADR-0017 lease guard. | — | done |
| K-4 | ~~Whether Pulse `durable` grants accept name patterns.~~ **Resolved 2026-11-02:** exact names only; DELETE permitted → fixed name + delete/recreate (ADR-0011). | — | done |
| K-5 | ~~ghostty-web package and API.~~ **Resolved 2026-11-02:** `ghostty-web` 0.4.0 (MIT): `init()`, `new Terminal({cols, rows, theme, fontSize, fontFamily, disableStdin, scrollback})`, `open`, `write(string \| Uint8Array)`, `resize`, `reset`, `dispose`; WebAssembly is inlined (ADR-0020; since ADR-0076 the page compiles the package's `ghostty-vt.wasm` asset instead). 2026-11-03 (ADR-0046): `term.options.disableStdin` is read on every key, `onData` delivers typed input and `focus()` exists (checked in the 0.4.0 dist). | — | done |
| K-6 | ~~Official Go MCP SDK version and streamable/stdio APIs.~~ **Resolved 2026-11-02:** `github.com/modelcontextprotocol/go-sdk` v1.8.0: `mcp.NewServer`, typed `mcp.AddTool`, raw `Server.AddTool` (input schema must be an object, or it panics), `IOTransport` for stdio. Upstream client (M3-03): `mcp.NewClient` + `Client.Connect` with `StreamableClientTransport{Endpoint, HTTPClient, MaxRetries, DisableStandaloneSSE, MaxEventSize}`; the connection context is detached from the `Connect` context; `ClientSession.Tools` (paginated), `CallTool`, `Close`. Transport failures surface as JSON-RPC code -32005. | — | done |
| K-7 | ~~TipTap extension set.~~ **Resolved 2026-11-02:** `@tiptap/react`, `starter-kit`, `markdown` (official Markdown parse/serialize), `extension-image`, `extension-list` (task lists), `extension-table`, `extension-file-handler` are MIT (npm registry). Pinned to 3.32.0 (released 2026-10-13); renderer `marked` 18.1.1 (MIT) + `dompurify` 3.4.17 (MPL-2.0 OR Apache-2.0). | — | done |
| K-8 | ~~llm-knowledge-base-template layout and licence; Piebald dream prompts licence.~~ **Resolved 2026-11-02:** KB template in `docs/contracts/kb-template.md`. Piebald-AI/claude-code-system-prompts is MIT, but its files are extracted Claude Code prompts whose text the repository licence may not cover; SpaceMan's dream prompt is written from the brief's principles and copies none of it (ADR-0027). | — | done |
| K-9 | ~~Codex ChatGPT-login token materialization (`auth.json`) vs API key.~~ **Resolved 2026-11-03:** the `codex_chatgpt_login` kind, one live copy per account linked into each `CODEX_HOME` (ADR-0053); a real ChatGPT login is not verified (no account). | SM-ACCT-002 | done |
| K-11 | ~~Hallpass applies SSO-sourced roles only to SSO sessions (its SR-26).~~ **Resolved 2026-11-02:** SSO grants are stored under `user:<id>#sso`, which only SSO sessions act as (ADR-0029); SR-26 ported as `TestReviewSR26SSOGrantsOnlyForSSOSessions` (`internal/auth`, `internal/oidc`) and `TestOIDCSignInOverHTTP`. | — | done |
| K-10 | ~~Claude `setup-token` OAuth via `CLAUDE_CODE_OAUTH_TOKEN` in interactive mode.~~ **Resolved 2026-11-02:** works interactively with an empty config dir once first-run state and folder trust are seeded (spike S-5, ADR-0021). | — | done |
| K-12 | Harbor Pilot integration design questions Q1–Q7. Answered by the operator on 2026-11-06 (ADR-0060), except **Q4**: routing of unscoped HP events (quota, access-blocked, binding/workspace/global budgets) is undecided; the interim default (control's proposal) is no automatic routing, delivery only to spaces that explicitly subscribe. Q7: a real upstream is "coming soon". | SM-GW-007, SM-GW-010 | ADR-0060 accepted 2026-11-08 with Q4 recorded as open; live-run placeholder in TRACEABILITY and RELEASE_READINESS §13 |
| K-13 | ~~Harbor Pilot 0.1.1 refuses Claude Code 2.1.317's `system`-role entries in `messages[]` (seen with the default Claude 5 model; `claude-sonnet-4-5` works).~~ **Resolved 2026-11-07:** Harbor Pilot 0.1.2 accepts them (0.1.3 downgrades them only for models known not to support them, its D-042). Re-run with Claude Code 2.1.317 on its default `claude-opus-5-5` through `serve --demo` v0.1.3 with a minted child token: `["user","system"]` got 200 and the turn completed, passed through unchanged on the demo's Anthropic-shaped upstream (`docs/contracts/harnesses.md`, Harbor Pilot 0.1.3 re-run). A real Anthropic upstream is not verified (demo upstreams only). | — | done; SpaceMan requires Harbor Pilot ≥ 0.1.3 (ADR-0060) |
| K-14 | Signature verification of Claude Code release manifests. Each version has `manifest.json.raw-sig.json` (`RSASSA-PKCS1-v1_5-SHA512` over a fixed prefix plus the manifest, key compiled into Claude Code) and a detached PGP `manifest.json.sig`; neither the key nor the procedure is documented publicly, and OpenPGP is outside the Go standard library and `x/crypto`. Until then the node verifies SHA-256 and size against the manifest only (ADR-0077; LIMITATIONS, Harness distribution). | SM-HARN-006 | Verify the PGP (or raw) signature once Anthropic documents the release key and procedure; re-check on each contract update |
| K-15 | ~~Usage-limit handling questions Q1–Q9 (failover, maximum wait, keep-alive versus park, node capacity, people, priority at reset, early stop, cross-space holds, gateway estimate).~~ **Resolved 2026-11-13:** the operator accepted every proposed default; recorded in ADR-0079 decision 10. | — | done |
| K-16 | Usage-limit behaviour not verified live (`docs/contracts/harnesses.md`, "Claude Code usage limits"): `--resume` with a **different real claude.ai account** (only different tokens against a fake API were tried; the binary has an `account_switch` auto-continue cancel); whether SpaceMan's interrupt counts as `ctrl_c` and cancels the auto-continue timer; auto-continue across a node agent restart that adopts the process; the `seven_day_opus` and `seven_day_sonnet` kinds; whether Claude Code reports OSC 7501 `error` (rather than `idle` or `done`) when a turn ends at a limit (the node scans on all three, so detection doesn't depend on it). A real limit can't be forced. Also unverified: how a real `--resume` of a parked session fails (a missing or unreadable session file), which UL-7 treats as a run that ends `failed` or `exited` before its first turn and restarts once in a fresh session (simulated only). | SM-RUN-004, SM-RUN-005 (real evidence) | Failover (ADR-0079 decision 8, off by default) is checked with two real accounts before it is relied on (T6/T7); the rest is recorded when a live limit is observed on a SpaceMan run. None had been observed when the work was documented (UL-12, 2026-11-14). ADR-0079 never interrupts a keep-alive run and parks by ending the process, so neither design path depends on the timer questions |
| K-17 | Account switching not verified with **two real claude.ai accounts** (ADR-0090; plan S-1, T1): `--resume` of a session under a different real account; `oauthAccount` in `.claude.json` after the change; whether the status line shows the new account's `rate_limits`; whether `StopFailure` and `Notification` fire as documented at a real limit (only if one can be reached cheaply). The Codex half (plan S-2, C1) is separate. Two subscription tokens come from the operator out of band; no token, email or account identity goes into the repository, logs or attachments. | SM-RUN-007, SM-ACCT-007 (real evidence) | Recorded in `docs/contracts/harnesses.md` when plan T1 runs. Until then the switch is implemented and simulated only (AGENTS.md status rules). Covers the switch path of K-16 |
| K-18 | Failover on a refused account and the transient-error retry (ADR-0111) not verified with a **real** refused account or a real API error: how Claude Code reports `authentication_failed`, `oauth_org_not_allowed`, `account_on_hold`, `billing_error`, `overloaded` and `server_error` through StopFailure in a live session; whether the program stays idle or exits after one; whether a typed retry prompt continues the turn. None was seen on the node in the 14 days before the change (2026-11-30). | SM-RUN-007 (real evidence) | Recorded in `docs/contracts/harnesses.md` when one is observed. Until then the hold, the move and the retry are implemented and simulated only (fake reports, fake clock) |

### ADR-0120 — SpaceMan stops a finished worker run after it sat idle past hand-back (`worker_stop_after_handback_minutes`)

- **Status:** Accepted, 2026-12-04 (operator decision: "build it, default 5 minutes"). Implemented and tested with simulated
  evidence (control unit tests with a fake clock, an app-level test with a scripted node).
- **Context:** SpaceMan never ended a worker run after its task left `running`. Workers that handed back (review,
  blocked, done) sat idle at their prompt until control called `worker_stop`; in one space eight accumulated, each
  holding a slot of `max_concurrent_runs` and a live program.
- **Amends:** ADR-0119, whose alternatives rejected "stopping finished workers automatically" (control may still want
  them). That stays true for the time before the limit: a worker is stopped only after it sat idle N minutes with its
  task handed back, the stop is an interrupt that keeps the worktree and session, and control can launch the worker
  again. The finished-worker notice of ADR-0119 is gated by this ADR (decision 6).
- **Decision:**
  1. **A limit.** `worker_stop_after_handback_minutes`: installation default 5, 0 turns it off, range 0–1,440 (like
     `worker_idle_watchdog_minutes`), overridable per space, shown on the Limits page and in the API and docs.
  2. **A sweep in the control watchdog.** After the hand-back check, each pass looks at the space's live worker runs
     (kind `worker`; control, dreamer and KB runs are never touched). A run is in a *finished stretch* while all of
     these hold: it is wanted and observed `running`; its program is `idle` or `done` with none of its SpaceMan tool
     calls in flight (the hand-back check's notion; a dialog reports blocked and counts as working); it has finished at
     least one turn; it has no open usage limit, no open human action it asked and no takeover; no unanswered question
     to control while its task is `blocked`; and its task is in `review`, `blocked`, `done`, `failed` or `cancelled`, or
     no task is assigned to it any more (deleted or reassigned). **Review is deliberate:** a worker whose task waits in
     review is stopped too. This was approved by the operator (human action hum_01m911mkgfetn9ny6myrnkvpeh); the cost is
     that a reviewer who wants changes launches a worker again, which the review notice and the consequences below say.
     With several tasks assigned to one run, the run is judged by the one `tasksByRun` picks (a running task wins, so a
     run holding a running task and a review task is not stopped). A task that is `running` again, or any other status
     (a preempted task is ready again), is not a hand-back.
  3. **The stretch ends** when any of these change: the task, its status or version; the run's finished turns; or a
     guard stops holding. The clock starts at the first pass that sees the stretch (after a restart of central it
     starts over: nothing is stored).
   4. **The stop.** At `N` minutes the watchdog reads the run again (it must still be idle at the same turn, unlimited
      and not taken over, with its task still handed back: a task that is running again keeps the run), and not while
      SpaceMan is already moving the run (an armed account switch or a limit wait; the stretch stays) and calls
      `fleet.StopRun` in mode `interrupt` with the reason "auto-stop: task handed back", as actor `system:worker-autostop`,
      so the stop is audited, counted and published like any stop. The worktree and the session stay.
  5. **One notification per pass.** Control gets one message, "Stopped N finished worker runs", listing each run, its
     role and its task and status; it is not sent when nothing was stopped.
  6. **Every finished worker is stopped or reported.** The finished-worker notice (ADR-0119: done, failed, cancelled)
     fires only for a status auto-stop does not stop, or when `worker_stop_after_handback_minutes` is 0; with auto-stop
     on, those statuses are covered, so the notice stays quiet and the stop's own notice is sent instead. A worker held
     back by a guard (a dialog, a takeover, a limit) is reported by neither: it is not finished from SpaceMan's view.
- **Rejected:** stopping on the task's status change itself (a worker often still writes its closing message after
  setting review, and control may send it back to `running`); a separate timer per run like control's idle stop
  (the watchdog's pass already reads the state, and a timer would not see a task change); `kill` (an interrupt
  lets the program leave cleanly).
- **Consequences:** the default of 5 minutes means a handed-back worker disappears from the live list shortly after
  review. A reviewer that wants to ask the worker something has about five minutes, then launches a worker for the task
  again. A blocked worker with an open question to control is held (the clock starts once the answer is delivered or the
  question is no longer open), so it is not stopped while waiting for its answer. A blocked worker whose question is
  never answered (or a request that is only read) is never auto-stopped. Setting the limit to 0 restores the old
  behavior. A provider that lists the limits explicitly needs a follow-up to expose the new key.

### ADR-0121 — Disk usage per space and node: an hourly node scan, reported to central and shown on the Usage page

- **Status:** Accepted, 2026-12-05. The operator answered plan §9 on 2026-12-04 with the proposed defaults. Implemented in #499, #500, #501, #502 and #503; this decision's documentation is T5. Operator request: "list how much disk each space
  uses on a node; a periodic calculation, for example hourly, is enough; also in the usage would be great to see" (the
  message was cut off there; read as "show it on the Usage page"). Plan and task breakdown:
  `docs/plans/2026-12-04-space-disk-usage.md`. Its §9 questions were answered on 2026-12-04; the answers are below.
- **Operator answers (2026-12-04):** every §9 question took its proposed default. (Q1) a Disk view on `/usage` and a card on each space's Usage page, with no alerts or quotas; (Q2) the interval in node agent config, `disk_usage.interval`, default 1 h; (Q3) one daily total per (node, space), kept 90 days, shown as a trend line; (Q4) categories only; (Q5) space:read for the per-space view, node:read for node-level figures; (Q6) retained copies node-level; (Q7) no control tool; (Q8) no alerts.
- **Context:** a node keeps each space's data in several places under its data directory: the space folder
  (`spaces/<workdir>/`: configured repositories, `worktrees/`, `work/`, `dreams/`, and `instances/<id>/` with each
  instance's Claude Code and Codex folders and saved attachments), role memory (`memory/<space_id>/`), Claude Code auto
  memory (`automemory/<space_id>/`), run folders (`runs/<run_id>/`) and Claude Code scratch folders under `tmp/`. The
  rest is the node's own (managed harness versions, journal, retained copies of moved spaces, relocation spools). Nothing
  measures any of it: the only size SpaceMan reports is the managed Claude Code cache (`HarnessInfo.CacheBytes`).
- **Decision:**
  1. **What counts per space.** Eight categories, each attributed by path, never by content: `repositories` (the space
     folder minus the reserved folders below), `worktrees`, `work` (`work/` and `dreams/`), `sessions` (each instance's
     `claude/projects` and `codex/sessions`: transcripts), `harness` (the rest of each instance's `claude` and `codex`
     folders: caches, plugins, file history, shell snapshots), `attachments`, `memory` (`memory/<space_id>` plus
     `automemory/<space_id>`) and `runs` (`runs/<run_id>` of the space's runs in the node journal, plus the space's
     Claude Code scratch folders in `tmp/` when the folder name maps to exactly one space). Everything else is
     **node-level** and reported separately: `harness_versions`, `journal`, `retained`, `relocations`, `tmp` (what
     maps to no single space), `unattributed` (space folders, memory and run folders no known space owns) and `other`
     (top-level folders SpaceMan does not create, such as an operator's tool caches), plus the file system's size and
     free space. Every figure is allocated bytes (`st_blocks`, what `du` shows) with a file count.
  2. **How the node measures.** One node-wide timer (not one per space, SM-ARCH-004): a scan every
     `disk_usage.interval` (agent config, default 1 h, 0 turns it off, 10 min to 24 h), the first one 2–7 minutes after
     the agent starts. The walk is one goroutine locked to its OS thread with idle I/O priority (`ioprio_set`
     `IOPRIO_CLASS_IDLE` on Linux; throttling only elsewhere) and the lowest CPU priority for that thread, an entry rate
     limit, and a time budget (`disk_usage.budget`, default 10 min). It uses `lstat` only and never opens a file or
     follows a symbolic link, counts an inode with several links once per scan (by device and inode), does not cross
     into another file system (device number differs from the data directory's), and uses an explicit stack, not
     recursion. A scan that runs out of budget, or hits an unreadable folder, reports what it measured and marks the
     affected categories incomplete; a timer never starts a scan while one runs.
  3. **Protocol.** Minor 20: `disk.usage` (node → central), a snapshot of the whole node, sent only on a session that
     negotiated minor ≥ 20, unacknowledged. The node keeps the latest snapshot in memory and sends it again after each
     welcome when it is younger than the interval, so a reconnect or a central restart does not wait for the next scan.
     Older nodes never send it; older centrals never receive it. Unknown categories are dropped by central (counted, not
     stored), so a newer node can add one without breaking an older central.
  4. **Storage.** Central keeps the latest value per (node, space, category), plus per node the last scan's times,
     completeness and file system size and free space. A snapshot replaces all of that node's rows in one transaction.
     Built: one total per (node, space) per UTC day, kept 90 days (`disk_usage_daily`, pruned by retention).
  5. **API.** Read-only operations: `get-space-disk-usage` (`GET /spaces/{space_id}/disk-usage`, space:read), `get-space-disk-usage-history` (`GET /spaces/{space_id}/disk-usage/history?days=`, space:read), `list-disk-usage` (`GET /disk-usage`: the spaces the caller can read, and nothing else), and `get-node-disk-usage` (`GET /nodes/{node_id}/disk-usage`, node:read: node-level categories, file system figures, and the spaces the caller can read by name, with the rest folded into one "Other spaces" total with no ID or name). CLI commands (`spaceman disk-usage`, `space disk-usage`, `space disk-usage-history`, `node disk-usage`), Telegram and admin MCP classes as for every operation. No agent tool (Q7).
  6. **Web.** The Usage page gets a Disk view (per space and node, a breakdown by category, the age of the measurement,
     incomplete and stale marks); a space's Usage page shows its own disk usage; node-level figures show for node:read.
  7. **No Terraform data source** (plan §7).
- **Security:** a report is untrusted node data, like a repository report: central validates the IDs, the categories
  (allowlist) and the bounds (non-negative sizes, at most 1,000 spaces per report, 4 MiB envelope) and never logs a
  path. The scan reads only metadata, as the agent's own user, under the data directory, so it reaches nothing a run
  could not already read; folder trees an agent builds (millions of files, deep nesting, hard links, symbolic links,
  FIFOs, mount points) can only make one scan incomplete. Disk figures reveal only sizes, and node-level figures need
  node:read. Not a relaxation of any requirement.
- **Rejected:** central polling nodes (a command per space per hour, against SM-ARCH-004 and more traffic); `du` as a
  subprocess (no hard-link set across folders, no budget, and its output is paths); live or inotify-based tracking (the
  operator asked for a periodic value; inotify cannot watch large trees cheaply); measuring apparent size (sparse and
  compressed files would mislead; allocated bytes is what fills a disk); per-file or per-folder detail beyond the
  categories (plan §9, Q4).
- **Consequences:** an extra metadata walk per hour per node, bounded by the budget and at idle I/O priority. The figures
  are up to one interval old (the UI shows the age), and a file hard-linked between two spaces counts for the first one
  walked (fixed order, documented).
- **Refined while building (review of #499–#503; the decisions are unchanged):** central accepts at most one disk report per node per minute (`fleet.DiskUsageMinGap`), with one in flight and one pending, the newest wins; the node sends at most one every 90 s, measured from the end of the write (`diskSendGap`). Central drops invalid entries and counts them (`dropped`) instead of refusing the report. A space's bytes count for it only while it is placed on, moving to, or has runs or repositories on the reporting node; otherwise they are `unattributed`. `get-node-disk-usage` folds the spaces the caller cannot read into one "Other spaces" entry with no ID and no name. The newest trend day is incomplete until every node that reported the day before has reported it. Interval 0 sends one empty `off` report, which replaces the node's figures. The walk keeps one frame per folder level, so its memory grows with depth. The scan metrics are on a private registry and are not served.
- **Evidence (Accepted):** #499 (T1: protocol minor 20, store, service, hub dispatch, retention): `internal/proto` `TestDiskUsageReportValidate`; `internal/diskusage` `TestReportReplaces`, `TestOlderReportIgnored`, `TestUnknownCategoriesDropped`, `TestUnknownWorkdirGoesToUnattributed`; `internal/fleet` `TestPurgeSpaceDeletesDiskUsage`, `TestDiskUsageReportDispatch`, `TestDiskUsageMinGap`, `TestDiskUsageFloodKeepsOneInFlightAndNewest`; `internal/retention` `diskusage_test.go`. #501 (T2: scanner, walk, attribution, send and resend, config): `internal/agent` `TestDiskWalkCategories`, `TestDiskWalkSkipsOtherMount`, `TestDiskWalkStopNeverWrongComplete`, `TestDiskWalkStopDuringReopenNeverWrongComplete`, `TestDiskWalkThreadPriority`, `TestDiskUsageOff`, `TestDiskUsageSendGap`, `TestDiskUsageNoOverlap`, `TestDiskUsageShutdownCancels`; `internal/app` `TestDiskUsageEndToEnd`; `BenchmarkDiskWalk`. #500 (T3: operations, permissions, stale, empty states): `internal/app` `TestDiskUsageAPIPermissions`, `TestDiskUsageAPIStale`, `TestDiskUsageNodeViewPartialRead`, `TestDiskUsageHistoryDaysTakeEffect`, `TestDiskUsageRules`. #502 (test-only follow-ups for #500). #503 (T4: web): `web/src/features/usage/DiskUsage.test.tsx`, `SpaceUsage.test.tsx`, `web/e2e/usage-disk.spec.ts`. T5 (this documentation): `make site-verify` (generated API, CLI and configuration references have no drift; Mermaid check) and `make traceability`.
- **Not verified:** a run on a real node or with a real harness (the tests use an in-process agent or fakes); the non-Linux walk (not built or tested); the scan metrics (not served, so not checked end to end).

### ADR-0122 — Paging the home walk back through an instance's runs, with a narrow fallback to the preferred account (security-relevant change)

- **Status:** Accepted, 2026-12-12 (next/v0.1.26). Amends ADR-0118 decision 1 and its consequence ("otherwise it stays
  until its next limit or an operator's relaunch"). Implemented and tested with simulated evidence only (fleet, control
  and accounts tests). Real two-account evidence stays K-17.
- **Security-relevant because:** SpaceMan moves more runs between credentials than before. An instance that SpaceMan
  alone kept on a non-preferred account, with no record of why, now goes back to the account the configuration prefers
  (the space's default, or the role pool's best tier). The target is still only an account the configuration chose,
  and the move still needs failover and `usage_limit_switch_back` on, an eligible target and an idle point.
- **Context (operator report, 2026-12-12, v0.1.25):** a space's control run (created by `system:control-autostart`)
  ran on the space's second account. The default account, bound at the same priority
  with no role pools, had two seven-day holds. The first, seen 2026-12-01 02:02:18Z from a run in another space, cleared
  2026-12-03 19:02Z; that hold caused the 2026-12-01 failover. The second was seen 2026-12-09 10:01Z and cleared 2026-12-10
  19:02Z. The control stayed on the second account after both. Every control auto-start of the instance since at least
  2026-12-04 (81 runs) named the last run's account, the second one. None of their manifests has `account_failover` or
  `account_home`. The instance's newest switch is the 2026-11-30 switch-back *to* the default account, so it names no
  origin for the second one. The move itself *was* recorded: the first run on the second account (a control auto-start,
  2026-12-01 02:02Z) carries `account_failover` {default → second, `usage_limit`}, a legitimate failover while another
  space's run held the default account's seven-day limit. Only the later auto-starts, each naming the last run's account,
  carry no record, and the 25-run walk could not see back to the first one. Central logged nothing about the account
  choice. In the code:
  1. `homeAccount` (`internal/fleet/accounthome.go`) read only the instance's newest 25 runs. All of them were
     auto-starts with no evidence, so it returned "no home". `LaunchRun`'s `ReturnHome` (`runs.go`) then kept the named
     stand-in, and the idle switch-back and the limit-wait job's pass (`switchBackOrigin`) never qualified the run.
  2. ADR-0118 treated "no evidence" as "not a stand-in", so a stand-in carried forward by name pinned the instance
     once the record was out of reach (the failover record was about 100 runs back, well within the cap below).
  3. `namedSince` saw only the walk's first page, so a person's launch after a switch, more than 25 runs back, was
     missed.
- **Decision:**
  1. **The walk pages back** (50 runs a page, at most 2000) through the instance's runs on `current`, newest first, with
     ADR-0118's evidence and stops unchanged. `namedSince` reads every run since the switch. This alone fixes the
     reported incident.
  2. **No record at all means the preferred account (defence in depth, narrow).** Only when the walk reaches the
     instance's *first* run, every run of the instance is on `current`, and each was SpaceMan's own launch (system or
     policy actor) with no failover record: the account was carried forward by SpaceMan from the very start, with
     nothing recording a choice. The home is then the account the pool prefers when nothing is avoided
     (`accounts.Preferred`): the space's default for the harness, or its only usable account, when the role has no
     pool; otherwise the role pool's usable accounts at its best priority. If `current` is one of those, it is not a
     stand-in. A walk that hits its cap keeps the account.
     It is safe because every sign of a choice still ends the walk with "no home": a run on another account (a
     usage-limit round trip and its switch-back, an operator's switch, a person's relaunch elsewhere), a person's, a
     token's or an agent's launch on `current`, and the operator's switch to it. An earlier draft also applied it when
     the walk reached a run on another account; that overrode an account a person or operator had chosen after a
     usage-limit round trip, and was dropped.
  3. **The walk is bounded where it cannot matter.** The preferred accounts are computed first. When `current` is
     one of them (an instance that never left its preferred account), decision 2 cannot apply and only one page of
     runs, with only the columns the walk reads, is looked at.
  4. A person's, a token's or an agent's launch on `current` is still a choice, and so is an operator switch to it.
  5. **Central logs the account choice.** Every launch logs `run account chosen` with the account, the account the
     launch named, and, when they differ, `account.home_from` or `account.failover_from` and its reason. A switch-back
     logs `run switched back to its home account`.
- **Rejected:** storing a home account per instance. It is new state to migrate, and it would have to be inferred from
  the same history anyway. Dropping the account from SpaceMan's restarts was rejected again for the same reason as in
  ADR-0118: an account a person named would be lost.
- **Consequences:** such a control goes back to the default account at its next idle point after the upgrade, or within 10 minutes
  through the job's pass, and later auto-starts start there. An instance moved off a non-preferred account by an
  ADR-0111 account-failure switch stays where the switch put it: the walk reaches its run on the old account, which ends
  it with no home. Changing the space's default account, or a role pool's best tier, moves an instance whose whole history
  is SpaceMan's own auto-starts on one account to the new preferred account, at its next idle point or relaunch
  (failover and switch-back on). Role pools with equal priorities keep their load spreading: every account of the best
  tier is preferred.

### ADR-0123 — Agents wait on external events through SpaceMan instead of polling (`spaceman_wait_for`)

- **Status:** Accepted, 2026-12-14 ; implemented in v0.1.27 (T1a to T8). Operator request: agents should be able to ask
  SpaceMan to wait for, for example, a GitHub Actions workflow to finish "instead of looping itself and burning tokens":
  the agent subscribes with a timeout it chooses (for example 30 minutes), idles with a waiting status, and SpaceMan sends
  it a prompt "like it typically does" when the event arrives; default prompts should say so; and it is "only available
  if the space has events matching the repos it's working with". Plan and task breakdown:
  `docs/plans/2026-12-14-event-waits.md`.
- **Operator answers (2026-12-14):** every plan §11 question took its proposed default, except Q11 (ship the
  `github-workflow-run-progress` template) and Q12 (every role may wait: control, worker, KB, dreamer, diagnostic).
  Decided by control on the design review: (A) the generic `event` kind ships, matching only events the subscription
  accepted, with a fixed-field result; (B) waits resolve as `uncovered` when their covering subscription is disabled,
  deleted or changed; (C) terminal PR states (`merged`, `closed`) get the lookback.
- **Context:** an agent that needs to know when CI finishes keeps its turn open with a sleep loop or a watch command,
  spending tokens on every poll, or ends its turn and is never told. Control can only schedule a reminder for a fixed time
  (ADR-0065), and other runs cannot at all. Meanwhile SpaceMan already receives the events: go-pulse-github publishes every
  webhook (`evt.github.<account>.webhook.<event>.<action>`), spaces subscribe through templates such as
  `github-workflow-run` and `github-check-suite` (`internal/events/template/github.go`), and `events.Service.Process`
  (`internal/events/ingest.go`) turns accepted ones into inbox items for control. The CI templates keep only failures by
  default, so a successful run is received but filtered. The notifier (`internal/messages/notify.go`) already wakes an idle
  run (or a working Claude Code turn, ADR-0110/0119) with a content-free line when a message waits; control is started for
  waiting messages and stopped when idle (ADR-0056); a usage-limited run is parked and resumed as a new run of its instance
  (ADR-0079); worker watchdogs remind idle workers and stop handed-back ones (ADR-0099 addendum, ADR-0120). A `run`
  message is read only by that run ID. Central has no GitHub API client.
- **Decision:**
  1. **Three agent tools** for every run kind: `spaceman_wait_for` (a matcher of a fixed kind, `workflow_run`,
     `check_suite`, `pull_request`, `pull_request_review`, or a generic `event` subject with filters; a required
     timeout; an optional note; `fresh` / `min_attempt` for re-runs) returning a wait ID, `spaceman_waits_list` and
     `spaceman_wait_cancel`. A run sees and cancels its own instance's waits; control any in its space. The tools appear
     only in spaces with an enabled event subscription (the principal-aware catalog path). No node protocol change.
  2. **Only for events the space receives.** A wait is accepted when an enabled subscription of the space covers its
     subject and its repository (the subscription's repository or owner scope, or, for an account-wide subscription, an
     event of that repository seen through it in the last 30 days); otherwise the call is refused with a text that names
     the missing subscription and how to get it. When coverage goes (a subscription disabled, deleted or changed by an update or by a template publish that moves it), open waits with no other cover resolve as `uncovered`.
  3. **Matching after the delivery is recorded.** At the end of `Process`, after the item (if any) and the delivery row
     are written, `Observe` records the event's fact (the newest state per workflow run, check suite or pull request, ordered by attempt and status (a check suite has no attempt: §7 gives its rule), kept 72 h) and matches the space's open waits in one transaction. Quarantined events
     never reach it; it applies the depth limit itself to filtered events. The fixed GitHub kinds see accepted and
     filtered events inside the subscription's repository scope (so "wait for green" works with the default
     failure-only CI subscription); the `event` kind sees only accepted events. `Observe` is idempotent under
     redelivery and naks at most 5 times per event before it gives up on the wait side, so ingestion never stalls on it.
  4. **Races.** A matcher pinned to a commit or a run, and a terminal PR state, is first checked against the facts in the
     transaction that creates the wait, so an event that already arrived resolves the call at once and none falls in a gap.
     Other matchers count only events first received by central after the wait was created (central's clock, not Pulse's). That includes CI waits keyed by a pull request number, which are forward only, with no lookback. Re-runs use `min_attempt` or `fresh`, or the progress template (facts only, never an item).
     SpaceMan never queries GitHub.
  5. **Durable, exactly once.** A wait is a row in central (`event_waits`), owned by the agent instance, resolved once
     (matched, timed out, uncovered, cancelled or error) with a version check; its timeout is one deadline on the shared
     timer, not a timer per wait (SM-ARCH-004).
  6. **Delivery is a message to the instance.** Messages gain an `instance` target (as human notifications have), so a
     result reaches whichever run of the instance is live next, across every SpaceMan relaunch, with nothing moved;
     control's results go to `control`. The message is deduplicated by wait and holds only constrained fields and
     code-quoted, truncated free text (outcome, conclusions, commit, run links, the agent's note); the `event` kind's
     result is a fixed summary (subscription, subject, event ID, time, item ID), never payload text. The notifier types its
     usual line and the agent reads it with `spaceman_messages` (SM-COMM-003 unchanged).
  7. **Lifecycle.** A live idle run whose instance has an open wait shows as *waiting for an event* (a derived field;
     `status` stays the program's) and spends no tokens; it keeps its slot (no parking). The hand-back and stuck reminders
     and auto-stop after hand-back hold while a wait is open; control's idle stop is unchanged (the result auto-starts
     control). An instance's waits are cancelled only when it has ended for good: no live run (`fleet.Live`, not `desired`, since a run that exits, fails or is lost keeps `desired = running`), no active limit wait, no `pending`, `parked` or `resumed` account switch, no active relocation of the space, no knowledge-base session of it that is not closed (a sleeping session wakes with its next request, and a failed one is relaunched with the same instance, so neither is ended; a result for it stays unread until then), and not control. A relocation never relaunches a run. This is checked in a transaction at every run end and at each transition that can make it true later. Unread results still addressed to the instance move to `control` at that point (`instance_ended`), so a result written and not yet read is not lost.
  8. **Limits:** `event_wait_max_minutes` (default 24 h), `event_waits_per_instance` (10), `event_waits_per_space`
     (100), and 60 creations per instance per hour.
  9. **UI and API:** the run list and workbench show the waiting state, what is awaited, the deadline and a cancel
     action; the space's Events page lists waits. `list-event-waits`, `get-event-wait` (run:read in the space),
     `cancel-event-wait` (run:control).
  10. **Prompts:** `builtinOrientation` (`internal/catalog/resolve.go`) tells every run in such a space to call
      `spaceman_wait_for` and end its turn instead of polling; the starter `implementor.md`, `reviewer.md`,
      `planner.md`, `kb.md` and `control.md` say when (new installations; existing role prompts are not changed).
- **Security:** a wait reads only events its own space's subscriptions received, scoped by the credential's space, never
  by arguments. For the fixed GitHub kinds, matching events that a subscription's content filters drop gives the space's
  agents nothing outside the repository scope the space subscribed to, and only as fixed fields; the generic `event` kind
  matches only accepted events, so it is no oracle over events the operator chose to drop. Untrusted text (workflow,
  branch and check names) is code-quoted and truncated as in the item templates (T-03); no payload, log or secret is
  copied. Counts and rates are bounded per instance and per space. Not a relaxation of any requirement; the build adds a
  threat-model row with the matching work (plan T1b).
- **Rejected:** a tool call that blocks until the event (the turn stays open and `working`, the harness's tool timeout
  ends it, and it cannot survive a restart); central polling GitHub (no credentials, and a poll per wait is what
  SM-ARCH-004 forbids); typing the event summary into the terminal (event text would become prompt input); scheduled
  messages as the only answer (a fixed time, not the event); a wait or result owned by the run rather than the instance
  (lost at every limit-wait resume or account switch); matching before `Apply` (it would let schema-invalid or too-deep
  events match and could not name the item); time cuts on Pulse's `ce-time` (clock skew).
- **Consequences:** agents stop polling CI; a waiting run still holds its `max_concurrent_runs` slot. "All CI green"
  needs the agent to name the workflows it expects (paths preferred, names are not unique), since events don't say which
  checks are required. Results for events SpaceMan never received (a core subscription's lost message, an event older
  than 72 h) arrive as timeouts. The `messages` table is rebuilt once for the `instance` target.
- **Implementation (v0.1.27):** T1a to T8 are in `next/v0.1.27`: the migrations for facts, waits and the `instance` target, `internal/eventwaits`, the three agent tools, the API, CLI and limits, the run state and the Waits tab, the watchdog guards, the progress template and the prompts (T6). The evidence is TRACEABILITY SM-EVT-020; the limits are LIMITATIONS, Event waits. No live run against Pulse or GitHub has been done for the waits: the tests use fixtures and an in-process Pulse server.

### ADR-0124 — The usage-limit scan reads a transcript to its end in passes (security-relevant change)

- **Status:** Accepted, 2026-12-16 (next/v0.1.28). Amends ADR-0079 decision 1 (the node's transcript scan) and THREAT_MODEL
  T-44. Implemented and tested with simulated evidence (`internal/agent` tests). The cause was established from a real
  transcript's sizes and offsets.
- **Security-relevant because:** it relaxes a T-44 bound. One scan read at most 64 MiB of a run's transcript, and the
  rest waited for the next status change. A scan now reads to the end of the file. It still reads at most 64 MiB per
  pass under the node-wide scan lock, and it journals the offset after each pass, but the total work of one scan is now
  bounded only by the transcript's size. That file is the run's own transcript on the node's disk.
- **Context (operator report, 2026-12-16, central v0.1.27, agent 0.1.26, Claude Code 2.1.348):** a space's control hit
  its weekly limit. At every wake, control auto-start resumed the same session on the same account. The wake prompt was
  refused at once with a typed `usage_limit_reached` record (`seven_day`, with a reset). Claude Code then sat at its
  usage-limit screen prompt until auto-start killed the run and started the next one. No run was flagged. The session's
  transcript was about 493 MiB, with each limit record in its last 200 KB. A new run's scan starts at offset 0 (ADR-0079
  reads past a resumed session's history by timestamp). Such a run got at most two scans: the idle one at launch and the
  one at its end. Together they read about 128 MiB and never reached the record. So no hold was placed, and failover
  had nothing to avoid.
- **Decision:** when a pass stops at its budget with more of the file left, and its offset moved forward, `limitScan`
  runs another pass at once. A pass that cannot move forward is not repeated: a wrap-up turn longer than the budget
  restarts at its note. Neither is a pass whose offset could not be journaled. This applies to the scans at a turn's
  end, at a StopFailure and at the run's end.
- **Rejected:** raising the budget: any fixed budget fails on a longer transcript. (Starting a resumed run's scan at the
  transcript's size at launch was first left as an optimisation; the follow-up below adopts it.)
- **Consequences:** a run that resumes a long session reads the whole history at its first scan, in several passes. A
  scan pending behind it on the same node waits between passes, not for the whole file. The limit is found at the first
  scan of the run that hit it, including the scan when the run is killed.
- **What this fix alone did not close:** the node sent the run's ended report before the run-end scan, so a run killed
  at the limit prompt (no turn ended, so no earlier scan) reported its limit only after central had handled the end.
  Central's OnRunEnded (the supervisor's restart after a watchdog kill, or a recovery) relaunched on the same account
  before the hold existed: **one wasted relaunch per limit remained.** Central itself was already correct: a limit that
  arrives with the ended report is held in the same transaction, before OnRunEnded runs (`TestLimitFirstSeenWithEndedReportHoldsBeforeRelaunch`).
- **Follow-up (same release), node agent only, no protocol change:**
  1. Run end: for a Claude run the final scan runs before the ended report is sent (`limitScanBeforeEnd`). It journals
     the limit without reporting it, and the ended report, which is built from the journal, carries it. It waits at most
     5 s (`limitEndBound`), so a run's end is never stuck behind the scan lock or a slow disk. When the bound passes,
     the report goes without the limit, and the limit the scan finds afterwards is sent in a report of its own.
  2. A run's scan starts at the transcript's size at launch, taken before the program starts (`limitStartOffset`), so
     nothing the run writes is skipped. The records before it are not applied anyway: a limit or wrap-up record older
     than the run's start is read past (`notBefore`), and with no open limit a usage record clears nothing
     (`TestLimitScanSkippingHistoryChangesNothing`). The passes of the fix above stay for the other cases (a long
     transcript the run itself wrote, an agent restart at offset 0).
  3. When the dialog watch flags a dialog the run is scanned for a limit (after `limitSettle`), so the hold is placed
     while the run is live, before anything kills it.

### ADR-0125 — SpaceMan's own restarts carry only what a launch chose over the role and profile
- **Context:** control auto-start (ADR-0056), the supervisor's relaunch and the usage-limit wait resume (ADR-0079) named
  the last run's `launch.model` and `launch.settings`. Those are the *resolved* values, so naming them turned a
  profile's value into a launch override that every later restart carried on: after a profile moved to another model,
  workers followed it and control did not.
- **Decision:** a run's launch records `model_override` and `settings_override`, the model and the settings keys the
  launch itself gave, beside the resolved ones. SpaceMan's own restarts and resumes name only those, so everything else
  is resolved from the role and profile again, as for a new worker. The override is recorded again on each restart, so it
  carries on. A resumed session takes the new `--model`. If a profile has no model, a resumed Claude session keeps its last model
  (`--resume` without `--model`). Additive fields in the stored launch JSON; no migration and no
  node protocol change.
- **Rejected:** reading the manifest's `effective.*.origin == "launch"`: control runs already pinned by earlier
  restarts record exactly that origin, so they would stay pinned.
- **Consequences:** runs launched by an earlier version record no override, so their restarts follow the profile, also
  where a person had chosen the model. A settings change to a role or profile, a permission mode included, now applies at
  control's next start; the policy ceiling applies to it as to any launch. A run resumed after a usage limit follows the
  profile too.

### ADR-0126 — The node deletes ended instances' folders after a retention, and only when central agrees

- **Status:** Accepted, 2026-12-22 (next/v0.1.30). Implemented and tested with simulated evidence (in-process central and
  agent, a fake runner, real files). Not yet run on a real node.
- **Context (operator request):** every launch that starts a new agent instance creates
  `<data_dir>/spaces/<space>/instances/<instance>` (the harness's configuration, caches, plugins, saved attachments and
  local transcripts), and nothing deleted it. One space had gathered 731 folders, 20 GB.
- **Why the node cannot decide alone:** only central knows whether an instance may run again (a usage-limit wait, an
  account switch, a relocation, a knowledge-base session that is not closed, control's or a dream's own instance, an
  unfinished task) and whether it stored a transcript whole. The node's journal marks an upload done also when central
  refused it. And only the node knows its live programs, unshipped recordings, unacknowledged role memory and what is on
  its disk. So both must agree.
- **Decision:**
  1. **Setting.** The node agent's `instance_retention`: 24 h by default, 1 hour to 1 year, 0 turns the deletion off (no
     timer, no request).
  2. **Pass.** One node-wide timer: the first pass 10 to 20 minutes after the agent starts, then hourly. It lists the
     instance folders of the spaces the node holds a valid lease of and leaves out the ones its journal shows live or
     recently ended.
  3. **Central confirms (protocol minor 21).** The node asks with `instance.prune_check` (at most 50 instances of one
     space) and central answers with one `instance.prune_verdict`. Central only reads. It keeps an instance it has no
     run of, one whose space is not placed on and leased to the asking node, one event waits would not call ended for good
     (`InstanceEndCheck`, ADR-0123 decision 7), a dream configuration's instance, one with a run that holds an
     unfinished task, and one whose last run ended within the retention by central's clock.
  4. **The node checks again** under the instance's lock, which a launch takes to journal its run: its runs, unfinished
     uploads, final usage reports and dream positions, recordings, role memory in every role, and each local transcript
     against the size central stored. A session with transcripts in more than one project folder keeps the folder:
     central names a session and a size, not which file it got.
  5. **Fails closed.** No connection, no answer in 30 seconds, an older central, an error or any doubt keeps the folder.
     The next pass asks again.
  6. **Kept because the folder holds the only full copy:** a transcript over 64 MiB (central keeps only its start), Codex
     sessions (never uploaded), and transcript bytes that an enabled, scheduled dream which reads the role has not read.
     A dream that only runs by hand holds nothing.
  7. **Deletion.** The folder is first renamed to `.pruned-<instance>`, one step, so a launch never meets a half-deleted
     folder; an interrupted deletion is finished by the next pass. Entries are deleted through open folder handles, no
     symbolic link is followed (a link is removed, not its target), and a folder on another file system or mount is left.
  8. **Pace.** At most 50 folders and 15 minutes a pass, 500 entries a second, on a thread at idle I/O priority (Linux). A
     backlog of 731 folders clears in about 15 hours.
  9. **Log.** Each pass logs `instance folders pruned` with the folders and bytes deleted, the folders kept by reason, the
     failures and whether more is waiting.
- **Compatibility:** a node of minor 21 with an older central asks nothing and deletes nothing. A central of minor 21
  refuses the message from an older session and never sends one unasked. No migration.
- **Security:** no requirement is relaxed. A verdict alone deletes nothing: it can only name instances the node asked
  about, and the node's own checks still apply. THREAT_MODEL T-65.
- **Rejected:** deciding on the node from the journal (it cannot see a wait, a switch or a failed upload); central sending
  a delete command (a stale or repeated command would delete by itself, and the node would need every check anyway);
  deleting by the folder's age (control and knowledge-base instances are old and in use); uploading transcripts whole or
  Codex sessions first (a larger change of its own).
- **Consequences:** the node counts the retention from the last change of a run's journal row, so a command that reaches
  the node after the run ended (a repeated stop, sent at the next reconnect) keeps the folder up to one retention longer.
  An instance's old conversation can't be resumed once its folder is gone; a launch that names the
  instance again starts with a new folder. The transcripts of Claude Code's subagents, which SpaceMan never uploads, go
  with the folder. Folders with a very long transcript or a Codex session stay until someone removes them by hand.

### ADR-0127 — A runner host owns herdr-core, so the node agent restarts without ending runs (security-relevant change)

- **Status:** **Accepted**, 2026-12-22 (operator request; the operator's answers to §11 of the design note are below). Implemented (plan tasks T1–T11),
  with simulated and stand-in evidence only; the cutover of real nodes and its evidence (T12) are open, and so is Q4. Plan, option comparison, tests and tasks:
  `docs/plans/2026-12-22-agent-restart-keeps-runs.md`. It amends ADR-0034 (the agent unit) and builds on ADR-0017 (lease guard), ADR-0090 (parking) and ADR-0098 (resume after a restart).
- **Number:** ADR-0127. ADR-0125 (#554) and ADR-0126 (#557) are the entries above it.
- **Security-relevant because:** stopping the agent no longer ends the node's runs at once. They go on until the agent is
  back or the lease guard ends them, at most lease + grace + 10 s after the last renewal (175 s by default). The immediate
  stop moves to the runner host. The journal also starts to hold hashes of live runs' tokens.
- **Context:** the agent starts herdr-core, so the core, its holder and every run share the agent's cgroup or container, and
  restarting the unit or the container ends them all. The adoption of ADR-0017 and SM-NODE-009 only ever worked where the
  agent is a plain process. Even there it is incomplete: run tokens are kept in memory only, so an adopted run's tool calls
  are refused, and the journal keeps neither the disconnect policy nor the grace.
- **Decision:**
  1. **A runner host.** `spaceman-agent runner-host` runs as its own systemd unit or container, supervises the core and does
     nothing else. The agent (`runner.mode: external`) only connects and never starts a core. `embedded` stays available.
  2. **Adoption is made complete.** The journal keeps the run token's SHA-256 and the lease's policy and grace; the
     herdr-core client reconnects; the bridge waits for a restarting agent; a live run terminal unknown to the journal is
     stopped and reported.
  3. **Enforcement is unchanged.** The lease guard runs under the runner host and reads the same lease file. No bound is
     extended for a planned restart, which has about 165 s with the default settings.
  4. **Stop everything** means stopping the runner host. Central gets a node drain (`wait`, `park`, `stop`).
  5. **Version skew.** Terminal names, labels, run files and the bridge protocol become an additive-only adoption contract.
     Runs keep the helper binary they were launched with, from a root-owned versioned directory. `spaceman-agent check` runs
     before the old agent stops. A herdr-core upgrade needs a drain until adoption across versions is verified.
  6. **Runs restart only on purpose.** An operation restarts one run at its idle point, or now, by parking and resuming it
     (cause `planned_restart`). `restart_needed` shows which runs would change; it never restarts one.
- **Operator answers (2026-12-22):** Q1 yes: the split is the documented default for new installations, and `embedded` stays for existing ones. Q2 yes: stopping only the agent leaves runs alive for up to about 3 minutes; stop the runner host to stop everything. Q3 yes: `restart_needed` only informs. Q5 yes: a planned restart waits up to 10 minutes for idle, then interrupts, as account switches do.
  **Q4 is still open:** whether a control agent may restart runs in its own space. Until the operator answers it, this ADR gives no control agent that right; draining a node stays with people.
- **Rejected:** `KillMode=process` (unowned processes after a stop, private `/tmp` removed under live runs, nothing for
  containers); the agent re-executing itself (a unit restart or a container recreate still ends everything); the systemd FD
  store (keeps descriptors, not processes); one scope or container per run (needs far more privilege); helpers in the
  agent's data directory (a run could replace the binary that handles other spaces' secrets).
- **Consequences:** agent upgrades and configuration changes no longer cost work. Nodes have two units to deploy and two
  versions to track. The switch to the new layout ends a node's runs one last time. Changes to the runner's image,
  toolchain or environment still restart all of its runs, by parking them.
- **Evidence so far:** spike S-9 in `docs/contracts/herdr-core.md` (hc 0.1.17 on Linux): programs survive a core restart and
  crash, and the restart and recreation of a separate agent container; the lease guard still ends them when the agent stays
  away. S-12 (T8) swapped the core from 0.1.17 to 0.1.23 under stub programs, which stayed live. CI runs the units under
  systemd and the example's containers with a stand-in for herdr-core. Not verified: the units or containers with a real
  herdr-core, other version pairs, and a real harness.
