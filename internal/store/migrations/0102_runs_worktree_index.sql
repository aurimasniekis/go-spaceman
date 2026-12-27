-- 0102_runs_worktree_index: the runs of a worktree folder.
--
-- The worktree list and the Repositories page look up the latest run of each folder a node reports. The folder and the
-- repository are inside launch_json, so without this index the lookup read the launch data of every run of the space.
-- The expressions must stay those of ListWorktreeOwnerRuns. They read launch data that is not JSON as naming no
-- worktree: the migration must not fail on such a row.

-- +goose Up
CREATE INDEX ix_runs_worktree ON runs (space_id, replace(CASE WHEN json_valid(launch_json) THEN json_extract(launch_json, '$.worktree.branch') END, '/', '-'),
  CASE WHEN json_valid(launch_json) THEN json_extract(launch_json, '$.worktree.repo') END, created_at, id)
  WHERE CASE WHEN json_valid(launch_json) THEN json_extract(launch_json, '$.worktree.branch') END != '';

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
