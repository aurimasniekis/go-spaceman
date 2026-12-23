-- 0083_node_drain: a node being emptied on purpose (ADR-0127, plan §5.3). drain_mode '' is not draining; wait, park and stop
-- say what happens to its live runs. drain_deadline is set only for park: when runs that found no idle point are
-- interrupted. A drain refuses new launches on the node until it is lifted.

-- +goose Up
ALTER TABLE nodes ADD COLUMN drain_mode TEXT NOT NULL DEFAULT '' CHECK (drain_mode IN ('', 'wait', 'park', 'stop'));
ALTER TABLE nodes ADD COLUMN drain_started_at INTEGER;
ALTER TABLE nodes ADD COLUMN drain_deadline INTEGER CHECK (drain_deadline IS NULL OR drain_mode = 'park');

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
