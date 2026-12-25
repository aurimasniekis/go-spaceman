-- 0085_run_worked: a run that ever reported `working` got its prompt, so a --resume it was started with took. Only the latest
-- status is stored, and the turn count moves only when a turn ends, so without this a run that crashes after hours in its
-- first turn looks like one whose resume failed at the start (ADR-0079).

-- +goose Up
ALTER TABLE runs ADD COLUMN worked INTEGER NOT NULL DEFAULT 0 CHECK (worked IN (0, 1));

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
