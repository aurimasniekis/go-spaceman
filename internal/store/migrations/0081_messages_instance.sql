-- 0081_messages_instance: messages to an agent instance, and where a routed message came from (ADR-0123 §6.2, §9.3).
--   to_kind 'instance'  a message to an agent instance (to_id: its instance ID), read by whichever run of the instance is
--                       live, so a relaunch of the instance (limit-wait resume, account switch, switch-back, watchdog
--                       restart; a relocation never relaunches) moves nothing. SpaceMan writes them (event-wait results); an agent cannot
--                       address one.
--   routed_from         where a message was addressed before SpaceMan routed it on ('instance:<id>'; '' when never).
--   route_reason        why it was routed: instance_ended (the instance ended for good with the message unread).
-- The table is rebuilt to widen the to_kind CHECK; nothing references it by foreign key.

-- +goose Up
CREATE TABLE messages_new (
  id               TEXT PRIMARY KEY,
  space_id         TEXT NOT NULL REFERENCES spaces (id) ON DELETE CASCADE,
  from_kind        TEXT NOT NULL CHECK (from_kind IN ('run', 'operator', 'system')),
  from_id          TEXT NOT NULL DEFAULT '',
  from_label       TEXT NOT NULL DEFAULT '',
  to_kind          TEXT NOT NULL CHECK (to_kind IN ('run', 'role', 'control', 'operators', 'instance')),
  to_id            TEXT NOT NULL DEFAULT '',
  kind             TEXT NOT NULL CHECK (kind IN ('message', 'request', 'reply', 'notification')),
  subject          TEXT NOT NULL,
  body             TEXT NOT NULL DEFAULT '',
  correlation_id   TEXT NOT NULL DEFAULT '',
  reply_to         TEXT NOT NULL DEFAULT '',
  dedup_key        TEXT NOT NULL DEFAULT '',
  state            TEXT NOT NULL DEFAULT 'stored' CHECK (state IN ('stored', 'available', 'acknowledged', 'resolved')),
  available_at     INTEGER,
  delivered_via    TEXT NOT NULL DEFAULT '',
  notice_command   TEXT NOT NULL DEFAULT '',
  noticed_at       INTEGER,
  acknowledged_at  INTEGER,
  acknowledged_by  TEXT NOT NULL DEFAULT '',
  resolved_at      INTEGER,
  resolution       TEXT NOT NULL DEFAULT '',
  created_at       INTEGER NOT NULL,
  version          INTEGER NOT NULL DEFAULT 1,
  deliver_at       INTEGER,
  routed_from      TEXT NOT NULL DEFAULT '',
  route_reason     TEXT NOT NULL DEFAULT ''
) STRICT, WITHOUT ROWID;

INSERT INTO messages_new (id, space_id, from_kind, from_id, from_label, to_kind, to_id, kind, subject, body, correlation_id, reply_to, dedup_key,
  state, available_at, delivered_via, notice_command, noticed_at, acknowledged_at, acknowledged_by, resolved_at, resolution, created_at, version,
  deliver_at)
SELECT id, space_id, from_kind, from_id, from_label, to_kind, to_id, kind, subject, body, correlation_id, reply_to, dedup_key,
  state, available_at, delivered_via, notice_command, noticed_at, acknowledged_at, acknowledged_by, resolved_at, resolution, created_at, version,
  deliver_at
FROM messages;

DROP TABLE messages;
ALTER TABLE messages_new RENAME TO messages;

CREATE INDEX ix_messages_inbox ON messages (space_id, to_kind, to_id, state, created_at);
CREATE INDEX ix_messages_notice ON messages (notice_command) WHERE notice_command <> '';
CREATE UNIQUE INDEX ux_messages_dedup ON messages (space_id, from_kind, from_id, dedup_key) WHERE dedup_key <> '';
CREATE INDEX ix_messages_scheduled ON messages (deliver_at) WHERE deliver_at IS NOT NULL AND state = 'stored';
CREATE INDEX ix_messages_from ON messages (space_id, from_kind, from_id);

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
