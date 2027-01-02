# SpaceMan — Known limitations

> Honest list of things SpaceMan does not do or does not guarantee. Each entry links to a requirement or ADR.
> This file is required reading before production use, and it is updated whenever a limitation is found or removed.

## Product boundaries (by design)
- **Trusted-team model.** SpaceMan is not a hostile multi-tenant system. Every operator with a node shell can read and change that node's spaces (SM-SEC-001).
- **No sandbox.** A space folder is not an isolation boundary. Agents with shell access can read other spaces' folders on the same node
  and bypass MCP mediation (SM-INV-007).
- **Runtime secrets are visible on the node.** Harness credentials have to exist in the harness process environment or config dir. Root
  or the agent's OS user on the node can read them (SM-ACCT-005).
- **No approval interception of arbitrary commands.** Enforced approvals cover only operations SpaceMan itself performs (MCP gateway
  tools and built-in privileged operations). Harness permission prompts that SpaceMan does not integrate stay in the terminal or need a takeover (SM-APPR-005).
- **At-least-once events.** Durable event ingestion is at-least-once, with deduplication on the event ID. Core NATS subscriptions are at-most-once and non-durable (SM-EVT-011, ADR-0042).
- **No hard currency limits.** Usage data may be delayed or missing. Unknown usage is shown as unknown (SM-REC-005, SM-LIMIT-003).
- **Single active central instance.** No high availability. Recovery is restore-from-backup (ADR-0001).
- **No infrastructure provisioning.** SpaceMan never creates machines, containers, networks or cloud resources. Operators
  install `spaceman-agent` and its harnesses on machines they own and enroll each node (SM-INV-004).
- **Only SpaceMan's own runs are managed.** A harness or other program started from an agent's shell, or by hand on a
  node, is not a managed worker: it has no run, lease, run credential or recording, and SpaceMan cannot prevent it
  (SM-RUN-003, SM-INV-007).

## Event ingestion
- **Pulse connections only.** Connections use the go-pulse SDK with Pulse `.creds` (a client tag is required), also for
  core NATS subscriptions; a plain NATS server without Pulse-issued credentials cannot be connected. Direct GitHub
  webhooks are not implemented (SM-EVT-019).
- **GitLab webhooks are untried and unfinished.** Sources, the endpoint, delivery, the API, the CLI and the web UI are built (ADR-0129,
  SM-EVT-021…028), but nothing has been tried against a live GitLab, waits for pipelines and merge requests included. A wait by commit
  or merge request ends with the first pipeline that finishes, and starting a manual job of a finished pipeline leaves its
  earlier result standing until it finishes again. Delivery writes
  one item at a time: one event for 200 subscriptions took about 3 s on a loaded development machine (71 to 83 items a
  second with small events, 49 to 51 with events of 753 kB), and other writes waited on average 39 to 81 ms each meanwhile
  (ADR-0129). There are gaps by design: an event sent while SpaceMan is unreachable is lost unless a
  person resends it from GitLab, which keeps a limited history and may be set not to log deliveries; and a push of more
  branches or tags than GitLab's limit (3 by default) sends no webhook. Also: GitLab 19.7 and later does
  not log successful deliveries of a new webhook unless that is turned on, so an event something else answered with success
  cannot be resent; bodies over 4 MiB, bursts over 3,000 a minute per source and requests that find no place to be read or
  processed in time are refused and lost, and count towards
  GitLab's disabling of the webhook; a secret-token source (needed before GitLab 19.0) has no replay protection beyond the
  token, and before 17.4 duplicates are recognised only by identical bodies within 10 minutes, so of two real events with
  the same body in that time **the second is lost**; events without a project (group-level epics) are counted and not
  delivered; restoring a backup loses the
  events accepted after it and brings back dropped secrets and revoked grants (every webhook source is disabled until an
  administrator has reviewed it, but SpaceMan cannot say which of them changed since the backup); and a grant follows a path, so a new project
  that takes over a renamed project's path inherits it.
- **A new sign-in can lose a pasted signing token.** When an SSO session's sign-in is no longer recent, saving a GitLab
  source leaves the page to sign in again, and a token pasted into the form is gone: generate it again in GitLab's still
  open webhook form.
- **What GitLab webhooks keep is bounded by fixed limits.** A source keeps at most 100,000 finished messages, so a very
  busy one forgets a message's ID before its 30 days and a later resend makes a second item. A webhook subscription's
  quarantine loses its resolved and oldest entries over 100 entries or 16 MiB (1,000 and 64 MiB per space), and every entry
  after 30 days; Pulse quarantine has no such limit. Cleanup runs hourly, so a source can be over the row limit in between.
  Administrators get no notice in the UI yet when a source fails, falls silent or loses events: watch the metrics.
- **Core NATS subscriptions lose messages by design.** No replay, redelivery or cursor; messages are lost while SpaceMan
  is down or disconnected, after a storage failure, when the client drops them as a slow consumer, and over the
  ingestion rate. Subjects must still be Pulse subjects under `evt.`. Without a `Nats-Msg-Id`, messages are
  deduplicated by a content hash, so identical messages without an ID or `ce-time` count once (ADR-0042).
- **Lag is pending counts, not time.** `spaceman_ingest_consumer_pending` is the number of messages a JetStream consumer
  has not delivered, summed over subscriptions and refreshed every 30 seconds; there is no per-subscription or
  age-of-oldest lag metric (labels stay bounded).
- **Grants are the Pulse operator's job.** Each subscription needs exactly the durable grant its page shows
  (`durable:<subject>:<durable>`, or `subscribe:<subject>` for core NATS). A missing durable grant shows up as a timeout
  in the subscription's error, not as a clear permission error (go-pulse v0.1.3 behaviour); a missing subscribe grant
  is reported as such. The in-process test server models only subscribe permissions, not Pulse's grants.
- **Live go-pulse-github evidence uses its own fixtures and no GitHub account.** A running pulse-github v0.1.0 published
  its `issues_opened` and `push` webhook fixtures to a real pulsed (`make test-real-pulse`). Its GitHub App
  installation lookup was answered by a local stand-in serving pulse-github's own test JSON, so the real GitHub API was
  not involved. There is no upstream pull request fixture, so the PR template has no real evidence.
- **The comment, review and CI templates have no live evidence.** `github-pr-comment`, `github-issue-comment`,
  `github-pr-review`, `github-pr-review-comment`, `github-workflow-run` and `github-check-suite` (ADR-0061) are tested
  against payloads derived from GitHub's documented webhook shapes and pulse-github's normalisation code, not against
  events a live pulse-github published. Lifecycle actions (closed, reopened, ready_for_review, …) keep the existing
  issue and pull request templates' generic rendering, which still puts the issue or pull request title in the item
  title.
- **Paused-space policies cover event items only.** A subscription's `while_paused` (defer, wake or stop, ADR-0049)
  decides about the items it creates. Other inputs of a paused space (operator items, worker messages, schedules,
  task and run notices) still reach a control run that runs under **Hold** at once. A `stop` subscription's durable
  events wait only as long as the Pulse stream keeps them; core NATS messages published while it is stopped are lost.
  Deferred notices are sent for items still `new` at the resume, oldest first, at most 10,000 per resume; the rest go
  out at the next resume or central start (SM-EVT-014).
- **Definitions are edited as JSON.** A custom definition (in the subscribe dialog) and a template draft are written as
  JSON text, checked as you type and by the server, with a sample-event preview; there is no field-by-field visual
  editor (SM-EVT-017).
- **A pull request wait for `closed` or `merged` can be answered from a stale close.** The wait is answered from the
  stored fact when it is created, and its coverage needs only `pull_request.closed`. When no subscription of the space
  also delivers `pull_request.reopened`, a reopen is never seen and the fact stays `closed` for its 72 hours of
  retention, so a new wait is answered at once from a close that a reopen has undone (ADR-0123).

## Event waits (ADR-0123)

- **No GitHub query.** SpaceMan holds no GitHub credentials and never asks GitHub. A state it never received (an event
  older than the 72-hour retention of facts, or a core NATS message that was lost) is unknown: the wait runs to its
  timeout, and the timeout result says what was seen.
- **Facts are kept 72 hours.** A wait pinned to a commit or a run, and a wait for a pull request's `merged` or `closed`
  state, is answered from the stored facts when it is created. Other waits see only events first received after they
  were created.
- **Re-runs need a flag or the progress template.** The default workflow template sees only completions. A re-run is
  waited for with `min_attempt` (with `run_id`), with `fresh` (a re-run that completed before the call is not counted,
  and the wait runs to its timeout), or with the `github-workflow-run-progress` template. A check suite has no attempt
  number, so `fresh` counts only a completion first received after the call.
- **Workflow names are not unique, and required checks are unknown.** Use the workflow file path (`.github/workflows/ci.yml`)
  in `workflows`. SpaceMan does not know which checks a branch requires, so "all CI green" is only as complete as the
  workflows the agent names.
- **Core subscriptions can miss events.** A lost core NATS message is not replayed, so a wait on it times out.
- **A waiting run keeps its slot.** It is not parked, so it holds one of its space's concurrent run slots until the event
  or the timeout (at most `event_wait_max_minutes`).
- **The stuck check's idle-failure trigger is held back while a run waits.** An account failure during the wait can go
  unflagged until the wait's timeout.
- **A sleeping knowledge-base session reads its results late.** Nothing wakes a sleeping session for a message, so a result
  for it stays unread until the session wakes with its next request. If the session closes first, the unread result moves
  to control.
- **No live evidence yet.** The waits are tested with event fixtures and an in-process Pulse server. No live run against
  a pulsed or GitHub has been done, so SM-EVT-020 has no real evidence.

## Event publication
- **Off by default; nothing is back-filled.** Events of a period with `events.outbound.enabled: false` are never
  published, and rows left pending when publication is turned off are dropped after the retention (ADR-0030).
- **At least once, no global order.** Consumers must deduplicate on `Nats-Msg-Id`; JetStream deduplicates retries only
  within its 2-minute window. Events of different subjects can arrive in any order (SM-OBS-004).
- **Automation depth follows recorded links only.** An installation drops events carrying its own `spaceman-origin`
  (unless a subscription opts in with `ingest_own` for its own run dialog events at depth 0, ADR-0104, or for every space's in an operations space an administrator granted fleet scope, ADR-0106), and quarantines events whose `spaceman-depth` reaches the space's `event_depth` (default 8, ADR-0049). The depth
  passes from an event to its inbox item, to tasks created from the item (`origin_kind` inbox_item) and their
  subtasks, and to their events. Runs, human actions, approvals, memory and KB events carry no depth: a change control
  makes on its own judgement after reading an item starts a new chain, bounded only by the run, tool-call and budget
  limits. A publisher that is not SpaceMan can send any depth, including none (SM-EVT-016).
- **No interrupted-execution event.** Approval executions marked interrupted by a central restart are not published.
- **Real Pulse evidence is local only.** Publication ran against a real `pulsed` v0.1.3 with nats-server 2.15.1 in its
  development profile on loopback (`make test-real-pulse`), with a client granted `publish:evt.spaceman.>`. pulsed's
  production profile (TLS behind a proxy) has not been run.

## Accounts
- **Codex API keys are stored on the node.** Interactive Codex reads an API key only from a stored login, so the node
  keeps it in each Codex instance's `CODEX_HOME/auth.json` (0600) between runs, rewritten at every launch; it is not
  removed when the account is deleted (ADR-0054). Claude Code credentials still reach a run only through the launcher.
- **A Codex ChatGPT login belongs to one node.** The node keeps one live copy of each ChatGPT login, which Codex
  refreshes in place; a refresh token works once, so the same login used on two nodes stops working on one of them
  after the first refresh. The copy stays on the node (0600, readable by the agent's user and root) and is not removed
  when the account is deleted. A real ChatGPT login has not been used: the layout was verified with codex-cli 0.166.0
  using an API-key file (ADR-0053, SM-ACCT-002).
- **Resuming a Codex run is not verified with a real Codex.** The node reads the session ID from the rollout file whose format was
  read from Codex's source (`docs/contracts/harnesses.md`). If a version writes it differently, the run comes back in a fresh
  session and is told so.
- **No real Codex run on an OpenAI account yet.** There is no Codex or OpenAI credential to run with. Real codex-cli
  0.166.0 runs through SpaceMan were made only against Harbor Pilot `serve --demo` with synthetic upstreams
  (`TestRealHarborPilotGatewayRuns`, 2026-11-08). They show the launch through the shim, a model turn and a second
  prompt by safe input, but not an API-key or ChatGPT login.
- **Claude first-run keys are observed, not documented.** SpaceMan seeds `.claude.json` keys seen in Claude Code
  2.1.316 (ADR-0021); the `lspRecommendationDisabled` seed was read from the 2.1.336 binary, not run against a live dialog; a Claude Code upgrade must be re-checked with the opt-in real suite.

## Harness distribution
- **Managed Claude Code is opt-in.** With `harness.claude.manage` off (the default) a run executes whatever `claude`
  its `PATH` resolves to, and an unpinned run records no version. A profile pin on such a node runs only when it equals
  the detected version, and a channel pin (`latest`, `stable`) fails there.
- **A node's reported version can lag by up to 30 minutes.** From protocol 1.11 a connected node re-reports its
  harness versions when its Claude Code cache or a channel target changes and at least every 30 minutes (SM-HARN-008);
  an unmanaged `claude` updated by hand shows up at the next periodic report. Older agents report only when they
  connect. The manifest's `node_default` is the last report; the run row holds what actually ran.
- **Pins need protocol 1.11.** Central refuses to send a pinned launch to an older node agent: the run fails as
  `node_too_old`. A node learns pins only from launches it has seen, so GC may remove a pinned version that no launch
  has used for 30 days. The next pinned launch downloads it again.
- **Checksum-verified, not signature-verified.** Under ADR-0077 the node accepts a downloaded Claude Code binary when
  its SHA-256 and size match the version's `manifest.json`, fetched over HTTPS from the release host or the operator's
  mirror. The manifest's signature is not checked until the release key and procedure are documented (K-14), so
  whoever controls that host or mirror controls the binary.
- **Live runs keep their version.** Under ADR-0077 a new version reaches new runs only; a running conversation moves
  only if it is stopped and resumed. Resuming across versions was checked once, 2.1.317 to 2.1.322 in print mode
  against a fake API (`docs/contracts/harnesses.md`, Distribution).

## Harbor Pilot gateway
- **Gateway runs need updated agents.** A node agent below protocol minor 9 can't hand the token to a harness, so
  central fails a routed launch to it as `agent_too_old` before minting, rather than let the harness start on the
  node's own login (ADR-0060). Update every node of a space before opting the space in.
- **A Harbor Pilot outage stops the space's gateway runs.** There is no fallback to a direct account (Q1): when
  Harbor Pilot is down, or its parent token is revoked or expired, every launch of a routed harness fails (at mint, as
  `gateway_unavailable`), and running runs lose model access. Revoking the parent in Harbor Pilot is the emergency stop
  for every gateway run at once (THREAT_MODEL T-39), and for the same reason a single point of failure for every
  opted-in space. Recovery is a new parent saved on the connection; runs that lost access must be relaunched.
- **No token refresh inside a run.** A run's token lives for the space's token lifetime (24 h by default, 15 min to
  7 days, Q2). A harness can't be given a new token while it runs, so a run that outlives its token loses model
  access and must be relaunched. A re-sent launch gets a fresh token only before its harness starts.
- **Codex's default model may not be routed.** A gateway Codex run without a model uses Codex's own default
  (`gpt-6.1-sol` in 0.166.0), which a Harbor Pilot plan may not route: the demo answers 403 "no eligible account". Set
  the role's model, or the space's allowed models, to one the plan routes. SpaceMan doesn't pick one.
- **Repository and harness-written settings are not checked.** In a gateway run SpaceMan refuses Claude Code profile
  settings that add a credential or endpoint, and removes stored logins. It does not inspect a Claude Code project
  `.claude/settings.json` in the run's working directory (repository content), keys Claude Code or the agent wrote
  into the instance's own `settings.json`, or a Codex `config.toml` in `CODEX_HOME`. Whether a project file's `env`
  can redirect Claude Code's base URL was not tested. The same holds for direct accounts (THREAT_MODEL T-36). A Codex
  `config.toml` can't redirect a gateway run's model traffic: with codex-cli 0.166.0 the `-c model_provider…`
  overrides won over its root `model_provider`, over a `<name>.config.toml` profile (even with `--profile`, which
  SpaceMan never passes) and over its own `[model_providers.harbor-pilot]`, and a legacy `profile =` key makes Codex
  refuse to start (checked by hand against two local servers, 2026-11-08). It can still add settings the overrides
  don't set, such as extra request headers. Later Codex versions may change this precedence.
- **The run can read its own token.** A gateway run's token is in its harness's environment, as account credentials
  are. It is bound to the run in Harbor Pilot and revoked when the run ends, but stays usable until then.
- **A crash right after a mint leaves an untracked token.** If central stops between Harbor Pilot's answer to a mint
  and the transaction that stores the token, nothing records that child token. It stays valid until its TTL (the
  space's token lifetime, 24 h by default) unless it, or the parent, is revoked in Harbor Pilot.
- **Revocations and the lease-loss sweep run only in `spaceman serve`.** They run on serve's deadline timer. A
  revocation queued by another process (an admin command) waits in the durable queue until the next `serve` runs.
- **Failed revocations need a person.** A revocation Harbor Pilot refuses, or one whose parent was replaced before it
  could be done, is audited, counted (connection page, `spaceman_gateway_revocations_failed`) and left to a person;
  no human action is raised.
- **The 0.1.3 minimum is still checked by a feature probe.** A gateway that does not know `check_budget` on mint
  (before 0.1.3) is refused; a later gateway that dropped the field would look old too. Harbor Pilot 0.1.4's
  `GET /api/v1/system` is read only with the service-principal token (it needs `config.read`), so without one the
  version shows as unknown and budget status, when it can be read at all, takes the 0.1.3 path. SpaceMan never compares
  version numbers: a gateway that answers `/api/v1/system` is treated as 0.1.4 or later.
- **Budget status by project only on 0.1.4 or later.** On 0.1.3 SpaceMan still reads every budget (the list is not
  paginated) and looks the project's workspace up. A 0.1.4 gateway whose version can't be read for a moment (a failed
  `/api/v1/system` read is retried after 5 s) is read the 0.1.3 way meanwhile. The version is cached for 10 minutes:
  when the gateway at the same address is downgraded below 0.1.4 meanwhile, it ignores the filters and answers every
  budget. SpaceMan takes an answer holding another project's or binding's budget, an account budget, two workspaces' or
  an item without `remaining_e10` (which 0.1.4 always sends) as unfiltered, drops the cached version and reads every
  budget the 0.1.3 way. A gateway that sends `remaining_e10` but ignores the filters would not be detected when its
  only foreign budget is one other workspace's. A filtered read that answers 404 (the space's project or the binding
  was deleted in Harbor Pilot) also falls back to the 0.1.3 path.
- **The launch check waits at most 15 s.** Every Harbor Pilot read of one launch's budget check (version, budget
  status, a fallback) shares one 15 s deadline; when it passes, status counts as unavailable and the space's
  `on_budget_status_unavailable` decides. The read itself goes on in the background and is cached for the next launch.
- **Inactive and unknown budget states never refuse.** Scheduled, expired, disabled and any state a later Harbor Pilot
  adds are shown but never refuse a launch, so SpaceMan's early check can't refuse more than Harbor Pilot would; Harbor
  Pilot's own mint check and request enforcement still apply.
- **A re-sent budget alert is a new inbox item.** After an upgrade to Harbor Pilot 0.1.4, or after a limit is raised,
  a budget alert that already fired in the current period fires again. SpaceMan makes it one more item in the same
  correlation as the first (only a redelivery of the same event is a duplicate); it does not merge them.
- **Demo evidence only.** Everything real ran against `harbor-pilot serve --demo` 0.1.3 (and 0.1.4 for the
  `make test-harbor-pilot` suite) with its synthetic upstreams:
  connection checks, run tokens, real Claude Code and Codex runs, budgets, per-run usage, events and the Terraform
  example. No run has gone through a production gateway to a real model provider (Q7: the operator will provide one;
  the evidence map is in RELEASE_READINESS §13).
- **Unscoped Harbor Pilot events have no routing decision.** Where quota, blocked-request and non-project budget events
  should go is undecided (Q4, DECISIONS K-12); until it is decided they reach only spaces that subscribe.
- **Harbor Pilot rounds share central's deadline timer.** Revocations, the lease-loss sweep and usage reads run one
  after another on the timer that also expires human actions and approvals and fires schedules. A revocation
  call is bounded by 5 s and a usage read by 10 s. A usage round stops asking Harbor Pilot after its first transport
  failure, but a revocation round still tries each due revocation (at most 10), so a gateway that accepts connections
  and never answers can delay human-action expiry, reminders and schedules by up to about 50 s per round, again each
  time the revocations are retried.
- **The early budget refusal is advisory and up to 30 s old.** SpaceMan reuses a budget status read for 30 s (5 s
  after a failed read), so a budget used up in that window can let a launch through. Harbor Pilot then refuses the
  run's token mint (`check_budget`) or its requests. The check can't see a request in flight that is about to push a
  budget over its limit. A budget with no spend yet passes even when the first request is then refused for its own
  estimate (Harbor Pilot's rule). Budgets on an upstream account are not shown or checked, because they cover
  whichever account serves a request, not a space. Harbor Pilot doesn't check them at mint either.
- **Workspace budgets need `config.read`.** Finding the project's workspace needs the service-principal token's
  `config.read`. It is looked up only when a workspace budget exists, and cached for 10 minutes. If the lookup fails,
  budget status is unavailable for the space, and its `on_budget_status_unavailable` decides.
- **Project usage counts every client.** The Limits card's project usage is Harbor Pilot's usage of the project over all
  its clients, not only this space's runs. Several spaces sharing a project see the same figures.
- **Per-run usage arrives late and may miss a slow request.** A gateway run's usage is read about 15 s, 2 min and 10 min
  after its end. A request still streaming after the last read is not counted. A run that ended while no
  service-principal token was set gets no usage. A read failing for an hour is given up, and the run keeps what it had.
  Usage is never written as zero: a read that finds no request for the run (the ledger behind, a binding changed, a
  run that made no request) stays with the run's gateway figures only, and the run's usage stays unknown, so a gateway
  run that really made no request is shown as unknown, not zero. Harbor Pilot counts requests whose provider reported
  no usage; their tokens are unknown and not counted.
- **Budget status errors on SpaceMan's side follow the unavailable policy.** A service-principal token that can't be
  opened or a database error while reading the connection counts as "status can't be read": the space's
  `on_budget_status_unavailable` decides, and the person sees a fixed reason (details only in central's log).
- **Who may read budget status.** A space's Harbor Pilot status needs only `space_config:read`, and it shows the global
  and client-binding budgets whose spend sums every space (ADR-0060, by design).
- **Status refreshes once a minute in the UI.** The Limits card re-reads status every 60 s (central reuses a read for
  30 s); a failed read shows an error on the card.
- **Only project budgets map to a space.** The `harbor-pilot-budget` template routes a project-scoped budget to the
  space whose subscription names that project. Quota windows, blocked requests and binding, workspace, account or global
  budgets name no project: they reach only spaces that subscribe to them, and nothing routes them automatically (Q4 is
  undecided, DECISIONS K-12). A blocked request is not mapped to the run or space that sent it.
- **One item per refused request.** Harbor Pilot sends `access.request.blocked` for every refused request; refusals
  of one binding share a correlation, but each is its own inbox item. There is no digest.
- **Harbor Pilot events: relay tested against SpaceMan's test Pulse only.** Harbor Pilot's own relay was run into
  SpaceMan's Pulse-shaped JetStream test server, not into a real `pulsed`. The quota window template was never fed a
  live event (the demo emits none) and is tested on events derived from Harbor Pilot's code.
- **A new Harbor Pilot Pulse destination misses earlier events.** Harbor Pilot starts a destination at its newest
  event; anything emitted before the relay picked it up is only sent by a replay from Harbor Pilot.
- **Stricter than Harbor Pilot's own validation.** The templates' input schemas expect Harbor Pilot 0.1.3's id, name
  and amount formats. An event that differs (a forged one, or a later Harbor Pilot that changes a format) is
  quarantined, not shown.

## Usage and transcripts
- **Codex usage is unknown** unless the run went through Harbor Pilot. Its records are not verified, so direct Codex
  runs show unknown usage (never zero). Gateway runs get Harbor Pilot's figures after they end (source `harbor-pilot`).
- **Cost figures are the harness's own estimates** at list prices; SpaceMan has no price list and cannot enforce
  spending limits from usage that arrives after the fact. Budgets (ADR-0036) warn and stop new runs once reported usage
  passes them; runs already started can go past a budget, and runs with unknown usage are not counted.
- **A final usage report can still be lost** when the node agent dies between the run's end and journaling it, and is
  given up after 30 days without central's acknowledgement. A late one is booked in the hour it arrives, so hourly
  series can show a run's last growth late; totals are right. Runs that ended before protocol minor 18 are not
  backfilled (ADR-0113).

## Limits and schedules
- **Budgets are windows over runs started in the last 24 hours**, not calendar days or billing periods.
- **Node capacity bounds worker and diagnostic runs only.** Control, KB support and dreamer runs have their own pools,
  so a node can run more processes than its capacity setting.
- **Throttled event ingestion can cause JetStream redeliveries**: events prefetched by the SDK may pass their
  acknowledgement timeout while waiting; they are deduplicated and recorded as redeliveries, never lost.
- **Delivery attempts are counted from SpaceMan's delivery history** (the Pulse SDK does not expose JetStream's
  delivery count), so history removed by retention restarts the count.
- **Schedules resolve to the minute** (cron) or second (interval), handle at most 10,000 missed occurrences per gap
  individually (beyond that the gap is summarized), and there is no "run now" action yet.
- **Terraform manages limits and schedules** (`spaceman_space_limits`, `spaceman_space_queue_policy`,
  `spaceman_schedule`, ADR-0041); the queue policy has no `If-Match` in the API (see Terraform provider below).
- **Transcripts are uploaded after a run ends**, up to 64 MiB (longer ones keep their start).

## Ended instances' folders (ADR-0126)
- **A folder with a transcript over 64 MiB is never deleted.** Central keeps only the start of such a transcript, so the
  node's copy is the only full one. The node agent keeps the instance's whole folder, whatever `instance_retention` says,
  until someone removes it by hand.
- **Codex instances' folders are never deleted.** Codex sessions are not uploaded.
- **A session with transcripts in two project folders keeps the instance's folder.** Central names a stored session and its
  size, not the file it got, so the node can't tell which of the two it holds.
- **Old auto memory can go with the folder.** Before ADR-0068, Claude Code kept an instance's auto memory in the instance
  folder (`claude/projects/*/memory`). It is copied to `<data_dir>/automemory` at the instance's next launch, so an
  instance last run before ADR-0068 has no copy, and its auto memory is deleted with the folder.
- **Subagent transcripts are deleted with the folder.** SpaceMan uploads a session's own transcript, not the files Claude
  Code keeps for its subagents, so those exist only on the node until the folder goes.
- **A deleted instance's conversation can't be resumed.** A launch that names the instance starts with a new folder.
- **A scheduled dream that never gets to a transcript holds it for a while.** The folder waits until every enabled dream
  configuration on a schedule that reads the role has read the transcript to the end, until it is older than
  `dream_unread_retention` (7 days, never less than two of the dream's intervals plus a day, and counted from no earlier
  than the first start with a limit, anew after the agent was stopped for more than a day; it is then skipped and counted), or until the node's journal forgets the instance's
  runs (`journal_retention`). When that is the only reason, the folder keeps just its transcripts (`.jsonl` files under
  `claude/projects`) and the rest is deleted. A configuration that only runs by hand holds nothing.
- **In a busy space a dream does not read everything.** It takes the newest transcripts, up to `max_files` and
  `max_bytes` (20 files and 2 MiB by default); older ones are skipped unread once past the limit. It looks at no more
  than 5,000 files and folders of one instance, a session's own transcript before its subagents', and finds instances by
  their runs' last change in the journal, so a file written into an instance long after its runs ended may be missed.
  The count of skipped transcripts covers the instances a dream or the folder prune came across.
- **Folders central knows nothing of stay**, for example those of runs newer than a restored backup, and so do those of a
  space that moved away or was deleted.
- **It needs both sides.** With an older central, or while central is not reachable, nothing is deleted.
- **Non-Linux nodes have no I/O priority**; the deletion is only slowed by its entry rate.
- **Simulated evidence only.** In-process central and agent with a fake runner; not yet run on a real node.

## Usage limits
Holding accounts and parking runs at a Claude usage limit (ADR-0079, SM-RUN-004..006):
- **No live subscription limit has been observed.** A real claude.ai limit can't be forced, and none has been seen
  on a SpaceMan run yet. Every test of the feature is simulated: scripted node reports, fake transcript records in
  the shapes the contract recorded (placeholder values), a fake clock and hpfake. Real evidence covers only the gateway side: the
  quota board and the all-exhausted 429 of a real `harbor-pilot serve --demo` (v0.1.6 and v0.1.4, 2026-11-14), with a
  scripted node and harness. TRACEABILITY's real-evidence column for SM-RUN-004..006 stays empty until a live limit
  is observed (K-16).
- **Not verified with real accounts (K-16):** `--resume` of a real parked session; how a real `--resume` fails
  when its session is missing; the `seven_day_opus` and `seven_day_sonnet` kinds; whether Claude Code reports an
  `error` status when a turn ends at its limit (the node scans on idle, error and end, so detection doesn't depend on
  it).
- **A gateway reset is an estimate.** Harbor Pilot's 429 names no reset, so SpaceMan takes the earliest `until` on
  the quota board, which covers every account of the Harbor Pilot installation, not only those the space's plan routes
  to (it has no project filter), or a blocking budget's period end. A run may resume early, hit the limit again and be
  parked again (no new notice), or resume up to 15 minutes late. Without the service-principal token, or while Harbor
  Pilot names no reset, the hold is probed like any unknown reset.
- **Codex isn't covered.** Only Claude Code transcripts are scanned. A Codex run at its limit is neither kept alive nor
  parked and opens no hold; it behaves as before (control may stop or relaunch it). A Codex launch through a Harbor
  Pilot connection that a Claude Code run found exhausted is refused while that hold is open.
- **Detection follows an undocumented format.** It reads typed fields of Claude Code's transcript records, recorded
  for 2.1.317–2.1.323 (`docs/contracts/harnesses.md`). A renamed field silently stops detection, and runs then behave
  as they did before ADR-0079. Node agents below protocol minor 12 never report limits.
- **More than half of subscription waits have no reset time.** Claude Code's wrap-up path names neither the reset nor
  the kind, so such a hold is probed (one launch after 1 h, then 2 h, 4 h …, at most every keep-alive) and a parked run
  is resumed by that probe, possibly hours after the real reset.
- **A live run is parked 10 minutes after its known reset if the limit is still open.** The grace is fixed. A run that
  Claude Code's auto-continue did not wake is then stopped and resumed from its session; SpaceMan never types
  "continue" into it. A reset reported late or wrongly can park a run that would have continued by itself, which the
  resume undoes within minutes.
- **A run's transcript can hold its account.** The transcript is untrusted. A forged record can hold an account for at
  most 8 days (the clamp), in every space bound to it; any progress on the account and an operator's clear end it.
- **Model-specific weekly limits hold the whole account**, for every model, not only the exhausted one.
- **KB support and dreamer runs aren't parked**; their schedulers start them again when needed.

### Account switching and pools (ADR-0090)
- **Little real two-account evidence (K-17).** Resuming a session under another real subscription account has been
  seen to work in production. A move to another account, the `oauthAccount` change, whether the status line shows the
  new account's windows, and whether the `StopFailure` hook and the notification fire as documented at a real limit are
  all unverified: these are simulated, with a fake harness, a fake API, a scripted node and a fake clock.
- **Headroom gate is simulated only.** With `usage_limit_min_headroom_percent` above 0, a new run (a launch, a resume of a
  parked run or a switch's resume) skips an account whose known window leaves less than that share free, and waits for the
  pool's earliest reset (at most an hour: usage older than an hour no longer counts). It reads the status-line windows of
  Claude Code runs, so an account that reports none is never refused, and an unreadable usage ledger fails open.
  Running agents are never moved for it. Tested with fake windows and a fake clock only.
- **Pool order ignores utilisation.** The resolver orders by priority, then the fewest live runs, then binding order. The
  windows are recorded and shown, and the headroom gate can refuse an account, but they don't rank the pool.
- **Claude Code only.** Codex runs are not moved; a Codex run at its limit waits as before.
- **A wider pool is picked up at once, simulated only.** Binding an account, enabling it, adding it to a role's pool,
  changing the pool's order, clearing a hold, or turning failover on (or loosening a switch limit) re-checks the space's limited runs right away (with failover on): a
  parked run resumes on the new account and a run kept alive at its limit moves to it. Each pass handles at most 50
  waits and 50 runs per space; the rest wait for their own resume time. A hold that resets on its own is still found by
  the wait's resume time, not by this check. The check runs once, after the commit: if it fails (a store error, a restart
  in between), it is logged and not retried, and the next pool change, or the wait's own time, picks the runs up.
  Tested with a fake clock and a scripted node only.
- **A woken wait spends no switch budget.** A wait that a wider pool wakes resumes on another account without writing an
  `account_switches` row, so it doesn't count against the daily switch budget (as pool-exhausted resumes already don't).
  The budget is still checked before the wait is woken.
- **Switch-back is simulated only (ADR-0105).** A run a usage limit moved goes back to its original account after the
  reset, at an idle point (`usage_limit_switch_back`, on by default). Tested with a fake harness, a scripted node and a
  fake clock; real two-account evidence is K-17. It costs a restart and an uncached first request, and an idle point
  reported just before the program starts another turn can still have that turn interrupted by the stop. A run an
  operator moved, a run through Harbor Pilot and a run at a dialog or under takeover are never moved back; one
  switch-back per instance in 6 hours. A run that failover put on a stand-in account at its launch counts too, and
  SpaceMan's own restarts and resumes start on the home account when it can take them (ADR-0118). The home account is
  found from the instance's last 25 runs on the stand-in: a control pinned on a stand-in by v0.1.23 or earlier with
  older evidence stays there until its next limit or an operator's relaunch. The same 25 runs bound the check for a
  person's launch on the stand-in after a switch to it (`namedSince`): a named launch more than 25 of the instance's runs
  old is not seen, so the switch's origin counts as home again and a restart can go there.
- **Worker auto-stop is a time guess (ADR-0120).** A handed-back worker run idle at its prompt is stopped after
  `worker_stop_after_handback_minutes` (5 by default). The idle notion is the hand-back check's, so a program that
  reports plain idle while background work it started still runs can be stopped (the interrupt ends that work); set the
  limit to 0 for a space where workers do that. Workers whose task is in review are stopped too (deliberate,
  operator-approved). A reviewer that wants to talk to the worker after hand-back must do it within the time or launch a
  worker again. Timers are in memory, so a restart of central starts every clock over. Simulated evidence only (fake
  clock, scripted node). A race remains: a notice or message typed into the worker between stopFinished's re-read and
  StopRun (or just before, while the run still reports idle at the same turn) is interrupted by the stop.
- **A move ends the old process.** Background shells and subagents end with it, and the new run's prompt cache starts
  cold (an extra uncached request).
- **A move can misattribute the last tokens of the old run.** A report that is lost or late is booked with the next
  run's report (the account after the move); tokens are counted once, but to the wrong account.
- **Subscription accounts are the case covered.** The status line reports windows for subscription accounts; an
  account that reports none shows unknown use.
- **A refused account is held and the run moved, simulated only (ADR-0111, K-18).** A run whose turn stops with
  `authentication_failed`, `oauth_org_not_allowed`, `account_on_hold` or `billing_error` holds its account and is moved
  to another account of its pool (failover on). No such error has been seen on a SpaceMan run: everything is tested with
  scripted node reports, fake accounts and a fake clock. A run that reports the class for itself (the report is the
  run's own) can hold the account it is on for up to 6 hours in every space and move itself within its pool and the
  daily switch budget, then forge again on the new account: up to `usage_limit_switch_max_per_day` + 1 accounts of its
  pool per instance and day, held again after each expiry while it runs (THREAT_MODEL T-63). A refused run that could
  not move stays idle; a pool that widens later doesn't re-check it (control is told, and relaunching moves it); a
  refused run parked without an account is woken by a wider pool. A hold ends on another run's evidence only at that
  run's next turn start, at least 30 s after a clean turn; a StopFailure class that is lost on the way (bridge down, node
  restarted) makes a failed turn of a never-refused run look clean. If Claude Code exits after such an error instead of staying idle, the armed switch is
  cancelled with the run and the run is not resumed elsewhere (the hold still protects other launches).
- **Transient API errors get a retry prompt (ADR-0111, ADR-0128, K-18).** A run stopped at `overloaded` or
  `server_error` gets one fixed prompt after `usage_limit_failure_retry_after_minutes`, at most two per episode, then
  control is told. That a typed prompt starts a new turn is verified live against a scripted API only, not after a
  provider's real error. The job reads at most 200 runs per round; a run whose prompt is refused waits the full time again,
  and after three refusals by its node control is told. A prompt the node can't tell was delivered counts as sent and is
  not repeated. Message notices a node refuses at such a run go on once an hour after the third refusal, until its next turn.
- **An older node agent never types into a run stopped at an error (ADR-0128).** An agent up to v0.1.30 refuses the retry prompt
  and every message notice there. Central notices the refusals and tells control, but only upgrading the agent lets the
  prompt and the messages reach the run.
- **Only the status kind `auth` marks a run stopped by a 401 (ADR-0128).** It waits at Claude Code's sign-in prompt, where
  SpaceMan types nothing. A harness that reports a 401 in another way is not noticed.
- **Pool-exhausted notices can be late.** A space at its open-action cap, or a crash in between, raises the notice
  later, within the hour; it is dropped once its window passes, never raised for a reset in
  the past.
- **Web UI not built.** The usage page, the switches list and the pools editor are not in the web UI yet; they are
  available through the API and the CLI.
- **Harbor Pilot routing per role isn't built.** Harbor Pilot is for third-party models only; no role is routed through
  it to pick a cheaper model.

## Disk usage (ADR-0121)
- **Figures are up to one interval old.** The default interval is one hour, plus the scan time, so nothing is live. Central keeps only the latest report per node, and a lost report is replaced by the next scan. A measurement older than three intervals, or from a disconnected node, is marked stale.
- **Hard links count once, for the first space walked.** A file linked from two spaces counts under the first place the walk reaches: space folders in name order, then memory, auto memory, runs, `tmp`, and the node's own folders. The other space shows less.
- **Scratch folders in `tmp/` match by key, not by owner.** A Claude Code scratch folder counts for a space only when its project key matches exactly one space folder; otherwise it is node-level `tmp`. Keys are not always decodable to a path, so a match is a best guess.
- **Allocated bytes, not apparent size.** A sparse or compressed file shows the space it takes on disk.
- **A file moved during a scan may be counted twice or not at all.** The walk takes no snapshot.
- **Incomplete figures are lower bounds, not guesses.** A scan that exceeds `disk_usage.budget` (default 10 minutes, about 12 million entries at the default rate cap), meets an unreadable folder, or hits a memory cap marks the affected categories incomplete. A tree larger than the budget stays incomplete on every scan until the budget or the rate cap is raised.
- **Walk memory grows with folder depth.** The walk keeps one frame per folder level, a few hundred bytes each. The set of hard-linked files and the queue of folders waiting to be read are each capped at 1,000,000 entries; past a cap the scan is incomplete.
- **Non-Linux nodes have no I/O priority.** On Linux the walk runs at idle I/O priority and the lowest CPU priority for its thread. Other Unix systems only throttle it by the entry rate. The agent does not build on other systems today, so the non-Linux walk is untested.
- **The scan metrics are not served.** `spaceman_agent_disk_scan_seconds`, `spaceman_agent_disk_scan_entries_total` and `spaceman_agent_disk_scan_incomplete_total` are recorded on a private registry. The node agent has no metrics endpoint, so they are not in the [metric catalog](/operators/observability).
- **Invalid entries are dropped, the report is not.** Central drops entries with an unknown category or an invalid space ID or workdir, counts them (`dropped`, shown with `node:read`) and stores the rest.
- **At most one report per node per minute.** Central accepts one disk report per node per minute, with one in flight and one pending (the newest wins). A node sends at most one every 90 seconds, so only a burst of resends is affected.
- **No alerts, quotas or agent tool.** Disk usage raises no alert and no event, no quota acts on it, and no agent or control tool reads it.
- **Categories only.** There are no per-worktree, per-instance or per-file sizes.
- **Daily totals are kept 90 days.** The trend keeps one total per node per UTC day. A day is marked incomplete while a node that reported the day before has not yet reported it.

## Dreams
- **Token budgets are advisory.** The dreamer is told its token budget; SpaceMan enforces only the time budget (by
  stopping the run) and the evidence budget.
- **Transcripts are found where harnesses keep them** (Claude Code `projects/`, Codex `sessions/` in each instance's
  folder); other formats are not offered.
- **Evidence is copied** into the dream's folder on the node; it is as sensitive as the transcripts.

## Knowledge bases
- **Sessions are per agent instance.** A relaunched worker with a new instance gets a new session.
- **Resumed conversations depend on the harness.** A session woken from sleep continues its conversation where the
  harness supports resuming (Claude Code); otherwise it starts fresh with the same worktree.
- **The knowledge branch must not be checked out in a linked worktree**; acceptance refuses such a branch. The
  repository's own checkout may have it checked out: it is fast-forwarded with the branch. An untracked file does not
  block it unless the new tip adds a file at the same path; then the merge is refused and nothing is overwritten. Ignored
  files are never overwritten, and local changes to tracked files, an operation in progress (merge, cherry-pick, revert,
  rebase) or a moved HEAD fail the acceptance. If the branch or HEAD moves after the merge landed, the proposal is still reported
  merged, with a note of the tips seen; SpaceMan never resets anything.
- **The check runs with the node user's rights**, like agent programs.
- **No proposal review by agents.** Accepting is a person's decision (reviewed) or automatic after the check
  (serialized); there is no maintainer-agent workflow.

## Role memory
- **Checkpoints need an idle signal or a run end.** A harness that never reports idle (OSC 7501) is checkpointed only
  when its run ends.
- **Codex may not be able to write memory.** Codex runs get `$SPACEMAN_MEMORY_DIR`, but whether its sandbox lets it
  write outside the workspace is unverified.
- **Central needs git** to store memory, and syncs are limited to 2 MiB of new history at a time.
- **Restored or relocated memory is not merged automatically.** History central did not acknowledge is preserved and
  reported. A relocation flushes and syncs memory first; with an unavailable source, history central never received is
  lost (the acknowledgement says so).
- **The flush before a backup is best effort.** Before each backup central asks the connected nodes to checkpoint and
  sync role memory and waits at most a minute (ADR-0045). A space whose node is disconnected, runs an agent older than
  protocol minor 5, does not answer in time or has history central did not acknowledge is backed up with the history
  central acknowledged, and the manifest and the Backups page name it as possibly stale. Offline backups
  (`spaceman backup create` with central stopped) cannot flush (SM-MEM-005).
- **The memory guard is a guard against accident and against other instances, not a sandbox** (ADR-0025 addendum,
  ADR-0094). The node refuses git in a checkout with a redirected git dir, config-based hooks, links inside `.git`,
  gitlinks, a nested `.git` or a FIFO, and never stages or materialises `.claude/`, `.codex/`, `.agents/` or a top-level
  `.mcp.json`. An agent can still edit its own checkout's `.git`, and the guard is rewritten at every checkpoint and run
  start. A harness-config file an instance writes into its own checkout stays there, unshared, until the checkout is
  next prepared (and then only if the sparse checkout was not already active). Central keeps history it was already
  given, so its file listing can still show such paths. A refused checkout is not repaired by SpaceMan: the operator
  removes or recreates it.
- **Fast-forward touches only idle, clean checkouts** (ADR-0094). A checkout with local changes, a diverged history, a
  run that is working or blocked, a taken-over terminal or input still waiting for its turn is left to its next
  checkpoint, which may still preserve a conflict. `memory.fast_forward: false` turns it off.
- **A role rename can stay open until an admin acts** (ADR-0093, addendum T-H4). A busy role is refused: a rename waits
  while a run of either name (or a dream run in the space) is active on the node, and the move happens when it ends. A
  node that keeps reporting `error` leaves the rename `failed` (central does not queue the command again on an `error`),
  and the node retries an `error` only at its next agent start, not periodically. A node downgraded below protocol minor 14
  after a rename never receives it. Until it is done the rename holds launches of both names and dream launches and
  refuses a clean relocation. The exits: fix or upgrade the node and **retry** (`spaceman role retry-rename`), **close**
  it (`spaceman role close-rename`, admins only), or a `source_unavailable` relocation (which closes the open rename as
  `not_needed`). A close is final: the rename is `abandoned`, and the node's old-name folder is left on the node as an
  orphan, never deleted and never synced again, so anything it held that central never received stays only there (a later
  role of that name sets it aside under `.retained/`). A closed rename whose command the node has not received yet keeps
  refusing renames of both names until the node connects, or until an admin closes it with `--forget-node`, which
  gives up delivery (the node, if it returns, keeps the old folder as an orphan). Retry and close are not in the web UI or Telegram. A deleted role's
  leftover memory collection blocks reusing its name as a rename target. Deleting or archiving a role's memory and a web UI
  rename are follow-ups. A rename changes only its own space: the installation-wide default human policy keeps a successor
  role of the old name.

## Space relocation
- **Only explicit and only stopped spaces.** Nothing moves a space on its own; a space with active runs needs `stop_runs`.
- **Both nodes need protocol 1.3** (this release's agent). An older agent rejects relocation steps, which block.
- **Unpushed is judged locally.** The source compares branches with the remote-tracking refs it has and does not fetch, so
  a branch pushed from elsewhere after the last fetch can look unpushed (it is then refused or exported, never lost).
- **Exports have limits.** 4 GiB per relocation; ignored files are not carried; staged and unstaged changes arrive as
  unstaged changes; worktrees outside the space folder and linked worktrees of outside repositories block the check;
  a checked out submodule, or a submodule's repository kept in the Git folder, blocks the check (the node never runs
  Git inside a submodule), and it blocks the safe worktree removal too. The submodule check and the `git add` of a
  snapshot are separate steps, so the check holds for the folder as it was read; a relocation stops the space's runs
  first.
- **Credentials in remote URLs are dropped.** The destination clones with its own Git authentication; a remote that only
  works with credentials embedded in its URL fails to clone (the relocation blocks with the error).
- **Some repository URLs can't be carried.** A URL with an `@` in its path or a non-ASCII host name is not shown,
  because it can't be told apart from a URL that holds a credential. Such a repository can't be moved cleanly to another
  node: its address is not shown.
- **The destination gets a keyed repository's key at Prepare.** For a repository with a SpaceMan SSH key, the
  relocation's destination receives the key in Prepare, before the lease moves, so the destination of a cancelled or
  failed relocation has held the key in memory. Nothing is stored on that node.
- **After a restore, central knows where a space was last only from the nodes.** The space page names another node with newer
  work once that node has connected with an agent from v0.1.34 on that still has its journal and the folder. Central compares lease
  generations, not files, and moves nothing by itself. Spaces created after the backup are unknown to it.
- **Native sessions are not carried.** Runs on the destination start fresh harness sessions (project continuity only).
- **Without the source, only central's copies.** The unavailable-source flow restores acknowledged memory, the
  space's configured repositories that have a URL and the repositories the operator lists; everything else on the
  source may be lost.
- **Retention by timer runs only in `spaceman serve`.** Expired retained folders are deleted by central's relocation timer;
  the source must be connected to delete them. A source that never returns keeps its folder.
- **An older destination agent keeps a cancelled relocation's copy.** Before v0.1.34 it can't tell that copy from an older
  folder of the space, so it refuses to discard it. The next move to that node puts the folder aside under `retained/`.
- **An older source agent keeps the source folder.** Before v0.1.34 it can't tell it from the folder of a space that came back, so
  it refuses to move or delete it (`unreachable`). An upgraded agent has no record of a space that left before the upgrade
  and keeps its folder too (`kept`); delete it by hand.
- **`spaces` on another filesystem than the data directory.** Setting a folder aside is a rename, so a release with `retain` fails
  there, and so does a move to a node that still has an older folder of the space.
- **Simulated evidence only.** Two in-process nodes with a fake runner and real Git; no relocation between real machines
  is recorded.

## MCP gateway
- **Streamable HTTP servers only.** Servers started as local processes (stdio) and the older SSE transport are not
  supported; run such a server behind a streamable HTTP adapter.
- **Static headers only.** Upstream OAuth flows are not supported; use a token in a header.
- **Tools are listed at harness start.** A tool or grant added later reaches runs launched afterwards. Revocations and
  disabling apply to the next call.
- **No requests from servers.** Sampling, elicitation, roots and server notifications are not relayed.
- **Upstream state is per run.** A relaunched run, or a run whose session failed or idled out, starts a new session.
- **Approvals for gateway calls need a policy.** A gateway call waits for a person only when an approval policy covers
  its operation (`mcp.<server>.<tool>` or a prefix such as `mcp.deploys.*`); other calls run at once (ADR-0024).
- **Shell access bypasses the gateway.** Agents with shell access can reach the network directly from their node.

## SpaceMan MCP
- **Simulated evidence only.** Servers are managed through the API, the CLI and the web UI, runs use
  the tools over the agent bridge and the external endpoint is served. All of it is tested in process with the real
  agent and bridge and a fake runner (`TestSpacemanMCPOverBridge`); no real harness has driven the tools through a
  model yet. The Terraform resource is `spaceman_admin_mcp_server` in terraform-provider-spaceman (released in v0.1.0).
- **Full admin by default, by design.** The default preset is `admin` on every space and the token never expires
  (operator decisions for a trusted infra space). An agent with these tools can do what its owner can, short of the
  hard exclusions; prompt injection into that space is accepted risk T-33.
- **In-run approvals are decided in the run's space.** A dangerous call's approval request appears in the space of the
  run that made it, and anyone with `approval:decide` there may approve it, also when the call acts on another space
  or on an installation-wide target. Give `approval:decide` in the infra space only to people trusted with the
  server's reach (accepted risk, T-33).
- **Launches are writes, overrides included.** `launch-run` needs no approval under the default `approval: none`,
  also when it overrides the role's `settings.permission_mode` (up to the installation ceiling) or `account_ref`;
  only diagnostic launches are gated. Saving a space role is dangerous, because it changes every later launch by
  that role (accepted risk, T-33). Set `approval: writes` to gate launches too.
- **Owned by a person.** The token acts for the admin who created the server: if that admin is disabled or loses
  grants, the server stops working until it is re-issued by someone else.
- **External endpoint (`/api/v1/mcp`): on for every user API token.** There is no setting to turn it off, globally
  or per token; a token can do there what it can do on the API. To keep it unreachable, don't forward `/api/v1/mcp`
  from the reverse proxy (accepted risk, T-38).
- **External endpoint: OAuth is half done (ADR-0135).** The server side is there, off by default, but the web UI has no consent
  page yet, so no client can finish connecting. Until then a client must send `Authorization: Bearer spaceman_at_…`. Tested
  with a test client only; no real client has connected.
- **OAuth connections: what they don't do.** No open registration: a client that is not on the list and can't be given a client
  ID by hand can't connect. No admin access, no "all spaces" and no file upload (`create_attachment_upload`). A restore from
  a backup ends all connections. A refresh that asks for fewer scopes than the connection has is refused (`invalid_scope`);
  the connection stays.
- **OAuth connections: a repeated refresh token ends the connection.** A client that refreshes twice with the same refresh
  token, for example in parallel or after losing an answer, must be connected again. Clients are reported to do this today,
  so expect connections to be lost.
- **OAuth connections outlive a password reset.** Resetting a password, changing the second factor or ending a user's
  sessions does not end their connections, as it does not revoke their API tokens. End them too: the user their own, an
  administrator any (`spaceman token revoke` with the connection's ID), or disable the user.
- **OAuth connections: client documents are fetched with Go's default `User-Agent`.** If a publisher starts to refuse it, enter the
  client by hand (`mcp.oauth.clients`) with an ID of its own.
- **External endpoint: no heartbeat.** An answer is one JSON document after the tool has run, and nothing is sent before. No
  tool waits for an event, so answers normally take seconds, but a proxy that cuts silent connections would cut a call
  that takes longer than its limit.
- **External endpoint: no dangerous tools without a second person.** A dangerous call needs an approval from someone
  other than the token's user (that user may only deny or withdraw it), so an installation with one administrator
  can't run them through the endpoint with a user's approval: approve with the root token, or use the API, CLI or
  web UI. Dangerous tools that act on no space (accounts, Git SSH keys, HTTP MCP servers, harness
  profiles, role templates, publishing, installation-wide human policies, node writes) and sensitive reads
  (recordings, transcripts) are not offered there at all.
- **External endpoint: the root token can approve.** An approval the endpoint asked for can be approved with the root
  token; on a single-admin installation that is the documented approval path (operator decision, ADR-0063).
- **External endpoint: one message per request.** JSON-RPC batches and protocol versions before 2025-06-18 are
  refused (400), so the per-token rate limit counts calls.
- **External endpoint: the token's grants are the selection.** There is no per-token tool preset; issue a token with
  narrower grants for a narrower client.

## Skills
- **Skill loading is verified, not a skill's use.** Codex runs get skills in `$CODEX_HOME/skills` (listed in the model's
  prompt input with codex-cli 0.166.0, no model call), Claude Code runs in `$CLAUDE_CONFIG_DIR/skills`; whether a model
  follows a skill is up to the model. Codex also lists its own built-in skills (`.system`), which SpaceMan leaves alone.
- **Skills follow their latest version.** The UI assigns skills following the latest published version; pinning a
  version is available only through the API.
- **Built-in skills are seeded once.** A newer SpaceMan with an updated HallPass skill does not change the catalog
  copy; publish the new content as a new version by hand.

## Human actions
- **Terminal prompts are denied for Claude Code only** (ADR-0066). Claude Code runs never see `AskUserQuestion` or
  `EnterPlanMode`, and every run's orientation says to use `spaceman_human_ask`. A profile gets either tool back by
  listing it in its own `permissions.allow` (per tool; there is no global switch). Codex's `request_user_input` (Plan mode, or Default mode
  with its feature flag) is only discouraged by the prompt: SpaceMan sets no override for it yet, because none has
  been verified against a live Codex session. A harness's own permission dialogs still appear in the terminal.
- **Claude Code permission dialogs are denied, not answered** (ADR-0068). `skipAutoPermissionPrompt` only skips the
  one-time notice shown when auto mode starts. Auto mode still raises a dialog for `ask` rules, for reads outside the
  working directories, and when its classifier falls back to asking after repeated blocks. SpaceMan's
  PermissionRequest hook denies each of them, so an `ask` rule works like a deny in SpaceMan runs: a person can't
  approve the call from the dialog, and the agent has to ask through `spaceman_human_ask` and then find another way or
  wait for a profile change. A profile that sets `disableAllHooks` (or a managed `allowManagedHooksOnly`) turns the
  hook off, and the dialogs stall the run again. A run whose permission mode is `plan` still ends in the
  `ExitPlanMode` approval dialog; only `EnterPlanMode` is denied.
- **A run's file tools reach its whole space folder** (ADR-0068). Every checkout and `work/` is readable and
  writable. Other instances' transcripts (`projects/*.jsonl`), settings and memory are readable but not writable.
  Everything in an instance's config dir that Claude Code loads, runs or restores at a later launch is denied to edits,
  for every instance, the run's own included, whatever their number: settings, the cached `remote-settings.json` and
  `policy-limits.json`, instructions (`CLAUDE.md`, `rules/`, agents, commands, skills, …), plugins, hooks, shell
  snapshots, auto memory and transcripts (`projects/`). The run's own auto memory lives outside the space folder
  (`<data_dir>/automemory/<space>/<instance>`); the memory an instance kept in its config dir before is copied there
  at its first launch on this release. The Claude Code and Codex login files are denied entirely. Three gaps remain:
  - in the folder of an instance created after the run started, and of every other instance in a space with more than
    50 of them, the files Claude Code doesn't load at launch (plan files, background job output) are writable;
  - the protected files and the stripped settings keys are deny-lists checked against Claude Code 2.1.317, so an entry
    a later version adds is not covered until SpaceMan adds it;
  - the node strips dangerous settings keys at every launch, but keeps keys the profile set.

  This is wider than before: the shell runs as the same OS user, but each shell command passes auto mode's classifier,
  which file tools inside a working directory skip. The folder of another space stays outside, and reading it raises a
  dialog, which the hook denies, unless a profile adds the node's whole spaces folder as a directory: its runs can
  then read and write other spaces' checkouts too. Every space's instance configuration, instructions, memory and
  transcripts stay denied to edits even then (the rules cover `<data_dir>/spaces/*`). A profile's own
  `autoMemoryDirectory` is ignored (the node logs a warning), so instances never share an auto memory folder.
- **The PermissionRequest hook can still end at the dialog** (ADR-0068):
  - **Timeout.** A hook that runs past its 30 s timeout ends at the dialog. A missing or failing agent binary does not:
    the command then prints a fixed deny.
  - **A profile hook that allows.** When a profile adds its own `PermissionRequest` hook, outside auto mode the first
    answer wins, so a profile hook that allows can win over SpaceMan's deny.
- **A run waiting at a terminal prompt raises no attention item.** SpaceMan doesn't detect that a run's terminal has
  been waiting for input for a long time. Follow-up: raise an attention item when the program status reports a
  waiting prompt for more than a few minutes.
- **Approvals are advisory unless a policy gates the operation.** Enforcement covers only operations SpaceMan performs:
  built-in agent tools and gateway tools. Shell commands and a harness's own permission prompts are not intercepted.
- **Agents call again after approval.** A gated call returns at once with a request; the agent must repeat the call
  with the same arguments after the notice. An approval belongs to the run that asked, so a relaunched run asks again.
- **Interrupted executions are not retried.** If central stops while an approved operation runs, its outcome is
  unknown; it is marked interrupted and needs a new approval to run again.
- **Ended requesters are not relaunched.** A response for a run that ended is routed to a live successor run, control
  or the operators, or held for the next run of the same instance; SpaceMan never relaunches the ended run to deliver
  it (ADR-0032, SM-HUM-009).
- **Response items carry no response.** With a policy's `response_inbox` (`routed` or `always`, ADR-0049) a response
  also becomes a `human_response` inbox item, but the item holds only metadata and a pointer to the action: the
  response stays readable only by the runs it concerns. Only answers make items (not withdrawals, expiries or
  clarification requests). The default is `off` (SM-INBOX-001).
- **Search is a substring match.** The search matches every word of the query as a substring of the title or the
  Markdown text, case-insensitively, over at most the space's 5,000 pending and its most recent final actions (the
  global list: the 5,000 oldest pending); there is no full-text index, ranking, stemming or search of comments and
  responses. Needs you lists pending actions only, so its status filter offers open and in progress (SM-HUM-006,
  SM-HUI-001).
- **Clarification answers come as comments.** An agent requester answers a clarification request with
  `spaceman_human_reply`; the request itself does not change (a corrected request is a follow-up). An operator
  requester sees the question on the action but is not notified unless their notification preferences say so and the
  UI is open (SM-HUM-006).
- **Notifications are in the web UI only.** Notification preferences decide what the open web UI announces to a user
  (in-app, and desktop notifications where the browser allows them). Nothing is announced while no SpaceMan page is
  open, and SpaceMan sends no e-mail or chat messages; external systems can follow the outbound `human.action.*` events
  (SM-HUI-006). A Telegram bot and Mini App for linked users exist (ADR-0083, SM-TG-001…014); see [Telegram](#telegram).
- **Retention deletes whole actions, daily.** A finished action is deleted with its comments and notifications once
  its space's `retention_human_actions_days` has passed, by one daily pass; there is no archive tier and no per-type
  period. Open actions and finished ones that open work still refers to are kept (ADR-0045, SM-HUI-007).
- **Exports are plaintext and whole-space.** A space export holds every human action with its response; there is no
  per-type, per-period or per-requester export, and the archive is not encrypted (ADR-0045).
- **Type permissions are role minimums per space.** A type's permission names the weakest built-in role that sees,
  asks with and responds to it, and which agent roles may ask; there are no per-user lists. Hidden actions are left
  out of the lists and the pending counts, but the attention summary still counts them per space and the change feed
  still announces their IDs (they read as not found). Agents' own view of actions they asked is unaffected
  (SM-HUI-008, ADR-0050).

## Control and repositories
- **A merged pull request vouches for a worktree only through events.** A worktree whose commits are on no remote branch is
  removable when its HEAD is the head of a merged pull request (ADR-0107 decision 10), which SpaceMan knows only from a
  subscription that delivers the pull request's `closed` event; without one it stays `unpushed`. GitHub only: another
  forge has no such events here. The configured URL must name the repository as the events do (host, owner, name), so a
  renamed repository or an SSH host alias gives no match. A worktree behind the merged head (say after "Update branch" on
  GitHub) stays too. Merges are remembered for a year. A worktree that an older node agent refused after its merge was
  recorded counts as refused (tried last, left out of the cleanup message) until it is removed or the refusal ages out. Simulated evidence only
  (temporary repositories with a `refs/pull/<number>/head` ref); not run against GitHub.
- **Repository reports follow events, not a clock.** The node reports a space's configured repositories (remote,
  default branch, last fetch, changes, unpushed commits, worktrees) when a repository is added or edited, when the node
  connects, when a run of the space ends and on **Sync now**; nothing polls idle spaces (SM-ARCH-004). A report can be
  minutes old and says when it was made; work an agent is doing right now shows after its run ends or the next sync
  (SM-REPO-003). Each report asks every remote for its default branch (`git ls-remote`, 30 s each), so an unreachable
  remote slows the report down. Worktrees are cleaned up automatically only for a space whose `worktree_retention_days` is above 0 (off by
  default): the daily retention pass asks the node to remove up to 10 per space and 50 per pass of those whose run's tasks
  are all done or cancelled, counted from the later of the run's end and the tasks' latest finish time (a task without a finish
  time keeps the worktree), through the node's safe-removal check (a dirty, unpushed or held one is refused and stays). A
  refused worktree is retried on later passes and counts against the batch bounds, but it is tried after the worktrees never
  refused or refused at another HEAD, and each pass starts at the space after the one where the last pass spent the whole
  batch (in memory: a restart starts at the first space). Many worktrees the node always refuses can still delay the others,
  within a space and, with enough such spaces, across spaces for several passes, until they are cleaned up or pushed. A refusal the node
  makes before it reads the HEAD (dirty, untracked, locked, fetch failed, no remote, outside) carries none, so the HEAD the
  listing showed when the removal was requested stands in for it. Only the newest 5000 answers of the last 30 days (or four
  times the retention days, if longer) are read to tell what was refused. Otherwise remove them with git
  when done or through control (ADR-0107). Once per `worktree_cleanup_message_days`-day period (off by default: 0; set it to 7 for a weekly message) the
  same pass also sends the space's control one message asking it to tidy, only when a worktree is finished and was not refused at its current HEAD; it counts
  from the node's last report and the runs that own its worktrees, names no worktree, and removes nothing, but as work waiting for control it starts control when `control_autostart` is on and none runs (an installation with many spaces holding finished worktrees starts that many controls once per period; set the limit to 0 where that is unwanted). Only active spaces are asked. Its periods are aligned
  to the Unix epoch, and a space whose node has not reported a finished worktree gets no message. A worktree's owner is the latest run SpaceMan launched
  with its repository and branch, however old that run is.
- **Reassignment does not move work.** Reassigning a task (the task drawer, `spaceman task update --role/--run`, the API)
  records the new role and run; it never stops the run working on it or starts another: control acts on the new
  assignee. A run of another space is refused; a run ID that matches no run is accepted as given (SM-CTRL-004).
- **Incidents only from trusted triggers; pausing is unexercised with real harnesses.** A space's queue policy names
  who may raise incidents (operators and control by default; event subscriptions and templates when listed). Workers,
  schedules, other spaces and the other inbox sources can never be trusted, even when control relays them: their
  incidents become proposals an operator confirms, or are refused (SM-QUEUE-009, ADR-0050). Trusting control trusts
  its judgement, which reads untrusted content; remove `control` to make it relay trusted sources only. A preempted
  task's workers finish, are paused (their turn interrupted) or are stopped, as the policy says. Pausing sends
  herdr-core's interrupt (Esc or Ctrl+C) and has been verified only with the in-memory runner; a paused worker stays
  paused until it is resumed, and automatic resumption only restarts tasks that still have a live worker (others wait
  for control to launch one).
- **Repository credentials.** Configured repositories are cloned and fetched with the node's own Git authentication
  (SSH keys, credential helpers, Hallpass Git roles), unless a repository has an SSH key SpaceMan holds (ADR-0057).
  SpaceMan refuses URLs that carry credentials, so a remote that needs a token in its URL cannot be configured
  (SM-REPO-005, ADR-0044). A SpaceMan SSH key:
  - is used only over SSH;
  - is used only for the node's own clones, fetches and `ls-remote` of that repository. Agents' git commands in their
    terminals don't get it;
  - needs node protocol 1.7 (agent 0.1.0-rc.6 or later). An older agent ignores it, and the repository shows a note.

  While a clone or fetch runs, the key is offered on a private agent socket. Agents run as the same Unix user as the
  node agent, so one could connect to that socket and have it sign. It can never read the key, and with a read-only
  deploy key that gives no more than the checkout the agent already has.

  Shared Git SSH keys (ADR-0058) behave the same way, but open every repository their Git account can read: use a
  read-only machine user. Built-in host-key pins cover github.com only; other hosts need the repository's known_hosts. A relocation's
  destination does not clone repositories that have a key: the first sync after the move does. Production accepts `https://`, `ssh://` and scp-like URLs only; `http://`, `git://`,
  `file://` and local paths need development mode.
- **Some permanent delivery failures are retried.** A node command central can't prepare for a transient reason is
  retried with a backoff (250 ms up to 30 s) while the node is connected. A run's command whose stored payload doesn't
  decode fails the run as `invalid_command`, but a few failures that can't heal are retried the same way, with a
  warning in central's log on every pass: a repository SSH key that can't be decrypted, and a command not tied to a run
  (a repository sync, a relocation's prepare) whose payload doesn't decode. Fix the key or remove the repository.
- **Unlisted folders still work.** Workers may still use a repository folder that is not in the space's list; such a
  folder is reported as unlisted but not tracked, and a relocation carries it only as the source has it. A space has at
  most 50 repositories. A repository's name and folder are fixed; changing the folder means adding another repository
  (the old folder stays on the node).
- **Older agents get no repository syncs.** Configured repositories need node protocol 1.4 (this release's agent); with
  an older agent the configuration is kept, nothing is cloned or reported, and an explicit sync says to upgrade.
- **Retention covers recordings, transcripts, attachments and finished human actions.** Each has a period per space
  (limits, ADR-0045). Inbox items, tasks and messages themselves are kept until the space is purged (only their
  attachments expire); event deliveries and outbound events follow installation-wide retention; audit retention is
  installation-wide. A space's storage quota still bounds new uploads and deletes nothing (SM-SPACE-001).
- **Restart budget is per space and hour.** Three supervisor restarts per hour; the counter is durable (runs created
  by the supervisor, without the one fresh start after a failed resume), not configurable yet.
- **Repository-local Git programs are refused.** The node daemon refuses to run Git in a repository whose own
  `.git/config` would make Git run a program: filter, merge or diff drivers, SSH or proxy commands, credential
  helpers, includes, URL rewrites. This covers memory checkouts, KB and writer worktrees, and relocation (ADR-0039). A
  repository with Git LFS installed per repository (`git lfs install --local`) is therefore refused. Install LFS in
  the node's global Git configuration instead. Relocation downloads LFS files after the checkout with the clone's
  authentication, pinned to the remote's own URL; a failure is a warning on the prepared repository, and the files stay
  pointers. LFS objects held only on the source are not exported. Hooks never run for the daemon. Agents' own Git use inside their
  terminal is not affected.
- **The control watchdog reminds; it does not make control act** (ADR-0099). A reminder is a line typed into control's
  terminal, naming counts only; whether control acts on it is up to the agent. The watchdog's state is in central's
  memory and starts over when central restarts (which can only delay a reminder). It judges backlog from SpaceMan's own
  state: work it cannot see (a pull request waiting for a person, a repository change) is not backlog. Restarting
  control on escalation is off by default and stays within the supervisor's restart budget. It is on by default for
  nudging: set `control_watchdog_minutes` to 0 to turn it off. A control waiting at its prompt on background shells or
  monitors is reminded (ADR-0110), and so is a Claude Code control in the middle of a turn while
  `notice_while_working` is on (the reminder is queued). Simulated evidence
  only (fake clock, scripted runs).
- **A failed resume is told by the program's status.** A resumed run gets its one fresh retry only when it ends without
  having reported `working` or finished a turn (ADR-0079). One whose conversation loads but whose first request the
  provider then refuses, and which exits after that, is an ordinary end, not retried.
- **Runs an agent restart stopped are resumed a limited number of times** (ADR-0098). At most 3 automatic resumes per
  chain (a resumed run that lived 30 minutes starts again); then the task goes back to `ready` and control is told. A
  run without a task, a task already in review, a run somebody asked to stop, a control run, and a run whose node was silent so long that the
  stale-run sweeper ended it are not resumed. A run whose program never reported a status, had no turn known from its hooks and called no
  SpaceMan tool (ADR-0133) starts again with its original prompt rather than resuming a session. Simulated evidence only (scripted node, fake clock): not verified with a real agent restart.

## Recordings
- **A full disk on the node leaves a gap in the node's local recording** (ADR-0097). The run is unaffected, and its
  output still reaches central's copy and the live view. The node tries the disk again with a backoff (5 s, up to a
  minute) and the local recording resumes in a new segment once space is freed; output while it was full is missing
  from the local copy only, and also from central's if it could not be shipped meanwhile (the node disconnected for
  more than about 1 MiB of output, or the agent restarted while disconnected). Recordings of nodes older than this release end with a `trunc` record (`disk`)
  at the failure instead.
- **A run central refuses is asked about for ever with an older central** (ADR-0114). A recording central will never
  store (a run unknown to it, another node's, or a deleted recording) is answered as such only by a central at node
  protocol minor 19 or later. With an older central the node keeps probing such a run with its catch-up backoff (up to
  30 s), and the run's local recording stays until the node's journal is reset. Live output of other runs is not held
  back by it. A node gives up on a gone run in memory only and for one connection, so on each new connection to central it
  asks once more (and logs the summary line of the runs central will not store again).
- **Purging a space does not clean its node at once.** The space's folder stays until an operator deletes it. The local
  recordings and journal rows of its runs stay until `journal_retention` has passed since each run ended. The node agent
  deletes them on its hourly prune, after it has connected and central has answered that it will never store them
  (ADR-0114). With a central below node protocol minor 19, or while the node can't reach central, they stay. There is no
  immediate deletion.
- **A write failure on central's own disk** stops central's copy of that recording, and nothing marks it there. The
  node keeps its local recording. Tested: node-side only (`make test-fault`).
- **Central's retention deletes central's copy only.** `retention_recordings_days` deletes central's copy of an ended
  run's recording and nothing on the node. The node prunes its own copy with its journal: once `journal_retention` has passed
  for an ended run, central has acknowledged the run's final state and the recording is fully shipped, the run's
  recording directory is removed with its journal row. A recording directory from an earlier release that has segments
  but no journal row is kept, because a lost journal looks the same; those folders are for the operator to remove
  (`runs/<id>/recording` on the node, once the run is over). Reclaiming them with central's confirmation is designed in
  ADR-0096 and not implemented. Empty leftovers are swept after 24 hours. The recording size limit (`recording_quota_bytes`) reaches nodes at launch: an agent older than this
  release ignores it and keeps 512 MiB, and a run keeps the size it started with (SM-REC-003).
- **Old recording directories with no journal row are still kept** (ADR-0096, design only). Since the acknowledgement
  fix, central acknowledges only records it synced to disk, so a node no longer deletes the only copy of a record
  central failed to store. Directories that an earlier release left behind with segments and no journal row remain on
  the node: the node cannot tell them from a run whose journal was lost, and reclaiming them waits for central to
  confirm what it holds (protocol minor 15, not implemented).
- **A recording that failed on central is not reopened for 5 seconds.** Chunks in that window are refused and the node
  re-ships them after central closes the connection and it reconnects; a persistent storage failure keeps the connection
  closing and the run's recording incomplete on central until the disk is fixed.

## Web UI
- **The attention summary covers central, not node disks.** **Attention** (and each space overview's counters) gathers
  pending human actions, blocked and failed tasks, quarantined events, unknown and recently failed runs, budget notices,
  attachment storage near its quota, disconnected nodes, outbound dead letters, failing backups and central's storage
  health. Node disks are not reported: a full node disk shows only as a warning in the node agent's log (and, on nodes
  older than this release, as a truncated recording labelled "Truncated (quota)"). Storage health has no change-feed event, so that section refreshes with other changes
  or on **Refresh**. Memory sync state and knowledge-base work stay on their pages (SM-UI-003).
- **Terminal takeover is time-bound and keeps the terminal's size.** An admin (`terminal:takeover`) can take over a
  running terminal; automated input waits until it ends. It ends 30 seconds after the holder's page stops renewing it,
  so revoking the holder's session ends it within 30 seconds (they cannot type after revocation). Taking over does not
  change the terminal's size (see the next item). Agents older than node protocol 1.6 cannot be taken over, and the
  typed-byte count in the audit record is per central process (ADR-0046, SM-UI-004).
- **A terminal has one size, shared by everyone watching.** A program runs at the node's terminal size
  (`runner.terminal_size`, default 160×48), at its space's `terminal_cols` × `terminal_rows` when both are set, or at
  the size an admin set from the web (fit to their window, a preset or a custom size, ADR-0075). The size is per run,
  not per viewer: the view scales the font to the width, follows the cursor and scrolls with the wheel, and opening a
  page never resizes the program. Resizing needs node protocol 1.10; the node holds a set size through one extra
  herdr-core connection per sized run. The Terraform provider's `spaceman_space_limits` resource has no attributes for
  the two limits yet (the API, `spaceman limits set` and `spaceman run terminal-size` work).
- **Scrolling back reaches only what the terminal keeps.** The live view scrolls back through the browser terminal's
  scrollback (a 24 MiB limit: at least 10,000 rows at 160 columns, ADR-0080; a page reload rebuilds it from the stored
  recording), never by sending the run input. A terminal first loads only the last 1 MiB of output; earlier output loads
  when the viewer asks at the top of the scrollback (ADR-0081). A tail restores the terminal size and the DEC private
  modes in effect where it starts, not colours, and a full-screen program's rows that it never repaints can be missing
  from a tail until earlier output is loaded. A full-screen program on the alternate screen keeps its history itself,
  so watchers see only its current screen: Claude Code runs therefore use its classic renderer unless the profile sets
  `"tui": "fullscreen"`, and other full-screen
  programs (Codex's alternate screen, editors) are the same. During a takeover the wheel scrolls such a program only
  when it asks for mouse input (or xterm's alternate-scroll mode) (ADR-0064).
- **Live views and many tabs over plain HTTP.** A browser opens at most six HTTP/1.1 connections to a host. The change
  feed is shared by all tabs where Web Locks exist (HTTPS, or `localhost`); a hidden tab releases its live terminal after
  5 seconds. Over plain HTTP to another host each tab holds its own feed, so only a few tabs work at once: serve central
  over HTTPS (HTTP/2) for more (ADR-0052).
- **TanStack Table on some lists.** The attention summary and the nodes page use the shared TanStack Table component
  (sortable headers, a filter box); other lists are Mantine tables or card lists. TanStack Store holds per-browser view
  preferences (table sort and filter, human-action filters); server data stays in TanStack Query (SM-UI-001).
- **View controls keep React state.** Every form uses TanStack Form, including the schema-driven human-action fields.
  Filters, tabs, version pickers and open or closed flags are view state, not forms, and stay React state or TanStack
  Store (SM-ATT-007).

## Attachments
- **Attachments are added when writing, not later.** Inbox items, tasks (at creation), human-action requests, responses
  and comments, and messages and replies reference attachments of their space. Editing a task does not add
  attachments. Agents attach existing attachments of their space through `attachment_ids` on `spaceman_human_ask`,
  `spaceman_message_send`, `spaceman_message_reply` and `spaceman_task_create` (the same limits as the API: 20, same
  space), and upload files they produced with `spaceman_attachment_upload` (ADR-0109) to attach or reference them
  (SM-ATT-001, SM-ATT-002).
- **Agents upload only from their own folders.** `spaceman_attachment_upload` takes a regular file inside the run's
  working folder (its worktree or `work/`) or its own instance folder; a file elsewhere (the harness's scratch folder,
  `/tmp`) must be copied there first. Links (hard links included), devices, FIFOs, sockets, `..` paths and anything under an instance's
  `claude/` or `codex/` folder are refused. The node reads at most 50 MiB per file and central's upload limit and the
  space quota apply; each run may start at most 30 uploads and 256 MiB within any 10 minutes, two at a time. An upload
  nothing references is removed after 24 hours, like any upload. A node agent or central from before protocol minor 17
  can't upload: the tool says which side to upgrade (ADR-0109).
- **Attachment retention follows references, not Markdown.** An attachment expires once every item that references
  it (an inbox item's attachment list) is finished. A `spaceman://attachment/…` link pasted into another item's text is
  not a reference: that link breaks when the attachment expires (SM-ATT-006).
- **Files reach a requester only when an agent hands them over** (ADR-0132), and every requester linked to a task sees all of
  the task's files. Nothing checks what an agent hands over: there is no approval step and no switch per space, only the
  tool's warning, the audit log and taking a file back, which can't undo a download. After a take-back a worker
  can't hand the same content over for that task again, as long as the attachment that was taken back exists. A replaced API
  token doesn't see the files of the old one's items. An item whose link to the task is changed or cleared, also by a status
  change that doesn't repeat the link, no longer shows them. Restoring a backup brings back hand-overs taken back since. There is no
  event for a hand-over. The Telegram Mini App shows handed-over files but can't take them back.
- **A requester linked to a task sees the name, size, type and hash of the files the task was created with**, not their content;
  and without `attachment:read`, a new token must upload a file again to reference it (ADR-0132).
- **Exports exclude recordings and transcripts**, and an export is not encrypted (ADR-0045). Download recordings and
  transcripts per run.
- **Agents fetch attachments through `spaceman_attachment_get`** (text, or base64 up to 512 KiB per call, with ranged
  reads; a larger binary is not returned inline) **or `spaceman_attachment_save`**, which copies the whole file into the
  run's own folder on the node until the run ends (SM-ATT-005, ADR-0073). Attachments are not copied there unasked.
  There is no server-side image downscale: the harness's own file reader scales images. A saved file stays until its
  run ends; files of a run that ended while its node agent was not running are removed when the node reconciles at
  its next start, or at the instance's next launch. A node that never starts again leaves them on disk.

## Audit and logs
- **Audit retention trusts its own checkpoint.** After `retention.audit_days` pruned events, verification starts from
  the recorded hash of the last pruned event. Someone able to rewrite the database could also rewrite that checkpoint;
  this is the same boundary as the whole chain (THREAT_MODEL). There is no export of the pruned events: copy the log
  forward (`GET /audit?after=`) before they are pruned (SM-OBS-003).
- **The audit page has no forward view.** The UI pages newest first; the forward cursor is in the API and CLI.
- **No HTTP access log.** Central logs errors and component events, not every request; request counts and latencies
  are metrics (SM-OBS-001).

## Messaging
- **A forced "Message the agent" can still be dropped.** The run page's box types the text at once (`force`), but a
  program reported as `blocked` (a permission prompt, for example) refuses it, as does a takeover that starts in
  between or a run that is ending. Central has already answered 202, so the operator learns of it afterwards: the run
  page shows a "Message not delivered" toast (not for changes older than a minute, such as a replay after a
  reconnect) and the audit log records a `run.input_rejected` event with the node's reason. The text is not retried;
  send it again. Operator input containing control characters (C0, DEL or C1, except tab and newline) is refused up
  front with a 400, so an escape sequence cannot act on the program (ADR-0084).
- **A Claude Code run that reports no status is known from its hooks (ADR-0133).** Claude Code reports nothing for the rest
  of its life when the terminal answers its one question at the start later than 2 seconds. Then:
  - SpaceMan learns that it waits about a minute after a turn ended, so notices and reminders come that much later. Nothing is
    typed into a turn, also with `notice_while_working` on.
  - A person who presses a key in the terminal after the turn ended keeps Claude Code from saying that it waits. After 5
    minutes the run has no status, and 10 minutes later control and the operators are told, once per run. The same happens, wrongly, when a turn
    goes on for about 15 minutes without a SpaceMan tool call after another Stop hook kept it going, after an interrupt
    that didn't end it, or after a takeover in which somebody typed. The status comes back with the next tool call.
  - Claude Code fires no hook when a turn is interrupted. SpaceMan knows about its own interrupt and about keys typed in a
    takeover: the run then has no status after 5 minutes, and people are told 10 minutes later. An Esc or Ctrl+C that reaches the
    terminal any other way (somebody attached to it directly) leaves the run `working` until its next prompt, and nobody is told.
  - A prompt typed in the middle of a turn fires its hook when it is typed, not when its own turn starts. The two turns count as
    one, and a queued turn that runs for about 15 minutes without a SpaceMan tool call is told about wrongly. Nothing is typed into it.
  - A run started without a prompt fires no turn hook until somebody types one. It has no status, gets no notices, and nobody
    is told, because it looks like one that is still starting.
  - Without the hooks there is no status: a profile or a checkout with `disableAllHooks`, an older node agent, a run started
    before the node's upgrade. Such a run gets no notices and must call `spaceman_messages` itself. Control and the
    operators are told after 10 minutes, once per run.
  - The prompt hook tries for about 2 seconds to reach the node agent, which delays the prompt by that long while the agent is
    down. A run that reports OSC 7501 waits as long: the hook can't know that it reports. A turn that starts during a longer
    outage is not seen until its first SpaceMan tool call or the next hook. Until then the
    run counts as waiting, so **a notice or reminder can be typed into that turn**, and could answer a permission dialog
    open in it. If the agent is down for about 25 seconds from when Claude Code says that it waits, that word is lost:
    without a `Stop` that arrived, the run stays `working` until its next prompt. Resumes on an older node agent still
    count towards the limit of resumes. Interrupting the run sends Ctrl+C instead of Esc, as for every program
    without a status.
  - A menu a person opened after the turn ended is not visible, as with a reported status.
  - Evidence: the hooks were checked live with Claude Code 2.1.358 against a scripted API; SpaceMan's use of them is simulated only.
- **Terminal notices need an idle program.** Notices are typed only when the harness reports idle or done through
  OSC 7501 or, for a Claude Code run that reports nothing, through its hooks; any other program without a status gets none
  and must call `spaceman_messages` itself. herdr-core's
  own gate accepts only idle, so a `done` program gets the notice ungated after a fresh status check (ADR-0052).
  With `notice_while_working` on (the default), a Claude Code run in the middle of a turn also gets a notice, which
  Claude Code queues; other harnesses, and every run with the switch off, wait until the program is at its prompt.
- **A notice typed into a working turn can approve a permission prompt (accepted risk, ADR-0110).** herdr-core checks
  the status, pastes, then presses Enter about 250 ms later. A permission prompt that opens in between is answered by
  that Enter with its default ("Yes"), and the tool call runs (6 of 33 timed sends in a live check). The operator
  accepted this on 2026-11-30; set `notice_while_working` to 0 for a space that cannot. The same, narrower window
  exists for a program at its prompt that starts a turn by itself (a background task's notification). Closing it needs
  a send in herdr-core that re-checks the status at Enter. While a run works, a notice goes out for each new batch of
  messages, at most one per run per minute and none while the node has not answered the last one (ADR-0119). That is
  up to 60 typed sends in a 60-minute working turn (ADR-0110 allowed 1 per turn), each with the race window of about
  250 ms above; the operator accepted this cadence explicitly on 2026-12-04. It does not apply where prompts cannot
  appear (auto mode, allow rules, SpaceMan's PermissionRequest hook denying), and `notice_while_working: 0` turns it
  off. The mark is in central's memory, so a restart may add one more. Claude Code holds a queued notice until the running tool
  returns: a single tool call that runs for 20 minutes delays it that long.
- **Idle workers with a finished task are reported when auto-stop is off (ADR-0119, gated by ADR-0120).** With `worker_stop_after_handback_minutes` above 0 auto-stop stops them instead. Control gets one notice when a worker
  run sits idle for `worker_idle_watchdog_minutes` while its task is done, failed or cancelled, and one reminder as
  long again; stopping it is control's call. A worker whose task is in review is not reported (it is in control's review backlog). Simulated
  evidence only.
- **Native harness messaging is not used.** Claude Code's and Codex's own messaging features are not verified across
  standalone runs, so SpaceMan does not rely on them (SM-COMM-003).
- **Schema forms cover common fields.** Strings (with formats and enums), numbers, booleans and string lists render as
  fields; nested objects and other arrays use the JSON editor.

## Cross-space requests
- **Text only.** Attachments, artifacts and files never cross between spaces; a reply is Markdown text (at most 20,000
  characters at the detailed level) and, for knowledge requests, the KB's evidence paths.
- **Disclosure is a size and field limit, not a content filter.** SpaceMan cuts the reply to the level's length and drops
  evidence or reasons, but it cannot tell whether the text itself reveals something; the destination's control writes it,
  and the tool description tells it not to paste secrets.
- **Causation is declared.** Depth and loop protection follow `caused_by` (or the only open incoming request). A control
  that declares a request `independent` starts a new chain; that is audited, and quotas still bound it.
- **Only control asks and answers.** Operators can withdraw outgoing and decline incoming requests, but not create or
  answer them from the UI.
- **Peers are configured by ID.** The UI offers the spaces the operator can see; there is no directory of spaces an
  operator cannot read.
- **No real-harness evidence.** Cross-space settings and peers are managed through the API, the UI and Terraform
  (`spaceman_space_xspace_settings`, `spaceman_xspace_peer`, ADR-0041), tested against the simulated suite only.

## Sign-in (OIDC)
- **Real Porch evidence is local, in development mode.** Sign-in, `porch.groups` mappings, group JIT and step-up ran
  against a real Porch v0.3.0 (`make test-real-porch`, SM-AUTH-002), but Porch ran on `http://localhost` without TLS,
  its upstream was Porch's fake Google test fixture rather than Google, and a scripted browser followed the link behind
  Porch's sign-in button. Linking by invitation and the test login were not part of the real run.
- **Porch must allow the `groups` scope.** A Porch application's allowed scopes default to `openid profile email
  offline_access`; unless `groups` is added, Porch drops the scope silently and SpaceMan sees no groups.
- **SSO-only and direct sign-in are installation-wide.** Password sign-in is turned off for everyone or no one, as in
  Hallpass; there is no per-user SSO-only flag (ADR-0045).
- **Provider sign-out needs no ID token, so Porch keeps its session.** RP-initiated logout sends `client_id` and
  `post_logout_redirect_uri` but no `id_token_hint` (SpaceMan does not keep ID tokens, as in Hallpass). Porch v0.3.0
  ends its own session only with an `id_token_hint`, so against Porch the sign-out redirects back without signing out
  at Porch. Provider sign-out has run only against the in-process test provider (ADR-0045).
- **SSO grants change at sign-in.** A group removed at the provider takes effect at the user's next SSO sign-in, not
  in sessions that are already open (deleting the provider or unlinking applies at once).
- **Step-up leaves the page.** Re-authenticating an SSO session goes to the provider and back; the action that asked
  for it has to be repeated.
- **Test-login previews are in memory** for ten minutes and are lost when central restarts.
- **Changing a user's email is not an SSO change.** Identities are matched by issuer and subject, never by email, so
  editing a user's email never relinks an identity, and SpaceMan does not copy a provider's later email changes to the
  user. Changing a password user's email ends their sessions (it is their sign-in name); API tokens keep working
  (SM-API-004, ADR-0050).

## Backups and restore
- **The KEK is the single point of recovery.** Every backup file is sealed under the KEK, and the KEK is never in a
  backup. Losing it loses every backup (SM-STORE-004, ADR-0031). The sealed format (`SMBAK1`) has not had external
  cryptographic review.
- **Node state is not backed up.** Dirty workspaces and worktrees, memory not yet synced to central, node credentials,
  journals and transcripts still on nodes are outside central's backups (SM-STORE-004).
- **A restore is a step back in time.** Nodes enrolled, users and tokens created, and revocations made after the backup
  are not in it: re-enroll such nodes and review users and tokens. Approvals approved with uses left are revoked and
  must be requested again (ADR-0031).
- **Replays and duplicates after a restore.** Event subscriptions replay from their oldest stored delivery (bounded by
  delivery retention); events that arrived after the backup create their inbox items again, and an event nak'd for
  longer than the delivery retention before the backup could be outside the replay. Outbox events pending at backup
  time are published again; consumers must deduplicate by event ID beyond Pulse's 2-minute window.
- **S3 limits.** Each backup object is a single PUT (at most 5 GiB, so a database or file larger than that cannot go to
  S3). The S3 target is verified against MinIO only (`make test-real-s3`: backup, list, verify, tamper detection and
  offline restore over TLS, path-style). AWS S3 and Cloudflare R2, virtual-hosted addressing, listings past 1000 keys,
  and scheduled runs and retention against a real bucket are unverified.
- **No download from the UI or API.** Backups are fetched from their target (directory or bucket); restore is CLI-only on
  a stopped central.
- **Restore needs `git`** when the backup holds role memory, and attachments outside the data directory are restored to
  the configured `artifacts.local_dir` only.
- **Backups copy the S3 artifact store whole.** With `artifacts.backend: s3` every artifact in the bucket is
  downloaded into each backup (ADR-0048), which takes time and backup space for a large bucket. A restore writes
  the artifacts to the local folders; run `spaceman artifacts migrate --to s3` before starting central.

## Packaging and deployment
- **Linux only, and not yet run on a physical or cloud Linux host.** The production target is Linux on amd64 and arm64
  (SM-PKG-003). macOS builds are labelled unsupported. The central and agent units ran a real installation of the linux/arm64 archive under
  systemd 257 in a Debian 13 container (`make test-real-systemd`, Docker Desktop's VM). linux/amd64 has not run under
  systemd, because systemd's own services fail under Docker Desktop's amd64 emulation. The agent unit has not run
  enrolled with herdr-core. Under `Restart=on-failure` an agent or runner host that fails at start (for example, hc missing) is
  restarted every 5 s until stopped.
- **No image is agent-ready.** Neither the `spaceman` nor the `spaceman-agent` image contains herdr-core or a harness.
  SpaceMan does not bundle them, because their redistribution terms are unverified (ADR-0034). A containerized node
  needs a runtime image that the operator builds. herdr-core, Claude Code and Codex have not been run inside a container.
- **Image rebuilds are not reproducible.** Releases publish the images to Docker Hub, and operators can build them with
  `make image` and `make image-agent`. Debian package versions
  in the images are not pinned, so rebuilds are not byte-identical. The release SBOMs cover the binaries' Go modules
  and the source tree (including the UI's npm lock), not the images' Debian packages. SBOMs are produced only when
  `syft` is installed.
- **The central image has a shell.** Central needs `git`, so the image is Debian slim rather than distroless (ADR-0034).
- **An agent restart keeps runs only with a runner host**, and that setup has **not run under systemd or in containers
  with a real harness** (ADR-0127). `spaceman-runner.service` with the agent's drop-in, and
  `deploy/examples/node/compose.yaml`, avoid ending runs; `spaceman-agent.service` alone and a single container still end
  them. CI runs the units under systemd and the example's containers with a stand-in for herdr-core (a failed start,
  helper ownership, users and mounts). That a program survives the agent is checked only with `SM_SMOKE_HC`
  (`scripts/systemd-smoke.sh`, `scripts/runner-smoke.sh`), which CI sets nightly and on manual dispatch, not on pull
  requests. The tests of `install-helper` and
  of the agent's ownership check run as an ordinary user with the root rule replaced. The agent can't check that the
  runner host sees the helpers directory at the same path, and nothing removes old entries. In the Compose example both
  containers see the node credential, and they don't share `/tmp`.
- **The agent's sandbox is looser than central's.** It allows JIT memory, namespaces, `ptrace` and the full `/proc`
  for the harnesses' tooling (ADR-0034). It does not separate spaces on the same node from each other (SM-INV-007).
- **Accepted but unused agent settings.** `management_listen` and `harness.git_binary` in the agent configuration are
  validated but have no effect. The agent serves no health endpoint, and it looks up `git` on `PATH`.
- **Accepted but unused central settings.** `auth.local_login_disabled` and `nodes.command_timeout` are validated but
  have no effect: password sign-in is turned off at run time on the Sign-in providers page or with
  `spaceman oidc settings set --sso-only` (which checks first that an administrator can still sign in), not by
  configuration, and node commands use fixed timeouts. See the configuration reference
  (`site/reference/configuration.md`).
- **The S3 artifact store** (`artifacts.backend: s3`, ADR-0048) is verified against MinIO only (`TestRealS3Artifacts`
  in `make test-real-s3`); AWS S3 and Cloudflare R2, virtual-hosted addressing and listings past 1000 keys are
  unverified. Objects are not encrypted by SpaceMan (as on the local disk): use a private bucket, with server-side
  encryption if wanted. One prefix serves one installation (garbage collection deletes unreferenced attachment
  content under it). Each object is a single PUT (at most 5 GiB). Central still needs local disk for the spool:
  recordings being shipped, transcripts being received and uploads in progress. Recordings are archived to the bucket
  only once their run ends; a recording or transcript whose upload failed stays on the local disk (and is served from
  there) until central's next start. Switching the backend moves nothing: stop central and run
  `spaceman artifacts migrate`. Recordings and transcripts of runs that are not in a restored database stay in the
  bucket.
- **Upgrades are not verified.** No test upgrades a whole installation from one release to the next, and central and nodes
  on different versions are untested. A new node agent taking over running programs has not been verified with a real
  herdr-core under systemd or in containers.

## Terraform provider
- **Phases 1 and 2, not published.** The provider (its own repository, `terraform-provider-spaceman`, ADR-0047) covers what the API supports today (ADR-0035,
  ADR-0041), space repositories (ADR-0044), human-action type permissions and user profile edits (ADR-0050). The backup
  target and schedule (configuration file only) are not managed (SM-API-004). Terraform 1.11 or later is required
  (write-only arguments).
- **No server-side precondition for two resources.** The queue policy API has no version and a user's grant changes do
  not bump the user's version, so `spaceman_space_queue_policy` and `spaceman_user_grants` re-read before writing and
  refuse a change made since the refresh; a change landing between that read and the write is still overwritten.
- **Importing `spaceman_space_limits` takes every stored override.** There is no configuration at import time to tell
  which overrides are Terraform's, so the next plan clears the ones the configuration does not set.
- **Relocation through Terraform is the clean flow only.** A `node_id` change runs SpaceMan's relocation and waits; a
  refusal fails the apply. The unavailable-source flow needs an operator's acknowledgement in the UI or API. A completed
  relocation through Terraform is tested only against a fake API (the acceptance harness runs no node agents).
- **Removed fields keep their value.** Optional fields left out of the configuration are not owned, so removing one keeps
  the last value instead of resetting it. Exceptions: removing a limit from `spaceman_space_limits` clears that override,
  and cross-space peer flags and user grants are owned whole (removing one turns it off).
- **Some objects cannot be deleted.** Destroying a prompt, skill, event template, human-action type, harness profile or
  role template only removes it from Terraform's state; knowledge bases, dream configurations and users are disabled;
  a queue policy is kept and cross-space settings are reset to the defaults; spaces are archived unless
  `purge_on_destroy` is set. Recreating such an object with the same slug (or a user with the same email) fails until it
  is imported.
- **Optional template filters are not in the provider yet.** Its definition type has no `if_set` or `unless_set` and
  refuses unknown fields, so a custom template or subscription definition using them cannot be managed through
  Terraform, and the `spaceman_event_template` data source drops them when it reads a built-in that has them
  (ADR-0061). Subscribing to the built-ins by slug works.
- **Write-only rotation is explicit.** Terraform cannot see a changed write-only secret: bump its `_wo_version`.
- **Tested against a local central only** (simulated, `make acc` in the provider repository); no Terraform run against a production
  deployment, a real identity provider or a real Pulse deployment is recorded.

## Extension points
- **One implementation per interface, mostly.** Every adapter kind has a Go interface (SM-ARCH-003, ADR-0048):
  harnesses (`harness.Harness`), runners (`runner.Runner`), artifact storage (`artifacts.Store`: local and S3),
  outbound publication (`outbox.Publisher`), inbound event sources (`events.Source`: Pulse durable consumers and core
  NATS) and MCP upstream transports (`gateway.Transport`). Adapters are compiled in. The gateway speaks only streamable
  HTTP to upstream servers (no stdio or SSE-only transport), and Pulse is the only inbound event system.

- **Central has no per-IP or global connection cap** (T-43, ADR-0085). Slow-body clients are bounded per connection (5 s on
  a JSON operation and on the enrolment and MCP endpoints, 10 minutes on an attachment upload, which needs a valid
  credential, 30 s without progress), but many connections
  at once each hold a goroutine for that long. A reverse proxy or firewall in front of central is the place for connection
  limits. A client below about 43 KiB/s can't upload a 25 MiB attachment within its 10 minutes.

## Telegram

Status: built and tested against a fake Bot API server only; **never run against a real bot** (SM-TG-001…014 stay
"tested (simulated)" in [TRACEABILITY.md](TRACEABILITY.md)). The user guide is the site's Telegram page.

- **Web only.** These are refused from Telegram by classification (not hidden in the UI), in the bot and the Mini App
  alike: everything that needs a step-up, re-authentication or MFA, and every personal session operation (API tokens,
  passwords, sessions, identities, recovery codes); linking itself is started and confirmed in the web; terminal takeover,
  typing into a terminal, terminal sizes and run launches; secrets, accounts, credentials, Git keys, Harbor Pilot, MCP
  servers, skills, prompts, roles, policies, human type definitions and permissions, event connections, templates and
  subscriptions, cross-space settings; users, grants, SSO providers, the root token, audit verification, backups,
  restore, purge, retention, deleting recordings and transcripts, nodes, relocation and space state; all Telegram
  configuration; bulk approvals; HallPass approvals; the MCP endpoint; and anything in a space whose Telegram content
  level is `off`. Recording downloads, transcripts and space exports are never served to Telegram. Task creation is in the
  Mini App only (not in chat).
- **Enforced approvals are decided in the browser** unless the space sets `enforced_approvals = confirm`. Withdrawing an
  approval is never possible from Telegram, and a group never decides one.
- **The terminal is watch-only and opt-in.** A run's page in the Mini App shows its live terminal only when the space
  turns `terminal_watch` on and the link holds `terminal:watch`; never with input, takeover, resizing or replay. Turning
  the setting off, or hiding or disabling the space, ends open streams at once. It exists only in the Mini App, never in a chat.
- **Chat content lives on Telegram's servers**, not end-to-end encrypted, within the space's content level. Terminal
  output, hidden responses, non-allowlisted attachment contents and secrets are never sent to a chat. Forwarding and
  saving are turned off for messages with a body, which doesn't stop screenshots.
- **Private chats only, unless a forum group is bound.** The bot leaves at once a chat that can never be bound (a channel,
  a basic group, a supergroup without topics), waits 15 minutes in an unbound forum group and then leaves, and leaves a
  group whose binding is lost. The wait is in memory: after a restart the first update from an unbound group makes the bot
  leave, and a group that stays silent stays until it produces one. Binding needs the admin-only `telegram_group:write`.
  Telegram has **no `web_app` buttons in groups**, so a group's forms open the Mini App through a direct link instead,
  which needs the bot's Main Mini App to be set in BotFather.
- **The content level is summary-only in groups.** Whatever the space's content level, a group gets summaries, and no
  attachment is ever sent to a group chat. Group membership grants nothing: each tap is authorized as the tapping
  person's own link. A group answers only `/inbox`, `/needsyou`, `/queue`, `/runs` and `/messages` (and a short refusal to
  `/spaces`, `/space` and `/control`); every other command, and a command for another bot, is ignored silently, so `/needs`
  works in a private chat only.
- **One bot per central**, one live link per Telegram account, and a different bot revokes every link.
- **No Telegram sign-in.** A link never signs anyone in to the web app.
- **In-memory state is lost on restart:** Mini App sessions and replay memory (see the next section), conversation steps in chat,
  the collected digest, pending confirmations and the update queue. A webhook update that was acknowledged but still queued
  when central stopped is lost; the bot acknowledges captures so people can resend.
- **Digest and quiet hours need a time zone,** per user. Without one both are off; there is no server-wide zone.
- **Telegram's own limits apply:** messages are rate-limited per chat and group, long content is split or cut, and the
  sender treats a chat that answers 403 as blocked (its queue is dropped, in memory only; the link is not marked).
- **Screenshots of the Mini App are not part of the guide** (the capture pipeline covers the web app only).

## Telegram Mini App

- **Download links live in memory.** A signed download link (ADR-0083 §3.4.3) is held by central for 60 seconds and 3
  requests, at most 16 per Telegram link (a new one replaces that link's oldest) and 10,000 in all (past that a mint is refused with 429, never by evicting another link's grant); a restart drops them all and the Mini App mints a new one. A
  refused request (revoked link, removed grant) still counts as a use, and every refusal is the same 404.
- **No `tg.html` until the client shell ships.** Central serves the Mini App page from the build when `tg.html` is in
  it (TG-9b adds the entry); without it the Mini App host answers 404 for pages.
- **Sessions live in memory.** Mini App sessions (ADR-0083 §3.4.2) are held by central only: a restart, a bot change
  or turning the Mini App off ends them all, and the user reopens the app. Unsaved form input is lost.
- **Session capacity can run out.** Central holds at most 20,000 Mini App sessions (5 per link, the oldest of a link
  dropped). When every slot holds a live session, new exchanges are refused with 429 until sessions expire (idle 15
  min, absolute 1 h by default). Only valid initData of linked users opens a session, so only linked Telegram accounts
  can use the capacity up, at 10 exchanges a minute each (SM-TG-005).
- **Replay memory is bounded.** Used initData is remembered for an hour (the largest allowed max age), at most 10,000
  entries; under a flood of distinct valid initData the oldest are forgotten first (SM-TG-005). Forgetting one that has
  not expired raises an auth_date watermark: initData issued at or before it is refused, so a flush can't revive a used
  one, and a user whose initData is that old reopens the app for fresh data.
- **Refused-exchange audit is aggregated.** Refusals are counted per address (an IPv6 /64 is one address), at most one
  audit row per address a minute and 60 rows a minute in all. Refusals the cap withholds, and those an evicted counter
  still held, are added to one global count that is reported as a single overflow row a minute (source address `*`, outside
  the 60-row cap), so the rows add up to every refusal; the overflow row appears with the next refusal after its minute,
  so the latest count can wait for it. At most 10,000 addresses are tracked, the oldest dropped first, so a flood from very
  many addresses costs per-address detail (an address's refusals then show only in the overflow row), not counts.
  An address's held-back count waits for its next refusal or its eviction before it is recorded.
- **Unlinked Telegram users can fill the replay cache.** Valid initData from any Telegram user is remembered before the
  link check, so users without a link can push entries through the 10,000-entry cache like linked ones (the watermark above
  still keeps a flushed initData from being reused).
- **A token rotation ends Mini App sessions.** Each session is bound to a hash of the bot's signing key; a new bot token
  (same bot ID) refuses the sessions opened under the old one.

## Pending verification (not yet guaranteed)
- **Dead-daemon enforcement** (ADR-0017) uses a lease-guard parent terminal. hc's parent/child semantics were verified (spike S-2). The
  mechanism needs the hc core and holder to be alive, and it can be defeated by a node operator. It cannot prove that processes an agent spawned
  outside hc have stopped (SM-NODE-008). Verified end to end on macOS with hc 0.1.16 (`test/real` `TestRealNodeEndToEnd`:
  a `SIGKILL`ed agent's run is ended by the guard; rerun 2026-11-03); not yet verified on Linux, because no herdr-core is
  installed in the Linux container the systemd suite uses (ADR-0034).
- **External integrations still without real evidence** (SM-VER-002, re-checked 2026-11-03):
  - a real Codex run: no Codex or OpenAI credential on the development machine;
  - a real Claude usage limit on a SpaceMan run (ADR-0079, K-16): none observed; the usage-limit tests are simulated;
  - AWS S3 and Cloudflare R2: no account (MinIO only);
  - a physical or cloud Linux host, and linux/amd64 under systemd (Docker Desktop's amd64 emulation breaks systemd);
  - Google behind Porch and the GitHub API behind go-pulse-github: no accounts (Porch's fake Google fixture and a local
    GitHub App stand-in serving pulse-github's own test JSON were used);
  - TLS and production profiles of Porch and pulsed: both ran in development mode on loopback.
- **Terminal byte stream has no sequence numbers** (herdr-core 0.1.16). After the node reattaches, SpaceMan records an explicit gap and the new screen repaint. It cannot recover output that was emitted while it was detached.
