-- Event waits, part 1 (ADR-0123): the facts SpaceMan last saw of CI objects and pull requests, and the repositories seen
-- through an account-wide subscription.

-- name: GetEventFact :one
SELECT * FROM event_facts WHERE space_id = ? AND kind = ? AND repository = ? AND object_key = ?;

-- name: UpsertEventFact :exec
INSERT INTO event_facts (space_id, repository, kind, object_key, head_sha, name, path, pull_requests, status, conclusion, attempt, pr_state,
  html_url, subscription_id, event_id, inbox_item_id, received_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (space_id, kind, repository, object_key) DO UPDATE SET head_sha = excluded.head_sha, name = excluded.name, path = excluded.path,
  pull_requests = excluded.pull_requests, status = excluded.status, conclusion = excluded.conclusion, attempt = excluded.attempt,
  pr_state = excluded.pr_state, html_url = excluded.html_url, subscription_id = excluded.subscription_id, event_id = excluded.event_id,
  inbox_item_id = excluded.inbox_item_id, received_at = excluded.received_at;

-- The first time an event reached any subscription of the space: central's receive time, the cut for ordering facts.
-- name: FirstEventDeliveryAt :one
SELECT CAST(COALESCE(MIN(d.at), 0) AS INTEGER) AS at FROM event_deliveries d
WHERE d.event_id = sqlc.arg(event_id) AND d.subscription_id IN (SELECT s.id FROM event_subscriptions s WHERE s.space_id = sqlc.arg(space_id));

-- Upserted at most once an hour per key.
-- name: TouchEventWaitCoverage :exec
INSERT INTO event_wait_coverage (space_id, subscription_id, repository, seen_at) VALUES (?, ?, ?, ?)
ON CONFLICT (space_id, subscription_id, repository) DO UPDATE SET seen_at = excluded.seen_at
WHERE excluded.seen_at - event_wait_coverage.seen_at >= 3600000000;

-- name: PruneEventFacts :execrows
DELETE FROM event_facts WHERE (space_id, kind, repository, object_key) IN (
  SELECT f.space_id, f.kind, f.repository, f.object_key FROM event_facts f WHERE f.received_at < sqlc.arg(cutoff) LIMIT sqlc.arg(lim));

-- name: PruneEventWaitCoverage :execrows
DELETE FROM event_wait_coverage WHERE (space_id, subscription_id, repository) IN (
  SELECT c.space_id, c.subscription_id, c.repository FROM event_wait_coverage c WHERE c.seen_at < sqlc.arg(cutoff) LIMIT sqlc.arg(lim));
