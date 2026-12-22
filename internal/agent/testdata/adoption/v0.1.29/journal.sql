PRAGMA application_id = 0;
PRAGMA user_version = 0;
CREATE TABLE commands (
  id              TEXT PRIMARY KEY,
  kind            TEXT NOT NULL,
  space_id        TEXT NOT NULL,
  run_id          TEXT NOT NULL DEFAULT '',
  generation      INTEGER NOT NULL,
  idempotency_key TEXT NOT NULL UNIQUE,
  state           TEXT NOT NULL CHECK (state IN ('received', 'done', 'rejected')),
  reason          TEXT NOT NULL DEFAULT '',
  received_at     INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
CREATE TABLE dream_pending (
  run_id    TEXT NOT NULL,
  config_id TEXT NOT NULL,
  path      TEXT NOT NULL,
  offset    INTEGER NOT NULL,
  PRIMARY KEY (run_id, path)
) STRICT, WITHOUT ROWID;
CREATE TABLE dream_positions (
  config_id  TEXT NOT NULL,
  path       TEXT NOT NULL,
  offset     INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (config_id, path)
) STRICT, WITHOUT ROWID;
CREATE TABLE goose_db_version (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		version_id INTEGER NOT NULL,
		is_applied INTEGER NOT NULL,
		tstamp TIMESTAMP DEFAULT (datetime('now'))
	);
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (1, 0, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (10, 9, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (11, 10, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (12, 11, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (2, 1, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (3, 2, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (4, 3, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (5, 4, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (6, 5, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (7, 6, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (8, 7, 1, '2026-12-22 16:31:39');
INSERT INTO goose_db_version (id, version_id, is_applied, tstamp) VALUES (9, 8, 1, '2026-12-22 16:31:39');
CREATE TABLE leases (
  space_id    TEXT PRIMARY KEY,
  generation  INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL,
  workdir     TEXT NOT NULL,
  updated_at  INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
INSERT INTO leases (space_id, generation, expires_at, workdir, updated_at) VALUES ('spc_00000000000000000000000001', 3, 1767323105000000, 'golden', 1767323045000000);
CREATE TABLE memory_sync (
  space_id           TEXT NOT NULL,
  role               TEXT NOT NULL,
  acked              TEXT NOT NULL DEFAULT '',
  last_ack_at        INTEGER,
  last_checkpoint_at INTEGER,
  retries            INTEGER NOT NULL DEFAULT 0,
  conflicts          INTEGER NOT NULL DEFAULT 0,
  last_error         TEXT NOT NULL DEFAULT '',
  updated_at         INTEGER NOT NULL, conflict_folders TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (space_id, role)
) STRICT, WITHOUT ROWID;
INSERT INTO memory_sync (space_id, role, acked, last_ack_at, last_checkpoint_at, retries, conflicts, last_error, updated_at, conflict_folders) VALUES ('spc_00000000000000000000000001', 'implementor', '', NULL, 1767323045000000, 0, 0, '', 1767323045000000, '');
CREATE TABLE relocation_results (
  command_id    TEXT PRIMARY KEY,
  relocation_id TEXT NOT NULL,
  kind          TEXT NOT NULL,
  report_json   TEXT NOT NULL,
  created_at    INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
CREATE TABLE role_renames (
  rename_id   TEXT PRIMARY KEY,
  space_id    TEXT NOT NULL,
  from_role   TEXT NOT NULL,
  to_role     TEXT NOT NULL,
  state       TEXT NOT NULL CHECK (state IN ('pending', 'moving', 'done', 'dropped')),
  result      TEXT NOT NULL DEFAULT '',
  message     TEXT NOT NULL DEFAULT '',
  acked       INTEGER NOT NULL DEFAULT 0,
  reported_at INTEGER,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
CREATE TABLE runs (
  run_id        TEXT PRIMARY KEY,
  space_id      TEXT NOT NULL,
  generation    INTEGER NOT NULL,
  kind          TEXT NOT NULL,
  role          TEXT NOT NULL,
  harness       TEXT NOT NULL,
  instance_id   TEXT NOT NULL,
  terminal_name TEXT NOT NULL UNIQUE,
  terminal_id   TEXT NOT NULL DEFAULT '',
  core_id       TEXT NOT NULL DEFAULT '',
  identity      TEXT NOT NULL DEFAULT '',
  pid           INTEGER NOT NULL DEFAULT 0,
  desired       TEXT NOT NULL CHECK (desired IN ('running', 'stopped')),
  state         TEXT NOT NULL,
  exit_code     INTEGER,
  reason        TEXT NOT NULL DEFAULT '',
  error         TEXT NOT NULL DEFAULT '',
  session_id    TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL DEFAULT '',
  status_kind   TEXT NOT NULL DEFAULT '',
  turn          INTEGER NOT NULL DEFAULT 0,
  adopted       INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
, harness_version TEXT NOT NULL DEFAULT '', harness_path TEXT NOT NULL DEFAULT '', harness_requested TEXT NOT NULL DEFAULT '', harness_fallback TEXT NOT NULL DEFAULT '', limit_kind TEXT NOT NULL DEFAULT '', limit_resets_at INTEGER, limit_since INTEGER, limit_offset INTEGER NOT NULL DEFAULT 0) STRICT, WITHOUT ROWID;
INSERT INTO runs (run_id, space_id, generation, kind, role, harness, instance_id, terminal_name, terminal_id, core_id, identity, pid, desired, state, exit_code, reason, error, session_id, status, status_kind, turn, adopted, created_at, updated_at, harness_version, harness_path, harness_requested, harness_fallback, limit_kind, limit_resets_at, limit_since, limit_offset) VALUES ('run_00000000000000000000000001', 'spc_00000000000000000000000001', 3, 'worker', 'implementor', 'claude-code', 'ins_00000000000000000000000001', 'r-00000000000000000000000001', 't2', 'fakecore', 'fakecore/t2/2026-12-22T16:31:39.32002896Z', 1002, 'running', 'running', NULL, '', '', '5fa48d26-c73a-4c08-9889-1408b51f1b88', 'working', '', 0, 0, 1767323045000000, 1767323045000000, '', '', '', '', '', NULL, NULL, 0);
INSERT INTO runs (run_id, space_id, generation, kind, role, harness, instance_id, terminal_name, terminal_id, core_id, identity, pid, desired, state, exit_code, reason, error, session_id, status, status_kind, turn, adopted, created_at, updated_at, harness_version, harness_path, harness_requested, harness_fallback, limit_kind, limit_resets_at, limit_since, limit_offset) VALUES ('run_00000000000000000000000002', 'spc_00000000000000000000000001', 3, 'worker', 'implementor', 'codex', 'ins_00000000000000000000000002', 'r-00000000000000000000000002', 't3', 'fakecore', 'fakecore/t3/2026-12-22T16:31:39.409413734Z', 1003, 'running', 'running', NULL, '', '', '', 'working', '', 0, 0, 1767323045000000, 1767323045000000, '', '', '', '', '', NULL, NULL, 0);
INSERT INTO runs (run_id, space_id, generation, kind, role, harness, instance_id, terminal_name, terminal_id, core_id, identity, pid, desired, state, exit_code, reason, error, session_id, status, status_kind, turn, adopted, created_at, updated_at, harness_version, harness_path, harness_requested, harness_fallback, limit_kind, limit_resets_at, limit_since, limit_offset) VALUES ('run_00000000000000000000000003', 'spc_00000000000000000000000001', 3, 'worker', 'implementor', 'claude-code', 'ins_00000000000000000000000003', 'r-00000000000000000000000003', 't4', 'fakecore', 'fakecore/t4/2026-12-22T16:31:39.509625364Z', 1004, 'stopped', 'exited', 129, 'killed', '', '167f6be3-8134-422a-a45b-9b0f0f517220', 'working', '', 0, 0, 1767323045000000, 1767323045000000, '', '', '', '', '', NULL, NULL, 0);
CREATE TABLE space_workdirs (
  space_id   TEXT PRIMARY KEY,
  workdir    TEXT NOT NULL,
  updated_at INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
INSERT INTO space_workdirs (space_id, workdir, updated_at) VALUES ('spc_00000000000000000000000001', 'golden', 1767323045000000);
CREATE TABLE store_space_probe (
  id   INTEGER PRIMARY KEY CHECK (id = 1),
  data BLOB NOT NULL
) STRICT;
CREATE TABLE transcript_uploads (
  run_id     TEXT PRIMARY KEY,
  path       TEXT NOT NULL,
  size       INTEGER NOT NULL,
  sha256     TEXT NOT NULL,
  truncated  INTEGER NOT NULL DEFAULT 0,
  next       INTEGER NOT NULL DEFAULT 0,
  done       INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
CREATE TABLE usage_finals (
  run_id      TEXT PRIMARY KEY,
  report_json TEXT NOT NULL,
  attempts    INTEGER NOT NULL DEFAULT 0,
  next_at     INTEGER NOT NULL,
  acked       INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
INSERT INTO usage_finals (run_id, report_json, attempts, next_at, acked, created_at, updated_at) VALUES ('run_00000000000000000000000003', '{"run_id":"run_00000000000000000000000003","source":"unavailable","models":[],"final":true,"note":"no transcript found for the run''s session"}', 0, 1767323045000000, 0, 1767323045000000, 1767323045000000);
CREATE INDEX ix_runs_harness_updated ON runs (harness, updated_at);
CREATE INDEX ix_runs_space ON runs (space_id);
CREATE INDEX role_renames_space ON role_renames (space_id, state);
