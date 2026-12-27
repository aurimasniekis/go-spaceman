-- 0098_restored_spaces: what central learns after a restore about where a space was (ADR-0037, amended; ADR-0031).
--
-- One row per space of the last applied restore. generation is the space's lease generation in the backup. node_id and
-- node_generation are the latest lease from before the restore, but after the backup, that a node reported: its folder of
-- the space holds newer work than the backup knows of. Empty until a node reports one, and again when the folder is
-- gone or a relocation carried or replaced it.

-- +goose Up
CREATE TABLE restored_spaces (
  space_id        TEXT PRIMARY KEY REFERENCES spaces (id) ON DELETE CASCADE,
  generation      INTEGER NOT NULL,
  node_id         TEXT NOT NULL DEFAULT '',
  node_generation INTEGER NOT NULL DEFAULT 0
) STRICT, WITHOUT ROWID;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
