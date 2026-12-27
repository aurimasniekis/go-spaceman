# Publishing SpaceMan events

SpaceMan can publish its own lifecycle events to [Pulse](https://github.com/aurimasniekis/go-pulse): runs launching
and ending, tasks changing state, inbox items arriving and changing status, human actions and approvals being decided, memory and knowledge
bases changing. Other systems subscribe to them like any Pulse event. Publishing is separate from
[receiving events](/guide/events) and is **off by default**.

```mermaid
flowchart LR
  A["API request / node report"] --> T["write transaction: change + outbox row"]
  T -->|"commit, then kick"| R["relay"]
  R -->|"Publish(WithID(evt_…))"| P[("Pulse: JetStream EVENTS")]
  R -.->|"failure: back off, retry with the same ID"| R
```

## How it works

- Every event is written to an **outbox** table in the same database transaction as the change it describes. If the
  change rolls back, so does the event; nothing is sent while the transaction is open.
- After the commit, a **relay** publishes the event with the go-pulse SDK and marks it published only once JetStream has
  stored it. The relay waits for new commits and for the next retry; it does not poll.
- A failed publish is retried with exponential backoff (about 1 s doubling, capped at 5 minutes). After 50 attempts or
  24 hours the event is **dead-lettered**. Every attempt uses the same event ID, so Pulse drops duplicates within its
  2-minute window. Delivery is **at least once**: consumers deduplicate on `Nats-Msg-Id`.
- Published and dead-lettered events are deleted after the retention (7 days by default).
- While publishing is off, no events are recorded, and events of that period are never published later.

## Configuration

Ask the Pulse operator for a client `.creds` file with the grant `publish:evt.spaceman.>`, then add to the central
configuration:

```yaml
events:
  outbound:
    enabled: true
    url: tls://pulse.example.com:4222     # tls:// in production (nats:// only on loopback or in development)
    creds_file: /etc/spaceman/pulse.creds # read at connect time; keep it mode 0600
    ca_file: /etc/spaceman/pulse-ca.pem   # optional: an extra CA for the Pulse certificate
    source: spaceman                      # ce-source and spaceman-origin; unique per installation
    retention: 168h                       # how long published and dead-lettered events are kept
```

Every key also has an environment override, for example `SPACEMAN_EVENTS_OUTBOUND_ENABLED=true`.

## Headers

Each event is a Pulse event (`docs/contracts/pulse.md`): `Nats-Msg-Id` is the event ID (`evt_…`), `ce-type` its type,
`ce-source` the configured source and `ce-time` when the change committed. SpaceMan adds headers of its own; they are
a SpaceMan extension, not part of Pulse:

| Header | Meaning |
|---|---|
| `spaceman-correlation-id` | The work the event belongs to: the run, the task, the approval, the human action's correlation or task, the memory collection, the KB proposal, the inbox item's correlation or the first request of a cross-space chain. |
| `spaceman-causation-id` | What caused it, when SpaceMan knows: the Pulse event that created an inbox item, a task's origin, the human action that decided an approval, the run that used it, the node's sync or command, or the API request (`req_…`). |
| `spaceman-origin` | The publishing installation's `source`. |
| `spaceman-depth` | The automation depth: how many SpaceMan ingestions led to the change (a decimal number). Sent only when it is above 0: on events about an inbox item made from an event, and about tasks created from such an item. |

By default SpaceMan never turns its own events back into inbox items: an incoming event whose `spaceman-origin` equals
this installation's source is acknowledged and shown as **filtered** in the subscription's deliveries. The one
exception is opt-in: a subscription with `ingest_own` on exactly `evt.spaceman.fleet.run.dialog_detected`,
`evt.spaceman.fleet.run.dialog_cleared`, `evt.spaceman.fleet.node.disconnected` or `evt.spaceman.fleet.node.connected`
ingests this installation's own dialog and node events, at automation depth 0 only, for its own space (a node event when
the space is pinned to the node) or, in an operations space an administrator granted fleet scope, for every space and node
([Ingest own events](/guide/events#ingest-own-events)). Give every
installation its own `source` so they can still receive each other's events. Loops through other installations end at
the receiving space's `event_depth` limit: an event that deep is quarantined instead
([Event loops between installations](/guide/events#event-loops-between-installations)).

## Event catalog

Payloads are JSON with identifiers and states only. Titles, bodies, objectives, results, reasons, requests, responses,
comments, prompts, approval arguments, error messages and terminal output are never published. A payload that changes
in a way that is not purely additive gets a new type version (`.v2`).

| Subject | Type | Payload fields |
|---|---|---|
| `evt.spaceman.fleet.run.launched` | `spaceman.fleet.run_launched.v1` | `space_id`, `run_id`, `node_id`, `kind`, `role`, `harness`, `instance_id`, `lease_generation` |
| `evt.spaceman.fleet.run.started` | `spaceman.fleet.run_started.v1` | the run fields, `adopted` |
| `evt.spaceman.fleet.run.ended` | `spaceman.fleet.run_ended.v1` | the run fields, `state` (exited, failed, lost), `end_reason`, `node_reason` (the node's own reason when central recorded `usage_limit`), `exit_code` |
| `evt.spaceman.fleet.run.dialog_detected` | `spaceman.fleet.run_dialog_detected.v1` | the run fields, `dialog_id` (the occurrence, `dlg_…`), `dialog` (a known dialog's ID, or `unknown`), `signal` (`screen_prompt`, `never_list`, `answer_declined`, `answer_failed`, `answer_withheld`), `harness_version`, `detected_at`; a run waits at an interactive dialog on its terminal that SpaceMan does not answer, and shows as `blocked_on_dialog`. Once per occurrence. The screen excerpt is not in the event: it is in the in-app notice to the operators and control, found by `dialog_id` |
| `evt.spaceman.fleet.run.dialog_cleared` | `spaceman.fleet.run_dialog_cleared.v1` | the dialog fields, `cleared_at`; the dialog of a `dialog_detected` is gone (a person answered it, or the program moved on) |
| `evt.spaceman.fleet.node.disconnected` | `spaceman.fleet.node_disconnected.v1` | `node_id`, `name`, `labels`, `spaces` (the spaces pinned to the node, archived ones left out: `space_id` and `slug` each), `last_seen_at` (absent: never seen), `disconnected_at` (when the connection ended); a node's agent stayed disconnected for longer than [`nodes.offline_event_grace`](#node-connection-events). Once per outage |
| `evt.spaceman.fleet.node.connected` | `spaceman.fleet.node_connected.v1` | the node fields, `disconnected_at` (as in the outage's `disconnected`), `connected_at`; a node reported by `node.disconnected` connected again. Routine reconnects publish nothing |
| `evt.spaceman.fleet.usage_limit.reached` | `spaceman.fleet.usage_limit_reached.v1` | `space_id`, `limit_id`, `scope` (`account` or `gateway`), `account_id`, `gateway_ref`, `kind`, `resets_at` (absent: unknown), `run_id`; once per hold, not per report |
| `evt.spaceman.fleet.usage_limit.cleared` | `spaceman.fleet.usage_limit_cleared.v1` | the usage-limit fields, `cleared_by` |
| `evt.spaceman.fleet.account_switch.started` | `spaceman.fleet.account_switch_started.v1` | `space_id`, `switch_id`, `instance_id`, `from_run_id`, `from_account_id`, `to_account_id`, `limit_kind`, `state` (`pending`); a run at its usage limit moves to another account of its pool at its next idle point (ADR-0090) |
| `evt.spaceman.fleet.account_switch.completed` | `spaceman.fleet.account_switch_completed.v1` | the switch fields, `new_run_id`, `state` (`succeeded`, `failed`, `fell_back`, `cancelled`), `reason` (a fixed word) |
| `evt.spaceman.queue.task.created` | `spaceman.queue.task_created.v1` | `space_id`, `task_id`, `parent_id`, `kind`, `priority`, `assignee_role`, `origin_kind`, `origin_id`, `status` |
| `evt.spaceman.queue.task.status_changed` | `spaceman.queue.task_status_changed.v1` | the task fields, `from`, `to`, `preempted` |
| `evt.spaceman.inbox.item.created` | `spaceman.inbox.item_created.v1` | `space_id`, `item_id`, `source_kind`, `source_id`, `subscription_id`, `urgency` |
| `evt.spaceman.inbox.item.status_changed` | `spaceman.inbox.item_status_changed.v1` | `space_id`, `item_id`, `from`, `to` (`new`, `in_progress`, `deferred`, `rejected`, `done`), `linked_kind`, `linked_id` (the item's link after the change; both absent without one, or when either is not a plain identifier), `version` (the item's version after the change), `correlation_id` (the item's own; absent when it has none, or when it is not a plain identifier of at most 128 characters). Once per change of status, however it was made: by a person, a token, control, a task created from the item or a cross-space request. A change of only the reason, deferral time or link publishes nothing |
| `evt.spaceman.human.action.created` | `spaceman.human.action_created.v1` | `space_id`, `action_id`, `type`, `type_slug`, `type_version`, `status`, `priority`, `requester_kind`, `task_id`, `blocks_task`, `follow_up_of` |
| `evt.spaceman.human.action.resolved` | `spaceman.human.action_resolved.v1` | the action fields and `outcome` |
| `evt.spaceman.human.action.cancelled` | `spaceman.human.action_cancelled.v1` | the action fields |
| `evt.spaceman.human.action.expired` | `spaceman.human.action_expired.v1` | the action fields |
| `evt.spaceman.human.action.reminded` | `spaceman.human.action_reminded.v1` | the action fields and `reminder_count` |
| `evt.spaceman.human.action.escalated` | `spaceman.human.action_escalated.v1` | the action fields (`priority` is the new one), `from_priority`, `reassigned` |
| `evt.spaceman.human.action.rerouted` | `spaceman.human.action_rerouted.v1` | the action fields, `notification_id`, `to` (`run`, `instance`, `control`, `operators`), `route_reason` |
| `evt.spaceman.approvals.approval.decided` | `spaceman.approvals.approval_decided.v1` | `space_id`, `approval_id`, `human_action_id`, `operation`, `state` (approved, denied, expired, revoked), `requester_run`, `decider_type` |
| `evt.spaceman.approvals.approval.executed` | `spaceman.approvals.approval_executed.v1` | `space_id`, `approval_id`, `execution_id`, `operation`, `result` (succeeded, failed), `error_code` |
| `evt.spaceman.memory.collection.synced` | `spaceman.memory.collection_synced.v1` | `space_id`, `collection_id`, `role`, `node_id`, `from_commit`, `to_commit` |
| `evt.spaceman.kb.proposal.accepted` | `spaceman.kb.proposal_accepted.v1` | `space_id`, `kb_id`, `proposal_id`, `session_id`, `commit`, `merged_commit` |
| `evt.spaceman.xspace.request.created` | `spaceman.xspace.request_created.v1` | `space_id`, `side` (`source` or `destination`: one event for each of the two spaces), `request_id`, `source_space_id`, `dest_space_id`, `kind`, `state`, `depth`, `correlation_id` |
| `evt.spaceman.xspace.request.state_changed` | `spaceman.xspace.request_state_changed.v1` | the request fields (`state` is the new one) and `from` |

#### Following inbox items

`inbox.item.status_changed` lets an integration follow an item without polling. Match on `item_id`: it is always there,
while `correlation_id` is not. A plain identifier is up to 128 characters of ASCII letters, digits, `.`, `_`, `:`, `-`,
`/`, `#`, `@`, `+` and `=`, starting with a letter or digit. The `spaceman-correlation-id` header falls back to the `item_id`; the data does
not.

A retried publish can deliver an item's events out of order. `version` grows with every change of the item, so apply an
event only when its `version` is higher than the last one applied for that item. Not every change publishes an event, so
gaps between versions are normal.

Events can also be missing: one is dead-lettered after 24 hours of failed publishing, and changes made while publishing
is off are never recorded. After an outage, read the items again through the API. After central is restored from a backup,
an item's `version` can be lower than one already seen: drop the remembered versions and read the items again.

Every event but the node events belongs to one space (`space_id`). A node event is installation-wide: it is about
a node, which several spaces or none may be pinned to, so it has no `space_id` and lists the spaces in `spaces`.

For example, a resolved question:

```json
{"space_id":"spc_…","action_id":"hum_…","type":"question","status":"resolved","outcome":"answered",
 "priority":"normal","requester_kind":"agent","task_id":"tsk_…","blocks_task":false}
```

### Node connection events

A node going offline is reported once, after a grace period, so an agent upgrade or a network blip stays quiet:

- When a node's connection ends, central waits `nodes.offline_event_grace` (default 2 minutes, 1 s to 24 h). If the node
  has not connected again by then, `fleet.node.disconnected` is published. A reconnect within the grace publishes
  nothing.
- When a node that was reported connects again, `fleet.node.connected` is published. A reconnect that follows no
  report publishes nothing.
- Only the node's newest connection counts: when a new connection replaces an older one, the end of the older one
  starts no grace.
- Only enrolled, enabled nodes are reported. A pending node never connected, and a disabled or revoked one was taken out
  of service on purpose.
- After central restarts, each enrolled node that has not been reported gets the same grace, counted from the start. One
  that does not connect in time is reported once. A node reported before the restart is not reported again, and its
  next connection publishes `connected`. Whether a node was reported is stored, so a restart never reports an outage
  twice or loses its recovery.

#### Subscribe to node outages

A space pinned to the node can turn an outage into an inbox item. Create a subscription on the exact subject with
`ingest_own` (the same flag as for `run.dialog_detected`, [Ingest own events](/guide/events#ingest-own-events)):

```sh
spaceman event subscription create --space alpha --name node-offline --connection <connection> \
  --custom-file node-offline.yaml --ingest-own
```

with `node-offline.yaml`:

```yaml
subject: evt.spaceman.fleet.node.disconnected
title: "Node {{data.name}} is offline"
body: "{{data | json}}"
```

A subscription in the node's own space sees only that space in `spaces`. An operations space with a fleet-scope grant and
`--ingest-own-scope fleet` sees every node's events with every pinned space listed.

An example `node.disconnected` payload as a fleet-scoped subscription receives it (a space-scoped one has only its own
entry in `spaces`):

```json
{"node_id":"nod_…","name":"build-1","labels":{"site":"lab"},"spaces":[{"space_id":"spc_…","slug":"alpha"}],
 "last_seen_at":"2026-11-28T08:00:00Z","disconnected_at":"2026-11-28T08:00:30Z"}
```

`node.connected` adds `connected_at`.

The same state is on the metrics endpoint as `spaceman_node_connected{node="<node id>"}` (1 connected, 0 not;
[Observability](/operators/observability)), which changes the moment the agent connects or disconnects, without the grace.

`nodes.disconnect_grace` is a different setting: it is how long a node keeps its runs going without central.

## Watching publication

Global administrators see the publication state under **Events → Publishing**: whether the relay is connected, how
many events are pending, retrying and dead-lettered, the **lag** (age of the oldest pending event), attempts since
start, the last error and recent failures. The same data is at `GET /api/v1/system/outbound-events`.

<Shot name="events-publishing" alt="Publishing tab with the relay connected, no pending events and the counts of published events" caption="Outbound publication status" />

The management listener's `/metrics` exports `spaceman_events_publish_total{outcome="published|retry|dead"}`,
`spaceman_events_pending`, `spaceman_events_dead` and `spaceman_events_lag_seconds`. Alert on a growing lag or any
dead-lettered events.

See [known limitations](/reference/limitations) for what is not covered yet.
