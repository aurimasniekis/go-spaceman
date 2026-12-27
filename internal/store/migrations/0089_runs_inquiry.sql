-- 0089_runs_inquiry: the run kind 'inquiry' (ADR-0130). Nothing starts such a run yet.
--
-- runs is rebuilt to allow the kind (SQLite cannot alter a CHECK constraint); every column, in its order, and every index
-- stays as it was. ix_runs_inquiry is new: every launch looks for an inquiry run that has its instance or session.
-- Nine tables reference runs, most with ON DELETE CASCADE, so foreign keys are off while the table is replaced, as in
-- 0080 and 0086. The writer pool has one connection, so the foreign-key pragma below applies to the
-- statements that follow. The kinds of limit_waits, account_switches, event_waits and role_templates stay as they are: an
-- inquiry run is never parked, moved to another account or waiting for an event, and no role has the kind.
--
-- Without goose's transaction the version row is written after the COMMIT below, so a stop between the two makes the next
-- start run this migration again. Keep it to statements that can run twice.

-- +goose NO TRANSACTION
-- +goose Up
PRAGMA foreign_keys = OFF;

BEGIN;

CREATE TABLE runs_new (
  id             TEXT PRIMARY KEY,
  space_id       TEXT NOT NULL REFERENCES spaces (id),
  node_id        TEXT NOT NULL REFERENCES nodes (id),
  generation     INTEGER NOT NULL,
  kind           TEXT NOT NULL CHECK (kind IN ('control', 'worker', 'kb', 'dreamer', 'diagnostic', 'inquiry')),
  role           TEXT NOT NULL,
  harness        TEXT NOT NULL CHECK (harness IN ('claude-code', 'codex')),
  instance_id    TEXT NOT NULL,
  session_id     TEXT NOT NULL DEFAULT '',
  desired        TEXT NOT NULL CHECK (desired IN ('running', 'stopped')),
  observed       TEXT NOT NULL CHECK (observed IN ('pending', 'starting', 'running', 'stopping', 'exited', 'failed', 'lost', 'unknown')),
  terminal_id    TEXT NOT NULL DEFAULT '',
  core_id        TEXT NOT NULL DEFAULT '',
  identity       TEXT NOT NULL DEFAULT '',
  pid            INTEGER NOT NULL DEFAULT 0,
  exit_code      INTEGER,
  end_reason     TEXT NOT NULL DEFAULT '',
  error          TEXT NOT NULL DEFAULT '',
  status         TEXT NOT NULL DEFAULT '',
  status_kind    TEXT NOT NULL DEFAULT '',
  turn           INTEGER NOT NULL DEFAULT 0,
  adopted        INTEGER NOT NULL DEFAULT 0,
  launch_json    TEXT NOT NULL,
  manifest_json  TEXT NOT NULL DEFAULT '{}',
  version        INTEGER NOT NULL DEFAULT 1,
  created_at     INTEGER NOT NULL,
  created_by     TEXT NOT NULL,
  started_at     INTEGER,
  ended_at       INTEGER,
  observed_at    INTEGER,
  updated_at     INTEGER NOT NULL,
  recording_deleted_at INTEGER,
  terminal_cols  INTEGER CHECK (terminal_cols IS NULL OR terminal_cols BETWEEN 40 AND 400),
  terminal_rows  INTEGER CHECK ((terminal_rows IS NULL) = (terminal_cols IS NULL) AND (terminal_rows IS NULL OR terminal_rows BETWEEN 10 AND 200)),
  harness_version   TEXT NOT NULL DEFAULT '',
  harness_requested TEXT NOT NULL DEFAULT '',
  harness_fallback  TEXT NOT NULL DEFAULT '',
  limit_kind     TEXT NOT NULL DEFAULT '',
  limit_resets_at INTEGER,
  limit_since    INTEGER,
  failure        TEXT NOT NULL DEFAULT '',
  failure_at     INTEGER,
  failure_since  INTEGER,
  failure_retries INTEGER NOT NULL DEFAULT 0,
  turn_ended_at  INTEGER,
  account_refused INTEGER NOT NULL DEFAULT 0 CHECK (account_refused IN (0, 1)),
  worked         INTEGER NOT NULL DEFAULT 0 CHECK (worked IN (0, 1))
) STRICT, WITHOUT ROWID;

INSERT INTO runs_new (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, desired, observed, terminal_id, core_id, identity, pid,
  exit_code, end_reason, error, status, status_kind, turn, adopted, launch_json, manifest_json, version, created_at, created_by, started_at, ended_at,
  observed_at, updated_at, recording_deleted_at, terminal_cols, terminal_rows, harness_version, harness_requested, harness_fallback, limit_kind,
  limit_resets_at, limit_since, failure, failure_at, failure_since, failure_retries, turn_ended_at, account_refused, worked)
SELECT id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, desired, observed, terminal_id, core_id, identity, pid,
  exit_code, end_reason, error, status, status_kind, turn, adopted, launch_json, manifest_json, version, created_at, created_by, started_at, ended_at,
  observed_at, updated_at, recording_deleted_at, terminal_cols, terminal_rows, harness_version, harness_requested, harness_fallback, limit_kind,
  limit_resets_at, limit_since, failure, failure_at, failure_since, failure_retries, turn_ended_at, account_refused, worked
FROM runs;

DROP TABLE runs;
ALTER TABLE runs_new RENAME TO runs;

CREATE INDEX ix_runs_space ON runs (space_id, created_at);
CREATE INDEX ix_runs_node_active ON runs (node_id, desired, observed);
CREATE UNIQUE INDEX ux_runs_one_control ON runs (space_id)
  WHERE kind = 'control' AND (desired = 'running' OR observed IN ('pending', 'starting', 'running', 'stopping', 'unknown'));
CREATE INDEX ix_runs_space_ended ON runs (space_id, ended_at) WHERE ended_at IS NOT NULL;
CREATE INDEX ix_runs_observed_live ON runs (observed) WHERE observed IN ('starting', 'running', 'stopping');
CREATE INDEX ix_runs_failure_retry ON runs (failure_at) WHERE failure IN ('overloaded', 'server_error');
CREATE INDEX ix_runs_instance ON runs (space_id, instance_id, created_at DESC, id DESC);
CREATE INDEX ix_runs_inquiry ON runs (instance_id, session_id) WHERE kind = 'inquiry';

COMMIT;

PRAGMA foreign_keys = ON;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
