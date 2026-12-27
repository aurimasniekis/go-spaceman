-- Webhook sources (ADR-0129): the sources, their secrets and the grants of spaces. A source is a row in event_connections
-- (kind gitlab_webhook) and one in webhook_sources with the same ID; its version is the connection's.
--
-- Never write REPLACE (INSERT OR REPLACE, UPDATE OR REPLACE) on webhook_sources, webhook_deliveries or
-- webhook_delivery_targets: the row it removes skips the delete triggers (recursive_triggers is off), so the running totals
-- in webhook_backlogs and stored_bytes go wrong for good. Use ON CONFLICT ... DO UPDATE or DO NOTHING.

-- name: InsertWebhookConnection :exec
INSERT INTO event_connections (id, name, kind, url, creds_enc, client_id, stream, enabled, space_id, created_at, created_by, updated_at)
VALUES (sqlc.arg(id), sqlc.arg(name), 'gitlab_webhook', sqlc.arg(url), x'', '', '', sqlc.arg(enabled), sqlc.narg(space_id), sqlc.arg(now),
  sqlc.arg(created_by), sqlc.arg(now));

-- name: InsertWebhookSource :exec
INSERT INTO webhook_sources (connection_id, hook_id, source_key, auth_mode, secret_enc, secret_set_at, allowed_projects_json, allowed_addresses_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- The reads of a source leave its sealed secrets out; only GetWebhookSourceSecrets returns them.
-- name: GetWebhookSource :one
SELECT c.id, c.name, c.kind, c.url, c.enabled, c.space_id, c.version, c.created_at, c.created_by, c.updated_at, w.hook_id, w.source_key, w.auth_mode,
  w.secret_set_at, w.previous_secret_until, w.allowed_projects_json, w.allowed_addresses_json, w.last_event_at, w.disabled_reason
FROM event_connections c JOIN webhook_sources w ON w.connection_id = c.id WHERE c.id = ?;

-- name: ListWebhookSources :many
SELECT c.id, c.name, c.kind, c.url, c.enabled, c.space_id, c.version, c.created_at, c.created_by, c.updated_at, w.hook_id, w.source_key, w.auth_mode,
  w.secret_set_at, w.previous_secret_until, w.allowed_projects_json, w.allowed_addresses_json, w.last_event_at, w.disabled_reason
FROM event_connections c JOIN webhook_sources w ON w.connection_id = c.id ORDER BY c.name;

-- The sources a space owns, not the installation's that it has a grant for.
-- name: ListWebhookSourcesOfSpace :many
SELECT c.id, c.name, c.kind, c.url, c.enabled, c.space_id, c.version, c.created_at, c.created_by, c.updated_at, w.hook_id, w.source_key, w.auth_mode,
  w.secret_set_at, w.previous_secret_until, w.allowed_projects_json, w.allowed_addresses_json, w.last_event_at, w.disabled_reason
FROM event_connections c JOIN webhook_sources w ON w.connection_id = c.id WHERE c.space_id = ? ORDER BY c.name;

-- name: GetWebhookSourceSecrets :one
SELECT auth_mode, secret_enc, previous_secret_enc, previous_secret_until FROM webhook_sources WHERE connection_id = ?;

-- Every change of a source goes through this version check first, in the same transaction as the change of its details.
-- name: UpdateWebhookConnection :execrows
UPDATE event_connections SET name = sqlc.arg(name), url = sqlc.arg(url), enabled = sqlc.arg(enabled),
  version = version + 1, updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version) AND kind = 'gitlab_webhook';

-- name: UpdateWebhookSourceLists :execrows
UPDATE webhook_sources SET allowed_projects_json = sqlc.arg(allowed_projects_json), allowed_addresses_json = sqlc.arg(allowed_addresses_json),
  disabled_reason = sqlc.arg(disabled_reason)
WHERE connection_id = sqlc.arg(connection_id);

-- Within a mode the current secret moves to the previous slot, whose own content ends at once.
-- name: RotateWebhookSecret :execrows
UPDATE webhook_sources SET previous_secret_enc = secret_enc, previous_secret_until = CAST(sqlc.arg(previous_until) AS INTEGER),
  secret_enc = sqlc.arg(secret_enc), secret_set_at = sqlc.arg(now)
WHERE connection_id = sqlc.arg(connection_id);

-- No overlap: a leaked secret, and every change of mode. Both old slots end at once.
-- name: ReplaceWebhookSecret :execrows
UPDATE webhook_sources SET auth_mode = sqlc.arg(auth_mode), secret_enc = sqlc.arg(secret_enc), secret_set_at = sqlc.arg(now),
  previous_secret_enc = NULL, previous_secret_until = NULL
WHERE connection_id = sqlc.arg(connection_id);

-- name: DropPreviousWebhookSecret :execrows
UPDATE webhook_sources SET previous_secret_enc = NULL, previous_secret_until = NULL
WHERE connection_id = ? AND previous_secret_enc IS NOT NULL;

-- name: DropExpiredWebhookSecrets :execrows
UPDATE webhook_sources SET previous_secret_enc = NULL, previous_secret_until = NULL
WHERE previous_secret_until <= CAST(sqlc.arg(now) AS INTEGER);

-- The details, grants and deliveries go with it.
-- name: DeleteWebhookConnection :execrows
DELETE FROM event_connections WHERE event_connections.id = sqlc.arg(id) AND event_connections.version = sqlc.arg(version)
  AND event_connections.kind = 'gitlab_webhook'
  AND NOT EXISTS (SELECT 1 FROM event_subscriptions s WHERE s.connection_id = event_connections.id);

-- Only an installation source has grants: for a space's own source this inserts nothing.
-- name: InsertWebhookGrant :execrows
INSERT INTO webhook_grants (id, connection_id, space_id, path, project_id, created_at, created_by)
SELECT sqlc.arg(id), c.id, sqlc.arg(space_id), sqlc.arg(path), sqlc.narg(project_id), sqlc.arg(now), sqlc.arg(created_by)
FROM event_connections c WHERE c.id = sqlc.arg(connection_id) AND c.kind = 'gitlab_webhook' AND c.space_id IS NULL;

-- name: ListWebhookGrants :many
SELECT * FROM webhook_grants WHERE connection_id = ? ORDER BY space_id, path;

-- name: ListWebhookGrantsOfSpace :many
SELECT * FROM webhook_grants WHERE connection_id = ? AND space_id = ? ORDER BY path;

-- name: DeleteWebhookGrant :execrows
DELETE FROM webhook_grants WHERE id = ? AND connection_id = ?;

-- The budgets (decision 6). Triggers keep webhook_backlogs and stored_bytes, so nothing else writes them.
-- name: GetWebhookBacklog :one
SELECT CAST(coalesce(sum(events), 0) AS INTEGER) AS events, CAST(coalesce(sum(body_bytes), 0) AS INTEGER) AS body_bytes
FROM webhook_backlogs WHERE subscription_id = ?;

-- name: GetWebhookBacklogOfSpace :one
SELECT CAST(coalesce(sum(events), 0) AS INTEGER) AS events, CAST(coalesce(sum(body_bytes), 0) AS INTEGER) AS body_bytes
FROM webhook_backlogs WHERE space_id = ?;

-- name: GetWebhookBacklogOfSource :one
SELECT CAST(coalesce(sum(events), 0) AS INTEGER) AS events, CAST(coalesce(sum(body_bytes), 0) AS INTEGER) AS body_bytes
FROM webhook_backlogs WHERE connection_id = ?;

-- Whose oldest targets expire when a source is over its budget: the space holding the most of the source, then the
-- subscription holding the most of the source in that space.
-- name: GetLargestWebhookBacklogOfSource :one
SELECT b.subscription_id, b.space_id, b.events, b.body_bytes FROM webhook_backlogs b
WHERE b.connection_id = sqlc.arg(connection_id) AND b.events > 0 AND b.space_id = (
  SELECT m.space_id FROM webhook_backlogs m WHERE m.connection_id = sqlc.arg(connection_id) AND m.events > 0
  GROUP BY m.space_id ORDER BY sum(m.body_bytes) DESC, m.space_id LIMIT 1)
ORDER BY b.body_bytes DESC, b.subscription_id LIMIT 1;

-- The bodies stored for all sources; above the limit the endpoint answers 503.
-- name: GetWebhookStoredBytes :one
SELECT CAST(coalesce(sum(stored_bytes), 0) AS INTEGER) FROM webhook_sources;

-- name: CountWebhookSourceKey :one
SELECT count(*) FROM webhook_sources WHERE source_key = ?;

-- name: CountSubscriptionsOfConnection :one
SELECT count(*) FROM event_subscriptions WHERE connection_id = ?;

-- Deleting a source or a space with many deliveries in one statement holds the only writer for seconds, so their rows go
-- first, in batches of their own transactions.
-- A body can be 1 MiB, so a batch is bounded by their sizes too: the sizes are read first. Both statements read the same
-- rows in the same order (received_at, over ix_webhook_deliveries_source), and neither reads a body.
-- name: ListWebhookDeliverySizes :many
SELECT d.body_bytes FROM webhook_deliveries d WHERE d.connection_id = sqlc.arg(connection_id)
ORDER BY d.received_at DESC, d.rowid LIMIT sqlc.arg(batch);

-- name: DeleteWebhookDeliveriesBatch :execrows
DELETE FROM webhook_deliveries WHERE id IN (
  SELECT d.id FROM webhook_deliveries d WHERE d.connection_id = sqlc.arg(connection_id)
  ORDER BY d.received_at DESC, d.rowid LIMIT sqlc.arg(batch));

-- name: DeleteWebhookTargetsBatch :execrows
DELETE FROM webhook_delivery_targets WHERE webhook_delivery_targets.subscription_id = sqlc.arg(subscription_id) AND delivery_id IN (
  SELECT t.delivery_id FROM webhook_delivery_targets t WHERE t.subscription_id = sqlc.arg(subscription_id) LIMIT sqlc.arg(batch));

-- The subscriptions that keep their space from being deleted in batches: all of the space's.
-- name: ListSubscriptionIDsOfSpace :many
SELECT id FROM event_subscriptions WHERE space_id = ? ORDER BY id;

-- name: DisableWebhookSourcesOfSpace :execrows
UPDATE event_connections SET enabled = 0, version = version + 1, updated_at = sqlc.arg(now)
WHERE space_id = sqlc.arg(space_id) AND kind = 'gitlab_webhook' AND enabled = 1;

-- The running totals that differ from what targets and deliveries add up to. Each is one statement, so it compares one
-- state of the database. Empty unless a trigger was lost or skipped.
-- name: ListWebhookBacklogDifferences :many
WITH actual AS (
  SELECT t.subscription_id, t.connection_id, t.space_id, count(*) AS events, sum(t.body_bytes) AS body_bytes
  FROM webhook_delivery_targets t WHERE t.state = 'waiting' GROUP BY t.subscription_id, t.connection_id, t.space_id
), differences AS (
  SELECT b.subscription_id, b.events AS stored_events, b.body_bytes AS stored_bytes,
    coalesce(a.events, 0) AS actual_events, coalesce(a.body_bytes, 0) AS actual_bytes
  FROM webhook_backlogs b LEFT JOIN actual a
    ON a.subscription_id = b.subscription_id AND a.connection_id = b.connection_id AND a.space_id = b.space_id
  WHERE b.events <> coalesce(a.events, 0) OR b.body_bytes <> coalesce(a.body_bytes, 0)
  UNION ALL
  SELECT a.subscription_id, 0, 0, a.events, a.body_bytes FROM actual a
  WHERE NOT EXISTS (SELECT 1 FROM webhook_backlogs b
    WHERE b.subscription_id = a.subscription_id AND b.connection_id = a.connection_id AND b.space_id = a.space_id)
)
SELECT CAST(subscription_id AS TEXT) AS subscription_id, CAST(stored_events AS INTEGER) AS stored_events,
  CAST(stored_bytes AS INTEGER) AS stored_bytes, CAST(actual_events AS INTEGER) AS actual_events,
  CAST(actual_bytes AS INTEGER) AS actual_bytes
FROM differences ORDER BY subscription_id;

-- name: ListWebhookStoredBytesDifferences :many
WITH actual AS (
  SELECT d.connection_id, sum(d.body_bytes) AS body_bytes FROM webhook_deliveries d GROUP BY d.connection_id
)
SELECT w.connection_id, w.stored_bytes, CAST(coalesce(a.body_bytes, 0) AS INTEGER) AS actual_bytes
FROM webhook_sources w LEFT JOIN actual a ON a.connection_id = w.connection_id
WHERE w.stored_bytes <> coalesce(a.body_bytes, 0) ORDER BY w.connection_id;

-- The intake of the public endpoint (decisions 4 and 6). What a request's path names; no secret, and no body is read.
-- name: GetWebhookEndpoint :one
SELECT c.id, c.url, c.enabled, w.source_key, w.auth_mode, w.allowed_addresses_json, w.last_event_at,
  CAST(coalesce(s.state = 'archived', 0) AS INTEGER) AS archived
FROM webhook_sources w JOIN event_connections c ON c.id = w.connection_id LEFT JOIN spaces s ON s.id = c.space_id
WHERE w.hook_id = ?;

-- name: TouchWebhookSource :exec
UPDATE webhook_sources SET last_event_at = CAST(sqlc.arg(now) AS INTEGER) WHERE connection_id = sqlc.arg(connection_id);

-- name: GetWebhookDeliveryByMessage :one
SELECT id, subject, project_path, project_id, confidential, unmatched, body_bytes FROM webhook_deliveries
WHERE connection_id = ? AND id_kind = ? AND message_id = ?;

-- name: GetWebhookDeliveryByHash :one
SELECT id, subject, project_path, project_id, confidential, unmatched, body_bytes FROM webhook_deliveries
WHERE connection_id = sqlc.arg(connection_id) AND body_hash = sqlc.arg(body_hash) AND received_at > sqlc.arg(since)
ORDER BY received_at DESC LIMIT 1;

-- name: InsertWebhookDelivery :exec
INSERT INTO webhook_deliveries (id, connection_id, id_kind, message_id, body_hash, subject, event, action, project_path, project_id,
  confidential, unmatched, received_at, body_bytes, body)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- A repeat whose stored body has gone brings its own, with what describes it (its project is the same). A stored body is
-- never replaced.
-- name: RestoreWebhookDeliveryBody :execrows
UPDATE webhook_deliveries SET subject = sqlc.arg(subject), event = sqlc.arg(event), action = sqlc.arg(action),
  confidential = sqlc.arg(confidential), body_bytes = sqlc.arg(body_bytes), body = sqlc.arg(body)
WHERE id = sqlc.arg(id) AND body IS NULL;

-- name: MarkWebhookDeliveryMatched :exec
UPDATE webhook_deliveries SET unmatched = 0 WHERE id = ?;

-- Disabled subscriptions too: like a durable consumer, they find what arrived meanwhile when they are enabled again.
-- name: ListWebhookSubscriptions :many
SELECT s.id, s.space_id, s.effective_subject, s.include_confidential FROM event_subscriptions s JOIN spaces p ON p.id = s.space_id
WHERE s.connection_id = ? AND p.state <> 'archived' ORDER BY s.id;

-- Of a source's subscriptions, those with something to expire: over their budget, or waiting since before the cutoff. One
-- statement for all of them, because a source can feed hundreds.
-- name: ListWebhookBacklogsToTrim :many
SELECT b.subscription_id FROM webhook_backlogs b
WHERE b.connection_id = sqlc.arg(connection_id) AND b.events > 0
  AND (b.events > sqlc.arg(max_events) OR b.body_bytes > sqlc.arg(max_bytes) OR (
    SELECT t.queued_at FROM webhook_delivery_targets t WHERE t.subscription_id = b.subscription_id AND t.state = 'waiting'
    ORDER BY t.queued_at LIMIT 1) < sqlc.arg(cutoff));

-- The spaces over their budget, over all sources.
-- name: ListWebhookSpacesToTrim :many
SELECT t.space_id FROM (SELECT space_id, sum(body_bytes) AS body_bytes FROM webhook_backlogs GROUP BY space_id) t
WHERE t.body_bytes > CAST(sqlc.arg(max_bytes) AS INTEGER);

-- name: ListWebhookTargetStates :many
SELECT subscription_id, state FROM webhook_delivery_targets WHERE delivery_id = ?;

-- A subscription that has the message, waiting or done, keeps its target as it is.
-- name: QueueWebhookTargets :execrows
INSERT INTO webhook_delivery_targets (delivery_id, subscription_id, connection_id, space_id, queued_at, body_bytes)
SELECT sqlc.arg(delivery_id), s.id, s.connection_id, s.space_id, sqlc.arg(now), sqlc.arg(body_bytes) FROM event_subscriptions s
WHERE s.id IN (SELECT value FROM json_each(sqlc.arg(subscription_ids)))
ON CONFLICT (delivery_id, subscription_id) DO UPDATE SET state = 'waiting', queued_at = excluded.queued_at, body_bytes = excluded.body_bytes,
  attempts = 0, next_attempt_at = NULL, finished_at = NULL, detail = ''
WHERE webhook_delivery_targets.state = 'expired';

-- name: ListOldestWebhookTargets :many
SELECT delivery_id, subscription_id, queued_at, body_bytes FROM webhook_delivery_targets
WHERE subscription_id = sqlc.arg(subscription_id) AND state = 'waiting' ORDER BY queued_at LIMIT sqlc.arg(batch);

-- name: ListOldestWebhookTargetsOfSpace :many
SELECT delivery_id, subscription_id, queued_at, body_bytes FROM webhook_delivery_targets
WHERE space_id = sqlc.arg(space_id) AND state = 'waiting' ORDER BY queued_at LIMIT sqlc.arg(batch);

-- name: ExpireWebhookTarget :execrows
UPDATE webhook_delivery_targets SET state = 'expired', finished_at = sqlc.arg(now), next_attempt_at = NULL, detail = sqlc.arg(detail)
WHERE delivery_id = sqlc.arg(delivery_id) AND subscription_id = sqlc.arg(subscription_id) AND state = 'waiting';

-- name: ClearFinishedWebhookBody :execrows
UPDATE webhook_deliveries SET body = NULL, body_bytes = 0
WHERE webhook_deliveries.id = sqlc.arg(id) AND body IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM webhook_delivery_targets t WHERE t.delivery_id = webhook_deliveries.id AND t.state = 'waiting');

-- Delivery (GL-T5). The oldest event the subscription can handle now. One whose last attempt failed waits for its next
-- attempt without holding up the others. The body is read later, by GetWaitingWebhookEvent.
-- name: NextWebhookTarget :one
SELECT delivery_id, queued_at FROM webhook_delivery_targets
WHERE subscription_id = sqlc.arg(subscription_id) AND state = 'waiting' AND coalesce(next_attempt_at, 0) <= CAST(sqlc.arg(now) AS INTEGER)
ORDER BY queued_at LIMIT 1;

-- When the next failed event is due; 0: none waits.
-- name: NextWebhookRetry :one
SELECT CAST(coalesce(min(next_attempt_at), 0) AS INTEGER) FROM webhook_delivery_targets
WHERE subscription_id = ? AND state = 'waiting';

-- No row: the target expired or went meanwhile.
-- name: GetWaitingWebhookEvent :one
SELECT d.id, d.subject, d.event, d.action, d.received_at, d.body, t.attempts
FROM webhook_delivery_targets t JOIN webhook_deliveries d ON d.id = t.delivery_id
WHERE t.delivery_id = ? AND t.subscription_id = ? AND t.state = 'waiting';

-- name: GetWebhookTargetState :one
SELECT state FROM webhook_delivery_targets WHERE delivery_id = ? AND subscription_id = ?;

-- Also one that expired while it was being handled: it was delivered, so a repeat must not queue it again. Not one whose
-- quarantine entry a limit has dropped meanwhile: nothing was made of it.
-- name: FinishWebhookTarget :execrows
UPDATE webhook_delivery_targets SET state = 'done', finished_at = sqlc.arg(now), next_attempt_at = NULL, detail = ''
WHERE delivery_id = sqlc.arg(delivery_id) AND subscription_id = sqlc.arg(subscription_id) AND state <> 'done'
  AND detail <> 'quarantine_limit';

-- name: RetryWebhookTarget :execrows
UPDATE webhook_delivery_targets SET attempts = attempts + 1, next_attempt_at = sqlc.arg(next_attempt_at)
WHERE delivery_id = sqlc.arg(delivery_id) AND subscription_id = sqlc.arg(subscription_id) AND state = 'waiting';

-- An event the space may not see leaves nothing, so that a repeat after a new grant reaches it.
-- name: DeleteWebhookTarget :execrows
DELETE FROM webhook_delivery_targets WHERE delivery_id = ? AND subscription_id = ?;

-- Every subscription something waits for, and since when.
-- name: ListWebhookBacklogs :many
SELECT b.subscription_id, CAST(coalesce((SELECT t.queued_at FROM webhook_delivery_targets t
  WHERE t.subscription_id = b.subscription_id AND t.state = 'waiting' ORDER BY t.queued_at LIMIT 1), 0) AS INTEGER) AS oldest
FROM webhook_backlogs b WHERE b.events > 0;

-- What a deleted subscription leaves behind: its targets go by cascade, the bodies do not.
-- Whether a reopening of a merge request, received after a time, still waits for delivery to the space (event waits).
-- name: HasQueuedMergeRequestReopen :one
SELECT EXISTS (SELECT 1 FROM webhook_delivery_targets t
  JOIN webhook_deliveries d ON d.id = t.delivery_id
  JOIN webhook_sources src ON src.connection_id = t.connection_id
  JOIN event_subscriptions s ON s.id = t.subscription_id
WHERE t.space_id = sqlc.arg(space_id) AND t.state = 'waiting' AND s.enabled = 1 AND src.source_key = sqlc.arg(source_key)
  AND d.event = 'merge_request' AND d.action = 'reopen' AND d.project_path = sqlc.arg(project_path) COLLATE NOCASE
  AND d.received_at > sqlc.arg(after)
  AND json_extract(CAST(d.body AS TEXT), '$.resource.number') = CAST(sqlc.arg(number) AS INTEGER));

-- name: ListWaitingWebhookTargets :many
SELECT delivery_id, body_bytes FROM webhook_delivery_targets WHERE subscription_id = ? AND state = 'waiting' ORDER BY queued_at;

-- name: ListArchivedSpaceIDs :many
SELECT id FROM spaces WHERE state = 'archived' ORDER BY id;

-- The API's reads (GL-T6). The sources a space has a grant on.
-- name: ListWebhookGrantedSourceIDs :many
SELECT DISTINCT connection_id FROM webhook_grants WHERE space_id = ? ORDER BY connection_id;

-- A source's newest messages, without their bodies, and what became of their targets: the installation administrators'
-- list, confidential ones included.
-- name: ListWebhookDeliveries :many
SELECT d.id, d.received_at, d.event, d.action, d.project_path, d.project_id, d.confidential, d.unmatched,
  (SELECT count(*) FROM webhook_delivery_targets t WHERE t.delivery_id = d.id AND t.state = 'waiting') AS waiting,
  (SELECT count(*) FROM webhook_delivery_targets t WHERE t.delivery_id = d.id AND t.state = 'done') AS done,
  (SELECT count(*) FROM webhook_delivery_targets t WHERE t.delivery_id = d.id AND t.state = 'expired') AS expired
FROM webhook_deliveries d WHERE d.connection_id = sqlc.arg(connection_id)
ORDER BY d.received_at DESC LIMIT sqlc.arg(batch);

-- A space's list leaves confidential events out before the limit, so that a short page does not tell of them.
-- confidential = 0 is written out, or SQLite cannot use the partial index.
-- name: ListVisibleWebhookDeliveries :many
SELECT d.id, d.received_at, d.event, d.action, d.project_path, d.project_id, d.confidential, d.unmatched,
  (SELECT count(*) FROM webhook_delivery_targets t WHERE t.delivery_id = d.id AND t.state = 'waiting') AS waiting,
  (SELECT count(*) FROM webhook_delivery_targets t WHERE t.delivery_id = d.id AND t.state = 'done') AS done,
  (SELECT count(*) FROM webhook_delivery_targets t WHERE t.delivery_id = d.id AND t.state = 'expired') AS expired
FROM webhook_deliveries d WHERE d.connection_id = sqlc.arg(connection_id) AND d.confidential = 0
ORDER BY d.received_at DESC LIMIT sqlc.arg(batch);

-- name: TouchWebhookProject :exec
INSERT INTO webhook_project_events (connection_id, project_path, last_event_at) VALUES (?1, ?2, ?3)
ON CONFLICT (connection_id, project_path) DO UPDATE SET last_event_at = excluded.last_event_at;

-- A source keeps only its newest projects: whoever holds its secret can name any path. Deletes those past the first
-- keep, at most batch of them.
-- name: TrimWebhookProjects :exec
DELETE FROM webhook_project_events
WHERE webhook_project_events.connection_id = sqlc.arg(connection_id) AND webhook_project_events.project_path IN (
  SELECT p.project_path FROM webhook_project_events p WHERE p.connection_id = sqlc.arg(connection_id)
  ORDER BY p.last_event_at DESC LIMIT sqlc.arg(batch) OFFSET sqlc.arg(keep));

-- The newest event of any project of the source, of one project, or of those below a group (from "group/" to "group0",
-- the next character after the slash). 0: none.
-- name: GetWebhookLastEvent :one
SELECT CAST(coalesce(max(last_event_at), 0) AS INTEGER) FROM webhook_project_events WHERE connection_id = ?;

-- name: GetWebhookProjectLastEvent :one
SELECT CAST(coalesce(max(last_event_at), 0) AS INTEGER) FROM webhook_project_events
WHERE connection_id = sqlc.arg(connection_id) AND project_path = sqlc.arg(project_path);

-- The group's is read over its own range of the primary key, so a quiet group costs nothing however many other projects
-- the source has.
-- name: GetWebhookGroupLastEvent :one
SELECT CAST(coalesce(max(last_event_at), 0) AS INTEGER) FROM webhook_project_events
WHERE connection_id = sqlc.arg(connection_id) AND project_path >= sqlc.arg(from_path) AND project_path < sqlc.arg(to_path);

-- Those no grant covered. unmatched = 1 is written out, or SQLite cannot use the partial index.
-- name: ListUnmatchedWebhookDeliveries :many
SELECT d.id, d.received_at, d.event, d.action, d.project_path, d.project_id, d.confidential
FROM webhook_deliveries d WHERE d.connection_id = sqlc.arg(connection_id) AND d.unmatched = 1
ORDER BY d.received_at DESC LIMIT sqlc.arg(batch);

-- A subscription that does not include confidential events counts none of them, also those it held while it did.
-- name: CountExpiredWebhookTargets :one
SELECT count(*) AS expired, CAST(coalesce(max(t.finished_at), 0) AS INTEGER) AS last_expired_at
FROM webhook_delivery_targets t JOIN webhook_deliveries d ON d.id = t.delivery_id
WHERE t.subscription_id = sqlc.arg(subscription_id) AND t.state = 'expired'
  AND (d.confidential = 0 OR CAST(sqlc.arg(confidential_too) AS INTEGER) = 1);

-- name: CountWaitingConfidentialWebhookTargets :one
SELECT count(*) FROM webhook_delivery_targets t JOIN webhook_deliveries d ON d.id = t.delivery_id
WHERE t.subscription_id = ? AND t.state = 'waiting' AND d.confidential = 1;

-- name: SetSubscriptionIncludeConfidential :exec
UPDATE event_subscriptions SET include_confidential = ? WHERE id = ?;

-- A webhook event that is delivered closes what an earlier attempt left open in quarantine, such as when a stop fell
-- between the two.
-- name: ResolveDeliveredWebhookQuarantine :execrows
UPDATE event_quarantine SET status = 'reprocessed', resolved_at = sqlc.arg(now), resolved_by = 'system'
WHERE subscription_id = sqlc.arg(subscription_id) AND event_id = sqlc.arg(event_id) AND status = 'open';
