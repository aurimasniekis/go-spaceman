-- 0075_scoped_grants: scoped API token grants and own-item reads (ADR-0117).
-- role_grants.permissions narrows a grant to some permissions of its role: a comma-separated, sorted list of
-- "object:action" names, '' for the whole role (every existing grant). Only API token grants carry one; the service
-- validates it and the authorization engine loads a list that does not validate as no grant at all.
-- inbox_items.source_token_id is the API token an operator item was filed with ('' for a session, and for every
-- existing item), so inbox:read_own tells two tokens of the same user apart.

-- +goose Up
ALTER TABLE role_grants ADD COLUMN permissions TEXT NOT NULL DEFAULT '';
ALTER TABLE inbox_items ADD COLUMN source_token_id TEXT NOT NULL DEFAULT '';
CREATE INDEX ix_inbox_source_token ON inbox_items (source_token_id, space_id, received_at DESC, id DESC) WHERE source_token_id <> '';

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
