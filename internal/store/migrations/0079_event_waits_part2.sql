-- 0079_event_waits_part2 (ADR-0123, part 2): the durable event waits agents create. A wait belongs to the agent instance,
-- is matched by ingestion against event_facts (0078) and resolved once (matched, timed_out, uncovered, cancelled, error)
-- with a version check. Resolved waits are deleted by retention after 30 days; space purge cascades.

-- +goose Up
CREATE TABLE event_waits (
  id             TEXT PRIMARY KEY,                                   -- ewt_…
  space_id       TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  instance_id    TEXT NOT NULL,                                      -- the owner; results go to it (or to control)
  created_run_id TEXT NOT NULL,                                      -- the run that asked (UI and audit only)
  run_kind       TEXT NOT NULL CHECK (run_kind IN ('control', 'worker', 'kb', 'dreamer', 'diagnostic')),
  kind           TEXT NOT NULL CHECK (kind IN ('workflow_run', 'check_suite', 'pull_request', 'pull_request_review', 'event')),
  repository     TEXT NOT NULL DEFAULT '',                           -- lower case owner/name; '' for the event kind
  matcher_json   TEXT NOT NULL,
  matcher_hash   TEXT NOT NULL,
  covered_by     TEXT NOT NULL DEFAULT '[]',                         -- subscription IDs that covered it
  note           TEXT NOT NULL DEFAULT '',
  lookback       INTEGER NOT NULL,                                   -- 1 for pinned and terminal-PR matchers without fresh
  after_attempts TEXT NOT NULL DEFAULT '{}',                         -- fresh: run id -> attempt known at creation
  progress_json  TEXT NOT NULL DEFAULT '{}',                         -- workflows: per entry, the completion that satisfied it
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
CREATE INDEX ix_event_waits_match ON event_waits (space_id, repository, kind) WHERE state = 'open';
CREATE INDEX ix_event_waits_deadline ON event_waits (deadline) WHERE state = 'open';
CREATE INDEX ix_event_waits_instance ON event_waits (space_id, instance_id, state);
CREATE INDEX ix_event_waits_resolved ON event_waits (resolved_at) WHERE resolved_at IS NOT NULL;
CREATE UNIQUE INDEX ux_event_waits_same ON event_waits (space_id, instance_id, matcher_hash) WHERE state = 'open';

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
