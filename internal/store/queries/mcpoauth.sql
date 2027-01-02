-- The store of the MCP endpoint's OAuth connections (ADR-0135).

-- name: PutMCPOAuthClient :exec
INSERT OR REPLACE INTO mcp_oauth_clients (id, name, uri, redirect_uris, scopes, no_refresh, created_at, last_used_at, auth_method,
  secret_digest, old_secret_digest, old_secret_expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetMCPOAuthClient :one
SELECT * FROM mcp_oauth_clients WHERE id = ?;

-- name: CountUnusedMCPOAuthClients :one
SELECT count(*) FROM mcp_oauth_clients WHERE last_used_at IS NULL;

-- name: EvictUnusedMCPOAuthClients :exec
DELETE FROM mcp_oauth_clients WHERE id IN (
  SELECT c.id FROM mcp_oauth_clients c WHERE c.last_used_at IS NULL ORDER BY c.created_at, c.id LIMIT sqlc.arg(n));

-- name: RotateMCPOAuthClientSecret :execrows
UPDATE mcp_oauth_clients SET old_secret_digest = CASE WHEN sqlc.narg(old_expires_at) IS NULL THEN NULL ELSE secret_digest END,
  old_secret_expires_at = sqlc.narg(old_expires_at), secret_digest = sqlc.arg(digest) WHERE id = sqlc.arg(id);

-- name: MarkMCPOAuthClientUsed :execrows
UPDATE mcp_oauth_clients SET last_used_at = ? WHERE id = ?;

-- name: CountLiveMCPOAuthRequests :one
SELECT count(*) FROM mcp_oauth_requests WHERE expires_at > ?;

-- name: CountUserMCPOAuthRequests :one
SELECT count(*) FROM mcp_oauth_requests WHERE user_id = sqlc.arg(user_id) AND expires_at > sqlc.arg(now);

-- name: PutMCPOAuthRequest :exec
INSERT INTO mcp_oauth_requests (digest, client_id, client_name, client_uri, client_source, no_refresh, redirect_uri, state, code_challenge,
  scopes, resource, created_at, expires_at, user_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetMCPOAuthRequest :one
SELECT * FROM mcp_oauth_requests WHERE digest = ?;

-- name: TakeMCPOAuthRequest :one
DELETE FROM mcp_oauth_requests WHERE digest = ? RETURNING *;

-- name: PutMCPOAuthCode :exec
INSERT INTO mcp_oauth_codes (digest, grant_id, client_id, redirect_uri, code_challenge, created_at, expires_at, used_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetMCPOAuthCode :one
SELECT * FROM mcp_oauth_codes WHERE digest = ?;

-- name: UseMCPOAuthCode :exec
UPDATE mcp_oauth_codes SET used_at = ? WHERE digest = ? AND used_at IS NULL;

-- name: PutMCPOAuthGrant :exec
INSERT OR REPLACE INTO mcp_oauth_grants (id, client_id, client_name, user_id, resource, scopes, no_refresh, created_at, expires_at, revoked_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetMCPOAuthGrant :one
SELECT * FROM mcp_oauth_grants WHERE id = ?;

-- name: RevokeMCPOAuthGrant :execrows
UPDATE mcp_oauth_grants SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL;

-- name: ListUnrevokedMCPOAuthGrants :many
SELECT * FROM mcp_oauth_grants WHERE user_id = ? AND revoked_at IS NULL ORDER BY created_at DESC, id DESC;

-- name: PutMCPOAuthToken :exec
INSERT INTO mcp_oauth_tokens (digest, id, kind, grant_id, created_at, expires_at, used_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: GetMCPOAuthToken :one
SELECT * FROM mcp_oauth_tokens WHERE digest = ?;

-- name: UseMCPOAuthRefreshToken :execrows
UPDATE mcp_oauth_tokens SET used_at = ? WHERE id = ? AND used_at IS NULL;

-- name: CountMCPOAuthTokensByID :one
SELECT count(*) FROM mcp_oauth_tokens WHERE id = ?;

-- name: PurgeMCPOAuthRequests :exec
DELETE FROM mcp_oauth_requests WHERE expires_at < ?;

-- name: PurgeMCPOAuthCodes :exec
DELETE FROM mcp_oauth_codes WHERE expires_at < ?;

-- name: PurgeMCPOAuthTokens :exec
DELETE FROM mcp_oauth_tokens WHERE expires_at < ?;

-- name: PurgeMCPOAuthGrants :exec
DELETE FROM mcp_oauth_grants WHERE expires_at < sqlc.arg(before) OR revoked_at < sqlc.arg(before);
