-- Read-only inquiries from outside (ADR-0130).

-- name: GetInquirySettings :one
SELECT * FROM inquiry_settings WHERE space_id = ?;

-- name: UpsertInquirySettings :exec
INSERT INTO inquiry_settings (space_id, enabled, max_level, review_mode, running_max, unfinished_max, held_max, held_token_max,
  hourly_token_max, daily_max, run_minutes, open_minutes, review_hours, reads_max, read_bytes_max, daily_tokens_max, extra_text,
  denied_paths_json, public_names_json, link_hosts_json, model, version, updated_at, updated_by)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (space_id) DO UPDATE SET enabled = excluded.enabled, max_level = excluded.max_level, review_mode = excluded.review_mode,
  running_max = excluded.running_max, unfinished_max = excluded.unfinished_max, held_max = excluded.held_max,
  held_token_max = excluded.held_token_max, hourly_token_max = excluded.hourly_token_max, daily_max = excluded.daily_max,
  run_minutes = excluded.run_minutes, open_minutes = excluded.open_minutes, review_hours = excluded.review_hours,
  reads_max = excluded.reads_max, read_bytes_max = excluded.read_bytes_max, daily_tokens_max = excluded.daily_tokens_max,
  extra_text = excluded.extra_text, denied_paths_json = excluded.denied_paths_json, public_names_json = excluded.public_names_json,
  link_hosts_json = excluded.link_hosts_json, model = excluded.model, version = excluded.version, updated_at = excluded.updated_at,
  updated_by = excluded.updated_by;

-- name: ListInquiryRepositories :many
SELECT * FROM inquiry_repositories WHERE space_id = ? ORDER BY public_label;

-- name: InsertInquiryRepository :exec
INSERT INTO inquiry_repositories (space_id, repository_id, branch, public_label, summary_paths_json) VALUES (?, ?, ?, ?, ?);

-- name: DeleteInquiryRepositories :exec
DELETE FROM inquiry_repositories WHERE space_id = ?;

-- name: CountSpaceRepository :one
SELECT count(*) FROM space_repositories WHERE id = ? AND space_id = ?;

-- name: InsertInquiry :exec
INSERT INTO inquiries (id, space_id, user_id, token_id, key_hash, request_hash, question, context, correlation_id, asked_level, level,
  state, expires_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetInquiry :one
SELECT * FROM inquiries WHERE id = ?;

-- name: GetInquiryByKey :one
SELECT * FROM inquiries WHERE space_id = ? AND user_id = ? AND token_id = ? AND key_hash = ?;

-- name: UpdateInquiry :execrows
UPDATE inquiries SET level = sqlc.arg(level), state = sqlc.arg(state), decline_reason = sqlc.arg(decline_reason),
  failure_code = sqlc.arg(failure_code), run_id = sqlc.arg(run_id), attempts = sqlc.arg(attempts), account_id = sqlc.arg(account_id),
  result_kind = sqlc.arg(result_kind), result_decline = sqlc.arg(result_decline), answer = sqlc.arg(answer),
  evidence_json = sqlc.arg(evidence_json), scan_result = sqlc.arg(scan_result), review_action_id = sqlc.arg(review_action_id),
  expires_at = sqlc.arg(expires_at), run_deadline_at = sqlc.arg(run_deadline_at), updated_at = sqlc.arg(updated_at),
  finished_at = sqlc.arg(finished_at), version = version + 1
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version);

-- name: InsertInquiryRun :exec
INSERT INTO inquiry_runs (run_id, inquiry_id, attempt, account_id, started_at) VALUES (?, ?, ?, ?, ?);

-- name: MarkInquiryRunFetched :exec
UPDATE inquiry_runs SET fetched_at = sqlc.arg(now) WHERE run_id = sqlc.arg(run_id) AND inquiry_id = sqlc.arg(inquiry_id) AND fetched_at = 0;

-- name: CountFetchedInquiryRun :one
SELECT count(*) FROM inquiry_runs WHERE run_id = ? AND inquiry_id = ? AND fetched_at > 0;

-- name: MarkInquiryRunRecorded :exec
UPDATE inquiry_runs SET recorded_at = sqlc.arg(now) WHERE run_id = sqlc.arg(run_id) AND recorded_at = 0;

-- name: ListUnsettledInquiryRuns :many
-- Every inquiry run central has not finished with: those alive, those that ended since, and those that were never launched
-- (no run row). It reads only ix_inquiry_runs_unsettled, however many inquiries there have been.
SELECT r.run_id, r.inquiry_id, i.space_id, r.account_id, r.started_at, r.fetched_at, r.recorded_at,
  CAST(i.state = 'running' AND i.run_id = r.run_id AS INTEGER) AS is_current,
  CAST(coalesce(u.observed, '') AS TEXT) AS observed, u.exit_code, CAST(coalesce(u.error, '') AS TEXT) AS error,
  CAST(coalesce(u.inquiry_settings, '') AS TEXT) AS inquiry_settings, CAST(coalesce(u.limit_kind, '') AS TEXT) AS limit_kind,
  CAST(coalesce(u.failure, '') AS TEXT) AS failure, CAST(coalesce(u.harness_version, '') AS TEXT) AS harness_version
FROM inquiry_runs r JOIN inquiries i ON i.id = r.inquiry_id LEFT JOIN runs u ON u.id = r.run_id
WHERE r.settled_at = 0 ORDER BY r.run_id;

-- name: SettleInquiryRun :execrows
UPDATE inquiry_runs SET settled_at = sqlc.arg(now), settings = sqlc.arg(settings) WHERE run_id = sqlc.arg(run_id) AND settled_at = 0;

-- name: ListLastInquiryRunSettings :many
-- The settings checks of an account's runs that made one, the newest first.
SELECT settings FROM inquiry_runs WHERE account_id = ? AND settled_at > 0 AND settings <> '' ORDER BY settled_at DESC, run_id DESC LIMIT ?;

-- name: GetInquiryRunAccount :one
-- The account of a run that is its inquiry's current one.
SELECT r.account_id FROM inquiry_runs r JOIN inquiries i ON i.id = r.inquiry_id
WHERE r.run_id = ? AND i.state = 'running' AND i.run_id = r.run_id;

-- name: ListQueuedInquiries :many
SELECT i.id, i.space_id, a.account_id FROM inquiries i JOIN inquiry_accounts a ON a.space_id = i.space_id
WHERE i.state = 'queued' ORDER BY i.created_at, i.id;

-- name: GetInquiryAccount :one
SELECT * FROM inquiry_accounts WHERE space_id = ?;

-- name: UpsertInquiryAccount :exec
INSERT INTO inquiry_accounts (space_id, account_id, secret_version, node_id, harness_version, shared, confirmed_at, confirmed_by)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (space_id) DO UPDATE SET account_id = excluded.account_id, secret_version = excluded.secret_version, node_id = excluded.node_id,
  harness_version = excluded.harness_version, shared = excluded.shared, confirmed_at = excluded.confirmed_at, confirmed_by = excluded.confirmed_by;

-- name: DeleteInquiryAccounts :exec
DELETE FROM inquiry_accounts;

-- name: GetInquiryAccountBlock :one
SELECT * FROM inquiry_account_blocks WHERE account_id = ?;

-- name: CountSpacesBindingAccount :one
SELECT count(*) FROM space_accounts WHERE account_id = ?;

-- name: ListInquiryUsageSince :many
-- What a space's inquiry runs reported since a time, for their own daily allowance.
SELECT u.source, u.models_json FROM runs r JOIN run_usage u ON u.run_id = r.id
WHERE r.space_id = ? AND r.created_at >= ? AND r.kind = 'inquiry';

-- name: CountInquiryRepositoryUse :one
-- Whether a held answer's inquiry was pinned to, or read, any of the repositories in the JSON array, and whether
-- anything says what it could read.
SELECT CAST(count(*) AS INTEGER) AS known,
  CAST(coalesce(sum(u.repository_id IN (SELECT value FROM json_each(sqlc.arg(repositories_json)))), 0) AS INTEGER) AS touched
FROM (SELECT v.repository_id FROM inquiry_revisions v WHERE v.inquiry_id = sqlc.arg(inquiry_id)
  UNION ALL SELECT d.repository_id FROM inquiry_reads d WHERE d.inquiry_id = sqlc.arg(inquiry_id)) u;

-- name: CountInquiriesByAskerSince :one
SELECT count(*) FROM inquiries WHERE user_id = ? AND token_id = ? AND created_at > ?;

-- name: CountInquiriesBySpaceSince :one
SELECT count(*) FROM inquiries WHERE space_id = ? AND created_at > ?;

-- name: GetInquiryCreatedAtByAskerSince :one
-- When the inquiry at a place among those CountInquiriesByAskerSince counts was asked, the oldest at place 0.
SELECT created_at FROM inquiries WHERE user_id = ? AND token_id = ? AND created_at > ? ORDER BY created_at LIMIT 1 OFFSET ?;

-- name: GetInquiryCreatedAtBySpaceSince :one
SELECT created_at FROM inquiries WHERE space_id = ? AND created_at > ? ORDER BY created_at LIMIT 1 OFFSET ?;

-- name: CountUnfinishedInquiries :one
SELECT count(*) FROM inquiries WHERE state IN ('queued', 'running', 'awaiting_review') AND space_id = ?;

-- name: CountHeldInquiries :one
SELECT count(*) FROM inquiries WHERE state = 'awaiting_review' AND space_id = ?;

-- name: CountHeldInquiriesByAsker :one
SELECT count(*) FROM inquiries WHERE state = 'awaiting_review' AND user_id = ? AND token_id = ?;

-- A place is taken by a running inquiry and by a run that is still alive although its inquiry has moved on: it is being
-- stopped. The run of a running inquiry is not settled.
-- name: CountRunningInquiries :one
SELECT count(*) FROM inquiry_runs r JOIN inquiries i ON i.id = r.inquiry_id LEFT JOIN runs u ON u.id = r.run_id
WHERE r.settled_at = 0 AND i.space_id = ?
  AND (i.state = 'running' AND i.run_id = r.run_id OR u.observed IN ('pending', 'starting', 'running', 'stopping', 'unknown'));

-- name: CountRunningInquiriesOnNode :one
SELECT count(*) FROM inquiry_runs r JOIN inquiries i ON i.id = r.inquiry_id JOIN spaces s ON s.id = i.space_id LEFT JOIN runs u ON u.id = r.run_id
WHERE r.settled_at = 0 AND coalesce(u.node_id, s.node_id) = ?
  AND (i.state = 'running' AND i.run_id = r.run_id OR u.observed IN ('pending', 'starting', 'running', 'stopping', 'unknown'));

-- name: ListOpenInquiriesBySpace :many
SELECT * FROM inquiries WHERE state IN ('queued', 'running', 'awaiting_review') AND space_id = ? ORDER BY id;

-- name: ListInquiryPage :many
-- Newest first: an ID starts with its time.
SELECT * FROM inquiries WHERE space_id = sqlc.arg(space_id) AND (sqlc.arg(state) = '' OR state = sqlc.arg(state))
  AND (sqlc.arg(before) = '' OR id < sqlc.arg(before)) ORDER BY id DESC LIMIT sqlc.arg(max_rows);

-- name: ListOpenInquiriesByAccount :many
SELECT * FROM inquiries WHERE state IN ('running', 'awaiting_review') AND account_id = ? ORDER BY id;

-- name: ListOpenInquiries :many
SELECT * FROM inquiries WHERE state IN ('queued', 'running', 'awaiting_review') ORDER BY id;

-- name: ListDueInquiries :many
SELECT * FROM inquiries WHERE state IN ('queued', 'running', 'awaiting_review')
  AND (expires_at <= sqlc.arg(now) OR (state = 'running' AND run_deadline_at <= sqlc.arg(now)))
ORDER BY id LIMIT sqlc.arg(max_rows);

-- name: NextInquiryDeadline :one
SELECT CAST(coalesce(min(CASE WHEN state = 'running' THEN min(expires_at, run_deadline_at) ELSE expires_at END), 0) AS INTEGER) AS t
FROM inquiries WHERE state IN ('queued', 'running', 'awaiting_review');

-- name: OldestUnpurgedInquiry :one
SELECT CAST(coalesce(min(finished_at), 0) AS INTEGER) AS t FROM inquiries WHERE finished_at > 0 AND text_purged_at = 0;

-- name: ListPurgeableInquiries :many
SELECT id FROM inquiries WHERE finished_at > 0 AND text_purged_at = 0 AND finished_at <= sqlc.arg(before) ORDER BY finished_at LIMIT sqlc.arg(max_rows);

-- name: PurgeInquiryText :exec
UPDATE inquiries SET question = '', context = '', correlation_id = '', answer = '', evidence_json = '[]', scan_result = '',
  request_hash = zeroblob(32),
  text_purged_at = sqlc.arg(now), updated_at = sqlc.arg(now), version = version + 1
WHERE id = sqlc.arg(id) AND finished_at > 0;

-- name: DeleteInquiryReads :exec
DELETE FROM inquiry_reads WHERE inquiry_id = ?;

-- name: DeleteInquiryRevisions :exec
DELETE FROM inquiry_revisions WHERE inquiry_id = ?;

-- name: DeleteInquiryRepositoryRevisions :exec
-- Forgets the commits an inquiry is pinned to of the repositories in the JSON array.
DELETE FROM inquiry_revisions WHERE inquiry_id = sqlc.arg(inquiry_id) AND repository_id IN (SELECT value FROM json_each(sqlc.arg(repositories_json)));

-- name: DisableAllInquiries :execrows
UPDATE inquiry_settings SET enabled = 0, version = version + 1, updated_at = sqlc.arg(now), updated_by = sqlc.arg(by) WHERE enabled = 1;

-- name: BlockInquiryAccount :exec
INSERT INTO inquiry_account_blocks (account_id, reason, blocked_at) VALUES (?, ?, ?) ON CONFLICT (account_id) DO NOTHING;

-- name: UnblockInquiryAccount :execrows
DELETE FROM inquiry_account_blocks WHERE account_id = ?;

-- name: CountUsableInquiryAccount :one
SELECT count(*) FROM accounts a WHERE a.id = ? AND a.enabled = 1
  AND NOT EXISTS (SELECT 1 FROM inquiry_account_blocks b WHERE b.account_id = a.id);

-- name: GetInquiryByRun :one
SELECT i.* FROM inquiry_runs r JOIN inquiries i ON i.id = r.inquiry_id WHERE r.run_id = ?;

-- name: PinInquiryRevision :exec
INSERT INTO inquiry_revisions (inquiry_id, repository_id, commit_id) VALUES (?, ?, ?) ON CONFLICT (inquiry_id, repository_id) DO NOTHING;

-- name: ListInquiryRevisions :many
SELECT * FROM inquiry_revisions WHERE inquiry_id = ? ORDER BY repository_id;

-- name: InquiryReadTotals :one
SELECT CAST(coalesce(max(seq), 0) AS INTEGER) AS last_seq, CAST(coalesce(sum(bytes), 0) AS INTEGER) AS bytes
FROM inquiry_reads WHERE inquiry_id = ?;

-- name: GetInquiryRunRead :one
SELECT * FROM inquiry_reads WHERE inquiry_id = ? AND run_id = ? AND seq = ?;

-- name: MarkInquiryReadCited :exec
UPDATE inquiry_reads SET cited = 1 WHERE inquiry_id = ? AND seq = ?;

-- name: ListInquiryScanNames :many
-- Every real name the scan of an answer looks for: nodes, spaces and repositories of the installation, a repository with its URL.
SELECT name, '' AS url FROM nodes
UNION SELECT name, '' FROM spaces
UNION SELECT slug, '' FROM spaces
UNION SELECT name, url FROM space_repositories;

-- name: InsertInquiryRead :exec
INSERT INTO inquiry_reads (inquiry_id, seq, run_id, kind, repository_id, path, commit_id, blob_id, line_from, line_to, bytes, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
