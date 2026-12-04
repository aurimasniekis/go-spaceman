-- name: GetDiskUsageScan :one
SELECT * FROM disk_usage_scans WHERE node_id = ?;

-- name: UpsertDiskUsageScan :exec
INSERT INTO disk_usage_scans (node_id, scan_id, started_at, finished_at, reported_at, complete, interval_us, fs_total, fs_free, entries, skipped_mounts, dropped)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (node_id) DO UPDATE SET scan_id = excluded.scan_id, started_at = excluded.started_at, finished_at = excluded.finished_at,
  reported_at = excluded.reported_at, complete = excluded.complete, interval_us = excluded.interval_us, fs_total = excluded.fs_total,
  fs_free = excluded.fs_free, entries = excluded.entries, skipped_mounts = excluded.skipped_mounts, dropped = excluded.dropped;

-- name: DeleteDiskUsageForNode :exec
DELETE FROM disk_usage WHERE node_id = ?;

-- name: InsertDiskUsage :exec
INSERT INTO disk_usage (node_id, space_id, category, bytes, files, complete) VALUES (?, ?, ?, ?, ?, ?);

-- name: UpsertDiskUsageDaily :exec
INSERT INTO disk_usage_daily (node_id, space_id, day, bytes) VALUES (?, ?, ?, ?)
ON CONFLICT (node_id, space_id, day) DO UPDATE SET bytes = excluded.bytes;

-- name: ResolveDiskUsageWorkdir :one
SELECT id FROM spaces WHERE node_id = ? AND workdir = ?;

-- name: DiskUsageSpaceOnNode :one
-- A space is known on a node when it is placed there (or moving there), has a run there, or the node reported its repositories.
SELECT count(*) FROM spaces s WHERE s.id = sqlc.arg(space_id) AND (
  s.node_id = sqlc.arg(node_id) OR s.desired_node_id = sqlc.arg(node_id)
  OR EXISTS (SELECT 1 FROM runs r WHERE r.space_id = s.id AND r.node_id = sqlc.arg(node_id))
  OR EXISTS (SELECT 1 FROM space_repository_reports p WHERE p.space_id = s.id AND p.node_id = sqlc.arg(node_id)));

-- name: DeleteDiskUsageDailyForNodeDay :exec
DELETE FROM disk_usage_daily WHERE node_id = ? AND day = ?;

-- name: ListDiskUsageSpaceRows :many
SELECT node_id, space_id, category, bytes, files, complete FROM disk_usage
WHERE space_id <> '' AND (sqlc.arg(node_id) = '' OR node_id = sqlc.arg(node_id)) AND (sqlc.arg(space_id) = '' OR space_id = sqlc.arg(space_id))
ORDER BY space_id, node_id, category;

-- name: ListDiskUsageNodeRows :many
SELECT node_id, space_id, category, bytes, files, complete FROM disk_usage
WHERE space_id = '' AND (sqlc.arg(node_id) = '' OR node_id = sqlc.arg(node_id))
ORDER BY node_id, category;

-- name: ListDiskUsageScans :many
SELECT * FROM disk_usage_scans WHERE (sqlc.arg(node_id) = '' OR node_id = sqlc.arg(node_id)) ORDER BY node_id;

-- name: ListDiskUsageSpaceNames :many
SELECT id, name FROM spaces;

-- name: ListDiskUsageDaily :many
SELECT node_id, space_id, day, bytes FROM disk_usage_daily WHERE space_id = ? AND day >= ? ORDER BY day, node_id;

-- name: DeleteDiskUsageDailyBefore :execrows
DELETE FROM disk_usage_daily WHERE day < ?;
