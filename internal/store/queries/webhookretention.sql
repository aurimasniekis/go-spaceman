-- What housekeeping deletes of the webhook sources (ADR-0129, GL-T9). Candidates are read on the read pool; each write
-- transaction takes a bounded number of them and checks again, so that it holds the only writer for a short time.

-- Bodies that no target waits for: those of a deleted subscription or of an interrupted purge.
-- name: ListOrphanedWebhookBodies :many
SELECT d.id, d.body_bytes FROM webhook_deliveries d
WHERE d.body IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM webhook_delivery_targets t WHERE t.delivery_id = d.id AND t.state = 'waiting')
ORDER BY d.received_at LIMIT sqlc.arg(batch);

-- name: ListOldWebhookDeliveries :many
SELECT d.id FROM webhook_deliveries d
WHERE d.received_at < sqlc.arg(cutoff)
  AND NOT EXISTS (SELECT 1 FROM webhook_delivery_targets t WHERE t.delivery_id = d.id AND t.state = 'waiting')
ORDER BY d.received_at LIMIT sqlc.arg(batch);

-- name: ListWebhookSourcesWithOldProjects :many
SELECT s.connection_id FROM webhook_sources s WHERE EXISTS (
  SELECT 1 FROM webhook_project_events p WHERE p.connection_id = s.connection_id AND p.last_event_at < sqlc.arg(cutoff));

-- name: DeleteOldWebhookProjectEvents :execrows
DELETE FROM webhook_project_events
WHERE webhook_project_events.connection_id = sqlc.arg(connection_id) AND webhook_project_events.project_path IN (
  SELECT p.project_path FROM webhook_project_events p
  WHERE p.connection_id = sqlc.arg(connection_id) AND p.last_event_at < sqlc.arg(cutoff)
  ORDER BY p.last_event_at LIMIT sqlc.arg(batch));

-- Sources with more rows without a body than the limit. body_bytes = 0 is "no body" (a CHECK keeps them equal).
-- name: ListWebhookSourcesOverRowLimit :many
SELECT connection_id, count(*) AS bodyless FROM webhook_deliveries WHERE body_bytes = 0
GROUP BY connection_id HAVING count(*) > CAST(sqlc.arg(max_rows) AS INTEGER);

-- The oldest rows without any target: no subscription ever had them, so over the limit they go first, unless they are
-- recent: administrators look there for a missing grant.
-- name: ListUntargetedWebhookDeliveries :many
SELECT d.id FROM webhook_deliveries d
WHERE d.connection_id = sqlc.arg(connection_id) AND d.body_bytes = 0 AND d.received_at < sqlc.arg(before)
  AND NOT EXISTS (SELECT 1 FROM webhook_delivery_targets t WHERE t.delivery_id = d.id)
ORDER BY d.received_at LIMIT sqlc.arg(batch);

-- name: ListBodylessWebhookDeliveries :many
SELECT d.id FROM webhook_deliveries d
WHERE d.connection_id = sqlc.arg(connection_id) AND d.body_bytes = 0
  AND NOT EXISTS (SELECT 1 FROM webhook_delivery_targets t WHERE t.delivery_id = d.id AND t.state = 'waiting')
ORDER BY d.received_at LIMIT sqlc.arg(batch);

-- A message can have a target for every subscription, so its targets go first, in batches of their own. A message queued
-- again since it was listed keeps all of them: they are what makes a further resend a repeat.
-- name: ListEndedWebhookTargets :many
SELECT t.delivery_id, t.subscription_id FROM webhook_delivery_targets t
WHERE t.delivery_id IN (SELECT value FROM json_each(sqlc.arg(delivery_ids)))
  AND NOT EXISTS (SELECT 1 FROM webhook_delivery_targets w WHERE w.delivery_id = t.delivery_id AND w.state = 'waiting')
LIMIT sqlc.arg(batch);

-- Only rows that still have no target and no body: a repeat can have queued the message again since it was listed.
-- name: DeleteWebhookDeliveriesByID :execrows
DELETE FROM webhook_deliveries
WHERE webhook_deliveries.id IN (SELECT value FROM json_each(sqlc.arg(ids))) AND webhook_deliveries.body_bytes = 0
  AND NOT EXISTS (SELECT 1 FROM webhook_delivery_targets t WHERE t.delivery_id = webhook_deliveries.id);

-- The quarantine of webhook subscriptions has limits of its own: an entry holds a whole event, outside every budget of
-- the intake. Open entries come first, then the newest, so what is over a limit is at the end.
-- name: ListWebhookQuarantineOfSpace :many
SELECT q.id, q.subscription_id, CAST(length(q.payload) AS INTEGER) AS bytes
FROM event_quarantine q JOIN event_subscriptions s ON s.id = q.subscription_id
  JOIN event_connections c ON c.id = s.connection_id
WHERE s.space_id = ? AND c.kind = 'gitlab_webhook'
ORDER BY q.status = 'open' DESC, q.created_at DESC, q.id DESC;

-- name: ListWebhookQuarantineSpaces :many
SELECT DISTINCT s.space_id FROM event_quarantine q JOIN event_subscriptions s ON s.id = q.subscription_id
  JOIN event_connections c ON c.id = s.connection_id
WHERE c.kind = 'gitlab_webhook';

-- name: ListOldWebhookQuarantine :many
SELECT q.id, CAST(length(q.payload) AS INTEGER) AS bytes FROM event_quarantine q JOIN event_subscriptions s ON s.id = q.subscription_id
  JOIN event_connections c ON c.id = s.connection_id
WHERE c.kind = 'gitlab_webhook' AND q.created_at < sqlc.arg(cutoff)
LIMIT sqlc.arg(batch);

-- What the status was when it went, not when it was listed, says whether an event is lost.
-- name: DeleteQuarantineEntries :many
DELETE FROM event_quarantine WHERE event_quarantine.id IN (SELECT value FROM json_each(sqlc.arg(ids)))
RETURNING subscription_id, event_id, status;

-- The event of an open entry that a limit dropped was never delivered. Its target expires, so that a resend is handled
-- again and not taken for a repeat.
-- name: ExpireDroppedWebhookTarget :execrows
UPDATE webhook_delivery_targets SET state = 'expired', finished_at = sqlc.arg(now), next_attempt_at = NULL, detail = 'quarantine_limit'
WHERE delivery_id = sqlc.arg(delivery_id) AND subscription_id = sqlc.arg(subscription_id);

-- Repairs of a running total that CheckWebhookTotals found wrong. Only these write the totals besides the triggers.
-- name: DeleteWebhookBacklog :exec
DELETE FROM webhook_backlogs WHERE subscription_id = ?;

-- name: RebuildWebhookBacklog :exec
INSERT INTO webhook_backlogs (subscription_id, connection_id, space_id, events, body_bytes)
SELECT t.subscription_id, t.connection_id, t.space_id, count(*), sum(t.body_bytes) FROM webhook_delivery_targets t
WHERE t.subscription_id = ? AND t.state = 'waiting' GROUP BY t.subscription_id, t.connection_id, t.space_id;

-- name: RebuildWebhookStoredBytes :exec
UPDATE webhook_sources SET stored_bytes = (SELECT coalesce(sum(d.body_bytes), 0) FROM webhook_deliveries d
  WHERE d.connection_id = webhook_sources.connection_id)
WHERE webhook_sources.connection_id = ?;

-- What the gauges show.
-- name: GetWebhookWaiting :one
SELECT CAST(coalesce(sum(events), 0) AS INTEGER) FROM webhook_backlogs;

-- Enabled sources of spaces that are not archived, whose last verified event is older than the cutoff. A source that
-- never had one is not silent: it waits for its first.
-- name: CountSilentWebhookSources :one
SELECT count(*) FROM webhook_sources w JOIN event_connections c ON c.id = w.connection_id
  LEFT JOIN spaces s ON s.id = c.space_id
WHERE c.enabled = 1 AND coalesce(s.state, '') <> 'archived' AND w.last_event_at < CAST(sqlc.arg(cutoff) AS INTEGER);
