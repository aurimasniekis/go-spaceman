-- 0086_webhook_sources: webhook sources, a second kind of event connection, for GitLab events (ADR-0129, planned: no
-- service or endpoint uses these tables yet).
--
-- event_connections is rebuilt to allow the kind 'gitlab_webhook' (SQLite cannot alter a CHECK constraint) and gets an
-- owning space: NULL is the installation, which owns every existing connection. event_subscriptions references it and
-- has child tables that cascade, so foreign keys are off while the table is replaced, as in 0025 and 0080. The writer
-- pool has one connection, so the foreign-key pragma below applies to the statements that follow.
--
-- webhook_sources             what only a webhook source has: its endpoint, authentication mode and sealed secrets.
-- webhook_grants              the projects and groups of an installation source that a space may see. No row, no event.
-- webhook_deliveries          one row per accepted message, committed before the sender gets its 200; kept 30 days.
-- webhook_delivery_targets    one row per message and subscription: each subscription has its own position and retries.
-- event_subscriptions.include_confidential
--                             off for every existing subscription; ingestion is to enforce it (decision 8).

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

CREATE TABLE webhook_sources (
  connection_id          TEXT PRIMARY KEY REFERENCES event_connections (id) ON DELETE CASCADE,
  -- The unguessable part of the endpoint's path.
  hook_id                TEXT NOT NULL UNIQUE CHECK (length(hook_id) >= 22),
  -- The source's part of an event's subject. It stays when the source is renamed, so subscriptions keep matching.
  source_key             TEXT NOT NULL UNIQUE CHECK (source_key <> ''),
  auth_mode              TEXT NOT NULL CHECK (auth_mode IN ('signing', 'secret_token')),
  -- Two slots, both sealed with the keyring (purpose credential) and bound to the source, not to the slot, so a rotation
  -- moves the ciphertext. The previous secret is valid until previous_secret_until and always of the same mode.
  secret_enc             BLOB NOT NULL CHECK (length(secret_enc) > 0),
  secret_set_at          INTEGER NOT NULL,
  previous_secret_enc    BLOB CHECK (length(previous_secret_enc) > 0),
  previous_secret_until  INTEGER,
  -- JSON lists; empty: no restriction.
  allowed_projects_json  TEXT NOT NULL DEFAULT '[]',
  allowed_addresses_json TEXT NOT NULL DEFAULT '[]',
  -- The last verified event; NULL while the source waits for its first one.
  last_event_at          INTEGER,
  CHECK ((previous_secret_enc IS NULL) = (previous_secret_until IS NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE webhook_grants (
  id            TEXT PRIMARY KEY,
  connection_id TEXT NOT NULL REFERENCES webhook_sources (connection_id) ON DELETE CASCADE,
  space_id      TEXT NOT NULL REFERENCES spaces (id) ON DELETE CASCADE,
  -- A project (group/project) or, with a slash at the end, a group with its subgroups (group/). GitLab compares paths
  -- without regard to case and allows ASCII only.
  path          TEXT NOT NULL COLLATE NOCASE CHECK (path <> ''),
  -- Optional, for a project only: a grant pinned to GitLab's project ID does not pass to a new project that takes over
  -- the path.
  project_id    INTEGER,
  created_at    INTEGER NOT NULL,
  created_by    TEXT NOT NULL,
  UNIQUE (connection_id, space_id, path),
  CHECK (project_id IS NULL OR substr(path, -1) <> '/')
) STRICT, WITHOUT ROWID;

CREATE INDEX ix_webhook_grants_space ON webhook_grants (space_id);

-- A rowid table, because a body can be 1 MiB. The body is the last column, so reading the others does not read it.
CREATE TABLE webhook_deliveries (
  -- The event ID that processing deduplicates on; every row has its own.
  id            TEXT PRIMARY KEY NOT NULL,
  connection_id TEXT NOT NULL REFERENCES webhook_sources (connection_id) ON DELETE CASCADE,
  id_kind       TEXT NOT NULL CHECK (id_kind IN ('webhook_id', 'idempotency_key', 'body_hash')),
  -- The ID from the header, NULL for a sender that gives none. NULLs are distinct, so the UNIQUE below holds for header
  -- IDs only.
  message_id    TEXT CHECK (length(message_id) BETWEEN 1 AND 128),
  -- SHA-256, only for a sender that gives no ID. Not unique: the same body is a repeat for 10 minutes only.
  body_hash     BLOB CHECK (length(body_hash) = 32),
  subject       TEXT NOT NULL,
  event         TEXT NOT NULL,
  action        TEXT NOT NULL DEFAULT '',
  project_path  TEXT NOT NULL DEFAULT '',
  project_id    INTEGER,
  confidential  INTEGER NOT NULL DEFAULT 0 CHECK (confidential IN (0, 1)),
  -- 1: no grant covered the event when it was received (listed for installation administrators only).
  unmatched     INTEGER NOT NULL DEFAULT 0 CHECK (unmatched IN (0, 1)),
  received_at   INTEGER NOT NULL,
  body_bytes    INTEGER NOT NULL DEFAULT 0,
  -- The cleaned event; NULL once every target is finished, or when there is none.
  body          BLOB,
  UNIQUE (connection_id, id_kind, message_id),
  CHECK ((id_kind = 'body_hash') = (message_id IS NULL)),
  CHECK ((id_kind = 'body_hash') = (body_hash IS NOT NULL))
) STRICT;

CREATE INDEX ix_webhook_deliveries_hash ON webhook_deliveries (connection_id, body_hash, received_at) WHERE body_hash IS NOT NULL;
CREATE INDEX ix_webhook_deliveries_source ON webhook_deliveries (connection_id, received_at DESC);
CREATE INDEX ix_webhook_deliveries_received ON webhook_deliveries (received_at);
CREATE INDEX ix_webhook_deliveries_stored ON webhook_deliveries (body_bytes) WHERE body IS NOT NULL;

CREATE TABLE webhook_delivery_targets (
  delivery_id     TEXT NOT NULL REFERENCES webhook_deliveries (id) ON DELETE CASCADE,
  subscription_id TEXT NOT NULL REFERENCES event_subscriptions (id) ON DELETE CASCADE,
  -- Copies for the budgets per source and space; they never change for a subscription.
  connection_id   TEXT NOT NULL,
  space_id        TEXT NOT NULL,
  state           TEXT NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'done', 'expired')),
  -- The subscription's order, and the start of the time it may wait: a repeat can add a target to an older message.
  queued_at       INTEGER NOT NULL,
  body_bytes      INTEGER NOT NULL DEFAULT 0,
  attempts        INTEGER NOT NULL DEFAULT 0,
  next_attempt_at INTEGER,
  finished_at     INTEGER,
  detail          TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (delivery_id, subscription_id),
  CHECK ((state = 'waiting') = (finished_at IS NULL))
) STRICT, WITHOUT ROWID;

CREATE INDEX ix_webhook_targets_sub ON webhook_delivery_targets (subscription_id, state, queued_at, body_bytes);
CREATE INDEX ix_webhook_targets_budget ON webhook_delivery_targets (connection_id, space_id, subscription_id, body_bytes) WHERE state = 'waiting';
CREATE INDEX ix_webhook_targets_space ON webhook_delivery_targets (space_id, subscription_id, body_bytes) WHERE state = 'waiting';

ALTER TABLE event_subscriptions ADD COLUMN include_confidential INTEGER NOT NULL DEFAULT 0 CHECK (include_confidential IN (0, 1));

COMMIT;

PRAGMA foreign_keys = ON;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
