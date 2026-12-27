-- Event waits, part 1 (ADR-0123): the facts SpaceMan last saw of CI objects and pull requests, and the repositories seen
-- through an account-wide subscription.

-- name: GetEventFact :one
SELECT * FROM event_facts WHERE space_id = ? AND kind = ? AND repository = ? AND object_key = ? AND source = ?;

-- name: UpsertEventFact :exec
INSERT INTO event_facts (space_id, repository, kind, object_key, head_sha, name, path, pull_requests, status, conclusion, attempt, pr_state,
  html_url, subscription_id, event_id, inbox_item_id, received_at, state_at, source)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (space_id, kind, repository, object_key, source) DO UPDATE SET head_sha = excluded.head_sha, name = excluded.name, path = excluded.path,
  pull_requests = excluded.pull_requests, status = excluded.status, conclusion = excluded.conclusion, attempt = excluded.attempt,
  pr_state = excluded.pr_state, html_url = excluded.html_url, subscription_id = excluded.subscription_id, event_id = excluded.event_id,
  inbox_item_id = excluded.inbox_item_id, received_at = excluded.received_at, state_at = excluded.state_at;

-- The first time an event reached any subscription of the space: central's receive time, the cut for ordering facts.
-- name: FirstEventDeliveryAt :one
SELECT CAST(COALESCE(MIN(d.at), 0) AS INTEGER) AS at FROM event_deliveries d
WHERE d.event_id = sqlc.arg(event_id) AND d.subscription_id IN (SELECT s.id FROM event_subscriptions s WHERE s.space_id = sqlc.arg(space_id));

-- Upserted at most once an hour per key.
-- name: TouchEventWaitCoverage :exec
INSERT INTO event_wait_coverage (space_id, subscription_id, repository, seen_at, source) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (space_id, subscription_id, repository, source) DO UPDATE SET seen_at = excluded.seen_at
WHERE excluded.seen_at - event_wait_coverage.seen_at >= 3600000000;

-- name: PruneEventFacts :execrows
DELETE FROM event_facts WHERE (space_id, kind, repository, object_key, source) IN (
  SELECT f.space_id, f.kind, f.repository, f.object_key, f.source FROM event_facts f WHERE f.received_at < sqlc.arg(cutoff) LIMIT sqlc.arg(lim));

-- name: PruneEventWaitCoverage :execrows
DELETE FROM event_wait_coverage WHERE (space_id, subscription_id, repository, source) IN (
  SELECT c.space_id, c.subscription_id, c.repository, c.source FROM event_wait_coverage c WHERE c.seen_at < sqlc.arg(cutoff) LIMIT sqlc.arg(lim));

-- Merged pull requests (ADR-0107 decision 10): kept when their facts are gone, for the safe removal of worktrees.

-- name: InsertMergedPullRequest :exec
INSERT INTO merged_pull_requests (space_id, host, repository, head_sha, number, recorded_at) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (space_id, host, repository, head_sha, number) DO NOTHING;

-- The merged pull requests of a repository with this head commit, the newest first.
-- name: ListMergedPullRequestsByHead :many
SELECT number, recorded_at FROM merged_pull_requests
WHERE space_id = ? AND host = ? AND repository = ? AND head_sha = ? ORDER BY number DESC LIMIT sqlc.arg(lim);

-- name: PruneMergedPullRequests :execrows
DELETE FROM merged_pull_requests WHERE (space_id, host, repository, head_sha, number) IN (
  SELECT m.space_id, m.host, m.repository, m.head_sha, m.number FROM merged_pull_requests m
  WHERE m.recorded_at < sqlc.arg(cutoff) LIMIT sqlc.arg(lim));

-- Event waits, part 2 (ADR-0123): the waits themselves.

-- name: InsertEventWait :exec
INSERT INTO event_waits (id, space_id, instance_id, created_run_id, run_kind, kind, repository, matcher_json, matcher_hash, covered_by, note,
  lookback, after_attempts, progress_json, deadline, state, outcome_json, end_reason, created_by, created_at, resolved_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetEventWait :one
SELECT * FROM event_waits WHERE id = ?;

-- name: GetOpenEventWaitByMatcher :one
SELECT * FROM event_waits WHERE space_id = ? AND instance_id = ? AND matcher_hash = ? AND state = 'open';

-- name: CountOpenEventWaitsOfInstance :one
SELECT count(*) FROM event_waits WHERE space_id = ? AND instance_id = ? AND state = 'open';

-- name: CountOpenEventWaitsOfSpace :one
SELECT count(*) FROM event_waits WHERE space_id = ? AND state = 'open';

-- The open waits an event of this repository and kind may resolve (ix_event_waits_match).
-- name: ListOpenEventWaitsFor :many
SELECT * FROM event_waits WHERE space_id = ? AND repository = ? AND kind = ? AND state = 'open' ORDER BY created_at, id;

-- name: ListOpenEventWaitsOfSpace :many
SELECT * FROM event_waits WHERE space_id = ? AND state = 'open' ORDER BY created_at, id;

-- name: ListEventWaits :many
SELECT * FROM event_waits WHERE space_id = sqlc.arg(space_id)
  AND (CAST(sqlc.arg(instance_id) AS TEXT) = '' OR instance_id = sqlc.arg(instance_id))
  AND (CAST(sqlc.arg(run_id) AS TEXT) = '' OR created_run_id = sqlc.arg(run_id))
  AND (CAST(sqlc.arg(state) AS TEXT) = '' OR state = sqlc.arg(state))
ORDER BY created_at DESC, id DESC LIMIT sqlc.arg(lim);

-- name: ResolveEventWait :execrows
UPDATE event_waits SET state = sqlc.arg(state), outcome_json = sqlc.arg(outcome_json), progress_json = sqlc.arg(progress_json),
  end_reason = sqlc.arg(end_reason), resolved_at = sqlc.arg(now), version = version + 1
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version) AND state = 'open';

-- name: SetEventWaitMessage :exec
UPDATE event_waits SET message_id = ? WHERE id = ?;

-- name: UpdateEventWaitProgress :execrows
UPDATE event_waits SET progress_json = sqlc.arg(progress_json), version = version + 1
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version) AND state = 'open';

-- name: UpdateEventWaitCoveredBy :execrows
UPDATE event_waits SET covered_by = sqlc.arg(covered_by), version = version + 1
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version) AND state = 'open';

-- name: NextEventWaitDeadline :one
SELECT CAST(COALESCE(MIN(deadline), 0) AS INTEGER) AS deadline FROM event_waits WHERE state = 'open';

-- name: ListDueEventWaits :many
SELECT * FROM event_waits WHERE state = 'open' AND deadline <= sqlc.arg(now) ORDER BY deadline, id LIMIT sqlc.arg(lim);

-- name: PruneEventWaits :execrows
DELETE FROM event_waits WHERE id IN (
  SELECT w.id FROM event_waits w WHERE w.resolved_at IS NOT NULL AND w.resolved_at < sqlc.arg(cutoff) LIMIT sqlc.arg(lim));

-- The facts of a repository and kind for a lookback; the repository is compared in lower case.
-- name: ListEventFactsByRepository :many
SELECT * FROM event_facts WHERE space_id = sqlc.arg(space_id) AND lower(repository) = sqlc.arg(repository) AND kind = sqlc.arg(kind)
ORDER BY received_at, object_key, source;

-- name: GetEventWaitCoverage :one
SELECT CAST(COALESCE(MAX(seen_at), 0) AS INTEGER) AS seen_at FROM event_wait_coverage
WHERE space_id = sqlc.arg(space_id) AND subscription_id = sqlc.arg(subscription_id) AND lower(repository) = sqlc.arg(repository)
  AND source = sqlc.arg(source);

-- name: DeleteEventWaitCoverageOf :exec
DELETE FROM event_wait_coverage WHERE space_id = ? AND subscription_id = ?;

-- The end check of an agent instance (ADR-0123 section 9.3): what still keeps it from having ended for good. live counts its
-- runs live by fleet.Live (observed pending, starting, running, stopping or unknown); limit_waits its waits still
-- waiting or resuming; switches its account switches still active (the ux_account_switches_active states);
-- relocations the space's relocations in progress; kb_sessions its knowledge-base sessions not closed (a failed
-- session is relaunched with the same instance, a sleeping one wakes with its next request); control whether it is
-- control's instance.
-- name: InstanceEndCheck :one
SELECT
  (SELECT count(*) FROM runs r WHERE r.space_id = sqlc.arg(space_id) AND r.instance_id = sqlc.arg(instance_id)
    AND r.observed IN ('pending', 'starting', 'running', 'stopping', 'unknown')) AS live,
  (SELECT count(*) FROM limit_waits l WHERE l.space_id = sqlc.arg(space_id) AND l.instance_id = sqlc.arg(instance_id)
    AND l.state IN ('waiting', 'resuming')) AS limit_waits,
  (SELECT count(*) FROM account_switches a WHERE a.space_id = sqlc.arg(space_id) AND a.instance_id = sqlc.arg(instance_id)
    AND a.state IN ('pending', 'parked', 'resumed')) AS switches,
  (SELECT count(*) FROM kb_sessions k WHERE k.space_id = sqlc.arg(space_id) AND k.instance_id = sqlc.arg(instance_id)
    AND k.state <> 'closed') AS kb_sessions,
  (SELECT count(*) FROM relocations x WHERE x.space_id = sqlc.arg(space_id) AND x.state NOT IN ('done', 'checked', 'failed', 'cancelled')) AS relocations,
  (SELECT count(*) FROM runs c WHERE c.space_id = sqlc.arg(space_id) AND c.instance_id = sqlc.arg(instance_id) AND c.kind = 'control')
    + (SELECT count(*) FROM event_waits w WHERE w.space_id = sqlc.arg(space_id) AND w.instance_id = sqlc.arg(instance_id) AND w.run_kind = 'control')
    AS control;

-- Whether anything is left for the end check to settle: an open wait of the instance or an unread message to it. The run-end
-- hook reads this first, so a run with nothing to settle opens no write transaction.
-- name: InstanceHasSettleWork :one
SELECT CAST((EXISTS (SELECT 1 FROM event_waits w WHERE w.space_id = sqlc.arg(space_id) AND w.instance_id = sqlc.arg(instance_id) AND w.state = 'open')
  OR EXISTS (SELECT 1 FROM messages m WHERE m.space_id = sqlc.arg(space_id) AND m.to_kind = 'instance' AND m.to_id = sqlc.arg(instance_id)
    AND m.state IN ('stored', 'available'))) AS INTEGER) AS work;

-- name: ListOpenEventWaitsOfInstance :many
SELECT * FROM event_waits WHERE space_id = ? AND instance_id = ? AND state = 'open' ORDER BY created_at, id;

-- The instances with open waits (the end check at central start, and a space-wide re-check).
-- name: ListInstancesWithOpenEventWaits :many
SELECT DISTINCT space_id, instance_id FROM event_waits WHERE state = 'open' AND run_kind <> 'control'
  AND (CAST(sqlc.arg(space_id) AS TEXT) = '' OR space_id = sqlc.arg(space_id));
