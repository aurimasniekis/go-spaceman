-- The highest generation of the leases the node had of a space (0: not known), kept after the lease is gone. The release of a
-- finished relocation (ADR-0037) works on the space's folder only when this is from before that relocation. A lease held now
-- is known; for a space without one nothing is assumed.

-- +goose Up
ALTER TABLE space_workdirs ADD COLUMN generation INTEGER NOT NULL DEFAULT 0;
UPDATE space_workdirs SET generation = coalesce((SELECT l.generation FROM leases l WHERE l.space_id = space_workdirs.space_id), 0);

-- +goose Down
ALTER TABLE space_workdirs DROP COLUMN generation;
