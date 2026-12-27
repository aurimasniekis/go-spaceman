-- 0099_runs_live_work_index: the live worker and diagnostic runs of a node (ADR-0131).
--
-- Every launch on a node and every pass of the node_slots job reads them inside a write transaction. Without an index of
-- the live runs alone, that read walks every run the node ever had. The terms must stay those of ListLiveWorkRunsOnNode.

-- +goose Up
CREATE INDEX ix_runs_live_work_node ON runs (node_id, created_at, id)
  WHERE kind IN ('worker', 'diagnostic') AND observed IN ('pending', 'starting', 'running', 'stopping', 'unknown');

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
