-- 0078_event_waits (ADR-0123, part 1): what SpaceMan last saw of a CI object or pull request per space (event_facts) and
-- the repositories seen through an account-wide subscription (event_wait_coverage). The waits themselves come later.
-- Both are written by ingestion and pruned by retention (facts after 72 hours, coverage after 30 days).

-- +goose Up
CREATE TABLE event_facts (
  space_id        TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  repository      TEXT NOT NULL,
  kind            TEXT NOT NULL,                    -- workflow_run, check_suite, pull_request, pull_request_review
  object_key      TEXT NOT NULL,                    -- run id, suite id, PR number, review id
  head_sha        TEXT NOT NULL DEFAULT '',
  name            TEXT NOT NULL DEFAULT '',
  path            TEXT NOT NULL DEFAULT '',
  pull_requests   TEXT NOT NULL DEFAULT '[]',
  status          TEXT NOT NULL DEFAULT '',
  conclusion      TEXT NOT NULL DEFAULT '',
  attempt         INTEGER NOT NULL DEFAULT 0,
  pr_state        TEXT NOT NULL DEFAULT '',         -- open, closed, merged (pull_request)
  html_url        TEXT NOT NULL DEFAULT '',
  subscription_id TEXT NOT NULL,
  event_id        TEXT NOT NULL,
  inbox_item_id   TEXT NOT NULL DEFAULT '',
  received_at     INTEGER NOT NULL,                 -- central's clock: the event's first delivery to the space
  PRIMARY KEY (space_id, kind, repository, object_key)
) STRICT, WITHOUT ROWID;
CREATE INDEX ix_event_facts_sha ON event_facts (space_id, repository, head_sha);
CREATE INDEX ix_event_facts_received ON event_facts (received_at);

CREATE TABLE event_wait_coverage (
  space_id        TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  subscription_id TEXT NOT NULL,
  repository      TEXT NOT NULL,
  seen_at         INTEGER NOT NULL,
  PRIMARY KEY (space_id, subscription_id, repository)
) STRICT, WITHOUT ROWID;
CREATE INDEX ix_event_wait_coverage_seen ON event_wait_coverage (seen_at);

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
