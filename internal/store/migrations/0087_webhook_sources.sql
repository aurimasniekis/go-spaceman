-- 0087_webhook_sources: what the webhook sources of 0086 need besides their connection (ADR-0129).
-- An ordinary migration: goose commits it together with its version row.
--
-- webhook_sources             what only a webhook source has: its endpoint, authentication mode and sealed secrets.
-- webhook_grants              the projects and groups of an installation source that a space may see. No row, no event.
-- webhook_deliveries          one row per accepted message, committed before the sender gets its 200; kept 30 days.
-- webhook_project_events      when each project of a space's own source last sent an event.
-- webhook_delivery_targets    one row per message and subscription: each subscription has its own position and retries.
-- webhook_backlogs            running totals of the waiting targets, for the budgets.
-- event_subscriptions.include_confidential
--                             off for every existing subscription; ingestion enforces it (decision 8).

-- +goose Up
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
  -- Why SpaceMan itself disabled the source, such as a restore; empty: it did not. Enabling the source clears it.
  disabled_reason        TEXT NOT NULL DEFAULT '',
  -- The last verified event; NULL while the source waits for its first one.
  last_event_at          INTEGER,
  -- The size of the stored bodies of its messages, kept by the triggers below: the total over all sources has a limit.
  stored_bytes           INTEGER NOT NULL DEFAULT 0,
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

-- When each project of a space's own source last sent an event that is not confidential: what the space is told as the
-- source's last event, read for the projects it may see without reading the messages. Kept as long as the messages are.
CREATE TABLE webhook_project_events (
  connection_id TEXT NOT NULL REFERENCES webhook_sources (connection_id) ON DELETE CASCADE,
  project_path  TEXT NOT NULL COLLATE NOCASE CHECK (project_path <> ''),
  last_event_at INTEGER NOT NULL,
  PRIMARY KEY (connection_id, project_path)
) STRICT, WITHOUT ROWID;

CREATE INDEX ix_webhook_project_events_newest ON webhook_project_events (connection_id, last_event_at);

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
  -- The size of the stored body, so 0 once it has gone.
  body_bytes    INTEGER NOT NULL DEFAULT 0,
  -- The cleaned event; NULL once every target is finished, or when there is none.
  body          BLOB,
  UNIQUE (connection_id, id_kind, message_id),
  CHECK ((id_kind = 'body_hash') = (message_id IS NULL)),
  CHECK ((id_kind = 'body_hash') = (body_hash IS NOT NULL)),
  CHECK (body_bytes = coalesce(length(body), 0))
) STRICT;

CREATE INDEX ix_webhook_deliveries_hash ON webhook_deliveries (connection_id, body_hash, received_at) WHERE body_hash IS NOT NULL;
CREATE INDEX ix_webhook_deliveries_source ON webhook_deliveries (connection_id, received_at DESC);
-- A space's list, which leaves confidential events out, without reading past them.
CREATE INDEX ix_webhook_deliveries_visible ON webhook_deliveries (connection_id, received_at DESC) WHERE confidential = 0;
CREATE INDEX ix_webhook_deliveries_received ON webhook_deliveries (received_at);
CREATE INDEX ix_webhook_deliveries_unmatched ON webhook_deliveries (connection_id, received_at DESC) WHERE unmatched = 1;
CREATE INDEX ix_webhook_deliveries_stored ON webhook_deliveries (received_at) WHERE body IS NOT NULL;

CREATE TABLE webhook_delivery_targets (
  delivery_id     TEXT NOT NULL REFERENCES webhook_deliveries (id) ON DELETE CASCADE,
  subscription_id TEXT NOT NULL REFERENCES event_subscriptions (id) ON DELETE CASCADE,
  -- Copies for the budgets per source and space. Like the subscription, they never change.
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
-- A space's oldest waiting targets, which expire first when it is over its budget.
CREATE INDEX ix_webhook_targets_space ON webhook_delivery_targets (space_id, queued_at) WHERE state = 'waiting';

-- What waits per subscription. The budgets of a space and of a source are sums over its few rows, so checking them does
-- not get slower with the number of waiting messages.
CREATE TABLE webhook_backlogs (
  subscription_id TEXT PRIMARY KEY REFERENCES event_subscriptions (id) ON DELETE CASCADE,
  connection_id   TEXT NOT NULL,
  space_id        TEXT NOT NULL,
  events          INTEGER NOT NULL,
  body_bytes      INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

-- Triggers keep the two totals exact, because targets and deliveries also go by cascade, without a query of ours. A
-- migration that rebuilds one of these tables has to create its triggers again, and REPLACE on them would skip the delete
-- triggers.
-- +goose StatementBegin
CREATE TRIGGER tr_webhook_targets_insert AFTER INSERT ON webhook_delivery_targets WHEN NEW.state = 'waiting'
BEGIN
  INSERT INTO webhook_backlogs (subscription_id, connection_id, space_id, events, body_bytes)
  VALUES (NEW.subscription_id, NEW.connection_id, NEW.space_id, 1, NEW.body_bytes)
  ON CONFLICT (subscription_id) DO UPDATE SET events = events + 1, body_bytes = body_bytes + excluded.body_bytes;
END;
-- +goose StatementEnd

-- An expired target can wait again, with another body.
-- +goose StatementBegin
CREATE TRIGGER tr_webhook_targets_update AFTER UPDATE OF state, body_bytes ON webhook_delivery_targets
WHEN OLD.state = 'waiting' OR NEW.state = 'waiting'
BEGIN
  INSERT INTO webhook_backlogs (subscription_id, connection_id, space_id, events, body_bytes)
  VALUES (NEW.subscription_id, NEW.connection_id, NEW.space_id, 0, 0)
  ON CONFLICT (subscription_id) DO NOTHING;
  UPDATE webhook_backlogs SET events = events + (NEW.state = 'waiting') - (OLD.state = 'waiting'),
    body_bytes = body_bytes + iif(NEW.state = 'waiting', NEW.body_bytes, 0) - iif(OLD.state = 'waiting', OLD.body_bytes, 0)
  WHERE subscription_id = NEW.subscription_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tr_webhook_targets_delete AFTER DELETE ON webhook_delivery_targets WHEN OLD.state = 'waiting'
BEGIN
  UPDATE webhook_backlogs SET events = events - 1, body_bytes = body_bytes - OLD.body_bytes WHERE subscription_id = OLD.subscription_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tr_webhook_deliveries_insert AFTER INSERT ON webhook_deliveries WHEN NEW.body_bytes > 0
BEGIN
  UPDATE webhook_sources SET stored_bytes = stored_bytes + NEW.body_bytes WHERE connection_id = NEW.connection_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tr_webhook_deliveries_update AFTER UPDATE OF body_bytes ON webhook_deliveries WHEN NEW.body_bytes <> OLD.body_bytes
BEGIN
  UPDATE webhook_sources SET stored_bytes = stored_bytes + NEW.body_bytes - OLD.body_bytes WHERE connection_id = NEW.connection_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER tr_webhook_deliveries_delete AFTER DELETE ON webhook_deliveries WHEN OLD.body_bytes > 0
BEGIN
  UPDATE webhook_sources SET stored_bytes = stored_bytes - OLD.body_bytes WHERE connection_id = OLD.connection_id;
END;
-- +goose StatementEnd

ALTER TABLE event_subscriptions ADD COLUMN include_confidential INTEGER NOT NULL DEFAULT 0 CHECK (include_confidential IN (0, 1));

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
