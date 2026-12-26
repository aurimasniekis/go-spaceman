-- 0084_merged_pull_requests (ADR-0107 decision 10): the head commits of merged pull requests, from the pull request events a
-- space receives. Event facts go after 72 hours and worktrees are cleaned up much later, so the heads are kept apart, for
-- a year (retention). host and repository come from the event and are lower case. A row alone never removes a worktree: the
-- node also asks the repository's configured remote for the pull request's head.

-- +goose Up
CREATE TABLE merged_pull_requests (
  space_id    TEXT NOT NULL REFERENCES spaces(id) ON DELETE CASCADE,
  host        TEXT NOT NULL,
  repository  TEXT NOT NULL,
  head_sha    TEXT NOT NULL,
  number      INTEGER NOT NULL,
  recorded_at INTEGER NOT NULL,                     -- central's clock: when the row was first written
  PRIMARY KEY (space_id, host, repository, head_sha, number)
) STRICT, WITHOUT ROWID;
CREATE INDEX ix_merged_pull_requests_recorded ON merged_pull_requests (recorded_at);

-- The merges of the last 72 hours are still known as facts. The host is what stands before /<repository>/pull/<number>.
-- recorded_at is the time of this migration, not of the event: a worktree refused before the upgrade, when the merge did
-- not count yet, must be asked again, and only a merge recorded after its refusal makes it so.
INSERT OR IGNORE INTO merged_pull_requests (space_id, host, repository, head_sha, number, recorded_at)
SELECT space_id, lower(substr(html_url, 9, length(html_url) - 8 - length('/' || repository || '/pull/' || object_key))),
  lower(repository), lower(head_sha), CAST(object_key AS INTEGER), CAST(unixepoch('now', 'subsec') * 1000000 AS INTEGER)
FROM event_facts
WHERE kind = 'pull_request' AND pr_state = 'merged' AND length(head_sha) IN (40, 64)
  AND lower(html_url) LIKE 'https://_%'
  AND lower(substr(html_url, -length('/' || repository || '/pull/' || object_key))) = lower('/' || repository || '/pull/' || object_key)
  AND instr(substr(html_url, 9, length(html_url) - 8 - length('/' || repository || '/pull/' || object_key)), '/') = 0
  AND length(html_url) > 8 + length('/' || repository || '/pull/' || object_key);

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
