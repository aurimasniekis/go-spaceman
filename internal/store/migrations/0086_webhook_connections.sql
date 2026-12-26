-- 0086_webhook_connections: a second kind of event connection, for GitLab events by webhook (ADR-0129, planned: no service
-- or endpoint uses it yet). Its other tables are in 0087.
--
-- event_connections is rebuilt to allow the kind 'gitlab_webhook' (SQLite cannot alter a CHECK constraint) and gets an
-- owning space: NULL is the installation, which owns every existing connection. event_subscriptions references it and
-- has child tables that cascade, so foreign keys are off while the table is replaced, as in 0080. The writer pool has one
-- connection, so the foreign-key pragma below applies to the statements that follow.
--
-- Without goose's transaction the version row is written after the COMMIT below, so a stop between the two makes the next
-- start run this migration again. Keep it to statements that can run twice: a CREATE TABLE of a table that stays, or an
-- ADD COLUMN, would then stop central from starting.

-- +goose NO TRANSACTION
-- +goose Up
PRAGMA foreign_keys = OFF;

BEGIN;

CREATE TABLE event_connections_new (
  id          TEXT PRIMARY KEY,
  name        TEXT NOT NULL UNIQUE,
  kind        TEXT NOT NULL CHECK (kind IN ('pulse', 'gitlab_webhook')),
  -- pulse: the NATS address. gitlab_webhook: the address of the GitLab the events come from.
  url         TEXT NOT NULL,
  -- pulse: .creds content sealed with the keyring (purpose credential); never returned by the API. gitlab_webhook: empty,
  -- its secrets are in webhook_sources.
  creds_enc   BLOB NOT NULL,
  client_id   TEXT NOT NULL,
  ca_pem      TEXT NOT NULL DEFAULT '',
  stream      TEXT NOT NULL DEFAULT 'EVENTS',
  enabled     INTEGER NOT NULL DEFAULT 1,
  version     INTEGER NOT NULL DEFAULT 1,
  created_at  INTEGER NOT NULL,
  created_by  TEXT NOT NULL,
  updated_at  INTEGER NOT NULL,
  -- The space that owns a webhook source, which goes with the space. NULL: the installation. Pulse connections are
  -- always the installation's.
  space_id    TEXT REFERENCES spaces (id) ON DELETE CASCADE,
  CHECK (space_id IS NULL OR kind = 'gitlab_webhook')
) STRICT, WITHOUT ROWID;

INSERT INTO event_connections_new (id, name, kind, url, creds_enc, client_id, ca_pem, stream, enabled, version, created_at, created_by, updated_at)
SELECT id, name, kind, url, creds_enc, client_id, ca_pem, stream, enabled, version, created_at, created_by, updated_at FROM event_connections;

DROP TABLE event_connections;
ALTER TABLE event_connections_new RENAME TO event_connections;

CREATE INDEX ix_event_connections_space ON event_connections (space_id) WHERE space_id IS NOT NULL;

COMMIT;

PRAGMA foreign_keys = ON;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
