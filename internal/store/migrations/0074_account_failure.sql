-- 0074_account_failure: an account-level StopFailure class holds the account and moves the run (ADR-0111).
--   usage_limits.kind    the account classes of Claude Code's StopFailure hook (authentication_failed,
--                        oauth_org_not_allowed, account_on_hold, billing_error) join the usage-limit kinds: a run that
--                        stops with one holds its account as a limit does, with no reset and no probe.
--   usage_limits.source  'stop_failure' joins the sources: the hold came from a run's StopFailure class.
--   account_switches.cause 'account_failure' joins the causes: a run moved off an account that refused it.
-- Both tables are rebuilt to widen their CHECKs; nothing references either by foreign key.
--   runs.failure_at       when the run's current failure class was stored (NULL: none). A transient class
--                         (overloaded, server_error) left idle this long gets one retry prompt.
--   runs.failure_since    when the current episode of transient failures began (NULL: none); a finished turn ends it.
--   runs.failure_retries  the retry prompts sent in the current episode; a finished turn resets it.
--   runs.turn_ended_at    when central stored the run's latest finished turn (its turn counter advanced; NULL: none).
--                         A turn counts as finished without a failure only when the next turn starts at least a
--                         settle time later with no class stored (ordered evidence, ADR-0111).
--   runs.account_refused  1 once the run stored an account-level class: its own turns never prove the account works.

-- +goose Up
CREATE TABLE usage_limits_new (
  id                  TEXT PRIMARY KEY,
  space_id            TEXT NOT NULL REFERENCES spaces (id) ON DELETE CASCADE,
  scope               TEXT NOT NULL CHECK (scope IN ('account', 'gateway')),
  account_id          TEXT NOT NULL DEFAULT '',
  gateway_ref         TEXT NOT NULL DEFAULT '',
  kind                TEXT NOT NULL CHECK (kind IN ('five_hour', 'seven_day', 'seven_day_opus', 'seven_day_sonnet', 'seven_day_overage_included', 'overage',
                        'gateway_quota', 'gateway_budget', 'unknown',
                        'authentication_failed', 'oauth_org_not_allowed', 'account_on_hold', 'billing_error')),
  resets_at           INTEGER,
  check_at            INTEGER,
  source              TEXT NOT NULL CHECK (source IN ('transcript', 'quota_board', 'budget_status', 'operator', 'stop_failure')),
  first_run_id        TEXT NOT NULL DEFAULT '',
  seen_at             INTEGER NOT NULL,
  cleared_at          INTEGER,
  cleared_by          TEXT NOT NULL DEFAULT '',
  notified_control_at INTEGER,
  notified_humans_at  INTEGER,
  version             INTEGER NOT NULL DEFAULT 1,
  created_at          INTEGER NOT NULL,
  updated_at          INTEGER NOT NULL,
  CHECK ((scope = 'account' AND account_id <> '' AND gateway_ref = '') OR (scope = 'gateway' AND gateway_ref <> '' AND account_id = ''))
) STRICT, WITHOUT ROWID;

INSERT INTO usage_limits_new (id, space_id, scope, account_id, gateway_ref, kind, resets_at, check_at, source, first_run_id, seen_at, cleared_at,
  cleared_by, notified_control_at, notified_humans_at, version, created_at, updated_at)
SELECT id, space_id, scope, account_id, gateway_ref, kind, resets_at, check_at, source, first_run_id, seen_at, cleared_at,
  cleared_by, notified_control_at, notified_humans_at, version, created_at, updated_at
FROM usage_limits;

DROP TABLE usage_limits;
ALTER TABLE usage_limits_new RENAME TO usage_limits;

CREATE UNIQUE INDEX ux_usage_limits_open ON usage_limits (space_id, scope, account_id, gateway_ref, kind) WHERE cleared_at IS NULL;
CREATE INDEX ix_usage_limits_account_open ON usage_limits (account_id) WHERE cleared_at IS NULL AND scope = 'account';
CREATE INDEX ix_usage_limits_gateway_open ON usage_limits (gateway_ref) WHERE cleared_at IS NULL AND scope = 'gateway';
CREATE INDEX ix_usage_limits_space ON usage_limits (space_id, seen_at);
CREATE INDEX ix_usage_limits_due ON usage_limits (resets_at) WHERE cleared_at IS NULL;
CREATE INDEX ix_usage_limits_check ON usage_limits (check_at) WHERE cleared_at IS NULL;
CREATE INDEX ix_usage_limits_cleared ON usage_limits (cleared_at) WHERE cleared_at IS NOT NULL;

CREATE TABLE account_switches_new (
  id                TEXT PRIMARY KEY,
  space_id          TEXT NOT NULL REFERENCES spaces (id) ON DELETE CASCADE,
  instance_id       TEXT NOT NULL,
  role              TEXT NOT NULL,
  run_kind          TEXT NOT NULL CHECK (run_kind IN ('control', 'worker', 'kb', 'dreamer', 'diagnostic')),
  harness           TEXT NOT NULL CHECK (harness IN ('claude-code', 'codex')),
  from_run_id       TEXT NOT NULL,
  new_run_id        TEXT NOT NULL DEFAULT '',
  from_account_id   TEXT NOT NULL,
  to_account_id     TEXT NOT NULL DEFAULT '',
  cause             TEXT NOT NULL CHECK (cause IN ('usage_limit', 'operator', 'switch_back', 'account_failure')),
  limit_kind        TEXT NOT NULL,
  limit_resets_at   INTEGER,
  limit_since       INTEGER,
  usage_limit_id    TEXT NOT NULL DEFAULT '',
  limit_wait_id     TEXT NOT NULL DEFAULT '',
  state             TEXT NOT NULL CHECK (state IN ('pending', 'parked', 'resumed', 'succeeded', 'failed', 'fell_back', 'cancelled')),
  reason            TEXT NOT NULL DEFAULT '',
  armed_until       INTEGER,
  version           INTEGER NOT NULL DEFAULT 1,
  created_at        INTEGER NOT NULL,
  updated_at        INTEGER NOT NULL,
  origin_account_id TEXT NOT NULL DEFAULT ''
) STRICT, WITHOUT ROWID;

INSERT INTO account_switches_new (id, space_id, instance_id, role, run_kind, harness, from_run_id, new_run_id, from_account_id, to_account_id,
  cause, limit_kind, limit_resets_at, limit_since, usage_limit_id, limit_wait_id, state, reason, armed_until, version, created_at, updated_at,
  origin_account_id)
SELECT id, space_id, instance_id, role, run_kind, harness, from_run_id, new_run_id, from_account_id, to_account_id,
  cause, limit_kind, limit_resets_at, limit_since, usage_limit_id, limit_wait_id, state, reason, armed_until, version, created_at, updated_at,
  origin_account_id
FROM account_switches;

DROP TABLE account_switches;
ALTER TABLE account_switches_new RENAME TO account_switches;

CREATE UNIQUE INDEX ux_account_switches_active ON account_switches (space_id, instance_id) WHERE state IN ('pending', 'parked', 'resumed');
CREATE INDEX ix_account_switches_space ON account_switches (space_id, created_at);
CREATE INDEX ix_account_switches_instance ON account_switches (space_id, instance_id, created_at);
CREATE INDEX ix_account_switches_from_run ON account_switches (from_run_id);
CREATE INDEX ix_account_switches_new_run ON account_switches (new_run_id) WHERE new_run_id <> '';
CREATE INDEX ix_account_switches_to_account ON account_switches (to_account_id, created_at);
CREATE INDEX ix_account_switches_armed ON account_switches (armed_until) WHERE state = 'pending';
CREATE INDEX ix_account_switches_finished ON account_switches (state, updated_at);

ALTER TABLE runs ADD COLUMN failure_at INTEGER;
ALTER TABLE runs ADD COLUMN failure_since INTEGER;
ALTER TABLE runs ADD COLUMN failure_retries INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN turn_ended_at INTEGER;
ALTER TABLE runs ADD COLUMN account_refused INTEGER NOT NULL DEFAULT 0 CHECK (account_refused IN (0, 1));
-- The retry job reads the runs idle at a transient class.
CREATE INDEX ix_runs_failure_retry ON runs (failure_at) WHERE failure IN ('overloaded', 'server_error');

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
