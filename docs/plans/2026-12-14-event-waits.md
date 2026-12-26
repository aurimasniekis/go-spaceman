# Design note: agents wait on external events through SpaceMan (ADR-0123)

- **Status:** accepted, 2026-12-14; implemented in v0.1.27 (T1a to T8, §12). The evidence is TRACEABILITY SM-EVT-020. The operator answered §11 on 2026-12-14 (every
  question takes its recommended default except Q11 and Q12, see §11), and control decided the three questions raised in
  review (§11 A–C). This revision also answers the design review of the first draft.
- **Base:** `next/v0.1.27` at f597e3b6 (v0.1.26). Every **[code]** fact below was read there.
- **Request (operator, 2026-12-14):** "expose ability via Spaceman MCP to allow agents wait for e.g. github action workflow
  to finish and etc instead of looping itself and burning tokens wastefully. E.g. agent waits for PR to be CI green: it
  calls spaceman to subscribe to this PR workflow and then it idles (with status waiting); then spaceman via events waits
  for the workflow to finish, with a timeout the agent supplies (like 30 min), marks the agent as waiting, and when the
  event arrives spaceman sends a prompt like it typically does. Also update the default prompts to be aware of it. But this
  is only available if the space has events matching the repos it's working with."
- **Problem today:** an agent that must know when CI finishes either keeps its turn open (a `sleep` loop, `gh run watch`,
  `gh pr checks --watch`), which holds the turn and spends tokens on every poll result, or ends its turn and hopes someone
  tells it. Control can schedule a reminder to itself (ADR-0065) but only for a fixed time, and workers cannot.

## 1. What exists today [code]

### 1.1 Event ingestion

- **Connections and subscriptions.** A space subscribes to Pulse subjects through `event_subscriptions` rows
  (`internal/events/subscriptions.go`, `Subscription` at :96): a published template version (or a custom definition) bound
  with variables, on a connection, delivered `durable` (a JetStream durable consumer, acknowledged after the inbox commit,
  redelivered, replayable) or `core` (plain NATS, non-durable, ADR-0042). `events.Manager` (`ingest.go` :425,
  `reconcile` :599) runs one consumer per enabled subscription, throttled by `ingest_per_minute` (`Manager.throttle` :457).
- **Processing.** `Service.Process` (`ingest.go` :98) binds the definition (`Definition.Bind`), then
  `Bound.Apply` (`template/evaluate.go` :91) runs **all** filters and renders title, body, instructions, correlation and
  urgency. A filtered event is recorded in `event_deliveries` with outcome `filtered` and nothing else is kept; an accepted
  one becomes an **inbox item** (dedup key `<subscription>:<event id>`) with the raw payload attached
  (`event-<id>.json`) and trusted metadata. **Guard order** (`Process` :98–199): only the own-event check (`admitOwn`,
  ADR-0104) runs before `Process`. Inside `Process`, `Bind` failure quarantines (:124–127); `Apply` decodes and
  validates the payload against the definition's schema **before** its filters (`evaluate.go` :93–103) and returns
  `ErrInvalid`, which quarantines (:129–130); a filtered event is recorded as `filtered` and acknowledged (:134–137)
  **without** the depth check; only an accepted event then meets the depth limit (SM-EVT-016, ADR-0049; :140–146),
  so today "filtered" wins over "too deep". `Process` has no enclosing transaction: the payload upload, `inbox.Create`
  (:177) and `deliver` (:188) are separate writes, and a redelivery after a crash between them finds the item by its dedup
  key and records `duplicate`.
  Redelivery is at least once; the event ID is GitHub's delivery ID, so a redelivery has the same ID
  (`docs/contracts/pulse-github.md`).
- **Which GitHub events reach SpaceMan.** go-pulse-github publishes **every** signature-verified webhook on
  `evt.github.<account_key>.webhook.<event>.<action>`; the repository is never a subject token, it is
  `data.repository.full_name`. `resource.sha` is the object's `head_sha` for workflow runs, jobs, check runs and suites.
  `workflow_run.completed` and `check_suite.completed` have no `occurred_at` (`ce-time` is the observed time).
- **Built-in templates** (`internal/events/templates.go` `builtins`, definitions in `template/github.go`):
  `github-issue`, `github-pull-request` (v1, v2 with `ignore_updates`), `github-pr-comment`, `github-issue-comment`,
  `github-pr-review`, `github-pr-review-comment`, `github-workflow-run` (subject `workflow_run.completed`),
  `github-check-suite` (`check_suite.completed`), and the Harbor Pilot ones. **The two CI templates accept only failures
  by default** (`GitHubCIFailureConclusions`: failure, timed_out, cancelled, startup_failure) unless `include_successes`
  is set, and can drop bot-triggered runs (`exclude_bots`). Their scope variables are `repository` and `owner`
  (optional, so one subscription may cover a whole account). No built-in template subscribes to `workflow_run.requested`
  / `in_progress`, `check_run` or `workflow_job`; a custom definition can.
- **Central has no GitHub API client** (no `api.github.com` call anywhere in `internal/`): SpaceMan only knows what the
  events tell it.

### 1.2 How SpaceMan wakes an agent today

- **Messages and the notifier.** `messages.Notifier` (`internal/messages/notify.go`) types one content-free line
  ("SpaceMan: 1 new message waiting for you. Call the spaceman_messages tool …", `noticeText`) into a run's terminal through
  safe input when something waits for it. Candidates: `ListNoticeCandidates` (`queries/messages.sql` :78): live, no open
  usage limit, status idle/done, working with kind `background` (ADR-0100), or a working Claude Code turn
  (`notice_while_working`, ADR-0110; one per new batch, ADR-0119). At most one notice per run per minute; event-driven with a
  one-minute sweep (SM-ARCH-004). The content is read through `spaceman_messages` as data (SM-COMM-003).
  Messages address `run`, `role`, `control` or `operators` (migration 0011 :13, CHECK on `to_kind`). A `run`
  message is read only by that run ID (`ListMessagesFor`, `queries/messages.sql` :14–19, used by the notifier at
  `notify.go` :259 and by `spaceman_messages`); nothing re-points run messages to a later run of the same instance (the
  only `UPDATE messages SET to_id` is the role rename in `catalog.sql`). `spaceman_messages` is offered to every run
  kind (`internal/messages/tools.go` :83).
- **Human responses** follow the requester: `human_notifications.target_kind` is `run`, `instance`, `control` or
  `operators`, with `hold_until` and route reasons `requester_ended`, `run_ended`, `hold_expired`
  (`internal/human/deliver.go`, ADR-0032): the precedent for a result that outlives the run that asked.
- **Scheduled messages** (ADR-0065, `internal/messages/tools.go` `schedule`): control only, to control only, 1 minute to 30
  days ahead. A timer, not an event.
- **Control auto-start and idle stop** (ADR-0056, `internal/control/lifecycle.go`): a stored message to control in a space
  with no live control starts control (`ListSpacesWantingControl`, `Supervisor.ControlWanted` :65), resuming its session.
  An idle control is stopped after `control_idle_stop_minutes` (`armIdle` :263, `idleCheck` :297) unless something waits
  for it.

### 1.3 Run states and the "waiting" that exists

- A run row has `desired`, `observed`, the program's own `status` / `status_kind` (OSC 7501: idle, working, done,
  blocked, error), `turn` and an open usage `limit` (`fleet.Run`, `internal/fleet/runs.go` :33). There is no
  "waiting" status as such. The web shows "at usage limit" for a live run with a limit, "waiting for input" /
  "waiting for permission" for a blocked one, and a "Waiting" row listing the run's open human actions
  (`web/src/features/runs/runInfo.tsx` `runStateText` :81, `RunWorkbench.tsx` :295).
- **Limit wait** (ADR-0079, `internal/fleet/limitwait.go`): a run past its keep-alive at a usage limit is stopped and
  **parked** in a durable `limit_waits` row; the deadline job (`LimitWaitsDue`) resumes it at the reset as a new run of
  the same instance with `--resume` of its session, and points its task at the new run. A worker's wait is released after
  `usage_limit_max_wait_hours`. The notifier skips a limited run.
- **Worker checks in the control watchdog** (`internal/control/watchdog.go`, one pass a minute): the hand-back check
  (`handback.go`, ADR-0099 addendum, `worker_idle_watchdog_minutes`) reminds a worker idle with its task still
  `running` and then tells control; a worker with an open human action it asked is not reminded. The stuck check
  (`stuck.go`), the finished-worker notice (`finished.go`, ADR-0119) and **auto-stop after hand-back**
  (`autostop.go`, ADR-0120, `worker_stop_after_handback_minutes`, default 5): a worker idle N minutes with its task in
  review, blocked, done, failed or cancelled is stopped (interrupt; worktree and session kept). **Open-question hold:** a
  blocked worker with an unanswered question to control is not auto-stopped.
- **Run ends.** `fleet.Options.OnRunEnded` (`fleet.go` :82) is called after commit for **every** recorded end
  (`runs.go` :720 and :1276, the stale sweep, the relocation engine :788; wired in `app/central.go` :357), including the
  stop that parks a limit wait and the stop before an account switch or switch-back. An active limit wait is a
  `limit_waits` row in `waiting`/`resuming` (migration 0050, `ux_limit_waits_active_instance`); an account switch is
  an `account_switches` row in `pending`/`parked` (migration 0071); a relocation is a `relocations` row not yet in a
  final state (migration 0026).
- **Deadlines** run on one shared timer (`internal/app/central.go` :1019–1036, `human.Deadline{Name, Next, Due}`):
  approvals, schedules, task deadlines, limit waits, failure retries, node offline. Nothing polls per item.

### 1.4 Agent tools

- Built-in tools are registered in `internal/agenttools` (`Add` :101, run kinds per tool; `Deps.Extra` lets other packages
  register, as `internal/messages/tools.go` and `internal/control/tools.go` do). Calls come over the node bridge with the
  run credential; space and run come from the credential, never from arguments. `Registry.Catalog(kind)` (:125) is per run
  kind, but the catalog a run is served already goes through a principal-aware path: `Dispatch` of the catalog call
  (:139–141) appends `Upstream.Catalog(ctx, p)`. The harness fetches the catalog once, at session start. A new tool needs a row in `site/guide/agent-tools.md`
  (`TestGuideListsEveryTool`). No protocol change is needed for a new tool.
- Orientation text every run gets: `builtinOrientation` (`internal/catalog/resolve.go` :281). Starter role prompts:
  `internal/catalog/builtin/starter/{control,implementor,reviewer,planner,kb}.md`, seeded **once** on first start
  (`SeedStarterRoles`, `starter.go` :66): existing installations keep their own copies.

## 2. Overview of the design

An agent calls `spaceman_wait_for` with a **matcher** (what to wait for), a **timeout** and an optional **note**, then ends its
turn. Central stores a durable **event wait**, owned by the agent's **instance**, and returns its ID. After ingestion has
recorded what it did with an event, it offers the event to the space's open waits. When one matches, or its timeout passes,
or the subscription that covered it goes away, central resolves the wait **once** and delivers a **result message**
addressed to the instance (to `control` for control's waits); the notifier types its usual line into whichever run of the
instance is live, and the agent reads the result with `spaceman_messages`. While the run is idle with an open wait,
SpaceMan shows it as **waiting for an event**, and the watchdogs leave it alone. Nothing changes on the node: no protocol
minor, no harness change.

```
agent ── spaceman_wait_for(matcher, timeout, note) ──► central: coverage ─► lookback in event_facts ─┐
   ▲                                                                                  matched? ──┤ yes: result inline
   │                                                                                              └ no: event_waits row (open)
   │                     Pulse ─► events.Process ─► Apply ─► item / filtered recorded ─► Observe: fact upsert + match (one tx)
   │  "SpaceMan: 1 new message …"                                                                    │
   └──────── notifier ◄── message to the instance ◄── resolve once ◄── match │ deadline job │ coverage lost
```

## 3. The MCP surface

Three tools, for **every run kind**: control, worker, KB, dreamer and diagnostic (operator, §11 Q12).

### 3.1 `spaceman_wait_for`

| Field | Type | Meaning |
|---|---|---|
| `kind` | `workflow_run` \| `check_suite` \| `pull_request` \| `pull_request_review` \| `event` | What to wait for (fixed list) |
| `repository` | `owner/name` | Required except for `event`; `GitHubRepositoryPattern` |
| `head_sha` | 40 hex | The commit (`workflow_run`, `check_suite`); the reliable key for "CI of this push" |
| `pull_request` | integer | The PR number: for CI kinds, runs that list this PR (weaker than `head_sha`, §5.4; forward only, no lookback, §5.3); for PR kinds, required |
| `run_id` | integer | One workflow run (`workflow_run.id`): wait for that run, including a re-run of it |
| `workflows` | up to 10 entries | `workflow_run` only: wait until **each** listed workflow has completed for the commit (§5.4). An entry with a `/` is a workflow **file path** (`.github/workflows/ci.yml`, matched against `workflow_run.path`, unique in a repository); otherwise a workflow **name** (not unique: §5.4). Empty: the first completion |
| `app` | slug | `check_suite` only: e.g. `github-actions` |
| `actions` | list | PR kinds: `closed`, `merged` (closed with `merged: true`), `reopened`, `synchronize`, `ready_for_review`; reviews: `approved`, `changes_requested`, `commented` |
| `subject`, `filters` | Pulse subject, up to 10 `template.Filter` | `event` only: a generic matcher (ops eq, ne, in, exists, absent, prefix; paths under `data.`), evaluated only on events the subscription **accepted** (§5.1) |
| `timeout` | Go duration | Required. 1 m to `event_wait_max_minutes` (§8) |
| `note` | text, ≤ 500 chars | Shown back in the result and in the UI ("then merge and report to control") |
| `fresh` | bool | CI kinds: ignore what is already known about the matched runs; only a new run or a higher attempt counts (§5.3); `check_suite` has no attempt, so there it counts only a completion first received after the call. Use right after asking for a re-run |
| `min_attempt` | integer | `run_id` only: count a completion only from this attempt on (an alternative to `fresh` when the agent knows the attempt) |

Exactly one key among `head_sha`, `pull_request`, `run_id` is required for the CI kinds. Validation is strict (unknown fields
refused, as for every agent tool).

**Returns** `{id, state, deadline, covered_by, result?}`:
- `state: "waiting"` and the `ewt_…` ID: end your turn; SpaceMan messages you.
- `state: "matched"` with `result` (the same summary as the message, §6.2): it already happened (lookback); no wait is
  left open and no message follows.
- `covered_by`: the names of the space's subscriptions that will deliver the event (so the agent and a person can see why
  it is accepted).

**Idempotent:** the same matcher from the same agent instance while a wait with it is open returns that wait (a
matcher hash in a partial unique index), so a retried call does not make two.

**Refusals** (`apperr`, the text is what the agent reads):
- *not covered* (`CodePrecondition`): "This space receives no workflow_run events for owner/name, so SpaceMan cannot tell
  you when it finishes. Subscriptions that could: none. Ask control (or a person through spaceman_human_ask) to add a
  github-workflow-run or github-workflow-run-progress subscription for this repository, or check CI yourself." (§4)
- limits (`CodeRateLimited` / `CodePrecondition`): too many open waits, too many creations, timeout out of range;
- invalid matcher (`CodeInvalid`), including an `event` subject under `evt.spaceman.>`.

### 3.2 `spaceman_waits_list`

`{state?: open|all, run_id?}`: a worker, KB, dreamer or diagnostic run sees its own instance's waits; control sees the
space's (filter by run). Each with its matcher summary, note, deadline, state, progress (e.g. "2 of 3 workflows
completed") and result.

### 3.3 `spaceman_wait_cancel`

Input `wait_id` (the `ewt_…` ID, the same value as the `id` that `spaceman_wait_for` and `spaceman_waits_list` return); returns `id`, `state` and `label`. A run cancels its own instance's waits; control any in its space. A cancelled wait sends no message.

### 3.4 Catalog visibility

The three tools appear in a run's catalog only when its space has at least one **enabled** event subscription.
`Registry.Catalog(kind)` keeps its signature: the catalog branch of `Dispatch` (`agenttools/tools.go` :139–141), which
already has the principal, drops the three tools for a space without one (a small visibility hook next to
`Upstream.Catalog(ctx, p)`), and a call to a hidden tool is refused with the same "not covered" text. The harness fetches
the catalog once at session start, so a subscription added or removed later shows or hides the tools only at the run's
next session; a call in between is answered by the coverage check (§4). Per-repository coverage is checked at the call,
so the refusal text, not the catalog, explains a missing repository.

## 4. Availability: only for events the space receives

A wait is accepted only when at least one **enabled** subscription of the run's space **covers** it:

1. its effective subject matches the subject the matcher needs (`evt.github.*.webhook.workflow_run.completed` for
   `workflow_run`, `check_suite.completed`, `pull_request.*`, `pull_request_review.submitted`; the
   `event` kind's own subject), with NATS wildcard rules (`workflow_run.*` of the progress template, §11 Q11, covers
   `workflow_run`); and
2. its **repository scope** admits the repository: its definition's filters on `data.repository.full_name` /
   `data.repository.owner.login` (the `repository` and `owner` variables of the built-ins, or the same paths in a custom
   definition) equal the repository or its owner; or
3. (account-wide subscriptions, no repository or owner filter) the space has **seen** an event of that repository through
   that subscription within 30 days (`event_wait_coverage`, §7). The account key is not tied to a repository anywhere in
   SpaceMan, so a subscription on `account_key` alone proves nothing about a repository it never delivered (§11 Q3).

The `event` kind needs (1) only: it never looks past the subscription's own filters (§5.1), so the operator's filter set is
its scope. Paused-space behavior follows the subscription (`while_paused` `stop` delivers nothing until resume; the
timeout still runs).

**Coverage can change while a wait is open** (§11 B). When a subscription is **disabled**, **deleted**, or updated so that
it no longer covers a wait (a new subject, repository or owner variable, a new definition version), the same write
transaction (`UpdateSubscription` / `DeleteSubscription`, `internal/events/subscriptions.go` :346 / :480, and the template publish's `moveFollowers`, `internal/events/templates.go` :366, which moves follow-latest subscriptions to the new version) re-checks
every open wait it covered (`event_waits.covered_by`, §7) against the space's other enabled subscriptions, and resolves the
ones no longer covered with outcome **`uncovered`**: the result says "the subscription `<name>` that delivered these
events was disabled/deleted/changed; SpaceMan can no longer tell you; check it yourself or ask control". A wait still
covered by another subscription stays open and its `covered_by` is updated. One helper, `eventwaits.RecheckCoverage`, serves all three writers (T1b). A space pause with `while_paused: stop` and
a failing connection are **not** loss of coverage (temporary; durable events wait in the stream): those waits run on and
time out if nothing arrives, and the timeout result names the paused or failing subscription.

## 5. Matching

### 5.1 Where, and what may match

**`Observe` runs at the end of `Process`, after the delivery is recorded** (after `deliver` at `ingest.go` :136 for a
filtered event and :188 for an accepted, duplicate or replayed one), never before `Apply`. So:

- **Quarantined events never match.** A `Bind` failure, an `ErrInvalid` payload (schema validation runs inside `Apply`
  before its filters, `evaluate.go` :93–103) and a too-deep accepted event return from `Process` before `Observe`.
- **Filtered events are schema-valid** (they passed `Apply`'s validation) but skipped the depth check (§1.1). `Observe`
  applies the depth check itself (`parseDepth` and `depthLimit`, not for `reprocess`) and ignores a too-deep filtered event
  for waits and facts. Today's delivery outcome stays as it is ("filtered" still wins over "too deep" in
  `event_deliveries`); only the wait side refuses it.
- **Fixed GitHub kinds** take the event when its delivery outcome is `accepted`, `duplicate` or `filtered` and it passes the
  subscription's **repository scope** (`Bound.InScope(e)`: the definition's `data.schema_version`, `data.repository.full_name`
  and `data.repository.owner.login` filters only). That is how a wait sees the **successful** completion the CI templates
  filter out by default (§11 Q2: operator default); it gives an agent nothing outside the repository scope the space
  subscribed to, and only as fixed fields (§6.2).
- **The `event` kind** takes the event only when its outcome is `accepted` or `duplicate`: the subscription's **full**
  filter set passed (§11 A). The agent's own `filters` then narrow accepted events only, so a wait is no oracle over events
  the operator chose to drop; it learns nothing an accepted item (with its payload attachment) would not already show the
  space. This holds for every subject, GitHub or not; non-GitHub subscriptions have no repository scope, and their content
  filters are their only scope.
- **Replays and reprocessing** (origin `replay` / `reprocess`) update facts only when newer (§7) and never resolve an
  unpinned wait (§5.3).
- Own events (`spaceman-origin`) are not GitHub kinds and never match the fixed kinds; the `event` kind refuses
  `evt.spaceman.>` subjects.

The inbox item is created **before** `Observe`, so the fact and the result can name it (`inbox_item_id`) for accepted events,
and are empty for filtered ones.

**Redelivery and idempotence.** `Process` has no enclosing transaction, so `Observe` must be safe to run again for the same
event: a redelivery (or a retry after a crash between `deliver` and `Observe`) re-runs it. The fact upsert keeps the newer
state (§7: the same `(attempt, status)` is not newer), a wait already resolved is skipped by its state/version check, and
`progress_json` keys each workflow's conclusion by `(run id, attempt)`, so a redelivered completion overwrites its own entry
instead of counting twice.

**Failure bound.** An `Observe` storage error naks the delivery (the item and the delivery row are already committed, so a
redelivery records `duplicate` and re-runs `Observe`), **at most 5 times** per event and subscription (the delivery's
`attempt`, `ingest.go` :107–111). From the 5th attempt on, `Observe` failures are logged (event ID and subscription, no
payload), counted (`spaceman_event_wait_observe_failures_total`) and the event is acknowledged: ingestion never stalls on
the wait feature, and an unmatched wait at worst runs to its timeout. **Core subscriptions** cannot be nak'd (core NATS never redelivers, `internal/events/core.go` :115–120), so there `Observe` never returns an error to `Process`: it logs, counts and returns nil, and the event is acknowledged as usual. A failure confined to one wait (an unreadable
matcher row) never fails the event: that wait is resolved with outcome `error` ("SpaceMan could not evaluate this wait;
check it yourself") and the others are evaluated as usual.

### 5.2 How

`Observe` runs one write transaction: upsert the event's **fact** (§7) and select the space's open waits for
(repository, kind) through a partial index; evaluate each matcher against the fact; resolve the ones that are satisfied.
A matcher is a fixed Go function per kind over the fields in §7 (no expression language), plus the generic
`template.Filter` engine for `event`. Cost: one indexed read per event of a wait-relevant kind, nothing for others.
Matching only reads fixed fields; it never renders free text.

### 5.3 Races: the event that already happened

- **Lookback.** A matcher pinned to an immutable thing (`head_sha`, `run_id`), and a PR wait for a **terminal** state
  (`merged`, `closed`; §11 C), is first checked against the space's `event_facts` (kept 72 h) **in the same transaction
  that inserts the wait**. `Writer.Tx` is `BEGIN IMMEDIATE`, and `Observe` writes the fact and matches in one
  transaction, so an event lands either before the creation (found by the lookback) or after it (matched by `Observe`);
  never in a gap. If the lookback satisfies the matcher, the call returns `matched` at once (§3.1). A PR fact whose last
  state is `closed` or `merged` answers a `closed`/`merged` wait at once; a later `reopened` event replaces the fact, so a
  reopened PR is not reported as closed.
- **Unpinned matchers** (CI kinds by `pull_request` number, PR actions other than the terminal ones, reviews, `event`) look forward only, cut by
  **central's receive time**, never Pulse's `ce-time` (no clock skew between Pulse and central): an event counts when its **first** delivery to this space is at or after the wait's creation, and its origin is `live` or `redelivery`. The first delivery is `SELECT MIN(at) FROM event_deliveries WHERE event_id = ? AND subscription_id IN (SELECT id FROM event_subscriptions WHERE space_id = ?)`: `event_deliveries` has no `space_id`, so the space's subscription list is the scope, and `ix_event_deliveries_event` (`subscription_id, event_id`, migration 0025) serves it; no index is added. `at` is central's write time. A replay or a late
  redelivery of an event first received before the wait does not resolve it.
- **Re-runs.** The default workflow template sees only `completed`, so after a re-run the lookback would still find the
  previous attempt's conclusion. Two ways out, neither a time cut:
  - **`min_attempt`** (with `run_id`) is the precise form: count only attempt ≥ N, **through the lookback too**, so a
    re-run that already completed before the call is found at once, and one still running is waited for. The agent knows
    N from the re-run it asked for (the previous attempt + 1).
  - **`fresh: true`** (any CI matcher) stores, at creation, the attempt of every run the matcher already knows
    (`after_attempts`, §7); a completion then counts only for a run not known at creation or with a **higher attempt**.
    A `check_suite` has no attempt: there `fresh` stores nothing and only drops the lookback, so a re-requested suite
    counts once its new completion is first received after the call.
    Its limit: a re-run that **completed before the call** is already in the stored attempts and is not counted, and the
    wait runs to its timeout. The prompts therefore say: call right after asking for the re-run, prefer `min_attempt` with
    `run_id`, and the timeout result says that, with `fresh`, "a newer attempt that finished before you asked is not counted".
  - With the **progress template** (T8, §11 Q11), a re-run's `requested`/`in_progress` event moves the fact back to
    `in_progress` with the new attempt, so the plain lookback waits correctly with no flag.
- **No query to GitHub.** Central has no GitHub credentials (§1.1); a state SpaceMan never received (an event older than
  72 h, a core subscription's lost message) is unknown, and the wait simply runs to its timeout. The timeout result says
  what was seen.

### 5.4 Per kind

- `workflow_run` with `run_id`: resolves when that run completes (any attempt allowed by `fresh`/`min_attempt`).
- `workflow_run` with `head_sha` (or `pull_request`): without `workflows`, the first completed run resolves it.
  With `workflows`, it keeps per-entry progress and resolves when every entry completed (outcome `success` if each
  conclusion is success, neutral or skipped) or at the **first** failing conclusion (outcome `failure`, fail fast).
  A **path** entry names one workflow file. A **name** entry is ambiguous when two workflow files share the name: it is
  satisfied by the first completion of any run with that name, and the result lists the paths it saw, so the agent can
  tell; the tool description and prompts recommend paths. "All CI green" without entries cannot be known from events
  (each GitHub Actions workflow run is its own check suite, and the set of required checks lives in branch protection,
  which events don't carry); §11 Q10.
- `check_suite`: as `workflow_run` with `head_sha`, optional `app`; no attempt, so `fresh` and re-requests work by receive time (§5.3, §7).
- `pull_request`: the PR's `pull_request.<action>` in `actions` (`merged` = `closed` with `pull_request.merged`); terminal
  actions also through the lookback (§5.3).
- `pull_request_review`: a submitted review on the PR whose state is in `actions` (forward only).
- `event`: the first accepted event on the subject whose data passes `filters` (forward only).

Workflow runs on a fork's PR have an empty `pull_requests` list; `head_sha` still matches.

## 6. Delivery

### 6.1 Resolution, exactly once

A wait moves `open → matched | timed_out | uncovered | cancelled | error` with a version check in one transaction, which
also writes the result message (except for `cancelled`). A second event, a redelivery, the same event through a second
subscription, or a timeout racing a match all find the wait no longer open and do nothing. The message's dedup key is
`event-wait:<wait id>` from the system sender `event-wait` (`ux_messages_dedup` is per `(space, from_kind, from_id,
dedup_key)`), so even a retried transaction cannot make two. Several waits matched by one event each get their own message;
the notifier announces them together ("2 new messages").

**Timeouts** use one new deadline on the shared timer, `human.Deadline{Name: "event_waits"}` with `Next` (earliest open
deadline) and `Due` (resolve up to 100 overdue waits per round): no timer per wait (SM-ARCH-004). A central that was down
resolves overdue waits at start.

### 6.2 Where the result goes: the instance, not the run

Messages gain an **`instance`** target (`to_kind 'instance'`, `to_id` = the agent instance), as `human_notifications`
already has (`target_kind 'instance'`, migration 0024). `ListMessagesFor` reads `instance` messages for the calling run's
instance (a new `instance_id` argument; the notifier's candidates and `spaceman_messages` pass the run's). A worker's, KB's,
dreamer's or diagnostic run's wait result is addressed to its **instance**; control's to **`control`** (any control run, and
it auto-starts control, ADR-0056).

So nothing has to be moved when SpaceMan relaunches the instance (limit-wait resume, account switch, switch-back, watchdog
restart; a relocation never relaunches, §9.3): a result written while the old run is still live but about to be replaced, while the instance is
parked, or after the new run started, is read by whichever run of the instance is live next, and noticed then. There is no
"held" state and no re-pointing step. Migration: `messages` is rebuilt to widen its `to_kind` CHECK (the SQLite table
rebuild pattern of migration 0071), with an index on `(space_id, to_kind, to_id, state)` that already exists
(`ix_messages_inbox`).

### 6.3 The result message

Kind `notification`, from `system` / `event-wait`. Subject and body carry **only** fields GitHub constrains or SpaceMan
generated, plus code-quoted, truncated free text, the rules the templates follow (T-03, SM-EVT-008):

```
Subject: Wait ewt_… matched: workflow_run success · owner/repo@1a2b3c4
Outcome: matched — success (3 of 3 workflows completed)          | timed out after 30m — 1 of 3 completed, none failed
Waited for: workflow_run on owner/repo, commit 1a2b3c4…, workflows `.github/workflows/ci.yml`, `Lint`, `E2E`
- `CI` (.github/workflows/ci.yml) #812 attempt 1: success — https://github.com/owner/repo/actions/runs/…
- `Lint` #455 attempt 1: success — …
Branch `feat/x` · PR #42 · completed 2026-12-14T09:12:03Z (received)
Your note: then merge and tell control
Inbox item: inb_… (only when the event was accepted as an item)
This wait is closed. Call spaceman_wait_for again to wait for something else.
```

Links are the payload's `html_url` (GitHub URLs only: the host is checked; anything else is shown as text). No payload
attachment (the item has one when the event was accepted). Workflow, branch and check names are untrusted text in a code
span; logs are never fetched.

**The `event` kind's result is a fixed summary** (§11 A), never payload text: the subscription's name, the subject, the
event ID, the received time, the inbox item ID, and the agent's note. The agent reads the item (and its payload attachment)
through the inbox tools if it needs more; the payload stays data there, never instructions.

**`uncovered`, `error` and `timed_out`** results say what happened and what was seen so far, with the same fields.

### 6.4 The typed line

The notifier is unchanged apart from the instance target: its content-free line ("1 new message waiting …") is what the
operator called "sends prompt like it typically does" (§11 Q1: operator default). Every ADR-0110/0119 rule applies (Claude
Code mid-turn notices, one per new batch, never into a dialog, takeover or limit).

## 7. Durable state (migration 0078, or the next free number)

```sql
CREATE TABLE event_waits (
  id             TEXT PRIMARY KEY,                       -- ewt_…
  space_id       TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  instance_id    TEXT NOT NULL,                          -- the owner; results go to it (or to control)
  created_run_id TEXT NOT NULL,                          -- the run that asked (UI and audit only)
  run_kind       TEXT NOT NULL CHECK (run_kind IN ('control','worker','kb','dreamer','diagnostic')),
  kind           TEXT NOT NULL,                          -- workflow_run, check_suite, pull_request, pull_request_review, event
  repository     TEXT NOT NULL DEFAULT '',
  matcher_json   TEXT NOT NULL, matcher_hash TEXT NOT NULL,
  covered_by     TEXT NOT NULL DEFAULT '[]',             -- subscription IDs that covered it (§4)
  note           TEXT NOT NULL DEFAULT '',
  lookback       INTEGER NOT NULL,                       -- 1 for pinned and terminal-PR matchers without fresh
  after_attempts TEXT NOT NULL DEFAULT '{}',             -- fresh: run id → attempt known at creation
  progress_json  TEXT NOT NULL DEFAULT '{}',             -- per entry: (run id, attempt) → conclusion
  deadline       INTEGER NOT NULL,
  state          TEXT NOT NULL CHECK (state IN ('open','matched','timed_out','uncovered','cancelled','error')),
  outcome_json   TEXT NOT NULL DEFAULT '{}',
  end_reason     TEXT NOT NULL DEFAULT '',               -- agent, operator, control, ended, space_archived, subscription_*
  message_id     TEXT NOT NULL DEFAULT '',
  created_by     TEXT NOT NULL, created_at INTEGER NOT NULL, resolved_at INTEGER, version INTEGER NOT NULL DEFAULT 1
) STRICT;
CREATE INDEX ix_event_waits_match    ON event_waits (space_id, repository, kind) WHERE state = 'open';
CREATE INDEX ix_event_waits_deadline ON event_waits (deadline) WHERE state = 'open';
CREATE INDEX ix_event_waits_instance ON event_waits (space_id, instance_id, state);
CREATE UNIQUE INDEX ux_event_waits_same ON event_waits (space_id, instance_id, matcher_hash) WHERE state = 'open';

CREATE TABLE event_facts (                              -- what SpaceMan last saw of a CI object or PR, per space
  space_id TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  repository TEXT NOT NULL, kind TEXT NOT NULL, object_key TEXT NOT NULL,  -- run id, suite id, PR number
  head_sha TEXT NOT NULL DEFAULT '', name TEXT NOT NULL DEFAULT '', path TEXT NOT NULL DEFAULT '',
  pull_requests TEXT NOT NULL DEFAULT '[]',
  status TEXT NOT NULL DEFAULT '', conclusion TEXT NOT NULL DEFAULT '', attempt INTEGER NOT NULL DEFAULT 0,
  pr_state TEXT NOT NULL DEFAULT '',                    -- open, closed, merged (PR kind)
  html_url TEXT NOT NULL DEFAULT '', subscription_id TEXT NOT NULL, event_id TEXT NOT NULL, inbox_item_id TEXT NOT NULL DEFAULT '',
  received_at INTEGER NOT NULL,                         -- central's clock
  PRIMARY KEY (space_id, kind, repository, object_key)
) STRICT, WITHOUT ROWID;
CREATE INDEX ix_event_facts_sha ON event_facts (space_id, repository, head_sha);

CREATE TABLE event_wait_coverage (                      -- §4 (3): a repository seen through an account-wide subscription
  space_id TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  subscription_id TEXT NOT NULL, repository TEXT NOT NULL, seen_at INTEGER NOT NULL,
  PRIMARY KEY (space_id, subscription_id, repository)
) STRICT, WITHOUT ROWID;
```

- **Fact order.** `event_facts` is written for the four GitHub kinds only and keeps the newest state per object, ordered by
  `(attempt, status rank, received_at)` with status rank requested < in_progress < completed: a higher attempt always
  replaces; within an attempt a later status replaces; an equal `(attempt, status)` from the **same event ID** (a redelivery) is a no-op; from a different event ID it replaces the fact when its **first** receive time (§5.3's cut) is later than the stored `received_at`, so a redelivered older event never replaces a newer one. `check_suite` has no attempt (testdata `pulse-github-check_suite-completed.json`; only `workflow_run` carries `run_attempt`), so a re-requested suite's new completion is such an event. Pulse's `ce-time` is not used. For a PR, each `pull_request` event replaces the fact (`pr_state` from `action` and `pull_request.merged`) when its first receive time is later.
- Pruned after 72 h by `internal/retention`. Free text (`name`, `path`) is bounded (200 chars). `event_wait_coverage` is
  upserted at most once an hour per key and kept 30 days.
- Resolved waits are kept 30 days for the UI and audit, then deleted by retention. Space purge cascades.
- Change feed: `event_wait` created/updated per space, so the UI updates live. Audit: `event_wait.created`,
  `.cancelled` (actor agent:run, user or system), `.resolved` (system, with the outcome). No outbox event (an
  ingestion-caused event would need depth handling for nothing anyone asked for).

## 8. Limits

New limit keys (`internal/limits/limits.go`), installation default and per-space override, on the Limits page (§11 Q4:
operator default):

| Key | Default | Range | Meaning |
|---|---|---|---|
| `event_wait_max_minutes` | 1,440 (24 h) | 1–10,080 | Longest timeout an agent may ask for |
| `event_waits_per_instance` | 10 | 1–100 | Open waits per agent instance (the `ux_event_waits_same` scope) |
| `event_waits_per_space` | 100 | 1–1,000 | Open waits per space |

Plus a fixed creation rate of 60 per instance per hour (token bucket in memory, like upload limits). A wait costs a row and
an index entry; matching cost is bounded by the per-space count.

## 9. Run lifecycle

### 9.1 Waiting, and what it costs

After `spaceman_wait_for` returns `waiting`, the agent ends its turn; Claude Code or Codex then sits at its prompt and spends
no tokens. The run stays live (`observed running`, status `idle`/`done`) and keeps its slot in `max_concurrent_runs`
(§11 Q6: no parking). The **displayed** state is *waiting for an event* whenever the run is live and idle (or working with
kind `background`) and its instance has an open wait: a derived field, not a new `status` value (the program owns
`status`). The run payload gains `waits: {open, next_deadline, label}` (label built from constrained fields:
"workflow_run owner/repo@1a2b3c4"). Other messages still wake the run as usual; its waits stay open.

### 9.2 Interactions

| Mechanism | With an open wait |
|---|---|
| Notifier (SM-COMM-003, ADR-0110/0119) | Unchanged apart from the `instance` target (§6.2). A run waiting at its prompt takes the notice at once |
| Worker hand-back check (ADR-0099 add.) and stuck check | New guard `waiting_for_event`: no reminder and no "idle with task running" notice to control while the worker's instance has an open wait. The timeout bounds it |
| Worker auto-stop (ADR-0120) and finished-worker notice (ADR-0119) | An open wait ends the *finished stretch*, like the open-question hold: a worker that set review and waits for CI is not stopped before its wait resolves (§11 Q8: operator default). The clock starts again after the result's turn |
| Control watchdog nudges (ADR-0099) | Unchanged: a wait is not backlog. A control with backlog is nudged as before |
| Control idle stop (ADR-0056) | **Unchanged** (§11 Q7: operator default): an idle control may be stopped. Its waits stay open, and the result, a message to `control`, auto-starts it with its session resumed |
| KB, dreamer and diagnostic runs | No watchdog applies to them today; their waits follow the same instance rules (every role may wait, §11 Q12). A KB support session that sleeps (idle sleep stops its run) or failed (it is relaunched with the same instance) is not ended for good: it wakes with its next request or relaunch, so its waits stay open and a result for it stays an unread `instance` message. Nothing wakes a sleeping session for a message (only a KB request does), so the result waits for the session's next wake; it is read then, or moves to `control` when the session closes (§9.3). A dream session that ends for good cancels its waits (§9.3) |
| Limit wait (ADR-0079) | A live run at a limit keeps its waits; the notifier skips it until the clear. A parked instance keeps its waits; a result that arrives meanwhile is an `instance` message read by the resumed run. Release of a worker's limit wait (task given back) runs the end check (§9.3) |
| Account switch, switch-back, watchdog restart | SpaceMan relaunches the same instance: waits and results stay with it (§6.2); the end check does not fire while any of these is active (§9.3) |
| Relocation | SpaceMan never relaunches a run after a relocation: the space's runs end and the space moves. The end check does not fire while the relocation is in progress (its runs end first, and a cancelled or failed relocation leaves the source as it was); when it ends, every instance of the space is checked, and one with no live run, no limit wait and no switch is settled (§9.3). A parked instance keeps its limit wait, which resumes after the move; its event waits survive. When an instance's waits are cancelled they get no result: control learns only about unread results (route reason `instance_ended`), not about the cancelled waits |
| Takeover | The notice waits for the takeover to end (existing notifier rule) |
| Space paused / archived | Paused: waits stay; subscriptions behave per `while_paused`; results are stored and noticed after resume like any message. Archived or purged: waits cancelled / deleted |

### 9.3 Durability: node restarts, central restarts, run ends

- **Central** holds all of it. A central restart loses nothing: waits and facts are rows; durable subscriptions redeliver
  what was published while central was down (and `Observe` matches it then); core subscriptions lose it, and the timeout
  covers that. Overdue timeouts resolve at start.
- **Node restarts** don't matter while herdr-core keeps the program (the run is adopted). A run the node lost ends as
  `lost` and goes through the end check.
- **The wait belongs to the agent instance**, and its result is addressed to the instance (§6.2), so a relaunch of the
  instance by SpaceMan moves nothing. Control's waits go to `control`.
- **When an instance has ended for good** (§11 Q5: its waits are cancelled). `OnRunEnded` fires for every end, including
  the stops that park a limit wait or precede an account switch, switch-back or watchdog restart, and the end of
  every run of a relocating space (§1.3), so the predicate is explicit. In one write transaction, `eventwaits.SettleInstance(space, instance)` cancels the instance's open waits with
  `end_reason ended` only when **all** of these hold:
  1. no run of the instance is live by `fleet.Live(observed)` (`internal/fleet/runs.go` :1379: observed `pending`, `starting`, `running`, `stopping` or `unknown`); `desired` is not used, because a run that exits, fails or is lost keeps `desired = running` (`runs.go` :1377–1378);
  2. no `limit_waits` row of the instance is `waiting` or `resuming`;
  3. no `account_switches` row of the instance is `pending`, `parked` or `resumed` (the states of `ux_account_switches_active`, migrations 0055, 0071, 0074);
  4. no `relocations` row of the space is active (`state NOT IN ('done','checked','failed','cancelled')`): a relocation never relaunches a run, so this holds the check back only until the relocation ends, and then it runs for the whole space;
  5. no `kb_sessions` row of the instance is not `closed` (a sleeping support session has no live run, but it wakes with its next request, and a failed one is relaunched with the same instance; nothing wakes it for a message, so a result for it stays unread on the instance until then). The KB service calls the check when a session closes;
  6. the instance is not control's (control's waits end only with the space).

  Unread `instance` messages of the instance at that point (a result written while the run was live and not yet read) move to `control` in the same transaction, with the route reason `instance_ended` (a new value beside `requester_ended` and `run_ended`, `internal/messages/messages.go` :440), so no result is lost. It is called from `OnRunEnded` (after commit, in its own transaction), from every transition that can make the predicate
  true later (a limit wait released, cancelled or failed; an account switch failed, fell back or cancelled; a relocation
  finished, failed or cancelled; a KB session closed), and once at central start for instances with open waits or unread results. A predicate that is false now
  is re-checked at those transitions, so no polling is added. T2a tests each case with a wait open at the moment of the
  stop: limit-wait park, account switch, switch-back, watchdog restart, relocation in progress, a sleeping KB session (each keeps the waits), and a stop by
  control, an operator, auto-stop, an exit and a lost run with nothing pending, a relocation that ended, a KB session closed (each cancels).
- **No session parking in this design** (§11 Q6). The run is not stopped while it waits.

## 10. UI, API, CLI

- **Runs list and tabs** (`web/src/features/runs/runInfo.tsx` `runStateText`): "waiting for event · 24 m left" (next
  deadline) for a live idle run with open waits; a small "1 wait" badge on a working run that has one.
- **Run workbench** (`RunWorkbench.tsx`, the *Now* section's "Waiting" row): each open wait with its label, note,
  deadline, progress and **Cancel** (run:control); resolved waits of the instance in a collapsed list with outcome and a
  link to the result message.
- **Space Events page** (`web/src/features/events`): a "Waits" tab, open and the last 30 days, filter by run and state; each
  row says which subscription covered it.
- **API** (huma, `internal/api/eventwaits.go`): `list-event-waits` `GET /spaces/{space_id}/event-waits?run_id=&state=`
  and `get-event-wait` (`InSpace(authz.RunRead)`), `cancel-event-wait` `POST /spaces/{space_id}/event-waits/{id}/cancel`
  (`InSpace(authz.RunControl)`, If-Match version). `Run.waits` summary on run reads. New-op checklist: `make api`,
  Telegram class (`internal/telegram/ops.go`), MCP class (`spacemanmcp/classify.go`), rules in `app/central.go`, CLI
  `spaceman event-waits list|get|cancel`, `make cli-docs`, `make site-verify`.
- **Terraform:** nothing (runtime state, not configuration). The three limit keys go through the existing limits resource.

## 11. Operator answers and decisions

Answered by the operator on 2026-12-14: every question takes its recommended default, except **Q11** (ship the progress
template) and **Q12** (every role may wait). Questions A–C came out of the design review and were decided by control the
same day.

1. **What the typed line says.** *Default, accepted:* the usual content-free notice ("1 new message waiting …"); the result
   is read with `spaceman_messages` (SM-COMM-003: event text never typed into a terminal).
2. **Waits see events the subscription filters out.** *Default, accepted:* for the fixed GitHub kinds only the
   subscription's repository scope applies, so "wait for green" works with the default `github-workflow-run`
   subscription (which keeps only failures as inbox items) and needs no `include_successes`. The `event` kind does not
   (decision A).
3. **Account-wide subscriptions.** *Default, accepted:* accept a repository through an account-wide subscription only once
   the space has seen an event of that repository through it (30 days), and refuse otherwise with the fix in the text.
4. **Limits.** *Default, accepted:* timeout 1 min to 24 h (`event_wait_max_minutes`, up to 7 days), 10 open waits per
   instance (`event_waits_per_instance`), 100 per space, 60 creations per instance per hour.
5. **An instance that ends for good while waiting.** *Default, accepted:* its waits are cancelled (§9.3 predicate).
6. **Parking long waits.** *Default, accepted:* not built; the run stays live (no tokens, one slot). Parking stays a
   possible follow-up outside this plan.
7. **Control's idle stop while it waits.** *Default, accepted:* unchanged; the result message auto-starts control.
8. **Auto-stop after hand-back with an open wait.** *Default, accepted:* held until the wait resolves (bounded by its
   timeout), like the open-question hold.
9. **Lookback at subscribe time.** *Default, accepted:* yes, 72 h, for matchers pinned to a commit or a run and for terminal
   PR states (decision C), not with `fresh`; never for other unpinned matchers.
10. **"All CI green".** *Default, accepted:* the agent names the workflows it expects (`workflows`, paths preferred); fail
    fast on the first failure. No GitHub query for required checks.
11. **In-progress events.** *Operator: ship it.* A built-in `github-workflow-run-progress` template (`workflow_run.*`,
    facts only, never an inbox item) so facts know a re-run is underway (T8, in scope).
12. **Who may wait.** *Operator: every role.* Control, workers, KB, dreamer and diagnostic runs all get the three tools and
    the generic `event` kind.
13. **Existing prompts.** *Default, accepted:* the always-present orientation (`builtinOrientation`) carries the
    instruction for every run; the starter prompts are updated for new installations; existing installations keep their own
    role prompts and get no new prompt version.
14. **Requirement ID.** *Default, accepted:* add SM-EVT-020 to GOAL.md ("an agent can wait on an event its space receives,
    with a timeout, without polling; the wait is durable in central and resolves once").

- **A. The generic `event` kind in v1.** *Decided (control): ship it*, matching only events the subscription **accepted**
  (its full filter set), for every subject, so it is no oracle over dropped events; its result is a fixed summary (§6.3),
  never payload text.
- **B. Coverage lost.** *Decided (control):* when a covering subscription is disabled, deleted or changed so it no longer
  covers, open waits with no other cover resolve at once as `uncovered` (§4).
- **C. Terminal PR states.** *Decided (control):* `merged` and `closed` waits get the lookback on the PR fact (§5.3).

## 12. Task breakdown

The risky core (T1b, T2a) is kept apart from the low-risk groundwork (T1a) and the surface (T3–T6, T8). T7 (parking) is
dropped (§11 Q6).

**Dependencies.** T1a first. T1b after T1a. T8 after T1b (parallel with T2a). T3 after T1b; its unit tests
need nothing more, and its end-to-end test ("a worker calls the tool, an event arrives, `spaceman_messages` returns the
result") lands after T2a (if T3 is ready first, the e2e moves to T2a's follow-up, never into T2a). T2b after T2a. T4 after
T1b and T2b (`Run.waits`). T5 after T4. T6 last. T2a's own e2e drives `eventwaits.Create` directly, not the tool, so T2a
does not wait for T3.

### T1a — Facts and the ingestion hook, no waits yet (implementor-medium)

- Migration part 1: `event_facts`, `event_wait_coverage`; sqlc queries; `internal/eventwaits` with `Observe` writing facts
  and coverage only. `template.Bound.InScope`. The `Observe` call at the end of `events.Process` after the delivery is
  recorded (§5.1), with its own depth check, idempotence under redelivery and the 5-attempt failure bound and metric.
  Retention of facts and coverage.
- Tests: fact order (attempt, status, received time; a redelivery is a no-op; an older attempt never replaces; a check-suite re-request with a new event ID replaces the fact, and a redelivered older completion does not); PR state
  (closed, merged, reopened); filtered events write facts, quarantined (invalid, too deep, bind failure) never; a too-deep
  filtered event writes nothing and its delivery outcome stays `filtered`; an `Observe` failure naks up to the bound and
  then acks; a crash between `deliver` and `Observe` (hook) recovers on redelivery.
- **Done when:** a fake Pulse event through `Process` leaves the expected fact; ingestion behavior for every existing test
  is unchanged; `make check-fast` green.

### T1b — Durable waits, matching and resolution (implementor-hard)

- Migration part 2: `event_waits`. `Create` (validation, matcher hash, coverage §4, limits §8, lookback including
  terminal PR states, `fresh`/`min_attempt` and insert in one transaction), matching inside `Observe` per kind (§5.4,
  paths and names), the `event` kind on accepted events only, forward-only cut by first receive time, `Cancel`, `List`,
  `Get`; resolution (`matched`, `timed_out`, `uncovered`, `cancelled`, `error`) with the version check; the
  `event_waits` deadline (`Next`/`Due`) wired in `app/central.go`; coverage re-check through `eventwaits.RecheckCoverage`, called from `UpdateSubscription`, `DeleteSubscription` and `moveFollowers` (decision B); retention of resolved waits; audit and change feed. Resolution calls a delivery hook
  that T2a fills (a test fake here). **`docs/THREAT_MODEL.md` row** (next free T-number): waits over filtered events (fixed
  kinds: repository scope, fixed fields; `event`: accepted only, fixed summary), coverage, limits.
- Tests: every kind's matcher on derived payloads (`internal/events/template/testdata` samples); lookback race (an event
  committed between a read and the insert, injected with a hook); same event twice, through two subscriptions, as a
  replay of an old event and as a late redelivery (unpinned: no match); timeout racing a match; fail fast; `workflows`
  progress by path and by an ambiguous name; a PR-number CI wait ignores an earlier push's completed run (forward only); `check_suite` with `fresh` counts a re-requested suite's new completion, not one completed before the call; `fresh` and `min_attempt` with a re-run completing before and after the call;
  terminal PR lookback and reopen; coverage (repository var, owner var, account-wide with and without evidence, custom
  definitions, disabled and core subscriptions); `event` kind ignores filtered events and non-GitHub subjects use the full
  filter set; `uncovered` on disable, delete, a scope change and a template publish that narrows a follow-latest subscription (`moveFollowers`), and not when another subscription still covers; a bad
  matcher row resolves `error` without failing the event; limits; purge cascade.
- **Why hard:** exactly-once resolution and the lookback/insert ordering must hold under concurrent ingestion and
  restarts, inside the ingestion path.
- **Done when:** a fake Pulse event resolves a wait through `Process`; `make check-fast` green; race run of the package.

### T2a — Delivery to the instance and the end of an instance (implementor-hard)

- Messages: the `instance` target (migration rebuilding `messages` with the widened CHECK), `ListMessagesFor` (a new `instance_id` argument) and every caller passing the run's instance: the notifier, `spaceman_messages`, unread counts. Every `to_kind` switch and check also takes `instance`: `ParseTo` (`internal/messages/messages.go` :151) keeps refusing it (system-only, never an agent's `to`); the reply and routing switches (`messages.go` :543, :595) and the `operators` branch (:661); the visibility predicate `isRecipient` (`internal/messages/tools.go` :74), which gates get, reply and mark-read by ID, so an instance message is visible to its instance's runs; `internal/xspace/requests.go` :997–1000 (`message` takes `toKind`; its callers choose control or run and need no change, but the enum does); the `to_kind` enum on `Message` (`messages.go` :42), `api/openapi.json` (both `to_kind` enums, :12980 and :13937; `make api`), `web/src/api/schema.gen.ts` (:10296, :10631), and the web views that show a recipient (`web/src/features/messages/MessageDetail.tsx`, `web/src/routes/spaces.$spaceId.messages.tsx`) so an `instance` message displays; the result message (§6.3) with dedup;
  control's waits to `control`. `SettleInstance` with the §9.3 predicate, called from `OnRunEnded`, the limit-wait,
  account-switch and relocation terminal transitions, and a start-up pass.
- Tests: an `instance` message is read by a later run of the instance and by no other instance; a result written while the
  old run is stopping for an account switch is read by the new run; for each relaunch path (limit-wait park and resume,
  account switch, switch-back, watchdog restart) and for a relocation in progress or a sleeping KB session, a wait open at the stop survives; for each final end (stop by
  control, operator, auto-stop, exit, lost) it is cancelled; a limit wait released later cancels then; a result unread when the instance ends moves to `control` with `instance_ended`; app e2e with a
  scripted node driving `eventwaits.Create`: the worker idles, a fake event arrives, the notice is typed,
  `spaceman_messages` returns the result; a control stopped by idle stop is auto-started by its result.
- **Why hard:** the `messages` table rebuild and every path that ends or relaunches a run (ADR-0079, -0090, -0099, -0118,
  -0120) must keep their behavior for runs without waits.
- **Done when:** the e2e flows pass under `-race`; `make check-fast` green.

### T2b — Watchdog guards and the run's waits field (implementor-medium)

- The `waiting_for_event` guard in the hand-back and stuck checks, the finished-worker notice and auto-stop (§9.2); the
  derived `waits` summary on run reads (the field only; T4 exposes it in the API).
- Tests: control unit tests with the fake clock for each guard, with and without an open wait; the clock restarting after
  the result's turn.
- **Done when:** `make check-fast` green.

### T3 — Agent tools (implementor-medium)

- `spaceman_wait_for`, `spaceman_waits_list`, `spaceman_wait_cancel` (§3) for every run kind, registered through
  `Deps.Extra`; model-facing schemas with descriptions that say "end your turn after this" and "prefer workflow paths";
  catalog visibility per space through the principal-aware catalog branch (§3.4); the refusal texts; rows in
  `site/guide/agent-tools.md`; the tool part of the THREAT_MODEL row.
- Tests: kinds allowed and refused, strict decoding, idempotent repeat, refusal texts, a non-control run cannot see or cancel
  another instance's waits, control can; the catalog with and without an enabled subscription. The tool e2e once T2a is in.
- **Done when:** `TestGuideListsEveryTool` and the tool tests pass.

### T4 — API, CLI and limits (implementor-medium)

- Operations of §10 with rules, `Run.waits`, the three limit keys (§8) with their Limits-page metadata, CLI commands,
  Telegram and MCP classes, `make api`, `make cli-docs`, `make config-docs` if needed, `make site-verify`.
- Tests: permission matrix (member, other space, run:control, scoped token), If-Match on cancel, limits validation.
- **Done when:** the operations are in `api/openapi.json` and covered; `make check-fast` green.

### T5 — Web (implementor-medium)

- Run state text and badge, the workbench Waiting row with cancel, the Events page Waits tab (§10). Unit tests; a
  Playwright check; screenshots if the page set lists them.
- **Done when:** `make web-check` and `make e2e` green.

### T6 — Prompts and documentation (implementor-light)

- `builtinOrientation` (`internal/catalog/resolve.go`), for every run kind when the space has an enabled subscription: "To
  wait for CI, a check suite, a pull request or another event, call spaceman_wait_for with a timeout and end your turn;
  SpaceMan messages you when it happens, times out or can no longer be told. Don't poll with sleep loops or watch
  commands." `starter_test.go` asserts it.
- Starter prompts (seeded for new installations only, §11 Q13): `internal/catalog/builtin/starter/implementor.md` (after
  pushing: wait for CI with `head_sha` and workflow paths, then hand back with the result), `reviewer.md` (wait for CI
  before reporting), `planner.md` and `kb.md` (one line: wait instead of polling), `control.md` ("Remind yourself"
  section: events vs scheduled messages; waiting on a PR to merge).
- `site/guide/event-waits.md` (new), `site/guide/events.md` (coverage rule, filtered events and the fixed kinds, the
  progress template), `site/guide/messages.md` (the instance target), `site/guide/control.md`, `site/guide/limits.md`;
  `docs/LIMITATIONS.md` (no GitHub query; 72 h lookback; re-runs need `fresh`, `min_attempt` or the progress template;
  core subscriptions can miss; ambiguous workflow names); GOAL SM-EVT-020 (§11 Q14); `docs/TRACEABILITY.md`; ADR-0123
  evidence; CHANGELOG.
- **Done when:** `make site-check` green.

### T8 — Progress template (implementor-medium)

- A built-in `github-workflow-run-progress` template on `evt.github.{{vars.account_key}}.webhook.workflow_run.*` with the
  `repository` / `owner` scope variables, marked **facts only**: `Process` records its events as `filtered` with the reason "facts only (event waits)" in the filter step, as for any filtered event; `Observe` then runs at the end (§5.1) and writes the fact, and the event never makes an item. The marker is a new
  definition field honoured by `Apply`; template docs, the template catalog page and the coverage rule (§4) updated.
- Tests: requested → in_progress → completed facts for a re-run; no inbox item ever; coverage of a `workflow_run` wait
  through it alone.
- **Done when:** `make check-fast` green; the template is listed in `site/guide/events.md`.
