-- 0076_runs_instance_index: an index for an instance's runs, newest first (ADR-0118). homeAccount reads an instance's
-- recent runs at every launch of a run that may return home and at every idle report of a run on a stand-in account
-- (ListRecentRunsOfInstance); without it that is a scan of the space's runs.

-- +goose Up
CREATE INDEX ix_runs_instance ON runs (space_id, instance_id, created_at DESC, id DESC);

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
