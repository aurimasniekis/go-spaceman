# Design note: agents wait on external events through SpaceMan (ADR-0123)

- **Status:** proposed, 2026-12-14. Design only; nothing is implemented. The operator answers §11 before the build.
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
  (`event-<id>.json`) and trusted metadata. Depth (SM-EVT-016, ADR-0049) and own-event (ADR-0104) guards run first.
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
  Messages address `run`, `role`, `control` or `operators` (migration 0011, CHECK on `to_kind`).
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
- **Deadlines** run on one shared timer (`internal/app/central.go` :1019–1036, `human.Deadline{Name, Next, Due}`):
  approvals, schedules, task deadlines, limit waits, failure retries, node offline. Nothing polls per item.

### 1.4 Agent tools

- Built-in tools are registered in `internal/agenttools` (`Add` :101, run kinds per tool; `Deps.Extra` lets other packages
  register, as `internal/messages/tools.go` and `internal/control/tools.go` do). Calls come over the node bridge with the
  run credential; space and run come from the credential, never from arguments. `Catalog(kind)` (:125) is per run kind,
  fetched by the harness at session start. A new tool needs a row in `site/guide/agent-tools.md`
  (`TestGuideListsEveryTool`). No protocol change is needed for a new tool.
- Orientation text every run gets: `builtinOrientation` (`internal/catalog/resolve.go` :281). Starter role prompts:
  `internal/catalog/builtin/starter/{control,implementor,reviewer,planner,kb}.md`, seeded **once** on first start
  (`SeedStarterRoles`, `starter.go` :66): existing installations keep their own copies.

## 2. Overview of the design

An agent calls `spaceman_wait_for` with a **matcher** (what to wait for), a **timeout** and an optional **note**, then ends its
turn. Central stores a durable **event wait** and returns its ID. Ingestion offers every event a space's subscriptions
receive to that space's open waits. When one matches, or its timeout passes, central resolves the wait **once** and
delivers a **result message** to the agent; the notifier types its usual line, and the agent reads the result with
`spaceman_messages`. While the run is idle with an open wait, SpaceMan shows it as **waiting for an event**, and the
watchdogs leave it alone. Nothing changes on the node: no protocol minor, no harness change.

```
agent ── spaceman_wait_for(matcher, timeout, note) ──► central: coverage check ─► lookback in event_facts ─┐
   ▲                                                                                         matched? ──┤ yes: result inline
   │                                                                                                     └ no: event_waits row (open)
   │  "SpaceMan: 1 new message …"   Pulse ─► events.Process ─► facts upsert + match open waits (same tx)
   └──────── notifier ◄── message (system: event wait) ◄── resolve once ◄── match │ deadline job (timeout)
```

## 3. The MCP surface

Three tools, for **control and worker** runs (KB, dreamer and diagnostic runs do not get them: §11 Q12).

### 3.1 `spaceman_wait_for`

| Field | Type | Meaning |
|---|---|---|
| `kind` | `workflow_run` | `check_suite` | `pull_request` | `pull_request_review` | `event` | What to wait for (fixed list) |
| `repository` | `owner/name` | Required except for `event`; `GitHubRepositoryPattern` |
| `head_sha` | 40 hex | The commit (`workflow_run`, `check_suite`); the reliable key for "CI of this push" |
| `pull_request` | integer | The PR number: for CI kinds, runs that list this PR (weaker than `head_sha`, §5.4); for PR kinds, required |
| `run_id` | integer | One workflow run (`workflow_run.id`): wait for that run, including a re-run of it |
| `workflows` | up to 10 names | `workflow_run` only: wait until **each** named workflow has completed for the commit (§5.4); empty: the first completion |
| `app` | slug | `check_suite` only: e.g. `github-actions` |
| `actions` | list | PR kinds: `closed`, `merged` (closed with `merged: true`), `reopened`, `synchronize`, `ready_for_review`; reviews: `approved`, `changes_requested`, `commented` |
| `subject`, `filters` | Pulse subject, up to 10 `template.Filter` | `event` only: a generic matcher (ops eq, ne, in, exists, absent, prefix; paths under `data.`) |
| `timeout` | Go duration | Required. 1 m to `event_wait_max_minutes` (§8) |
| `note` | text, ≤ 500 chars | Shown back in the result and in the UI ("then merge and report to control") |
| `fresh` | bool | Skip the lookback (§5.3): only events after this call count. Use after a re-run |

Exactly one key among `head_sha`, `pull_request`, `run_id` is required for the CI kinds. Validation is strict (unknown fields
refused, as every agent tool).

**Returns** `{wait_id, state, deadline, covered_by, result?}`:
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
  github-workflow-run subscription for this repository, or check CI yourself." (§4)
- limits (`CodeRateLimited` / `CodePrecondition`): too many open waits, too many creations, timeout out of range;
- invalid matcher (`CodeInvalid`).

### 3.2 `spaceman_waits_list`

`{state?: open|all, run_id?}`: a worker sees its own instance's waits; control sees the space's (filter by run). Each with
its matcher summary, note, deadline, state, progress (e.g. "2 of 3 workflows completed") and result.

### 3.3 `spaceman_wait_cancel`

`{wait_id}`: a worker cancels its own; control any in its space. A cancelled wait sends no message.

### 3.4 Catalog visibility

The three tools appear in a run's catalog only when its space has at least one **enabled** event subscription
(`Catalog` gains the principal's space; today it takes only the kind). Per-repository coverage is checked at the call
(§4), so the refusal text, not the catalog, explains a missing repository.

## 4. Availability: only for events the space receives

A wait is accepted only when at least one **enabled** subscription of the run's space **covers** it:

1. its effective subject matches the subject the matcher needs (`evt.github.*.webhook.workflow_run.completed` for
   `workflow_run`, `check_suite.completed`, `pull_request.*`, `pull_request_review.submitted`; the
   `event` kind's own subject), with NATS wildcard rules; and
2. its **repository scope** admits the repository: its definition's filters on `data.repository.full_name` /
   `data.repository.owner.login` (the `repository` and `owner` variables of the built-ins, or the same paths in a custom
   definition) equal the repository or its owner; or
3. (account-wide subscriptions, no repository or owner filter) the space has **seen** an event of that repository through
   that subscription within 30 days (`event_facts`, §7). The account key is not tied to a repository anywhere in
   SpaceMan, so a subscription on `account_key` alone proves nothing about a repository it never delivered (§11 Q3).

The `event` kind needs (1) only, plus its own filters. Paused-space behavior follows the subscription
(`while_paused` `stop` delivers nothing until resume; the timeout still runs).

## 5. Matching

### 5.1 Where

In `events.Service.Process`, after `Bind` and the depth and own-event guards, and **before** the content filters:
a new `Bound.InScope(e)` evaluates only the definition's `data.schema_version` and `data.repository.*` filters. An event in
scope is offered to `eventwaits.Observe(ctx, spaceID, subscriptionID, e)` whether `Apply` later accepts it as an item or
filters it. That is how a wait sees the **successful** completion the CI templates filter out by default (§11 Q2). It
gives an agent of the space nothing the space's subscription did not already receive.

Quarantined events (invalid, too deep) never match. Own events (`spaceman-origin`) are not GitHub kinds and never match the
fixed kinds; the `event` kind refuses `evt.spaceman.>` subjects.

### 5.2 How

`Observe` runs one write transaction: upsert the event's **fact** (§7) and select the space's open waits for
(repository, kind) through a partial index; evaluate each matcher against the fact; resolve the ones that are satisfied.
A matcher is a fixed Go function per kind over the fields in §7 (no expression language), plus the generic
`template.Filter` engine for `event`. Cost: one indexed read per GitHub event of a wait-relevant kind, nothing for
others. Matching only reads the payload's fixed fields; it never renders free text.

### 5.3 Races: the event that already happened

- **Lookback.** A matcher pinned to an immutable thing (`head_sha`, `run_id`) is first checked against the space's
  `event_facts` (kept 72 h) **in the same transaction that inserts the wait**. SQLite serialises write
  transactions, and `Observe` writes the fact and matches in one, so an event lands either before the creation (found by
  the lookback) or after it (matched by `Observe`); never in a gap. If the lookback satisfies the matcher, the call returns
  `matched` at once (§3.1).
- **Unpinned matchers** (`pull_request` number alone, PR actions, `event`) look forward only: an event counts when its
  `ce-time` is at or after the wait's creation, so a replay or redelivery of an old event does not resolve it.
- **Re-runs.** The built-in workflow template sees only `completed`, so after a re-run the lookback would still find the
  previous attempt's conclusion. The fact keeps `run_attempt`, the result reports it, and `fresh: true` skips the lookback;
  the prompts say so. A subscription that also receives `workflow_run.requested` / `in_progress` lets the fact go back to
  "in progress", and the lookback then waits correctly (§11 Q11).
- **No query to GitHub.** Central has no GitHub credentials (§1.1); a state SpaceMan never received (an event older than
  72 h, a core subscription's lost message) is unknown, and the wait simply runs to its timeout. The timeout result says
  what was seen.

### 5.4 Per kind

- `workflow_run` with `run_id`: resolves when that run completes (any attempt after the lookback cut).
- `workflow_run` with `head_sha` (or `pull_request`): without `workflows`, the first completed run resolves it.
  With `workflows`, it keeps per-name progress and resolves when all named workflows completed (outcome `success` if each
  conclusion is success, neutral or skipped) or at the **first** failing conclusion (outcome `failure`, fail fast).
  "All CI green" without names cannot be known from events (each GitHub Actions workflow run is its own check suite, and
  the set of required checks lives in branch protection, which events don't carry); §11 Q10.
- `check_suite`: as `workflow_run` with `head_sha`, optional `app`.
- `pull_request`: the PR's `pull_request.<action>` in `actions` (`merged` = `closed` with `pull_request.merged`).
- `pull_request_review`: a submitted review on the PR whose state is in `actions`.
- `event`: the first in-scope event on the subject whose data passes `filters`.

Workflow runs on a fork's PR have an empty `pull_requests` list; `head_sha` still matches.

## 6. Delivery

### 6.1 Resolution, exactly once

A wait moves `open → matched | timed_out | cancelled` with a version check in one transaction, which also writes the
result message (or, for a parked run, marks the result held, §9.3). A second event, a redelivery, the same event through a
second subscription, or a timeout racing a match all find the wait no longer open and do nothing. The message's dedup key
is `event-wait:<wait id>` from the system sender `event-wait` (the `ux_messages_dedup` namespace is per sender), so even a
retried transaction cannot make two. Several waits matched by one event each get their own message; the notifier
announces them together ("2 new messages").

**Timeouts** use one new deadline on the shared timer, `human.Deadline{Name: "event_waits"}` with `Next` (earliest open
deadline) and `Due` (resolve up to 100 overdue waits per round): no timer per wait (SM-ARCH-004). A central that was down
resolves overdue waits at start.

### 6.2 The result message

To the run (`to_kind run`, or `control` for control's waits, §9.2), kind `notification`, from `system` / `event-wait`.
Subject and body carry **only** fields GitHub constrains or SpaceMan generated, plus code-quoted, truncated free text, the
rules the templates follow (T-03, SM-EVT-008):

```
Subject: Wait ewt_… matched: workflow_run success · owner/repo@1a2b3c4
Outcome: matched — success (3 of 3 workflows completed)          | timed out after 30m — 1 of 3 completed, none failed
Waited for: workflow_run on owner/repo, commit 1a2b3c4…, workflows `CI`, `Lint`, `E2E`
- `CI` #812 attempt 1: success — https://github.com/owner/repo/actions/runs/…
- `Lint` #455 attempt 1: success — …
Branch `feat/x` · PR #42 · completed 2026-12-14T09:12:03Z (observed)
Your note: then merge and tell control
Inbox item: inb_… (when the event also became an item)
This wait is closed. Call spaceman_wait_for again to wait for something else.
```

Links are the payload's `html_url` (GitHub URLs only: the host is checked; anything else is shown as text). No payload
attachment (the item has one when the event was accepted). Workflow, branch and check names are untrusted text in a code
span; logs are never fetched.

### 6.3 The typed line

The notifier is unchanged: its content-free line ("1 new message waiting …") is what the operator called "sends prompt like
it typically does". Every ADR-0110/0119 rule applies (Claude Code mid-turn notices, one per new batch, never into a dialog,
takeover or limit). §11 Q1 asks whether the line should name the wait instead.

## 7. Durable state (migration 0078, or the next free number)

```sql
CREATE TABLE event_waits (
  id            TEXT PRIMARY KEY,                       -- ewt_…
  space_id      TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  instance_id   TEXT NOT NULL,                          -- follows the agent across SpaceMan's relaunches
  run_id        TEXT NOT NULL,                          -- the run it is delivered to now
  run_kind      TEXT NOT NULL CHECK (run_kind IN ('control','worker')),
  kind          TEXT NOT NULL,                          -- workflow_run, check_suite, pull_request, pull_request_review, event
  repository    TEXT NOT NULL DEFAULT '',
  matcher_json  TEXT NOT NULL, matcher_hash TEXT NOT NULL,
  note          TEXT NOT NULL DEFAULT '',
  lookback      INTEGER NOT NULL,                       -- 0 for fresh and unpinned matchers
  progress_json TEXT NOT NULL DEFAULT '{}',             -- per-workflow conclusions seen so far
  deadline      INTEGER NOT NULL,
  state         TEXT NOT NULL CHECK (state IN ('open','matched','timed_out','cancelled')),
  outcome_json  TEXT NOT NULL DEFAULT '{}',
  end_reason    TEXT NOT NULL DEFAULT '',               -- agent, operator, control, run_ended, space_archived
  message_id    TEXT NOT NULL DEFAULT '',
  held          INTEGER NOT NULL DEFAULT 0,             -- resolved while no run of the instance was live (§9.3)
  created_by    TEXT NOT NULL, created_at INTEGER NOT NULL, resolved_at INTEGER, version INTEGER NOT NULL DEFAULT 1
) STRICT;
CREATE INDEX ix_event_waits_match    ON event_waits (space_id, repository, kind) WHERE state = 'open';
CREATE INDEX ix_event_waits_deadline ON event_waits (deadline) WHERE state = 'open';
CREATE INDEX ix_event_waits_run      ON event_waits (run_id, state);
CREATE UNIQUE INDEX ux_event_waits_same ON event_waits (space_id, instance_id, matcher_hash) WHERE state = 'open';

CREATE TABLE event_facts (                              -- what SpaceMan last saw of a CI object or PR, per space
  space_id TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  repository TEXT NOT NULL, kind TEXT NOT NULL, object_key TEXT NOT NULL,  -- run id, suite id, PR number
  head_sha TEXT NOT NULL DEFAULT '', name TEXT NOT NULL DEFAULT '', pull_requests TEXT NOT NULL DEFAULT '[]',
  status TEXT NOT NULL DEFAULT '', conclusion TEXT NOT NULL DEFAULT '', attempt INTEGER NOT NULL DEFAULT 0,
  html_url TEXT NOT NULL DEFAULT '', subscription_id TEXT NOT NULL, event_id TEXT NOT NULL, inbox_item_id TEXT NOT NULL DEFAULT '',
  observed_at INTEGER NOT NULL,
  PRIMARY KEY (space_id, kind, repository, object_key)
) STRICT, WITHOUT ROWID;
CREATE INDEX ix_event_facts_sha ON event_facts (space_id, repository, head_sha);
```

- `event_facts` is written for the four GitHub kinds only, keeps the newest event per object (a newer attempt or status
  replaces it; an older `ce-time` never does), and is pruned after 72 h by `internal/retention`. Free text (`name`) is
  bounded (200 chars). It doubles as the coverage evidence of §4 (3) through a per-subscription "last seen" kept 30 days
  (a small `event_wait_coverage(space_id, subscription_id, repository, seen_at)` table, upserted at most once an hour per
  key).
- Resolved waits are kept 30 days for the UI and audit, then deleted by retention. Space purge cascades.
- Change feed: `event_wait` created/updated per space, so the UI updates live. Audit: `event_wait.created`,
  `.cancelled` (actor agent:run, user or system), `.resolved` (system). No outbox event (§11 note: an ingestion-caused event
  would need depth handling for nothing anyone asked for).

## 8. Limits

New limit keys (`internal/limits/limits.go`), installation default and per-space override, on the Limits page:

| Key | Default | Range | Meaning |
|---|---|---|---|
| `event_wait_max_minutes` | 1,440 (24 h) | 1–10,080 | Longest timeout an agent may ask for |
| `event_waits_per_run` | 10 | 1–100 | Open waits per agent instance |
| `event_waits_per_space` | 100 | 1–1,000 | Open waits per space |

Plus a fixed creation rate of 60 per instance per hour (token bucket in memory, like upload limits). A wait costs a row and
an index entry; matching cost is bounded by the per-space count.

## 9. Run lifecycle

### 9.1 Waiting, and what it costs

After `spaceman_wait_for` returns `waiting`, the agent ends its turn; Claude Code or Codex then sits at its prompt and spends
no tokens. The run stays live (`observed running`, status `idle`/`done`) and keeps its slot in `max_concurrent_runs`
(§11 Q6 for parking). The **displayed** state is *waiting for an event* whenever the run is live and idle (or working with
kind `background`) and has an open wait: a derived field, not a new `status` value (the program owns `status`).
The run payload gains `waits: {open, next_deadline, label}` (label built from constrained fields: "workflow_run
owner/repo@1a2b3c4"). Other messages still wake the run as usual; its waits stay open.

### 9.2 Interactions

| Mechanism | With an open wait |
|---|---|
| Notifier (SM-COMM-003, ADR-0110/0119) | Unchanged. The result is a message; a run waiting at its prompt takes the notice at once |
| Worker hand-back check (ADR-0099 add.) and stuck check | New guard `waiting_for_event`: no reminder and no "idle with task running" notice to control while a wait of the run is open. The timeout bounds it |
| Worker auto-stop (ADR-0120) and finished-worker notice (ADR-0119) | An open wait ends the *finished stretch*, like the open-question hold: a worker that set review and waits for CI is not stopped before its wait resolves (§11 Q8). The clock starts again after the result's turn |
| Control watchdog nudges (ADR-0099) | Unchanged: a wait is not backlog. A control with backlog is nudged as before |
| Control idle stop (ADR-0056) | Proposed: **unchanged**: an idle control may be stopped. Its waits stay open (they belong to control, not the run), and the result, a message **to control**, auto-starts it with its session resumed (§11 Q7) |
| Limit wait (ADR-0079) | A live run at a limit keeps its waits; the notifier skips it until the clear. A parked run's waits stay open and follow the instance to the resumed run (§9.3). A result that arrives while parked is held and delivered to the resumed run. Release of a worker's limit wait (task given back) cancels its waits (`run_ended`) |
| Account switch, switch-back, watchdog restart, relocation | SpaceMan relaunches the same instance: waits follow it (§9.3) |
| Takeover | The notice waits for the takeover to end (existing notifier rule) |
| Space paused / archived | Paused: waits stay; subscriptions behave per `while_paused`; results are stored and noticed after resume like any message. Archived or purged: waits cancelled / deleted |

### 9.3 Durability: node restarts, central restarts, run ends

- **Central** holds all of it. A central restart loses nothing: waits and facts are rows; durable subscriptions redeliver
  what was published while central was down (and `Observe` matches it then); core subscriptions lose it, and the timeout
  covers that. Overdue timeouts resolve at start.
- **Node restarts** don't matter while herdr-core keeps the program (the run is adopted). A run the node lost ends as
  `lost` and is handled as a run end.
- **The wait belongs to the agent instance, not the run.** When SpaceMan itself relaunches the instance (limit-wait resume,
  account switch, switch-back, watchdog restart, relocation), the launch moves the instance's open and held waits to the
  new run in the launch transaction (`run_id`), and a held result becomes its message then. Control's waits are delivered
  to `control`, so any control run (and auto-start) gets them.
- **A worker run that ends for good** (stopped by control, an operator or auto-stop; exited; failed; lost with no
  relaunch pending) cancels its open waits with `run_ended` in the run-end path (`fleet.Options.OnRunEnded` and a start-up
  pass for runs that ended while central was down). Nobody would read the result; control already hears about ended
  workers. A later `spaceman_worker_launch` of the task starts fresh (§11 Q5).
- **No session parking in this design.** The run is not stopped while it waits. Parking (stop the program, `--resume` it
  on the result, reusing the limit-wait machinery) would free the slot for long waits; it is a follow-up (§11 Q6, T7).

## 10. UI, API, CLI

- **Runs list and tabs** (`runInfo.tsx` `runStateText`): "waiting for event · 24 m left" (next deadline) for a live idle run with
  open waits; a small "1 wait" badge on a working run that has one.
- **Run workbench** (`RunWorkbench.tsx`, the *Now* section's "Waiting" row): each open wait with its label, note,
  deadline, progress and **Cancel** (run:control); resolved waits of the run in a collapsed list with outcome and link to
  the result message.
- **Space Events page** (`web/src/features/events`): a "Waits" tab, open and the last 30 days, filter by run and state; each
  row says which subscription covered it.
- **API** (huma, `internal/api/eventwaits.go`): `list-event-waits` `GET /spaces/{space_id}/event-waits?run_id=&state=`
  and `get-event-wait` (`InSpace(authz.RunRead)`), `cancel-event-wait` `POST /spaces/{space_id}/event-waits/{id}/cancel`
  (`InSpace(authz.RunControl)`, If-Match version). `Run.waits` summary on run reads. New-op checklist: `make api`,
  Telegram class (`internal/telegram/ops.go`), MCP class (`spacemanmcp/classify.go`), rules in `app/central.go`, CLI
  `spaceman event-waits list|get|cancel`, `make cli-docs`, `make site-verify`.
- **Terraform:** nothing (runtime state, not configuration). The three limit keys go through the existing limits resource.

## 11. Open questions for the operator

1. **What the typed line says.** Proposed: the usual content-free notice ("1 new message waiting …"); the result is read
   with `spaceman_messages` (SM-COMM-003: event text never typed into a terminal). Alternative: a fixed line naming the
   wait and its outcome ("SpaceMan: wait ewt_… matched (success). Call spaceman_messages."), still with no free text.
2. **Waits see events the subscription filters out.** Proposed: yes, only the subscription's repository scope applies, so
   "wait for green" works with the default `github-workflow-run` subscription (which keeps only failures as inbox items)
   and needs no `include_successes` (which would flood control's inbox with every green run). Alternative: a wait sees only
   what the subscription accepts.
3. **Account-wide subscriptions.** Proposed: accept a repository through an account-wide subscription only once the
   space has seen an event of that repository through it (30 days), and refuse otherwise with the fix in the text.
   Alternative: trust any account-wide subscription (the wait would silently time out for a repository of another
   account).
4. **Limits.** Proposed: timeout 1 min to 24 h (`event_wait_max_minutes`, up to 7 days), 10 open waits per instance, 100
   per space, 60 creations per instance per hour. Different numbers?
5. **A worker run that ends while waiting.** Proposed: its waits are cancelled (nobody reads the result). Alternative:
   keep them and, on the result, tell control ("worker X's CI finished: success") so control can relaunch the task.
6. **Parking long waits.** Proposed: not in the first build; the run stays live (no tokens, one slot). Follow-up T7:
   waits longer than a threshold (e.g. 2 h) park the run and resume its session on the result, like a limit wait. Wanted?
7. **Control's idle stop while it waits.** Proposed: unchanged; the result message auto-starts control with its session.
   Alternative: hold the idle stop while control has an open wait (one more live program per waiting space).
8. **Auto-stop after hand-back with an open wait.** Proposed: held until the wait resolves (bounded by its timeout),
   like the open-question hold, so "set review, wait for CI, report" works. Alternative: auto-stop wins and cancels the wait.
9. **Lookback at subscribe time.** Proposed: yes, 72 h, for matchers pinned to a commit or a run, skipped with
   `fresh: true`; never for unpinned matchers. Alternative: never look back (the agent must subscribe before pushing).
10. **"All CI green".** Proposed: the agent names the workflows it expects (`workflows`); fail fast on the first failure. SpaceMan
    does not query GitHub for required checks (central has no GitHub credentials). Alternative: a "settle" window (resolve
    when no new completion arrived for N minutes after the first), which guesses.
11. **In-progress events.** Proposed: no new built-in template now; document `fresh: true` after a re-run. Alternative: ship
    a `github-workflow-run-progress` template (`workflow_run.*`, never makes items) so facts know a re-run is underway.
12. **Who may wait.** Proposed: control and workers; not KB, dreamer or diagnostic runs. The generic `event` kind for both.
13. **Existing prompts.** Starter prompts are seeded once, so this installation's own role prompts keep their text. Proposed:
    the always-present orientation (`builtinOrientation`) carries the instruction for every run; operators add a line to their
    own prompts if they want more. Should SpaceMan also offer the new starter text as a new prompt version?
14. **Requirement ID.** Proposed: add SM-EVT-020 to GOAL.md ("an agent can wait on an event its space receives, with a
    timeout, without polling; the wait is durable in central and resolves once").

## 12. Task breakdown

Dependencies: T1 first; T2, T3 and T4 after T1 (T2 and T3 in parallel); T5 after T4; T6 last. T7 and T8 only if §11 Q6 /
Q11 say so. The risky core (T1, T2) is kept apart from the surface (T3–T6).

### T1 — Durable waits, facts and matching (implementor-hard)

- Migration (next free number), sqlc queries, `internal/eventwaits` service: `Create` (validation, matcher hash,
  coverage §4, limits §8, lookback and insert in one transaction), `Observe` (fact upsert + match + resolve in one
  transaction, §5), matchers per kind (§5.4), `Cancel`, `List`, `Get`; the `event_waits` deadline (`Next`/`Due`)
  wired in `app/central.go`; retention of facts, coverage and resolved waits; `template.Bound.InScope` and the call in
  `events.Process` before `Apply`. Resolution writes the outcome; message creation is a hook T2 fills (a test fake here).
- Tests: every kind's matcher on derived payloads (`internal/events/template/testdata` samples); lookback race (an event
  committed between a read and the insert, injected with a hook); same event twice, through two subscriptions, as a replay
  of an old event (unpinned: no match); timeout racing a match; fail fast; `workflows` progress; coverage (repository
  var, owner var, account-wide with and without evidence, custom definitions, disabled and core subscriptions);
  filtered-by-content events still match; quarantined never; limits; purge cascade.
- **Why hard:** the exactly-once resolution and the lookback/insert ordering must hold under concurrent ingestion and
  restarts, and the match runs inside the ingestion path (a failure there must nak, never lose an event or an item).
- **Done when:** a fake Pulse event resolves a wait through `Process`; `make check-fast` green; race run of the package.

### T2 — Delivery and run lifecycle (implementor-hard)

- Result message (§6.2) with dedup; control's waits to `control`; held results; moving waits to the relaunched run in the
  launch paths (limit-wait resume, account switch and switch-back, watchdog restart, relocation; one helper called from
  `fleet.LaunchRun` for SpaceMan's own relaunches of an instance); cancel on a worker's final end (`OnRunEnded` + a start-up
  pass); watchdog guards (hand-back, stuck, finished notice, auto-stop) per §9.2; control idle-stop per Q7; the derived
  run `waits` summary on run reads (the field only; T4 exposes it).
- Tests: control unit tests with the fake clock (each guard); fleet tests for each relaunch path; app e2e with a scripted
  node: worker waits, idles (state waiting), a fake event arrives, the notice is typed, `spaceman_messages` returns the
  result; a parked worker gets its held result after the resume; control stopped by idle stop is auto-started by its
  result.
- **Why hard:** it touches every path that ends or relaunches a run (ADR-0079, -0090, -0099, -0118, -0120) and must
  not change their behavior for runs without waits.
- **Done when:** the e2e flows pass under `-race`; `make check-fast` green.

### T3 — Agent tools (implementor-medium)

- `spaceman_wait_for`, `spaceman_waits_list`, `spaceman_wait_cancel` (§3), registered through `Deps.Extra`; model-facing
  schemas with descriptions that say "end your turn after this"; catalog visibility per space (§3.4); the refusal texts;
  rows in `site/guide/agent-tools.md`.
- Tests: kinds allowed and refused, strict decoding, idempotent repeat, refusal texts, a worker cannot see or cancel
  another instance's waits, control can.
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

- `builtinOrientation` (`internal/catalog/resolve.go`), when the space has an enabled subscription: "To wait for CI, a
  check suite or a pull request event, call spaceman_wait_for with a timeout and end your turn; SpaceMan messages you when
  it happens or times out. Don't poll with sleep loops or watch commands." `starter_test.go` asserts it.
- Starter prompts: `internal/catalog/builtin/starter/implementor.md` (after pushing: wait for CI with `head_sha` and
  `workflows`, then hand back with the result), `reviewer.md` (wait for CI before reporting), `control.md` ("Remind yourself"
  section: events vs scheduled messages; waiting on a PR to merge).
- `site/guide/event-waits.md` (new), `site/guide/events.md` (coverage rule, filtered events still match),
  `site/guide/messages.md`, `site/guide/control.md`, `site/guide/limits.md`; `docs/LIMITATIONS.md` (no GitHub query; 72 h
  lookback; re-runs need `fresh`; core subscriptions can miss); `docs/THREAT_MODEL.md` row; GOAL SM-EVT-020 if Q14 is yes;
  `docs/TRACEABILITY.md`; ADR-0123 to Accepted with evidence; CHANGELOG.
- **Done when:** `make site-check` green.

### T7 — Park long waits (implementor-hard, only if §11 Q6 is yes)

- A wait longer than the threshold stops the run (interrupt) after its turn ends and parks it with a `limit_waits`-like
  row (cause `event_wait`); the result resumes the instance with `--resume` and delivers the message to the new run.

### T8 — Progress template (implementor-light, only if §11 Q11 is yes)

- A built-in `github-workflow-run-progress` template on `workflow_run.*` that writes facts and never makes items; docs.
