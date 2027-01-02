-- name: InsertAttachment :exec
INSERT INTO attachments (id, space_id, sha256, size, mime, name, uploaded_by, uploaded_token_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetAttachment :one
SELECT * FROM attachments WHERE id = ?;

-- name: SpaceAttachmentBytes :one
SELECT CAST(coalesce(sum(size), 0) AS INTEGER) AS total FROM attachments WHERE space_id = ?;

-- name: InsertAttachmentRef :exec
INSERT INTO attachment_refs (attachment_id, owner_kind, owner_id, created_at) VALUES (?, ?, ?, ?)
ON CONFLICT DO NOTHING;

-- name: ListAttachmentsByOwner :many
SELECT a.* FROM attachments a JOIN attachment_refs r ON r.attachment_id = a.id
WHERE r.owner_kind = sqlc.arg(owner_kind) AND r.owner_id = sqlc.arg(owner_id) ORDER BY a.created_at, a.id;

-- name: DeleteAttachmentRefsByOwner :execrows
DELETE FROM attachment_refs WHERE owner_kind = ? AND owner_id = ?;

-- name: DeleteUnreferencedAttachments :execrows
DELETE FROM attachments WHERE attachments.created_at < sqlc.arg(before)
  AND NOT EXISTS (SELECT 1 FROM attachment_refs r WHERE r.attachment_id = attachments.id)
  AND NOT EXISTS (SELECT 1 FROM requester_files f WHERE f.attachment_id = attachments.id
    AND (f.taken_back_at IS NULL OR f.taken_back_at >= sqlc.arg(before)));

-- name: CountAttachmentsBySHA :one
SELECT count(*) FROM attachments WHERE sha256 = ?;

-- name: ListAttachmentRefs :many
-- Every reference to an attachment; for a comment reference, the action the comment belongs to.
SELECT r.owner_kind, r.owner_id, coalesce(c.action_id, '') AS comment_action_id
FROM attachment_refs r LEFT JOIN human_comments c ON r.owner_kind = 'human_comment' AND c.id = r.owner_id
WHERE r.attachment_id = ?;

-- name: ListAttachmentsByOwners :many
SELECT r.owner_id, a.id, a.space_id, a.sha256, a.size, a.mime, a.name, a.uploaded_by, a.created_at
FROM attachments a JOIN attachment_refs r ON r.attachment_id = a.id
WHERE r.owner_kind = sqlc.arg(owner_kind) AND r.owner_id IN (sqlc.slice(owner_ids)) ORDER BY a.created_at, a.id;

-- name: IsOwnUpload :one
SELECT EXISTS (SELECT 1 FROM attachments WHERE id = sqlc.arg(id) AND space_id = sqlc.arg(space_id) AND uploaded_by = sqlc.arg(user_id)
  AND uploaded_token_id = sqlc.arg(token_id)) AS own;

-- An attachment only while it is handed over (ADR-0132) for a task that an inbox item the API token filed is linked to. The
-- filer conditions are those of ListOwnInboxItems (ADR-0117).
-- name: GetFiledRequesterAttachment :one
SELECT a.* FROM attachments a
WHERE a.id = sqlc.arg(id) AND a.space_id = sqlc.arg(space_id) AND EXISTS (
  SELECT 1 FROM requester_files f JOIN inbox_items i ON i.linked_id = f.task_id AND i.linked_kind = 'task'
  WHERE f.attachment_id = a.id AND f.taken_back_at IS NULL AND i.space_id = a.space_id AND i.source_kind = 'operator'
    AND i.source_id = sqlc.arg(user_id) AND i.source_token_id = sqlc.arg(token_id) AND i.source_token_id <> '');

-- name: ListRequesterFiles :many
SELECT f.task_id, f.attachment_id, f.caption, f.handed_over_by, f.handed_over_at, a.name, a.size, a.mime, a.sha256
FROM requester_files f JOIN attachments a ON a.id = f.attachment_id
-- A numbered parameter may not follow a slice list: the list takes the numbers it would have (TestNoNumberedParameterAfterSlice).
WHERE a.space_id = sqlc.arg(space_id) AND f.task_id IN (sqlc.slice(task_ids)) AND f.taken_back_at IS NULL
ORDER BY f.handed_over_at, f.attachment_id;

-- Every hand-over of one task, those taken back too, in one statement: a file is read as handed over or as taken back,
-- never both.
-- name: ListRequesterFileStates :many
SELECT f.attachment_id, f.caption, f.handed_over_by, f.handed_over_at, f.taken_back_at, a.name, a.size, a.mime, a.sha256
FROM requester_files f JOIN attachments a ON a.id = f.attachment_id
WHERE a.space_id = sqlc.arg(space_id) AND f.task_id = sqlc.arg(task_id)
ORDER BY coalesce(f.taken_back_at, f.handed_over_at), f.attachment_id;

-- name: GetRequesterFile :one
SELECT * FROM requester_files WHERE task_id = ? AND attachment_id = ?;

-- name: WasContentTakenBack :one
SELECT EXISTS (SELECT 1 FROM requester_files f JOIN attachments a ON a.id = f.attachment_id
WHERE f.task_id = sqlc.arg(task_id) AND f.taken_back_at IS NOT NULL AND a.sha256 = sqlc.arg(sha256)) AS taken_back;

-- name: CountRequesterFiles :one
SELECT count(*) FROM requester_files WHERE task_id = ? AND taken_back_at IS NULL;

-- name: PutRequesterFile :exec
INSERT INTO requester_files (task_id, attachment_id, caption, handed_over_by, handed_over_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (task_id, attachment_id) DO UPDATE SET caption = excluded.caption, handed_over_by = excluded.handed_over_by,
  handed_over_at = excluded.handed_over_at, taken_back_by = '', taken_back_at = NULL;

-- name: TakeBackRequesterFile :execrows
UPDATE requester_files SET taken_back_by = sqlc.arg(by), taken_back_at = sqlc.arg(at)
WHERE task_id = sqlc.arg(task_id) AND attachment_id = sqlc.arg(attachment_id) AND taken_back_at IS NULL;

-- name: ListItemsLinkedToTask :many
SELECT id, version FROM inbox_items WHERE linked_kind = 'task' AND linked_id = sqlc.arg(task_id) AND space_id = sqlc.arg(space_id) ORDER BY id;

-- name: ListUnfinishedTasksOfRun :many
SELECT id, parent_id FROM tasks
WHERE space_id = sqlc.arg(space_id) AND assignee_run = sqlc.arg(run_id) AND status NOT IN ('done', 'failed', 'cancelled') ORDER BY id;

-- One-time upload URLs (ADR-0134).
-- name: InsertAttachmentUpload :exec
INSERT INTO attachment_uploads (id, secret_hash, space_id, user_id, token_id, channel, name, size, content_type, sha256, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetAttachmentUpload :one
SELECT * FROM attachment_uploads WHERE secret_hash = sqlc.arg(secret_hash) AND id = sqlc.arg(id) AND expires_at > sqlc.arg(now);

-- name: TakeAttachmentUpload :execrows
DELETE FROM attachment_uploads WHERE id = sqlc.arg(id) AND expires_at > sqlc.arg(now);

-- name: CountOpenAttachmentUploads :one
SELECT count(*) FROM attachment_uploads WHERE token_id = sqlc.arg(token_id) AND expires_at > sqlc.arg(now);

-- name: DeleteExpiredAttachmentUploads :execrows
DELETE FROM attachment_uploads WHERE expires_at <= sqlc.arg(now);
