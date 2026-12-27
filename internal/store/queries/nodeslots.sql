-- Fair sharing of a node's worker slots (ADR-0131). A space's node is spaces.node_id. Times are Unix microseconds.

-- The spaces that wait for a worker slot of a node.
-- name: ListNodeSlotRequests :many
SELECT q.*, s.state AS space_state, CAST(s.desired_node_id IS NOT NULL AS INTEGER) AS relocating
FROM spaces s JOIN node_slot_requests q ON q.space_id = s.id WHERE s.node_id = ? ORDER BY q.since, q.space_id;

-- name: GetNodeSlotRequest :one
SELECT * FROM node_slot_requests WHERE space_id = ?;

-- name: InsertNodeSlotRequest :exec
INSERT INTO node_slot_requests (space_id, id, since, control_asked) VALUES (?, ?, ?, ?);

-- name: UpdateNodeSlotRequest :exec
UPDATE node_slot_requests SET since = sqlc.arg(since), control_asked = sqlc.arg(control_asked), holds = sqlc.arg(holds),
  hold_until = sqlc.narg(hold_until), hold_wait_id = sqlc.arg(hold_wait_id)
WHERE space_id = sqlc.arg(space_id);

-- name: DeleteNodeSlotRequest :exec
DELETE FROM node_slot_requests WHERE space_id = ?;

-- name: ListNodesWithSlotRequests :many
SELECT DISTINCT s.node_id FROM node_slot_requests q JOIN spaces s ON s.id = q.space_id ORDER BY s.node_id;

-- When something of the requests is due (0: never): the earliest end of a hold, and the oldest request without one.
-- name: NextNodeSlotRequest :one
SELECT count(*) AS requests, CAST(coalesce(min(hold_until), 0) AS INTEGER) AS hold_until,
  CAST(coalesce(min(CASE WHEN hold_until IS NULL THEN since END), 0) AS INTEGER) AS since
FROM node_slot_requests;

-- Nobody could use a hold while central was down.
-- name: RenewNodeSlotHolds :execrows
UPDATE node_slot_requests SET hold_until = sqlc.arg(hold_until) WHERE hold_until IS NOT NULL;

-- Reservations count while their space is active and pinned to the node.
-- name: ListNodeSlotReservations :many
SELECT r.space_id, r.slots FROM node_slot_reservations r JOIN spaces s ON s.id = r.space_id AND s.node_id = r.node_id
WHERE r.node_id = ? AND s.state = 'active' ORDER BY r.space_id;

-- Runs SpaceMan moves or restarts itself, which claim the slot they had (ADR-0131 decision 7): the run has ended and its
-- wait has not been refused for a reason other than the run still ending. A drain's refusal doesn't count once the drain
-- was lifted. Only worker and diagnostic runs take a slot. since is when the claim began.
-- name: ListNodeSlotMoves :many
SELECT w.id, w.space_id, CAST(max(coalesce(r.ended_at, r.updated_at), coalesce(w.slot_claim_from, 0)) AS INTEGER) AS since
FROM spaces s JOIN limit_waits w ON w.space_id = s.id AND w.node_id = s.node_id JOIN runs r ON r.id = w.run_id
WHERE s.node_id = sqlc.arg(node_id) AND w.state IN ('waiting', 'resuming') AND w.run_kind IN ('worker', 'diagnostic')
  AND r.observed IN ('exited', 'failed', 'lost')
  AND (w.cause IN ('switch_back', 'account_failure', 'planned_restart', 'agent_restart') OR w.switch_to_account_id <> '' OR w.fresh_retry = 1)
  AND (w.last_error IN ('', 'run_not_ended', 'interrupted') OR (w.last_error = 'node_draining' AND w.slot_claim_from IS NOT NULL))
  AND max(coalesce(r.ended_at, r.updated_at), coalesce(w.slot_claim_from, 0)) > CAST(sqlc.arg(after) AS INTEGER);

-- A lifted drain: the waits it held back claim their slots from now on.
-- name: StartNodeSlotClaims :exec
UPDATE limit_waits SET slot_claim_from = CAST(sqlc.arg(now) AS INTEGER)
WHERE state IN ('waiting', 'resuming') AND last_error = 'node_draining'
  AND space_id IN (SELECT s.id FROM spaces s WHERE s.node_id = sqlc.arg(node_id));

-- The parked runs that wait for a slot of a node, the longest wait first.
-- name: ListNodeFullWaits :many
SELECT w.id, w.space_id FROM spaces s JOIN limit_waits w ON w.space_id = s.id
WHERE s.node_id = ? AND w.state IN ('waiting', 'resuming') AND w.run_kind IN ('worker', 'diagnostic') AND w.last_error = 'node_full'
ORDER BY w.created_at, w.id;

-- A resume refused for want of a slot waits for one from the refusal's own transaction on.
-- name: MarkLimitWaitNodeFull :exec
UPDATE limit_waits SET last_error = 'node_full', version = version + 1, updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state = 'resuming' AND last_error <> 'node_full';

-- A slot is held for the parked run: it is due now.
-- name: WakeNodeFullWait :execrows
UPDATE limit_waits SET resume_at = sqlc.arg(now), version = version + 1, updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state = 'waiting' AND resume_at > sqlc.arg(now);

-- name: CountControlRunsAtLimit :one
SELECT count(*) FROM runs WHERE space_id = ? AND kind = 'control' AND limit_kind <> ''
  AND observed IN ('pending', 'starting', 'running', 'stopping', 'unknown');

-- Every reservation of a node, with whether it counts: an archived space's, or one of a space that moved away, doesn't.
-- name: ListNodeReservationRows :many
SELECT r.space_id, s.name, s.slug, r.slots, CAST(s.node_id = r.node_id AND s.state = 'active' AS INTEGER) AS counts
FROM node_slot_reservations r JOIN spaces s ON s.id = r.space_id WHERE r.node_id = ? ORDER BY r.space_id;

-- name: SetNodeSlotReservation :exec
INSERT INTO node_slot_reservations (node_id, space_id, slots, created_at, created_by, updated_at, updated_by)
VALUES (sqlc.arg(node_id), sqlc.arg(space_id), sqlc.arg(slots), sqlc.arg(now), sqlc.arg(by), sqlc.arg(now), sqlc.arg(by))
ON CONFLICT (node_id, space_id) DO UPDATE SET slots = excluded.slots, updated_at = excluded.updated_at, updated_by = excluded.updated_by;

-- name: DeleteNodeSlotReservation :exec
DELETE FROM node_slot_reservations WHERE node_id = ? AND space_id = ?;

-- A changed reservation changes the node's version, which its If-Match names.
-- name: TouchNodeVersion :execrows
UPDATE nodes SET version = version + 1, updated_at = ? WHERE id = ? AND version = ?;

-- The spaces that have a slot, a reservation or a request on a node are named in its view.
-- name: ListSpaceNamesByNode :many
SELECT id, name, slug FROM spaces WHERE node_id = ?;

-- Whether another space waits for a slot of the node a space is on.
-- name: CountOtherNodeSlotRequests :one
SELECT count(*) FROM spaces me JOIN spaces s ON s.node_id = me.node_id AND s.id <> me.id JOIN node_slot_requests q ON q.space_id = s.id
WHERE me.id = ?;
