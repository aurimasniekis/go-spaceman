-- 0105_mcp_oauth: connections of MCP clients made with OAuth (ADR-0135).
--
-- A connection is one api_tokens row, marked by mcp_client_id, with ordinary role grants. It has no secret of its own: the
-- client holds access and refresh tokens, which are rows here, and the grant they belong to has the ID of that api_tokens
-- row. So a connection keeps its token ID while its tokens rotate, and approvals bound to that ID stay valid.
--
-- Every code, token and request handle is stored as a keyed MAC only. Nothing refers to other tables by foreign key: a
-- connection is ended by revoking its api_tokens row, which also revokes the grant, in one transaction. Expired rows are
-- removed by the hourly clean-up, and a restore from a backup ends every connection.

-- +goose Up
-- The OAuth client a token row is the connection of; empty for every other token.
ALTER TABLE api_tokens ADD COLUMN mcp_client_id TEXT NOT NULL DEFAULT '';
CREATE INDEX ix_api_tokens_mcp_client ON api_tokens (user_id, created_at) WHERE mcp_client_id <> '';

-- Registered clients. SpaceMan's clients come from the configuration and their metadata documents, so this stays empty;
-- the library's store contract needs it.
CREATE TABLE mcp_oauth_clients (
  id                    TEXT PRIMARY KEY,
  name                  TEXT NOT NULL,
  uri                   TEXT NOT NULL DEFAULT '',
  redirect_uris         TEXT NOT NULL CHECK (json_valid(redirect_uris)),
  scopes                TEXT NOT NULL DEFAULT '',
  no_refresh            INTEGER NOT NULL DEFAULT 0 CHECK (no_refresh IN (0, 1)),
  created_at            INTEGER NOT NULL,
  last_used_at          INTEGER,
  auth_method           TEXT NOT NULL DEFAULT '',
  secret_digest         BLOB,
  old_secret_digest     BLOB,
  old_secret_expires_at INTEGER
) STRICT, WITHOUT ROWID;

-- Authorization requests waiting for the signed-in user's decision.
CREATE TABLE mcp_oauth_requests (
  digest         BLOB PRIMARY KEY,
  client_id      TEXT NOT NULL,
  client_name    TEXT NOT NULL,
  client_uri     TEXT NOT NULL,
  client_source  TEXT NOT NULL,
  no_refresh     INTEGER NOT NULL CHECK (no_refresh IN (0, 1)),
  redirect_uri   TEXT NOT NULL,
  state          TEXT NOT NULL,
  code_challenge TEXT NOT NULL,
  scopes         TEXT NOT NULL,
  resource       TEXT NOT NULL,
  created_at     INTEGER NOT NULL,
  expires_at     INTEGER NOT NULL,
  -- Who opened it: waiting requests are limited per user.
  user_id        TEXT NOT NULL DEFAULT ''
) STRICT, WITHOUT ROWID;
CREATE INDEX ix_mcp_oauth_requests_expires ON mcp_oauth_requests (expires_at);

CREATE TABLE mcp_oauth_grants (
  id            TEXT PRIMARY KEY,
  client_id     TEXT NOT NULL,
  client_name   TEXT NOT NULL,
  user_id       TEXT NOT NULL,
  resource      TEXT NOT NULL,
  scopes        TEXT NOT NULL,
  no_refresh    INTEGER NOT NULL CHECK (no_refresh IN (0, 1)),
  created_at    INTEGER NOT NULL,
  -- NULL: no end date.
  expires_at    INTEGER,
  revoked_at    INTEGER
) STRICT, WITHOUT ROWID;
CREATE INDEX ix_mcp_oauth_grants_user ON mcp_oauth_grants (user_id, created_at);

-- Authorization codes. A used one is kept until the clean-up, so that a second use is recognised.
CREATE TABLE mcp_oauth_codes (
  digest         BLOB PRIMARY KEY,
  grant_id       TEXT NOT NULL,
  client_id      TEXT NOT NULL,
  redirect_uri   TEXT NOT NULL,
  code_challenge TEXT NOT NULL,
  created_at     INTEGER NOT NULL,
  expires_at     INTEGER NOT NULL,
  used_at        INTEGER
) STRICT, WITHOUT ROWID;
CREATE INDEX ix_mcp_oauth_codes_expires ON mcp_oauth_codes (expires_at);

-- Access and refresh tokens. A used refresh token is kept until the clean-up, so that its reuse is recognised.
CREATE TABLE mcp_oauth_tokens (
  digest     BLOB PRIMARY KEY,
  id         TEXT NOT NULL UNIQUE,
  kind       TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
  grant_id   TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER
) STRICT, WITHOUT ROWID;
CREATE INDEX ix_mcp_oauth_tokens_expires ON mcp_oauth_tokens (expires_at);

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
