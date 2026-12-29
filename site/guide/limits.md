# Limits and budgets

Every limit SpaceMan enforces is part of one model. The installation sets a default for each limit in its
configuration file, a space may override any of them, and the space's **Limits** section shows the value in force, where
it comes from and where SpaceMan enforces it.

<Shot name="space-limits" alt="A space's Limits page: the budget card with its usage-reporting note, and the effective limits with their sources" caption="A space's effective limits" />

## What you can limit

| Limit | Default | Bounds | Bounds what | Enforced at |
|---|---|---|---|---|
| Concurrent runs (`max_concurrent_runs`) | 8 | 1–256 | worker and diagnostic runs active in the space | run launch |
| Running top-level tasks (`max_top_level_tasks`) | 1 | 1–20 | top-level queue tasks running at once | queue selection; set per space in the [queue policy](/guide/queue#policy) |
| KB support sessions (`max_kb_sessions`) | 8 | 1–64 | active support sessions across the space's knowledge bases | KB scheduler |
| Support depth (`support_depth`) | 1 | 1–3 | how deep support may nest | KB ask tool |
| Pending human actions (`max_human_pending`) | 500 | 1–5000 | open human actions in the space | human-action creation |
| Pending human actions per run (`max_human_pending_per_run`) | 25 | 1–500 | open human actions one agent run asked | human-action creation |
| Tool calls per run (`max_tool_calls_per_run`) | 5000 | 0–1,000,000 (0: none) | SpaceMan and MCP gateway tool calls of one run | agent tool gateway |
| Event ingestion rate (`ingest_per_minute`) | 600 | 1–60,000 | events one subscription ingests per minute | event ingestion |
| Event automation depth (`event_depth`) | 8 | 1–64 | SpaceMan ingestions an inbound event may already have passed through; deeper events are quarantined ([event loops](/guide/events#event-loops-between-installations)) | event ingestion |
| Task deadline (`task_deadline_minutes`) | none | 0–43,200 | how long a top-level task runs before you are told | deadline timer |
| Attachment storage (`storage_quota_bytes`; installation default `artifacts.space_quota_bytes`) | 1 GiB | 1 MiB–1 TiB | attachment bytes stored for the space | uploads and event payloads |
| Files handed to the requester (fixed) | 20 per task; captions 500 characters | not configurable | files an agent has handed over for one task and not taken back; they count towards the attachment storage quota | the hand-over tool |
| Token budget, 24 h (`budget_tokens_24h`) | none | 0: none | reported tokens of runs started in the last 24 hours | run launch |
| Cost budget, 24 h (`budget_cost_cents_24h`) | none | 0: none | harness cost estimates, in US cents | run launch |
| Token budget per run (`budget_tokens_per_run`) | none | 0: none | reported tokens of one run | warning only |
| Budget warning (`budget_warn_percent`) | 80 | 1–100 | when budget warnings are sent | usage reports |
| Terminal recording size (`recording_quota_bytes`) | 512 MiB | 1 MiB–64 GiB | one run's recording on the node | the node's recorder, from the launch |
| Export size (`export_max_bytes`) | 2 GiB | 1 MiB–64 GiB | one space export archive | space export |
| Recording, transcript, attachment and finished human-action retention (`retention_*_days`) | kept (0) | 0–36,500 days | how long central keeps them | the daily retention pass ([Retention and export](/guide/retention)) |
| Worktree retention (`worktree_retention_days`) | off (0) | 0–36,500 days | how long after its work finished a worktree SpaceMan created may be pruned: every task of its run done or cancelled and the run ended, counted from the later of the run's end and the tasks' latest finish time (never for failed or open tasks, a task without a finish time, or worktrees without an owner task); the daily retention pass asks the node to remove them, at most 10 per space and 50 per pass, and the node refuses any that are dirty, unpushed or in use | daily pass ([Retention and export](/guide/retention)) |
| Worktree cleanup message (`worktree_cleanup_message_days`) | 0 | 0–365 (0: never) | days between the messages that ask the space's control to tidy its repositories with `spaceman_worktrees_list` and `spaceman_worktrees_prune`; set it to 7 to get it weekly; sent only when a finished worktree exists that the node has not refused, removes nothing itself and needs no `retention:write` | daily retention pass ([Repositories](/guide/repositories#the-weekly-cleanup-message)) |
| Start control on new work (`control_autostart`) | on (1) | 0 off, 1 on | whether work waiting for control starts the space's control role ([Control](/guide/control#starting-and-stopping-on-its-own)) | control supervisor |
| Stop idle control (`control_idle_stop_minutes`) | 30 | 0–10,080 (0: never) | how long control sits idle before it is stopped | control supervisor |
| Control watchdog (`control_watchdog_minutes`) | 15 | 0–1,440 (0: off) | how long work may wait for a live, idle control that does nothing before SpaceMan types a reminder into its terminal ([control watchdog](/guide/control#the-control-watchdog)) | control watchdog |
| Control watchdog escalation (`control_watchdog_nudges`) | 3 | 0–20 (0: never) | how many reminders in a row control may leave unanswered before the space's people get a human action | control watchdog |
| Control watchdog restart (`control_watchdog_restart`) | off (0) | 0 off, 1 on | when the watchdog escalates, also stop control and start it again, resuming its session, within the supervisor's restart budget | control watchdog |
| Notices while working (`notice_while_working`) | on (1) | 0 off, 1 on | also type message notices and the watchdog's reminders into a Claude Code run in the middle of a turn, which queues them; accepted risk: a permission prompt that opens just as a notice is typed is answered by it (ADR-0110) | message notifier, control watchdog, node safe input |
| Worker start watchdog (`worker_start_watchdog_minutes`) | 10 | 0–1,440 (0: off) | how long a running worker run's program may go without connecting to SpaceMan (loading its SpaceMan tools or calling one) after it started before control gets one notification to check its terminal ([control watchdog](/guide/control#the-control-watchdog)) | control watchdog |
| Worker hand-back watchdog (`worker_idle_watchdog_minutes`) | 10 | 0–1,440 (0: off) | how long a live worker may sit idle with its task still running, without handing it back (review or blocked) or messaging control, before SpaceMan types one reminder into its terminal; as long again unanswered and control gets one notification; control is also told once when a worker sits idle this long with its task done, failed or cancelled, only while the stop below is off (ADR-0119, ADR-0120); the same time also bounds how long a run may stay at a usage limit past its known reset (and the park grace), or idle with an account-level failure and no running task, before control gets one notification ([control watchdog](/guide/control#the-control-watchdog)) | control watchdog |
| Stop finished workers (`worker_stop_after_handback_minutes`) | 5 | 0–1,440 (0: never) | how long a live worker run may sit idle at its prompt after its task was handed back (review, blocked, done, failed or cancelled) or is gone or reassigned before SpaceMan stops it (interrupt: its worktree and session stay) and control gets one notification; never while the worker is mid-turn, at a dialog or usage limit, waiting for a person or taken over, or once its task runs again | control watchdog |
| Usage-limit failover (`usage_limit_failover`) | off (0) | 0 off, 1 on | when the account a launch would use is held at a usage limit, use another account bound to the space for the same harness that isn't held; a space routed through Harbor Pilot never falls back to a direct account | run launch |
| Usage-limit keep-alive (`usage_limit_keep_alive_max_minutes`) | 360 | 1–1,440 | how long a run at a usage limit waits for the reset with its process kept alive (after that, or at once when the reset is further away, SpaceMan stops it and parks it to resume at the reset); also the longest gap between re-checks of a hold whose reset time is unknown | usage-limit holds and parking |
| Usage-limit maximum wait (`usage_limit_max_wait_hours`) | 168 (7 days) | 1–720 | how long a worker or diagnostic run parked at a usage limit waits to be resumed before its task goes back to the queue, ready and unassigned; control is never given up on | usage-limit waits |
| Usage-limit people notice (`usage_limit_notify_after_hours`) | 12 | 0–720 (0: never) | how far away the reset of an account held at a usage limit must be for the space's people to get one human action about it, once per account and limit window (12 h: weekly limits, not 5-hour ones) | usage-limit holds |
| Usage-limit wait for a near reset (`usage_limit_wait_if_reset_within`) | 15 | 0–1,440 minutes | with failover on, a run at its usage limit moves to another account of its pool unless its account resets within this many minutes; then it waits (an unknown reset counts as further away) | run reports |
| Account switches per day (`usage_limit_switch_max_per_day`) | 6 | 0–50 (0: never move) | how many times one agent instance may move to another account in 24 hours; beyond it the run waits for the reset | run reports |
| Switch back after a reset (`usage_limit_switch_back`) | 1 (on) | 0–1 | with failover on, a run that a usage limit moved to another account goes back to its original account once that has reset, at its next idle point (at most one per instance in 6 hours; it counts toward the daily switch budget); the same for a run that failover started on another account, and SpaceMan's own restarts start on the original account when it can take them | idle points and the usage-limit job |
| Retry after an API error (`usage_limit_failure_retry_after_minutes`) | 5 | 0–240 (0: never) | a run whose turn stopped with a temporary API error (`overloaded`, `server_error`) and is still idle this many minutes later gets one prompt to continue; at most two per episode, then control is told | the failure-retry job |
| Longest event wait (`event_wait_max_minutes`) | 1,440 (24 h) | 1–10,080 | the longest timeout an agent may ask for when it waits for a CI result, pull request event or subscribed event; open waits keep their deadline when it is lowered | the event wait tools |
| Open event waits per agent (`event_waits_per_instance`) | 10 | 1–100 | open event waits one agent instance may have at once; a new wait beyond it is refused | the event wait tools |
| Open event waits per space (`event_waits_per_space`) | 100 | 1–1,000 | open event waits all agents of the space may have at once | the event wait tools |
| Event waits created per agent per hour | 60 | fixed | waits one agent instance may create in any sliding hour (at most 60 in the last 60 minutes); beyond it the call is refused until an earlier wait leaves that hour | the event wait tools |
| Launch headroom gate (`usage_limit_min_headroom_percent`) | 0 (off) | 0–100 | a new agent (a launch or a fresh resume) does not start on an account when a window with known usage has less than this percentage free; it uses the next eligible account of its pool, or the launch is refused until the earliest reset (an account with no known usage is not refused; running agents are never moved) | launches and resumes |

Some limits are set elsewhere and only shown here: the node's **capacity** (shared by every space on the node; see
[Node capacity](/operators/nodes#node-capacity)), each knowledge base's own session limit, human-action rate limits per type
([policies](/guide/human-actions)), the MCP gateway's limits per server, dream budgets and the installation-wide audit
retention (`retention.audit_days`).

Retention periods are the one kind of limit whose lowering removes something: the next daily pass deletes what is older
than the new period. Changing them needs `retention:write` (admins); see [Retention and export](/guide/retention). The worktree
retention period (`worktree_retention_days`) needs the same permission, because it lets SpaceMan remove worktrees.

A launch beyond a limit is refused with `rate_limited` and a message that names the limit; control gets the same answer
from its tools.

A run that SpaceMan is restarting, or moving to another account, keeps its place in the space's concurrent-runs limit
while it is between its end and its new start, for up to ten minutes, on a node with a known capacity. A launch can
then be refused although fewer runs are live than the limit allows. Once the run is live again it fills that same place,
so more runs can start only when one ends.

How the spaces of a full node share its slots is under [Sharing a full node](/operators/nodes#sharing-a-full-node).

## Separate pools: no starvation, no recursion

Workers and diagnostic runs share the space's concurrency limit and the node's capacity. Control (one per space), KB
support sessions and dreamer runs have their own pools and never count against them, so busy workers cannot keep a
knowledge base from answering, and many support sessions cannot keep workers from starting.

A worker or diagnostic run that is waiting for its Claude usage limit to reset (its process kept alive until the reset)
doesn't count against the space's concurrency limit, so another run can start meanwhile. It still counts against the
node's capacity, because its process is still running there.

A run that waits longer than the keep-alive is **parked** and resumed at the reset, and its account is held
meanwhile. [When an account runs out](./usage-limits) explains holds, parked runs, Harbor Pilot gateway estimates, who
is told and what you can do.

Support never starts more support without bound. At the default **support depth** of 1, a KB support session cannot ask
any knowledge base; raising the depth allows that many levels. KB sessions never launch workers.

## Lowering a limit never stops work

Lowering a limit only refuses new work beyond it. Runs keep running, open human actions stay open, stored files stay,
and a run over its tool-call limit keeps running without more tool calls.

The one exception is a choice you make per space: **When the concurrent-runs limit is lowered → Stop the newest runs** stops the newest worker and
diagnostic runs beyond the new limit (interrupt, then kill after the grace), so the oldest keep running. The default,
**drain**, lets them finish. A passed task deadline is reported to control and to the operators once; the task is never
stopped, failed or moved.

## Budgets are usage-based

::: warning Not a hard currency limit
Budgets use the usage the harnesses report. That usage arrives late, often only when a run ends, or not at all (Codex
reports none). SpaceMan therefore never claims a hard currency limit: a budget warns and stops **new** runs once the
reported usage passes it. Runs in progress are never stopped, and runs with unknown usage are shown as unknown, not
counted as zero. A run's final usage that does not reach central (a dropped connection) is sent again until it does,
so it arrives late rather than never.
:::

- The window is the last 24 hours, rolling, over runs started in it.
- At the warning share (80 % by default) the operators get one message per budget and window in the space's
  **Messages**; past the budget they get another, and new runs of every kind are refused until reported usage falls
  below it or you raise the budget.
- The cost budget adds up the harnesses' own estimates, with their assumptions (see
  [Usage and transcripts](/guide/usage)).

**Hard limits come from Harbor Pilot.** A space that routes runs through the [Harbor Pilot
gateway](/operators/harbor-pilot) also shows a **Harbor Pilot budgets** card on this page. Those budgets are enforced by
Harbor Pilot itself on every request, and a used-up one refuses new launches of the routed harnesses at once, naming
the budget, its spend and when it resets ([Budgets and usage](/operators/harbor-pilot#budgets-and-usage)). Usage that
Harbor Pilot reads back for a Codex run counts toward the budgets above like any reported usage.

## Configuration and API

Installation defaults are the `limits:` section of the configuration file (and `artifacts.space_quota_bytes` for
storage); values outside the bounds above are refused at start.

```yaml
limits:
  max_concurrent_runs: 8
  max_kb_sessions: 8
  support_depth: 1
  task_deadline_minutes: 0      # no deadline
  budget_tokens_24h: 0          # no budget
  budget_warn_percent: 80
  control_autostart: 1          # start control when work waits for it (0: off)
  control_idle_stop_minutes: 30 # stop control after 30 idle minutes (0: never)
  control_watchdog_minutes: 15  # remind a stalled control after 15 quiet minutes (0: off)
  control_watchdog_nudges: 3    # tell people after 3 unanswered reminders (0: never)
  control_watchdog_restart: 0   # also restart control when escalating (1: on)
  notice_while_working: 1       # also type notices into a Claude Code turn, which queues them (0: only at the prompt)
  worker_start_watchdog_minutes: 10  # tell control about a worker whose program never connected to SpaceMan (0: off)
  worker_idle_watchdog_minutes: 10   # remind an idle worker whose task is still running, then tell control (0: off)
  worker_stop_after_handback_minutes: 5  # stop a worker idle this long after handing its task back (0: never)
  worktree_retention_days: 0         # remove worktrees of finished work after this many days (0: never)
  worktree_cleanup_message_days: 0   # ask control to tidy its worktrees every this many days, e.g. 7 (0: never)
```

- `GET /api/v1/spaces/{space_id}/limits`: every limit with its value, default, override and source, the related limits
  and the budget state.
- `PUT /api/v1/spaces/{space_id}/limits` with `{"values": {...}, "on_lower": "drain"}` replaces the space's overrides
  (keys left out inherit). Send `If-Match` once the space has stored overrides. Changes are audited with the old and
  new value of each limit.
- `GET /api/v1/limits/definitions` lists every limit with its unit, bounds and enforcement point.

Viewers of a space can read its limits; changing them needs the space configuration permission (operators and admins).
