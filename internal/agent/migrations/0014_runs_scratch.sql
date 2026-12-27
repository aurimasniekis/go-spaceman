-- Where a run's Claude Code session keeps its scratch files (ADR-0126): the project folder in Claude Code's temporary
-- folder, <tmp>/claude-<uid>/<project key>, and the working folder the run was started in. '' for a run without one.

-- +goose Up
ALTER TABLE runs ADD COLUMN scratch_dir TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN work_dir TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE runs DROP COLUMN work_dir;
ALTER TABLE runs DROP COLUMN scratch_dir;
