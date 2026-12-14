-- 0080_human_questions: the built-in human action type 'questions' (several questions answered in one action).
--
-- human_actions and human_policies are rebuilt to allow the new type (SQLite cannot alter a CHECK constraint), the way
-- 0013 did. The writer pool has one connection, so the foreign-key pragma below applies to the statements that follow.

-- +goose NO TRANSACTION
-- +goose Up
PRAGMA foreign_keys = OFF;

BEGIN;

CREATE TABLE human_actions_new (
  id                TEXT PRIMARY KEY,
  space_id          TEXT NOT NULL REFERENCES spaces (id) ON DELETE CASCADE,
  type              TEXT NOT NULL CHECK (type IN ('question', 'approval', 'todo', 'message', 'questions', 'custom')),
  type_version      INTEGER NOT NULL DEFAULT 1,
  type_version_id   TEXT NOT NULL DEFAULT '',
  type_slug         TEXT NOT NULL DEFAULT '',
  title             TEXT NOT NULL,
  body              TEXT NOT NULL DEFAULT '',
  request_json      TEXT NOT NULL DEFAULT '{}',
  requester_kind    TEXT NOT NULL CHECK (requester_kind IN ('agent', 'operator', 'system')),
  requester_id      TEXT NOT NULL DEFAULT '',
  requester_role    TEXT NOT NULL DEFAULT '',
  requester_run     TEXT NOT NULL DEFAULT '',
  requester_session TEXT NOT NULL DEFAULT '',
  requester_label   TEXT NOT NULL DEFAULT '',
  task_id           TEXT NOT NULL DEFAULT '',
  inbox_item_id     TEXT NOT NULL DEFAULT '',
  correlation_id    TEXT NOT NULL DEFAULT '',
  dedup_key         TEXT NOT NULL DEFAULT '',
  blocks_task       INTEGER NOT NULL DEFAULT 0,
  priority          TEXT NOT NULL DEFAULT 'normal' CHECK (priority IN ('low', 'normal', 'high', 'urgent')),
  rank              INTEGER NOT NULL,
  due_at            INTEGER,
  expires_at        INTEGER,
  assignee          TEXT NOT NULL DEFAULT '',
  status            TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'in_progress', 'resolved', 'cancelled', 'expired')),
  outcome           TEXT NOT NULL DEFAULT '',
  response_json     TEXT NOT NULL DEFAULT '{}',
  responded_by      TEXT NOT NULL DEFAULT '',
  responded_at      INTEGER,
  status_reason     TEXT NOT NULL DEFAULT '',
  follow_up_of      TEXT NOT NULL DEFAULT '',
  created_at        INTEGER NOT NULL,
  created_by        TEXT NOT NULL,
  updated_at        INTEGER NOT NULL,
  version           INTEGER NOT NULL DEFAULT 1
, reminder_count INTEGER NOT NULL DEFAULT 0, reminded_at INTEGER, next_reminder_at INTEGER, escalate_at INTEGER, escalated_at INTEGER, escalated_from TEXT NOT NULL DEFAULT '') STRICT, WITHOUT ROWID;

INSERT INTO human_actions_new (id, space_id, type, type_version, type_version_id, type_slug, title, body, request_json, requester_kind, requester_id, requester_role, requester_run, requester_session, requester_label, task_id, inbox_item_id, correlation_id, dedup_key, blocks_task, priority, rank, due_at, expires_at, assignee, status, outcome, response_json, responded_by, responded_at, status_reason, follow_up_of, created_at, created_by, updated_at, version, reminder_count, reminded_at, next_reminder_at, escalate_at, escalated_at, escalated_from)
SELECT id, space_id, type, type_version, type_version_id, type_slug, title, body, request_json, requester_kind, requester_id, requester_role, requester_run, requester_session, requester_label, task_id, inbox_item_id, correlation_id, dedup_key, blocks_task, priority, rank, due_at, expires_at, assignee, status, outcome, response_json, responded_by, responded_at, status_reason, follow_up_of, created_at, created_by, updated_at, version, reminder_count, reminded_at, next_reminder_at, escalate_at, escalated_at, escalated_from FROM human_actions;

DROP TABLE human_actions;
ALTER TABLE human_actions_new RENAME TO human_actions;

CREATE INDEX ix_human_space_rank ON human_actions (space_id, status, rank);;
CREATE INDEX ix_human_status ON human_actions (status, space_id);;
CREATE INDEX ix_human_expiry ON human_actions (expires_at) WHERE expires_at IS NOT NULL AND status IN ('open', 'in_progress');;
CREATE UNIQUE INDEX ux_human_dedup ON human_actions (space_id, dedup_key) WHERE dedup_key <> '';;
CREATE INDEX ix_human_reminder ON human_actions (next_reminder_at) WHERE next_reminder_at IS NOT NULL AND status IN ('open', 'in_progress');;
CREATE INDEX ix_human_escalate ON human_actions (escalate_at) WHERE escalate_at IS NOT NULL AND status IN ('open', 'in_progress');;
CREATE INDEX ix_human_requester_created ON human_actions (requester_run, created_at) WHERE requester_run <> '';;
CREATE INDEX ix_human_space_created ON human_actions (space_id, created_at);;
CREATE INDEX ix_human_actions_space_updated ON human_actions (space_id, status, updated_at);;

CREATE TABLE human_policies_new (
  id                     TEXT PRIMARY KEY,
  space_id               TEXT REFERENCES spaces (id) ON DELETE CASCADE,
  action_type            TEXT NOT NULL CHECK (action_type IN ('all', 'question', 'approval', 'todo', 'message', 'questions', 'custom')),
  remind_after_minutes   INTEGER NOT NULL DEFAULT 0,
  remind_every_minutes   INTEGER NOT NULL DEFAULT 0,
  max_reminders          INTEGER NOT NULL DEFAULT 1,
  escalate_after_minutes INTEGER NOT NULL DEFAULT 0,
  escalate_priority      TEXT NOT NULL DEFAULT '' CHECK (escalate_priority IN ('', 'high', 'urgent')),
  escalate_assignee      TEXT NOT NULL DEFAULT '',
  requester_ended        TEXT NOT NULL DEFAULT 'reroute' CHECK (requester_ended IN ('reroute', 'next_launch')),
  hold_minutes           INTEGER NOT NULL DEFAULT 60,
  successor_role         TEXT NOT NULL DEFAULT '',
  wake_idle              INTEGER NOT NULL DEFAULT 1,
  rate_per_run_hour      INTEGER NOT NULL DEFAULT 30,
  rate_per_space_hour    INTEGER NOT NULL DEFAULT 300,
  created_at             INTEGER NOT NULL,
  created_by             TEXT NOT NULL,
  updated_at             INTEGER NOT NULL,
  updated_by             TEXT NOT NULL,
  version                INTEGER NOT NULL DEFAULT 1
, response_inbox TEXT NOT NULL DEFAULT 'off' CHECK (response_inbox IN ('off', 'routed', 'always'))) STRICT, WITHOUT ROWID;

INSERT INTO human_policies_new (id, space_id, action_type, remind_after_minutes, remind_every_minutes, max_reminders, escalate_after_minutes, escalate_priority, escalate_assignee, requester_ended, hold_minutes, successor_role, wake_idle, rate_per_run_hour, rate_per_space_hour, created_at, created_by, updated_at, updated_by, version, response_inbox)
SELECT id, space_id, action_type, remind_after_minutes, remind_every_minutes, max_reminders, escalate_after_minutes, escalate_priority, escalate_assignee, requester_ended, hold_minutes, successor_role, wake_idle, rate_per_run_hour, rate_per_space_hour, created_at, created_by, updated_at, updated_by, version, response_inbox FROM human_policies;

DROP TABLE human_policies;
ALTER TABLE human_policies_new RENAME TO human_policies;

CREATE UNIQUE INDEX ux_human_policies_default ON human_policies (action_type) WHERE space_id IS NULL;;
CREATE UNIQUE INDEX ux_human_policies_space ON human_policies (space_id, action_type) WHERE space_id IS NOT NULL;;

COMMIT;

PRAGMA foreign_keys = ON;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
