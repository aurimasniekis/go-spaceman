-- 0088_inquiries: read-only inquiries from outside (ADR-0130). An ordinary migration.
--
-- inquiry_settings        what an installation administrator set for a space; no row means off.
-- inquiry_repositories    the repositories a space's inquiries may read, under a public label.
-- inquiries               one question and what became of it. The row outlives its text (30 days), for the limits.
-- inquiry_runs            every run an inquiry was given: at most two.
-- inquiry_revisions       the commit of each repository an inquiry is pinned to.
-- inquiry_reads           what was delivered to the model, recorded before it is delivered.
-- inquiry_account_blocks  accounts that may not serve inquiries until an installation administrator has looked.

-- +goose Up
CREATE TABLE inquiry_settings (
  space_id          TEXT PRIMARY KEY REFERENCES spaces (id) ON DELETE CASCADE,
  enabled           INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
  max_level         TEXT NOT NULL CHECK (max_level IN ('project_summary', 'documentation', 'technical_read_only')),
  review_mode       TEXT NOT NULL CHECK (review_mode IN ('held', 'every')),
  running_max       INTEGER NOT NULL CHECK (running_max > 0),
  unfinished_max    INTEGER NOT NULL CHECK (unfinished_max > 0),
  held_max          INTEGER NOT NULL CHECK (held_max > 0),
  held_token_max    INTEGER NOT NULL CHECK (held_token_max > 0),
  hourly_token_max  INTEGER NOT NULL CHECK (hourly_token_max > 0),
  daily_max         INTEGER NOT NULL CHECK (daily_max > 0),
  run_minutes       INTEGER NOT NULL CHECK (run_minutes > 0),
  open_minutes      INTEGER NOT NULL CHECK (open_minutes > 0),
  review_hours      INTEGER NOT NULL CHECK (review_hours > 0),
  reads_max         INTEGER NOT NULL CHECK (reads_max > 0),
  read_bytes_max    INTEGER NOT NULL CHECK (read_bytes_max > 0),
  -- The daily token allowance. It has no default and must be set before the switch is turned on.
  daily_tokens_max  INTEGER CHECK (daily_tokens_max > 0),
  extra_text        TEXT NOT NULL DEFAULT '',
  denied_paths_json TEXT NOT NULL DEFAULT '[]',
  -- Real names that don't hold an answer, besides the public labels.
  public_names_json TEXT NOT NULL DEFAULT '[]',
  link_hosts_json   TEXT NOT NULL DEFAULT '[]',
  model             TEXT NOT NULL DEFAULT '',
  version           INTEGER NOT NULL DEFAULT 1,
  updated_at        INTEGER NOT NULL,
  updated_by        TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE inquiry_repositories (
  space_id           TEXT NOT NULL REFERENCES spaces (id) ON DELETE CASCADE,
  repository_id      TEXT NOT NULL REFERENCES space_repositories (id) ON DELETE CASCADE,
  branch             TEXT NOT NULL CHECK (branch <> ''),
  public_label       TEXT NOT NULL CHECK (public_label <> ''),
  summary_paths_json TEXT NOT NULL DEFAULT '[]',
  PRIMARY KEY (space_id, repository_id),
  UNIQUE (space_id, public_label)
) STRICT, WITHOUT ROWID;

CREATE INDEX ix_inquiry_repositories_repository ON inquiry_repositories (repository_id);

CREATE TABLE inquiries (
  id               TEXT PRIMARY KEY,
  space_id         TEXT NOT NULL REFERENCES spaces (id) ON DELETE CASCADE,
  -- Who asked: a user, and the API token used ('' for a session). No foreign keys: the row stays when they go.
  user_id          TEXT NOT NULL,
  token_id         TEXT NOT NULL DEFAULT '',
  -- SHA-256 of the Idempotency-Key and of the request. Both are outside text, so only digests are kept. The request's
  -- is zeroed with the text: it would confirm a guess of a short question.
  key_hash         BLOB NOT NULL CHECK (length(key_hash) = 32),
  request_hash     BLOB NOT NULL CHECK (length(request_hash) = 32),
  -- The text, emptied 30 days after the inquiry ended (text_purged_at).
  question         TEXT NOT NULL,
  context          TEXT NOT NULL DEFAULT '',
  correlation_id   TEXT NOT NULL DEFAULT '',
  answer           TEXT NOT NULL DEFAULT '',
  evidence_json    TEXT NOT NULL DEFAULT '[]',
  scan_result      TEXT NOT NULL DEFAULT '',
  asked_level      TEXT NOT NULL CHECK (asked_level IN ('project_summary', 'documentation', 'technical_read_only')),
  level            TEXT NOT NULL CHECK (level IN ('project_summary', 'documentation', 'technical_read_only')),
  state            TEXT NOT NULL CHECK (state IN ('queued', 'running', 'awaiting_review', 'answered', 'declined', 'failed', 'expired', 'cancelled')),
  decline_reason   TEXT NOT NULL DEFAULT '' CHECK (decline_reason IN ('', 'out_of_scope', 'not_found', 'not_allowed', 'unclear', 'not_released')),
  failure_code     TEXT NOT NULL DEFAULT '' CHECK (failure_code IN ('', 'source_unavailable', 'run_failed', 'not_verified',
                     'account_unavailable', 'review_full', 'withdrawn', 'internal_error')),
  -- The current run ('' while queued), how many it has had, and the account of the current one.
  run_id           TEXT NOT NULL DEFAULT '',
  attempts         INTEGER NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 2),
  account_id       TEXT NOT NULL DEFAULT '',
  -- What the current run recorded. The first record is final.
  result_kind      TEXT NOT NULL DEFAULT '' CHECK (result_kind IN ('', 'answer', 'decline')),
  result_decline   TEXT NOT NULL DEFAULT '',
  -- The human action of a held answer.
  review_action_id TEXT NOT NULL DEFAULT '',
  -- When the inquiry expires: the time to start and finish, then the time for review.
  expires_at       INTEGER NOT NULL,
  -- When the current run is killed; 0 while not running.
  run_deadline_at  INTEGER NOT NULL DEFAULT 0,
  created_at       INTEGER NOT NULL,
  updated_at       INTEGER NOT NULL,
  finished_at      INTEGER NOT NULL DEFAULT 0,
  text_purged_at   INTEGER NOT NULL DEFAULT 0,
  version          INTEGER NOT NULL DEFAULT 1
) STRICT, WITHOUT ROWID;

CREATE UNIQUE INDEX ux_inquiries_key ON inquiries (space_id, user_id, token_id, key_hash);
CREATE INDEX ix_inquiries_space_created ON inquiries (space_id, created_at);
CREATE INDEX ix_inquiries_asker_created ON inquiries (user_id, token_id, created_at);
CREATE INDEX ix_inquiries_state ON inquiries (state, space_id);
CREATE INDEX ix_inquiries_unpurged ON inquiries (finished_at) WHERE finished_at > 0 AND text_purged_at = 0;

CREATE TABLE inquiry_runs (
  run_id     TEXT PRIMARY KEY,
  inquiry_id TEXT NOT NULL REFERENCES inquiries (id) ON DELETE CASCADE,
  attempt    INTEGER NOT NULL,
  account_id TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  -- When the run was given the question (inquiry_get); 0 if never. Without it the run's result is refused.
  fetched_at INTEGER NOT NULL DEFAULT 0,
  UNIQUE (inquiry_id, attempt)
) STRICT, WITHOUT ROWID;

CREATE TABLE inquiry_revisions (
  inquiry_id    TEXT NOT NULL REFERENCES inquiries (id) ON DELETE CASCADE,
  repository_id TEXT NOT NULL,
  commit_id     TEXT NOT NULL,
  PRIMARY KEY (inquiry_id, repository_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE inquiry_reads (
  inquiry_id    TEXT NOT NULL REFERENCES inquiries (id) ON DELETE CASCADE,
  seq           INTEGER NOT NULL,
  run_id        TEXT NOT NULL,
  kind          TEXT NOT NULL CHECK (kind IN ('file', 'search_match')),
  repository_id TEXT NOT NULL,
  path          TEXT NOT NULL,
  commit_id     TEXT NOT NULL,
  blob_id       TEXT NOT NULL,
  line_from     INTEGER NOT NULL,
  line_to       INTEGER NOT NULL,
  bytes         INTEGER NOT NULL,
  cited         INTEGER NOT NULL DEFAULT 0 CHECK (cited IN (0, 1)),
  created_at    INTEGER NOT NULL,
  PRIMARY KEY (inquiry_id, seq)
) STRICT, WITHOUT ROWID;

CREATE TABLE inquiry_account_blocks (
  account_id TEXT PRIMARY KEY,
  reason     TEXT NOT NULL,
  blocked_at INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
