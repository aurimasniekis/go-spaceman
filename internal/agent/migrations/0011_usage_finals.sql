-- 0011_usage_finals: the node's journal of final usage reports (ADR-0113, protocol minor 18). One row per ended run: the
-- first final usage.report built for it (report_json, sent again as stored), how often it was sent (attempts) and when
-- the next resend is due (next_at, Unix microseconds) while the connection stays up, and whether central acknowledged it
-- (acked, also set at once when the connection's central is below minor 18 and will never answer). An unacknowledged row
-- holds its ended run in the journal until created_at is 30 days old; then it is dropped.

-- +goose Up
CREATE TABLE usage_finals (
  run_id      TEXT PRIMARY KEY,
  report_json TEXT NOT NULL,
  attempts    INTEGER NOT NULL DEFAULT 0,
  next_at     INTEGER NOT NULL,
  acked       INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
