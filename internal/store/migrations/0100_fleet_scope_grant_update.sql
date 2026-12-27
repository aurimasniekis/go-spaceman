-- A replaced fleet-scope grant took the time and the administrator of the replacement, so who gave it first and when
-- was lost. granted_at and granted_by now stay, and the two new columns say who last wrote it. For a grant made before,
-- only the last write is known.

-- +goose Up
ALTER TABLE event_fleet_scope_grants ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE event_fleet_scope_grants ADD COLUMN updated_by TEXT NOT NULL DEFAULT '';
UPDATE event_fleet_scope_grants SET updated_at = granted_at, updated_by = granted_by;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
