# Observability

SpaceMan writes structured JSON logs and serves health checks and Prometheus metrics on a **separate management
listener** (`http.management_listen`, for example `127.0.0.1:9090`). The management listener is unauthenticated:
bind it to a private address and let only your monitoring reach it.

| Path | What it answers |
|---|---|
| `/healthz` | The process is alive. |
| `/readyz` | 200 while the database is healthy and writable, also when only degraded (database busy, or the data disk below its 256 MiB / 2 % reserve); 503 otherwise. It is served once central has started, which needs the KEK. |
| `/metrics` | Prometheus metrics in the text exposition format. Scrapes are limited in concurrency and time. |

## Overview page

**Overview** is the first page in the web UI. It shows the top items from **Attention**, the tokens of the last seven days with
their change against the seven days before, a 14-day sparkline, the top five spaces and models by tokens, and a strip of
the accounts with their usage windows. The change is left out when the earlier week had no usage. The [Overview guide](/guide/overview) describes each part.

<Shot name="overview" alt="The Overview page: the top attention items, the last seven days' tokens with their change, a 14-day sparkline, the top spaces and models, and the accounts strip with their windows" caption="The reworked Overview" />

## Attention page

For people, **Attention** in the web UI (and `GET /api/v1/attention`, `spaceman system attention`) gathers what needs
a person in one view: pending, overdue and escalated human actions, blocked and failed tasks, quarantined events, runs
whose state is unknown and runs that failed or were lost in the last 24 hours, budget warnings of the last 24 hours,
attachment storage at 90 % or more of a space's quota, and spaces whose node is not connected, each linked to the page
that handles it. With `system:read` it also shows enrolled nodes that are not connected, outbound dead letters,
failing backups or verifications (installation administrators also see [webhook sources](/operators/gitlab#monitor) that
fail, are silent or lose events), and central's storage: readiness and its checks, the database's health and the data
directory's free space against its reserve. Every section appears only where you may read it. Each space's overview
shows the same counters for that space. The [Attention guide](/guide/attention) describes the list and its filters.

It is computed on request, one grouped query per category, and refreshes when the change feed reports a change to a
space, run, node, task, human action, subscription, limit or backup. Storage health has no change event: use
**Refresh**, or the metrics and `/readyz` for alerting. Node disks are not reported; a recording cut short by a full
node disk shows on its run.

<Shot name="attention" alt="The Attention page: two spaces with pending human actions and quarantined events, outbound events, backups and central's storage with the data disk's free space" caption="Everything that needs a person" />

## System page

**System** (under Access, for global administrators) is this instance's own status, like Hallpass's System page. It is
also `GET /api/v1/system` (`system:read`) and `spaceman system status`:

- **Status:** readiness, whether the database accepts writes (the `store.writable` check), the database's health, the
  version, commit and build date, the **boot ID** (new at every start of central, so a restart is easy to spot and to
  match with the logs), the start time and uptime, the database schema version (the last applied migration; a warning
  shows when the binary has a newer one), and the node protocol range central accepts.
- **Activity:** spaces that are not archived, connected nodes of the active ones, runs starting, running or stopping,
  open human actions, and connected live-event streams (browser change feeds, terminal and recording streams).
- **This instance:** the public URL, the data directory, the database and WAL sizes, the data disk's free space, and
  the Go version and platform.

It names no key material, key path or token. When the counts or the node state can't be read, those fields show
**unavailable** and the rest of the page still loads. Central logs the boot ID in its `spaceman serving` line. The page refreshes every 15 seconds. The version alone is public: the
account menu shows it to everyone, and `spaceman system info` (`GET /api/v1/system/info`) reads it without a token.

<Shot name="ops-system" alt="The System page: readiness, accepting writes, version, commit, boot ID, start time, schema version and node protocol range; counts of spaces, nodes, runs, human actions and live streams; the public URL, data directory, database size and data disk" caption="This instance's status" />

## Labels are bounded

Every label value comes from a fixed list or a capped set of code-defined names (transaction names, job names, OIDC
provider slugs, HTTP route templates). Anything else is reported as `other`. Space, node, run, task, subscription and
event identifiers, subjects, client addresses, prompts, payloads and credentials are never labels.

## Metric catalog

All SpaceMan metrics use the `spaceman_` prefix. The Go runtime (`go_*`) and process (`process_*`) collectors are
included as well.

### Storage

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spaceman_store_tx_duration_seconds` | histogram | `name` | Write transaction duration including retries. |
| `spaceman_store_tx_total` | counter | `name`, `result` | Write transactions by final result (`ok`, `busy`, `full`, `io`, `corrupt`, `constraint`, `conflict`, `not_found`, `canceled`, `error`). |
| `spaceman_store_tx_busy_retries_total` | counter | | Attempts retried after `SQLITE_BUSY`. |
| `spaceman_store_writer_wait_seconds` | histogram | | Time spent waiting for the single writer connection. |
| `spaceman_store_writer_queue_depth` | gauge | | Write transactions waiting for the writer. |
| `spaceman_store_db_bytes`, `spaceman_store_wal_bytes` | gauge | | Database and WAL file sizes. |
| `spaceman_storage_filesystem_size_bytes`, `spaceman_storage_filesystem_avail_bytes` | gauge | `volume` (`data`, `artifacts`, `backups`) | Size and free space of the filesystem holding a volume. |

### Inbound events (ingestion)

These cover [event subscriptions](/guide/events): durable JetStream consumers and core NATS subscriptions. The
`delivery` label is `durable` or `core`.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spaceman_ingest_deliveries_total` | counter | `delivery`, `origin`, `result` | Events handled. `origin` is `live`, `redelivery` (the stream delivering again: a retry), `replay` (an operator's replay) or `reprocess` (a reprocessed quarantine entry). `result` is `created` (an inbox item), `duplicate`, `filtered` (a filter did not match, or SpaceMan's own event), `quarantined`, `error` (storage or other transient failure) or `rate_limited`. |
| `spaceman_ingest_processing_duration_seconds` | histogram | `delivery` | Time to handle one event: validate, render and store. Rate-limited events are not timed. |
| `spaceman_ingest_consumer_pending` | gauge | `delivery` | Events waiting for SpaceMan, summed over subscriptions. Durable: messages the JetStream consumers have not delivered yet (consumer lag, `num_pending`). Core: messages buffered in the client. |
| `spaceman_ingest_consumer_ack_pending` | gauge | | Events the durable consumers delivered and SpaceMan has not acknowledged yet (`num_ack_pending`). |
| `spaceman_ingest_core_dropped_total` | counter | | Core NATS messages the client dropped because a subscription fell behind (slow consumer). They are lost. |
| `spaceman_ingest_subscriptions` | gauge | `delivery`, `state` (`running`, `stopped`, `error`, `disabled`, `paused`) | Subscriptions by runtime state. |
| `spaceman_ingest_connections` | gauge | `connection_kind` (`pulse`), `state` (`connected`, `reconnecting`, `error`, `disabled`) | Event connections by state. |
| `spaceman_ingest_quarantine_open` | gauge | | Open quarantine entries over every subscription. |
| `spaceman_ingest_replays_total` | counter | | Explicit replays recorded: replay operations and cursor changes that deliver history again. |
| `spaceman_event_wait_observe_failures_total` | counter | | Events whose event-wait observation (the facts agents' event waits are matched against) failed and was given up on after the retry bound, or on a core subscription; the event was acknowledged. |

The gauges are refreshed after every round of the ingestion manager: on any connection or subscription change, and
every 30 seconds. Durable pending counts take one consumer-info request per subscription and round; a consumer that
cannot be reached is left out of the sum. Rate-limited events are counted with origin `live`, because they are
refused before the delivery history is read.

### Worker slots

These cover the sharing of a full node's worker slots between spaces (see [Nodes](nodes.md#sharing-a-full-node)). No label names a node or a space.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spaceman_node_slot_requests` | gauge | | Spaces that wait for a worker slot. A value that stays above zero means a node is too small for its work. |
| `spaceman_node_slot_wait_seconds` | histogram | | Time from a space's request to the launch that took a slot. |
| `spaceman_node_slot_requests_ended_total` | counter | `outcome` | How requests ended: `used`, `missed` (the hold ran out), `expired` (no slot in 24 hours) or `removed` (nobody of the space waited any more). A launch that leaves somebody of the space waiting counts no end. |
| `spaceman_node_slot_unused_hold_seconds_total` | counter | | Time slots were held for a space that did not use them. A hold lasts five minutes. A high rate means spaces don't react to the message: a control that is stopped or never started, or a launch that is refused after the slot was granted, such as for a held account. |

### Webhook sources

These cover the endpoint for GitLab webhooks, `POST /webhooks/gitlab/<hook id>` (ADR-0129). Sources are made with `spaceman event webhook create`. No label names a source, a space, a project or an address.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spaceman_webhook_requests_total` | counter | `result` | Requests by result. Answered 200: `stored`, `repeat` (a message stored before), `unsupported` (an event type SpaceMan does not handle), `no_project`. Refused before the request was verified: `unknown` (no such hook id), `inactive` (the source is disabled or its space archived), `bad_method`, `bad_type` (not JSON), `bad_address` (outside the allowed addresses), `bad_headers`, `bad_message_id`, `bad_timestamp` (more than 5 minutes off), `bad_credentials` (a wrong signature or token), `too_large` (over 4 MiB), `bad_read` (the body did not arrive in time). Refused although verified: `bad_body` (not a GitLab event), `rate_limited` (over 3,000 a minute for one source), `busy` (no place to read or process the body in time), `store_full` (the waiting events of all sources reached 1 GiB) and `error` (a storage or other internal failure). |
| `spaceman_webhook_deliveries_total` | counter | `outcome` | Stored events handled for a subscription: `delivered` (an item, a duplicate or filtered out), `quarantined`, `dropped` (the space may not see it any more) or `retried` (failed, tried again later). |
| `spaceman_webhook_events_expired_total` | counter | `reason` | **Events lost before delivery**: `waited_too_long` (7 days), `subscription_budget`, `space_budget`, `source_budget` or `quarantine_limit` (an open quarantine entry dropped over a limit). Alert on any increase. |
| `spaceman_webhook_events_waiting` | gauge | | Events waiting to be delivered, counted once per subscription. |
| `spaceman_webhook_oldest_waiting_seconds` | gauge | | Age of the oldest waiting event (0: none). |
| `spaceman_webhook_stored_bytes` | gauge | | Stored event bodies; at 1 GiB the endpoint answers 503. |
| `spaceman_webhook_silent_sources` | gauge | | Enabled sources that had an event once but none for 7 days. |
| `spaceman_webhook_cleanup_total` | counter | `kind` | What housekeeping deleted: `bodies`, `rows` (older than 30 days), `rows_over_limit` (over 100,000 per source), `quarantine` or `secrets` (whose rotation overlap ended). |
| `spaceman_webhook_total_repairs_total` | counter | `total` | Running totals of the intake found wrong and repaired: `backlog` or `stored_bytes`. It should stay 0; report it otherwise. |

The gauges are refreshed after every round of the ingestion manager. To notice a source that fails, watch
`spaceman_webhook_requests_total` for refusals such as `bad_credentials` without any `stored`.

### Telegram updates

These cover the Telegram bot's inbound side (ADR-0083): the webhook route `POST /telegram/webhook/<hook id>` and the
long-polling mode, which share one bounded queue and dispatcher. No label carries a chat, user or update identifier.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spaceman_telegram_webhook_requests_total` | counter | `result` | Webhook requests. `result` is `accepted` (queued), `duplicate` (an `update_id` already seen), `queue_full` (503, Telegram retries later), `unauthorized` (401, wrong or missing secret token), `not_found` (no webhook configured or a wrong hook id), `bad_method`, `bad_type` (not JSON), `forbidden_ip` (outside the source-IP allowlist), `too_large` (413, over 256 KiB), `bad_request` or `unavailable` (the dispatcher isn't running). A rising `unauthorized` count means someone is probing the route. |
| `spaceman_telegram_updates_total` | counter | `outcome` | Updates the dispatcher handled: `linked` (handed on for a linked user), `unlinked_replied` (the linking instructions, at most once an hour per user and once a second overall), `unlinked_dropped`, `left_chat` (the bot left a group it was added to), `ignored`, `failed`, `throttled` (a linked user over the inbound action limit, who gets one "slow down" answer) or `link` (a linking step: `/start <code>` or a tap on a link confirmation button). |
| `spaceman_telegram_updates_queued` | gauge | | Accepted updates waiting for a dispatcher worker (at most 1024). |
| `spaceman_telegram_poll_errors_total` | counter | | Failed `getUpdates` calls in polling mode. |

### Outbound events and outbox

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spaceman_events_publish_total` | counter | `outcome` (`published`, `retry`, `dead`) | Publish attempts of SpaceMan's own events ([publishing](/guide/publishing-events)). |
| `spaceman_events_pending`, `spaceman_events_dead` | gauge | | Events waiting to be published, and dead-lettered ones. |
| `spaceman_events_lag_seconds` | gauge | | Age of the oldest event waiting to be published. |
| `spaceman_outbox_pending`, `spaceman_outbox_dead` | gauge | | Outbox messages queued or awaiting retry, and dead-lettered ones. |

### Telegram sender

These cover the outbound queue of the planned Telegram bot (ADR-0083, Proposed). Nothing sends through it yet, so the
counters stay at 0. `class` is the priority class: `interactive`, `needs_you`, `notification` (overflow notices
too), `edit` or `digest`. Chat, link and user identifiers are never labels.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spaceman_telegram_sends_total` | counter | `class`, `result` (`sent`, `failed`, `blocked`) | Messages the sender finished. `failed`: an error retrying won't fix, or the 3 retries ran out. `blocked`: 403, the user blocked the bot or it can't write to the chat. |
| `spaceman_telegram_dropped_total` | counter | `class`, `reason` (`queue_full`, `coalesced`, `blocked`, `shutdown`) | Messages dropped without sending: a queue bound was reached and this was the lowest class, a newer message with the same key replaced it, its chat blocked the bot, or central stopped. |
| `spaceman_telegram_rate_limited_total` | counter | `scope` (`chat`, `global`) | 429 answers, by what the sender paused: the chat, or every chat when the answer looked global. |
| `spaceman_telegram_overflow_notices_total` | counter | | Overflow notices queued: a chat's dropped messages collapsed into one "N updates — open the app" message. |
| `spaceman_telegram_queue_depth` | gauge | `class` | Messages waiting in the queue, overflow notices included. |
| `spaceman_telegram_queue_wait_seconds` | histogram | `class` | Time from enqueue to the first send attempt. |

### Jobs, backups, HTTP and sign-in

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spaceman_job_runs_total` | counter | `job`, `result` (`ok`, `error`) | Background job runs. |
| `spaceman_backup_runs_total` | counter | `result` (`succeeded`, `failed`) | Backup runs made by central (schedule, Backups page, API); offline `spaceman backup` commands are not counted. |
| `spaceman_backup_duration_seconds` | histogram | | Backup run duration. |
| `spaceman_backup_last_success_timestamp_seconds` | gauge | | Start of the last successful backup (Unix seconds; 0 if none). |
| `spaceman_http_requests_total` | counter | `route`, `method`, `code` | Requests by route template, method and status class. |
| `spaceman_http_request_duration_seconds` | histogram | `route`, `method` | Request duration. |
| `spaceman_http_requests_in_flight` | gauge | | Requests being served. |
| `spaceman_sse_clients` | gauge | | Connected live-event streams. |
| `spaceman_oidc_logins_total` | counter | `provider`, `outcome` | OIDC login completions. |
| `spaceman_user_logins_total` | counter | `method`, `outcome` | Login attempts. |

### Nodes and runs

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spaceman_nodes_connected` | gauge | | Connected node agents. |
| `spaceman_node_connected` | gauge | `node` | 1 while an enrolled node's agent is connected, 0 after it disconnected, by node ID. The series appears at a node's first connection since central started (a node that has not connected has none) and is removed when the node is revoked. The label is the node ID, bounded by the number of enrolled nodes. |
| `spaceman_node_connects_total` | counter | `result` | Node connection attempts. |
| `spaceman_node_commands_total` | counter | `type`, `result` | Commands sent to nodes by acknowledgement. |
| `spaceman_execution_lease_fenced_total` | counter | | Reports or commands rejected for a stale lease generation. |
| `spaceman_runs_active` | gauge | `harness` | Live runs. |
| `spaceman_runs_started_total` | counter | `harness`, `result` | Launch outcomes. |
| `spaceman_runs_ended_total` | counter | `harness`, `reason` | Run ends. |
| `spaceman_runs_reconciled_stale_total` | counter | `reason` (`stale_not_on_node`, `stale_lease_lost`) | Runs the stale-run sweeper moved to `lost` (ADR-0074). |
| `spaceman_account_switches_total` | counter | `result` (`started`, `succeeded`, `failed`, `fell_back`, `cancelled`) | Runs moved to another account of their pool at a usage limit: armed, and how each switch ended (ADR-0090). |
| `spaceman_gateway_revocations_failed` | gauge | | Harbor Pilot run or validation tokens whose revocation failed; each stays valid until it expires unless a person revokes it, or its parent, in Harbor Pilot. |
| `spaceman_build_info` | gauge | `version`, `revision`, `goversion` | Always 1. |

## Suggested alerts

| Condition | Expression |
|---|---|
| Ingestion failing | `sum(rate(spaceman_ingest_deliveries_total{result="error"}[10m])) > 0` |
| Events piling up | `sum(spaceman_ingest_consumer_pending) > 1000` for 15 minutes |
| Core NATS losing messages | `increase(spaceman_ingest_core_dropped_total[15m]) > 0` |
| Quarantine growing | `spaceman_ingest_quarantine_open > 0` |
| Subscription or connection down | `spaceman_ingest_subscriptions{state="error"} > 0` or `spaceman_ingest_connections{state=~"error|reconnecting"} > 0` for 5 minutes |
| Retries hot | `sum(rate(spaceman_ingest_deliveries_total{origin="redelivery"}[10m])) > 1` |
| Publication stuck | `spaceman_events_lag_seconds > 300` or `spaceman_events_dead > 0` |
| Telegram rate-limited | `increase(spaceman_telegram_rate_limited_total[15m]) > 0` (the sender's buckets should prevent every 429) |
| Telegram dropping | `increase(spaceman_telegram_dropped_total{reason="queue_full"}[15m]) > 0` |
| Backups stale | `time() - spaceman_backup_last_success_timestamp_seconds > 2 * 86400` |

## Logs

Logs go to standard error as JSON (`slog`, one object per line; `log.format: text` for a terminal). They never contain
credentials, request bodies, prompt text, terminal output or event payloads. An event that core NATS ingestion lost is
logged as `core NATS message lost` with the subscription and event IDs only.
