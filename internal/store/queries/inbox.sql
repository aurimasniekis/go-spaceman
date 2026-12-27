-- name: InsertInboxItem :execrows
INSERT INTO inbox_items (id, space_id, source_kind, source_id, source_label, title, content_type, body, payload_ref, correlation_id,
  dedup_key, trusted_json, subscription_id, urgency, received_at, created_by, updated_at, notice_deferred, depth, source_token_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT DO NOTHING;

-- name: GetInboxItem :one
SELECT * FROM inbox_items WHERE id = ?;

-- name: GetInboxItemByDedup :one
SELECT * FROM inbox_items WHERE space_id = ? AND source_kind = ? AND dedup_key = ?;

-- name: ListInboxItems :many
SELECT * FROM inbox_items
WHERE space_id = sqlc.arg(space_id)
  AND (sqlc.arg(status) = '' OR status = sqlc.arg(status))
  AND (sqlc.arg(before_at) = 0 OR received_at < sqlc.arg(before_at) OR (received_at = sqlc.arg(before_at) AND id < sqlc.arg(before_id)))
ORDER BY received_at DESC, id DESC
LIMIT sqlc.arg(lim);

-- name: CountInboxByStatus :many
SELECT status, count(*) AS n FROM inbox_items WHERE space_id = ? GROUP BY status;

-- The correlation ID reads are queries of their own, with a plain equality that ix_inbox_correlation serves, and so that
-- the unfiltered count keeps its covering index. Their counts group by +status: a plain status makes SQLite walk the
-- status index over the whole space, not ix_inbox_correlation.

-- name: ListInboxItemsCorrelated :many
SELECT * FROM inbox_items
WHERE space_id = sqlc.arg(space_id) AND correlation_id = sqlc.arg(correlation_id)
  AND (sqlc.arg(status) = '' OR status = sqlc.arg(status))
  AND (sqlc.arg(before_at) = 0 OR received_at < sqlc.arg(before_at) OR (received_at = sqlc.arg(before_at) AND id < sqlc.arg(before_id)))
ORDER BY received_at DESC, id DESC
LIMIT sqlc.arg(lim);

-- name: CountInboxByStatusCorrelated :many
SELECT status, count(*) AS n FROM inbox_items WHERE space_id = ? AND correlation_id = ? GROUP BY +status;

-- Own-item reads (ADR-0117): only the operator items one user filed with one API token. The token ID is never empty
-- here (the API grants the own scope only to API tokens).

-- name: ListOwnInboxItems :many
SELECT * FROM inbox_items
WHERE space_id = sqlc.arg(space_id) AND source_kind = 'operator' AND source_id = sqlc.arg(user_id)
  AND source_token_id = sqlc.arg(token_id) AND source_token_id <> ''
  AND (sqlc.arg(status) = '' OR status = sqlc.arg(status))
  AND (sqlc.arg(before_at) = 0 OR received_at < sqlc.arg(before_at) OR (received_at = sqlc.arg(before_at) AND id < sqlc.arg(before_id)))
ORDER BY received_at DESC, id DESC
LIMIT sqlc.arg(lim);

-- name: CountOwnInboxByStatus :many
SELECT status, count(*) AS n FROM inbox_items
WHERE space_id = sqlc.arg(space_id) AND source_kind = 'operator' AND source_id = sqlc.arg(user_id)
  AND source_token_id = sqlc.arg(token_id) AND source_token_id <> ''
GROUP BY +status; -- as above: ix_inbox_source_token, not the whole space

-- name: ListOwnInboxItemsCorrelated :many
SELECT * FROM inbox_items
WHERE space_id = sqlc.arg(space_id) AND source_kind = 'operator' AND source_id = sqlc.arg(user_id)
  AND source_token_id = sqlc.arg(token_id) AND source_token_id <> '' AND correlation_id = sqlc.arg(correlation_id)
  AND (sqlc.arg(status) = '' OR status = sqlc.arg(status))
  AND (sqlc.arg(before_at) = 0 OR received_at < sqlc.arg(before_at) OR (received_at = sqlc.arg(before_at) AND id < sqlc.arg(before_id)))
ORDER BY received_at DESC, id DESC
LIMIT sqlc.arg(lim);

-- name: CountOwnInboxByStatusCorrelated :many
SELECT status, count(*) AS n FROM inbox_items
WHERE space_id = sqlc.arg(space_id) AND source_kind = 'operator' AND source_id = sqlc.arg(user_id)
  AND source_token_id = sqlc.arg(token_id) AND source_token_id <> '' AND correlation_id = sqlc.arg(correlation_id)
GROUP BY +status;

-- name: ListOwnLinkedTaskIDs :many
SELECT DISTINCT linked_id FROM inbox_items
WHERE space_id = sqlc.arg(space_id) AND source_kind = 'operator' AND source_id = sqlc.arg(user_id)
  AND source_token_id = sqlc.arg(token_id) AND source_token_id <> '' AND linked_kind = 'task' AND linked_id <> ''
ORDER BY linked_id;

-- name: UpdateInboxStatus :execrows
UPDATE inbox_items SET status = sqlc.arg(status), status_reason = sqlc.arg(status_reason), defer_until = sqlc.arg(defer_until),
  linked_kind = sqlc.arg(linked_kind), linked_id = sqlc.arg(linked_id), updated_at = sqlc.arg(now), version = version + 1
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version);

-- name: ListDeferredInboxNotices :many
SELECT * FROM inbox_items WHERE space_id = ? AND notice_deferred = 1 ORDER BY received_at, id LIMIT ?;

-- name: ListSpacesWithDeferredNotices :many
SELECT DISTINCT i.space_id FROM inbox_items i JOIN spaces s ON s.id = i.space_id WHERE i.notice_deferred = 1 AND s.state = 'active' ORDER BY i.space_id;

-- name: ClearInboxNoticeDeferred :execrows
UPDATE inbox_items SET notice_deferred = 0 WHERE id = ? AND notice_deferred = 1;
