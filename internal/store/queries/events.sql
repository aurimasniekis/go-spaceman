-- name: InsertEventConnection :exec
INSERT INTO event_connections (id, name, kind, url, creds_enc, client_id, ca_pem, stream, enabled, created_at, created_by, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- Pulse connections only: a webhook source is a row of the same table, read through queries/webhooks.sql. The Pulse API and
-- the connection manager must not see one.
-- name: GetEventConnection :one
SELECT * FROM event_connections WHERE id = ? AND kind = 'pulse';

-- name: ListEventConnections :many
SELECT * FROM event_connections WHERE kind = 'pulse' ORDER BY name;

-- name: UpdateEventConnection :execrows
UPDATE event_connections SET name = sqlc.arg(name), url = sqlc.arg(url), creds_enc = sqlc.arg(creds_enc), client_id = sqlc.arg(client_id),
  ca_pem = sqlc.arg(ca_pem), stream = sqlc.arg(stream), enabled = sqlc.arg(enabled), version = version + 1, updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version) AND kind = 'pulse';

-- name: DeleteEventConnection :execrows
DELETE FROM event_connections WHERE event_connections.id = ? AND event_connections.kind = 'pulse' AND NOT EXISTS (SELECT 1 FROM event_subscriptions s WHERE s.connection_id = event_connections.id);

-- name: InsertEventTemplate :exec
INSERT INTO event_templates (id, slug, name, description, builtin, created_at, created_by, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetEventTemplate :one
SELECT * FROM event_templates WHERE id = ?;

-- name: GetEventTemplateBySlug :one
SELECT * FROM event_templates WHERE slug = ?;

-- name: ListEventTemplates :many
SELECT * FROM event_templates ORDER BY name;

-- name: InsertEventTemplateVersion :exec
INSERT INTO event_template_versions (id, template_id, version, status, definition_json, notes, created_at, created_by, published_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetEventTemplateVersion :one
SELECT * FROM event_template_versions WHERE id = ?;

-- name: ListEventTemplateVersions :many
SELECT * FROM event_template_versions WHERE template_id = ? ORDER BY version DESC;

-- name: LatestPublishedTemplateVersion :one
SELECT * FROM event_template_versions WHERE template_id = ? AND status = 'published' ORDER BY version DESC LIMIT 1;

-- name: MaxTemplateVersion :one
SELECT CAST(coalesce(max(version), 0) AS INTEGER) AS v FROM event_template_versions WHERE template_id = ?;

-- name: UpdateTemplateDraft :execrows
UPDATE event_template_versions SET definition_json = sqlc.arg(definition_json), notes = sqlc.arg(notes)
WHERE id = sqlc.arg(id) AND status = 'draft';

-- name: PublishTemplateVersion :execrows
UPDATE event_template_versions SET status = 'published', published_at = sqlc.arg(now) WHERE id = sqlc.arg(id) AND status = 'draft';

-- name: InsertEventSubscription :exec
INSERT INTO event_subscriptions (id, space_id, name, connection_id, template_id, template_version_id, follow, custom_json, vars_json,
  effective_subject, durable, enabled, start_policy, start_time, start_seq, created_at, created_by, updated_at, delivery, while_paused, ingest_own,
  ingest_own_scope)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetEventSubscription :one
SELECT * FROM event_subscriptions WHERE id = ?;

-- name: ListEventSubscriptionsBySpace :many
SELECT * FROM event_subscriptions WHERE space_id = ? ORDER BY name;

-- name: ListEventSubscriptions :many
SELECT * FROM event_subscriptions ORDER BY space_id, name;

-- name: ListFollowingSubscriptions :many
SELECT * FROM event_subscriptions WHERE template_id = ? AND follow = 'latest';

-- name: UpdateEventSubscription :execrows
UPDATE event_subscriptions SET name = sqlc.arg(name), template_id = sqlc.arg(template_id), template_version_id = sqlc.arg(template_version_id),
  follow = sqlc.arg(follow),
  custom_json = sqlc.arg(custom_json), vars_json = sqlc.arg(vars_json), effective_subject = sqlc.arg(effective_subject), enabled = sqlc.arg(enabled),
  cursor_generation = sqlc.arg(cursor_generation), start_policy = sqlc.arg(start_policy), start_time = sqlc.arg(start_time),
  start_seq = sqlc.arg(start_seq), replay = sqlc.arg(replay), while_paused = sqlc.arg(while_paused),
  ingest_own = sqlc.arg(ingest_own), ingest_own_scope = sqlc.arg(ingest_own_scope), version = version + 1, updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version);

-- name: ListPausedSpaceIDs :many
SELECT id FROM spaces WHERE state = 'paused' ORDER BY id;

-- name: MarkSubscriptionApplied :exec
UPDATE event_subscriptions SET applied_generation = ? WHERE id = ?;

-- name: TouchSubscription :exec
UPDATE event_subscriptions SET last_event_at = ? WHERE id = ?;

-- name: DeleteEventSubscription :execrows
DELETE FROM event_subscriptions WHERE id = ?;

-- name: InsertEventDelivery :exec
INSERT INTO event_deliveries (subscription_id, event_id, subject, type, stream_seq, outcome, inbox_item_id, detail, at, origin, attempt, replay_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: CountEventDeliveriesOf :one
SELECT COUNT(*) FROM event_deliveries WHERE subscription_id = ? AND event_id = ?;

-- name: InsertSubscriptionReplay :exec
INSERT INTO subscription_replays (id, subscription_id, space_id, generation, policy, start_time, start_seq, fresh_items, reason, requested_by, requested_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetSubscriptionReplayByGeneration :one
SELECT * FROM subscription_replays WHERE subscription_id = ? AND generation = ?;

-- name: SetSubscriptionReplayBoundary :exec
UPDATE subscription_replays SET boundary_at = ? WHERE subscription_id = ? AND generation = ? AND boundary_at IS NULL;

-- name: ListSubscriptionReplays :many
SELECT * FROM subscription_replays WHERE subscription_id = ? ORDER BY requested_at DESC LIMIT ?;

-- name: ListEventDeliveries :many
SELECT * FROM event_deliveries WHERE subscription_id = ? ORDER BY id DESC LIMIT ?;

-- At most batch of them, the oldest first: a delete of everything overdue would hold the only writer too long.
-- name: PurgeEventDeliveries :execrows
DELETE FROM event_deliveries WHERE event_deliveries.id IN (
  SELECT d.id FROM event_deliveries d WHERE d.at < sqlc.arg(cutoff) ORDER BY d.at LIMIT sqlc.arg(batch));

-- name: InsertQuarantine :execrows
INSERT INTO event_quarantine (id, subscription_id, event_id, subject, type, source, event_time, content_type, payload, error, created_at, depth)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (subscription_id, event_id) DO UPDATE SET error = excluded.error, depth = excluded.depth, status = 'open';

-- name: GetQuarantine :one
SELECT * FROM event_quarantine WHERE id = ?;

-- name: ListQuarantine :many
SELECT * FROM event_quarantine WHERE subscription_id = ? AND (sqlc.arg(status) = '' OR status = sqlc.arg(status)) ORDER BY created_at DESC LIMIT sqlc.arg(lim);

-- name: ResolveQuarantine :execrows
UPDATE event_quarantine SET status = sqlc.arg(status), resolved_at = sqlc.arg(now), resolved_by = sqlc.arg(by) WHERE id = sqlc.arg(id) AND status = 'open';

-- name: CountOpenQuarantine :one
SELECT count(*) FROM event_quarantine WHERE subscription_id = ? AND status = 'open';

-- name: CountAllOpenQuarantine :one
SELECT count(*) FROM event_quarantine WHERE status = 'open';

-- name: SetSubscriptionCursor :execrows
UPDATE event_subscriptions SET cursor_generation = sqlc.arg(cursor_generation), start_policy = sqlc.arg(start_policy), start_time = sqlc.arg(start_time),
  start_seq = sqlc.arg(start_seq), replay = 1, version = version + 1, updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version);

-- Fleet-scope grants (ADR-0106): the spaces an installation administrator allows to ingest other spaces' run dialog
-- events.

-- name: GetEventFleetScopeGrant :one
SELECT * FROM event_fleet_scope_grants WHERE space_id = ?;

-- name: ListEventFleetScopeGrants :many
SELECT * FROM event_fleet_scope_grants ORDER BY space_id;

-- name: UpsertEventFleetScopeGrant :exec
INSERT INTO event_fleet_scope_grants (space_id, reason, granted_at, granted_by, updated_at, updated_by) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (space_id) DO UPDATE SET reason = excluded.reason, updated_at = excluded.updated_at, updated_by = excluded.updated_by;

-- name: DeleteEventFleetScopeGrant :execrows
DELETE FROM event_fleet_scope_grants WHERE space_id = ?;

-- name: CountFleetScopeSubscriptions :one
SELECT count(*) FROM event_subscriptions WHERE space_id = ? AND ingest_own_scope = 'fleet';
