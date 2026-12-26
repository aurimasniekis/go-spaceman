-- Webhook sources (ADR-0129): the sources, their secrets and the grants of spaces. A source is a row in event_connections
-- (kind gitlab_webhook) and one in webhook_sources with the same ID; its version is the connection's.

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
  w.secret_set_at, w.previous_secret_until, w.allowed_projects_json, w.allowed_addresses_json, w.last_event_at
FROM event_connections c JOIN webhook_sources w ON w.connection_id = c.id WHERE c.id = ?;

-- name: ListWebhookSources :many
SELECT c.id, c.name, c.kind, c.url, c.enabled, c.space_id, c.version, c.created_at, c.created_by, c.updated_at, w.hook_id, w.source_key, w.auth_mode,
  w.secret_set_at, w.previous_secret_until, w.allowed_projects_json, w.allowed_addresses_json, w.last_event_at
FROM event_connections c JOIN webhook_sources w ON w.connection_id = c.id ORDER BY c.name;

-- The sources a space owns, not the installation's that it has a grant for.
-- name: ListWebhookSourcesOfSpace :many
SELECT c.id, c.name, c.kind, c.url, c.enabled, c.space_id, c.version, c.created_at, c.created_by, c.updated_at, w.hook_id, w.source_key, w.auth_mode,
  w.secret_set_at, w.previous_secret_until, w.allowed_projects_json, w.allowed_addresses_json, w.last_event_at
FROM event_connections c JOIN webhook_sources w ON w.connection_id = c.id WHERE c.space_id = ? ORDER BY c.name;

-- name: GetWebhookSourceSecrets :one
SELECT auth_mode, secret_enc, previous_secret_enc, previous_secret_until FROM webhook_sources WHERE connection_id = ?;

-- Every change of a source goes through this version check first, in the same transaction as the change of its details.
-- name: UpdateWebhookConnection :execrows
UPDATE event_connections SET name = sqlc.arg(name), url = sqlc.arg(url), enabled = sqlc.arg(enabled), version = version + 1, updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version) AND kind = 'gitlab_webhook';

-- name: UpdateWebhookSourceLists :execrows
UPDATE webhook_sources SET allowed_projects_json = sqlc.arg(allowed_projects_json), allowed_addresses_json = sqlc.arg(allowed_addresses_json)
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
