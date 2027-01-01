-- 0104_attachment_uploads: open one-time upload URLs (ADR-0134).
--
-- A row is a URL that still works: taking it for an upload deletes it, in one statement, so it works once. Expired rows are
-- removed by the hourly clean-up. The secret is stored as its SHA-256 only. Who may upload is checked again when the URL is
-- used, so nothing here grants anything. Purging the space deletes its rows.

-- +goose Up
CREATE TABLE attachment_uploads (
  id           TEXT PRIMARY KEY,
  secret_hash  BLOB NOT NULL UNIQUE,
  space_id     TEXT NOT NULL REFERENCES spaces (id) ON DELETE CASCADE,
  user_id      TEXT NOT NULL,
  token_id     TEXT NOT NULL CHECK (token_id <> ''),
  -- The entry point the URL was made through, for the audit: 'mcp_endpoint', or empty for the API itself.
  channel      TEXT NOT NULL DEFAULT '',
  name         TEXT NOT NULL,
  size         INTEGER NOT NULL CHECK (size >= 0),
  -- What the caller said about the content; empty: nothing.
  content_type TEXT NOT NULL DEFAULT '',
  sha256       TEXT NOT NULL DEFAULT '',
  created_at   INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

CREATE INDEX ix_attachment_uploads_token ON attachment_uploads (token_id, expires_at);
CREATE INDEX ix_attachment_uploads_space ON attachment_uploads (space_id);
CREATE INDEX ix_attachment_uploads_expires ON attachment_uploads (expires_at);

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
