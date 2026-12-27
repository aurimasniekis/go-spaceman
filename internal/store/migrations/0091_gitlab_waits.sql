-- 0091_gitlab_waits (ADR-0123, ADR-0129): event waits for GitLab pipelines and merge requests.
--
-- source                 the key of the webhook source a fact or a coverage row came from, empty for Pulse; part of the key, so
--                        equal project paths and IDs of two sources never overwrite or resolve each other (ADR-0129 decision 13).
-- event_facts.state_at   when GitLab says the object reached the stored state (a pipeline's finished_at, a merge request's
--                        updated_at), 0 when unknown: GitLab pipelines have no attempt number to order events by.
-- event_waits.kind       two more kinds.
-- A primary key or a CHECK cannot be changed in place, so the three tables are rebuilt; nothing references them.

-- +goose Up
CREATE TABLE event_facts_new (
  space_id        TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  repository      TEXT NOT NULL,
  kind            TEXT NOT NULL,
  object_key      TEXT NOT NULL,
  source          TEXT NOT NULL DEFAULT '',
  head_sha        TEXT NOT NULL DEFAULT '',
  name            TEXT NOT NULL DEFAULT '',
  path            TEXT NOT NULL DEFAULT '',
  pull_requests   TEXT NOT NULL DEFAULT '[]',
  status          TEXT NOT NULL DEFAULT '',
  conclusion      TEXT NOT NULL DEFAULT '',
  attempt         INTEGER NOT NULL DEFAULT 0,
  state_at        INTEGER NOT NULL DEFAULT 0,
  pr_state        TEXT NOT NULL DEFAULT '',
  html_url        TEXT NOT NULL DEFAULT '',
  subscription_id TEXT NOT NULL,
  event_id        TEXT NOT NULL,
  inbox_item_id   TEXT NOT NULL DEFAULT '',
  received_at     INTEGER NOT NULL,
  PRIMARY KEY (space_id, kind, repository, object_key, source)
) STRICT, WITHOUT ROWID;
INSERT INTO event_facts_new (space_id, repository, kind, object_key, head_sha, name, path, pull_requests, status, conclusion, attempt,
  pr_state, html_url, subscription_id, event_id, inbox_item_id, received_at)
SELECT space_id, repository, kind, object_key, head_sha, name, path, pull_requests, status, conclusion, attempt,
  pr_state, html_url, subscription_id, event_id, inbox_item_id, received_at
FROM event_facts;
DROP TABLE event_facts;
ALTER TABLE event_facts_new RENAME TO event_facts;
CREATE INDEX ix_event_facts_sha ON event_facts (space_id, repository, head_sha);
CREATE INDEX ix_event_facts_received ON event_facts (received_at);

CREATE TABLE event_wait_coverage_new (
  space_id        TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  subscription_id TEXT NOT NULL,
  source          TEXT NOT NULL DEFAULT '',
  repository      TEXT NOT NULL,
  seen_at         INTEGER NOT NULL,
  PRIMARY KEY (space_id, subscription_id, repository, source)
) STRICT, WITHOUT ROWID;
INSERT INTO event_wait_coverage_new (space_id, subscription_id, repository, seen_at)
SELECT space_id, subscription_id, repository, seen_at FROM event_wait_coverage;
DROP TABLE event_wait_coverage;
ALTER TABLE event_wait_coverage_new RENAME TO event_wait_coverage;
CREATE INDEX ix_event_wait_coverage_seen ON event_wait_coverage (seen_at);

CREATE TABLE event_waits_new (
  id             TEXT PRIMARY KEY,
  space_id       TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  instance_id    TEXT NOT NULL,
  created_run_id TEXT NOT NULL,
  run_kind       TEXT NOT NULL CHECK (run_kind IN ('control', 'worker', 'kb', 'dreamer', 'diagnostic')),
  kind           TEXT NOT NULL CHECK (kind IN ('workflow_run', 'check_suite', 'pull_request', 'pull_request_review', 'event',
                   'gitlab_pipeline', 'gitlab_merge_request')),
  repository     TEXT NOT NULL DEFAULT '',
  matcher_json   TEXT NOT NULL,
  matcher_hash   TEXT NOT NULL,
  covered_by     TEXT NOT NULL DEFAULT '[]',
  note           TEXT NOT NULL DEFAULT '',
  lookback       INTEGER NOT NULL,
  after_attempts TEXT NOT NULL DEFAULT '{}',
  progress_json  TEXT NOT NULL DEFAULT '{}',
  deadline       INTEGER NOT NULL,
  state          TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'matched', 'timed_out', 'uncovered', 'cancelled', 'error')),
  outcome_json   TEXT NOT NULL DEFAULT '{}',
  end_reason     TEXT NOT NULL DEFAULT '',
  message_id     TEXT NOT NULL DEFAULT '',
  created_by     TEXT NOT NULL,
  created_at     INTEGER NOT NULL,
  resolved_at    INTEGER,
  version        INTEGER NOT NULL DEFAULT 1
) STRICT;
INSERT INTO event_waits_new (id, space_id, instance_id, created_run_id, run_kind, kind, repository, matcher_json, matcher_hash,
  covered_by, note, lookback, after_attempts, progress_json, deadline, state, outcome_json, end_reason, message_id, created_by,
  created_at, resolved_at, version)
SELECT id, space_id, instance_id, created_run_id, run_kind, kind, repository, matcher_json, matcher_hash,
  covered_by, note, lookback, after_attempts, progress_json, deadline, state, outcome_json, end_reason, message_id, created_by,
  created_at, resolved_at, version
FROM event_waits;
DROP TABLE event_waits;
ALTER TABLE event_waits_new RENAME TO event_waits;
CREATE INDEX ix_event_waits_match ON event_waits (space_id, repository, kind) WHERE state = 'open';
CREATE INDEX ix_event_waits_deadline ON event_waits (deadline) WHERE state = 'open';
CREATE INDEX ix_event_waits_instance ON event_waits (space_id, instance_id, state);
CREATE INDEX ix_event_waits_resolved ON event_waits (resolved_at) WHERE resolved_at IS NOT NULL;
CREATE UNIQUE INDEX ux_event_waits_same ON event_waits (space_id, instance_id, matcher_hash) WHERE state = 'open';

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
