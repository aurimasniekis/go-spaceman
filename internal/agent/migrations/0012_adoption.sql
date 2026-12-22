-- 0012_adoption: what a restarted agent needs to take over the runs that outlived it (ADR-0127). token_hash is the SHA-256
-- of the run's bridge token, never the token itself; it is empty for a run without one, and emptied when the run ends.
-- disconnect_policy and grace (microseconds) are the lease's, so a restarted agent enforces them before central grants again.
-- Existing rows get what a restarted agent assumed until now: no token, interrupt, no grace.

-- +goose Up
ALTER TABLE runs ADD COLUMN token_hash BLOB NOT NULL DEFAULT x'';
ALTER TABLE leases ADD COLUMN disconnect_policy TEXT NOT NULL DEFAULT 'interrupt';
ALTER TABLE leases ADD COLUMN grace INTEGER NOT NULL DEFAULT 0;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
