-- 0101_restored_space_nodes: every node's report after a restore is kept, not only the highest (ADR-0037, amended), so one
-- node's wrong generation can't hide another node's. dismissed marks a report that a person, or a relocation that carried
-- or replaced that folder, has dealt with; only a later lease generation from the node shows it again.

-- +goose Up
CREATE TABLE restored_space_nodes (
  space_id   TEXT NOT NULL REFERENCES restored_spaces (space_id) ON DELETE CASCADE,
  node_id    TEXT NOT NULL,
  generation INTEGER NOT NULL,
  dismissed  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (space_id, node_id)
) STRICT, WITHOUT ROWID;
INSERT INTO restored_space_nodes (space_id, node_id, generation)
  SELECT space_id, node_id, node_generation FROM restored_spaces WHERE node_id <> '';
ALTER TABLE restored_spaces DROP COLUMN node_id;
ALTER TABLE restored_spaces DROP COLUMN node_generation;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
