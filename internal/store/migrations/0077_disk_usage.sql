-- 0077_disk_usage: per-space disk usage on nodes (ADR-0121). disk_usage holds the latest scan of each node by space and
-- category (space_id '' is node-level); a report replaces all of a node's rows. disk_usage_scans is the scan header.
-- disk_usage_daily keeps one total per node, space and UTC day (day is the day's start in microseconds), pruned by retention.

-- +goose Up
CREATE TABLE disk_usage (
  node_id  TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  space_id TEXT NOT NULL DEFAULT '',
  category TEXT NOT NULL,
  bytes    INTEGER NOT NULL,
  files    INTEGER NOT NULL,
  complete INTEGER NOT NULL,
  PRIMARY KEY (node_id, space_id, category)
) WITHOUT ROWID;
CREATE INDEX ix_disk_usage_space ON disk_usage (space_id);

CREATE TABLE disk_usage_scans (
  node_id     TEXT PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  scan_id     TEXT NOT NULL,
  started_at  INTEGER NOT NULL,
  finished_at INTEGER NOT NULL,
  reported_at INTEGER NOT NULL,
  complete    INTEGER NOT NULL,
  interval_us INTEGER NOT NULL,
  fs_total    INTEGER NOT NULL,
  fs_free     INTEGER NOT NULL,
  entries     INTEGER NOT NULL DEFAULT 0,
  skipped_mounts INTEGER NOT NULL DEFAULT 0,
  dropped     INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE disk_usage_daily (
  node_id  TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  space_id TEXT NOT NULL,
  day      INTEGER NOT NULL,
  bytes    INTEGER NOT NULL,
  PRIMARY KEY (node_id, space_id, day)
) WITHOUT ROWID;
CREATE INDEX ix_disk_usage_daily_space ON disk_usage_daily (space_id, day);

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
