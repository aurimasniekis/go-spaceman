-- name: InsertMessage :exec
INSERT INTO messages (id, space_id, from_kind, from_id, from_label, to_kind, to_id, kind, subject, body, correlation_id, reply_to, dedup_key, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetMessage :one
SELECT * FROM messages WHERE id = ?;

-- name: GetMessageByDedup :one
SELECT * FROM messages WHERE space_id = ? AND from_kind = ? AND from_id = ? AND dedup_key = ?;

-- name: ListSpaceMessages :many
SELECT * FROM messages WHERE space_id = ? ORDER BY created_at DESC, id DESC LIMIT ?;

-- name: ListMessagesFor :many
SELECT * FROM messages
WHERE space_id = sqlc.arg(space_id) AND state IN ('stored', 'available')
  AND (deliver_at IS NULL OR deliver_at <= sqlc.arg(now))
  AND ((to_kind = 'run' AND to_id = sqlc.arg(run_id)) OR (to_kind = 'role' AND to_id = sqlc.arg(role)) OR (to_kind = 'control' AND sqlc.arg(is_control) = 1)
    OR (to_kind = 'instance' AND to_id = CAST(sqlc.arg(instance_id) AS TEXT) AND CAST(sqlc.arg(instance_id) AS TEXT) <> ''))
ORDER BY created_at LIMIT sqlc.arg(lim);

-- name: MarkMessagesAvailable :execrows
UPDATE messages SET state = 'available', available_at = sqlc.arg(now), delivered_via = sqlc.arg(via), version = version + 1
WHERE id IN (sqlc.slice(ids)) AND state = 'stored';

-- name: MarkNoticeAccepted :execrows
UPDATE messages SET state = 'available', available_at = sqlc.arg(now), delivered_via = 'terminal_notice', version = version + 1
WHERE notice_command = sqlc.arg(command) AND state = 'stored';

-- name: ClearRefusedMessageNotice :exec
UPDATE messages SET noticed_at = NULL WHERE notice_command = sqlc.arg(command) AND state IN ('stored', 'available');

-- name: SetMessageNotice :exec
UPDATE messages SET notice_command = sqlc.arg(command), noticed_at = sqlc.arg(now) WHERE id IN (sqlc.slice(ids));

-- name: AckMessage :execrows
UPDATE messages SET state = 'acknowledged', acknowledged_at = sqlc.arg(now), acknowledged_by = sqlc.arg(by),
  available_at = coalesce(available_at, sqlc.arg(now)), version = version + 1
WHERE id = sqlc.arg(id) AND state IN ('stored', 'available');

-- name: ResolveMessage :execrows
UPDATE messages SET state = 'resolved', resolved_at = sqlc.arg(now), resolution = sqlc.arg(resolution), version = version + 1
WHERE id = sqlc.arg(id) AND state <> 'resolved';

-- name: CountOperatorMessages :one
SELECT count(*) FROM messages WHERE space_id = ? AND to_kind = 'operators' AND state IN ('stored', 'available');

-- name: ListHumanNotificationsFor :many
SELECT n.id, n.action_id, n.kind, n.created_at, n.notice_command, n.noticed_at, n.wake, n.state, n.delivered_at, n.target_kind, n.original_run, n.routed_from, n.route_reason,
  a.title, a.type, a.outcome, a.status, a.requester_role
FROM human_notifications n JOIN human_actions a ON a.id = n.action_id
WHERE n.space_id = sqlc.arg(space_id) AND n.state IN ('pending', 'delivered')
  AND ((n.target_kind = 'run' AND n.target_run = sqlc.arg(run_id)) OR (n.target_kind = 'control' AND sqlc.arg(is_control) = 1))
ORDER BY n.created_at LIMIT sqlc.arg(lim);

-- name: MarkNotificationsDelivered :execrows
UPDATE human_notifications SET state = 'delivered', delivered_at = sqlc.arg(now) WHERE id IN (sqlc.slice(ids)) AND state = 'pending';

-- name: MarkNotificationNoticeAccepted :execrows
UPDATE human_notifications SET state = 'delivered', delivered_at = sqlc.arg(now) WHERE notice_command = sqlc.arg(command) AND state = 'pending';

-- name: ClearRefusedNotificationNotice :exec
UPDATE human_notifications SET noticed_at = NULL WHERE notice_command = sqlc.arg(command) AND state IN ('pending', 'delivered');

-- name: SetNotificationNotice :exec
UPDATE human_notifications SET notice_command = sqlc.arg(command), noticed_at = sqlc.arg(now) WHERE id IN (sqlc.slice(ids));

-- name: AckNotification :execrows
UPDATE human_notifications SET state = 'acknowledged', acknowledged_at = sqlc.arg(now), delivered_at = coalesce(delivered_at, sqlc.arg(now))
WHERE id = sqlc.arg(id) AND space_id = sqlc.arg(space_id) AND state IN ('pending', 'delivered')
  AND ((target_kind = 'run' AND target_run = sqlc.arg(run_id)) OR (target_kind = 'control' AND sqlc.arg(is_control) = 1));

-- A candidate's program takes a notice (runner.Status.TakesNotice): it is idle or done, or it reports working only
-- because background tasks still run after its turn finished (status_kind 'background', ADR-0100), or it is a Claude
-- Code run in the middle of a turn (working, no kind), which the notifier keeps only where the space's
-- notice_while_working is on (ADR-0110: the notice is queued into the turn), or a Claude Code run whose turn stopped
-- with an API error (error: it is at its prompt, ADR-0128). A run waiting for
-- its usage limit to reset (limit_kind set) is no candidate: a notice would start a turn that fails at once. Its items
-- wait for the clear (ADR-0079 decision 3).
-- An inquiry run is never noticed (ADR-0130).
-- name: ListNoticeCandidates :many
SELECT id, space_id, kind, role, instance_id, harness, status, status_kind, turn, coalesce(started_at, created_at) AS since FROM runs
WHERE desired = 'running' AND observed = 'running' AND limit_kind = '' AND kind <> 'inquiry'
  AND (status IN ('idle', 'done') OR (status = 'working' AND status_kind = 'background')
    OR (status IN ('working', 'error') AND status_kind = '' AND harness = 'claude-code'));

-- name: ListMessagesByNotice :many
SELECT id, space_id, version FROM messages WHERE notice_command = ?;

-- name: ListSpacesWantingControl :many
-- Active spaces where something waits for control that no control has seen (a stored message to control that is due, a pending
-- human response that wakes it, or one held for the next launch of control's agent instance: the instance of the space's
-- latest control run, which auto-start resumes) and no control run is authoritative (the ux_runs_one_control condition).
SELECT s.id FROM spaces s
WHERE s.state = 'active'
  AND (EXISTS (SELECT 1 FROM messages m WHERE m.space_id = s.id AND m.to_kind = 'control' AND m.state = 'stored'
      AND (m.deliver_at IS NULL OR m.deliver_at <= sqlc.arg(now)))
    OR EXISTS (SELECT 1 FROM human_notifications n WHERE n.space_id = s.id AND n.state = 'pending' AND n.wake = 1
      AND (n.target_kind = 'control' OR (n.target_kind = 'instance' AND n.target_instance = (SELECT c.instance_id FROM runs c
        WHERE c.space_id = s.id AND c.kind = 'control' ORDER BY c.created_at DESC, c.id DESC LIMIT 1)))))
  AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.space_id = s.id AND r.kind = 'control'
    AND (r.desired = 'running' OR r.observed IN ('pending', 'starting', 'running', 'stopping', 'unknown')));

-- Scheduled messages (ADR-0065): a stored message whose deliver_at is in the future is not delivered, noticed or
-- counted as waiting work until that time.

-- name: SetMessageDeliverAt :exec
UPDATE messages SET deliver_at = sqlc.arg(deliver_at) WHERE id = sqlc.arg(id) AND state = 'stored';

-- name: ListScheduledMessages :many
SELECT * FROM messages
WHERE space_id = sqlc.arg(space_id) AND state = 'stored' AND deliver_at > sqlc.arg(now)
ORDER BY deliver_at, id LIMIT sqlc.arg(lim);

-- name: CountScheduledMessages :one
SELECT count(*) FROM messages WHERE space_id = sqlc.arg(space_id) AND state = 'stored' AND deliver_at > sqlc.arg(now);

-- name: GetScheduledByDedup :one
SELECT * FROM messages
WHERE space_id = sqlc.arg(space_id) AND state = 'stored' AND deliver_at > sqlc.arg(now) AND dedup_key = sqlc.arg(dedup_key)
ORDER BY created_at LIMIT 1;

-- name: NextScheduledMessage :one
-- The earliest due time of a scheduled message in an active space (the notifier sweeps then; 0: none).
SELECT CAST(coalesce(min(m.deliver_at), 0) AS INTEGER) FROM messages m
WHERE m.state = 'stored' AND m.deliver_at > sqlc.arg(now)
  AND EXISTS (SELECT 1 FROM spaces s WHERE s.id = m.space_id AND s.state = 'active');

-- name: CancelScheduledMessage :execrows
UPDATE messages SET state = 'resolved', resolved_at = sqlc.arg(now), resolution = sqlc.arg(resolution), version = version + 1
WHERE id = sqlc.arg(id) AND state = 'stored' AND deliver_at > sqlc.arg(now);

-- name: RunMessagesToControl :one
-- The newest message a run sent control (to control, or to one of the space's control runs, as a reply does), and how
-- many of them are still open: not acknowledged yet, or a request not resolved (the worker hand-back watchdog, ADR-0099).
SELECT CAST(coalesce(max(m.created_at), 0) AS INTEGER) AS latest,
  CAST(coalesce(sum(CASE WHEN m.state IN ('stored', 'available') OR (m.kind = 'request' AND m.state <> 'resolved') THEN 1 ELSE 0 END), 0) AS INTEGER) AS open
FROM messages m
WHERE m.space_id = sqlc.arg(space_id) AND m.from_kind = 'run' AND m.from_id = sqlc.arg(run_id)
  AND (m.to_kind = 'control'
    OR (m.to_kind = 'run' AND m.to_id IN (SELECT r.id FROM runs r WHERE r.space_id = sqlc.arg(space_id) AND r.kind = 'control')));

-- Operator inbox across spaces (GET /messages): messages to operators in the given spaces (a JSON array of the caller's
-- readable space IDs), newest first, keyset-paged on (created_at, id). only_open = 1 keeps the open ones (stored,
-- available). kind is '' for any kind. to_id = '' lets the index reach state. The spaces come as JSON because sqlc expands
-- a slice into positional parameters and mixes badly with the numbered ones.
-- name: ListOperatorMessages :many
SELECT * FROM messages
WHERE to_kind = 'operators' AND to_id = ''
  AND space_id IN (SELECT value FROM json_each(sqlc.arg(spaces)))
  AND (sqlc.arg(only_open) = 0 OR state IN ('stored', 'available'))
  AND (sqlc.arg(kind) = '' OR kind = sqlc.arg(kind))
  AND (created_at, id) < (CAST(sqlc.arg(after_created) AS INTEGER), CAST(sqlc.arg(after_id) AS TEXT))
ORDER BY created_at DESC, id DESC LIMIT sqlc.arg(lim);

-- name: CountOperatorMessagesIn :one
SELECT count(*) FROM messages
WHERE to_kind = 'operators' AND to_id = '' AND state IN ('stored', 'available') AND space_id IN (SELECT value FROM json_each(sqlc.arg(spaces)));


-- Messages to an agent instance (ADR-0123 section 6.2) that no run of it has acknowledged yet: when the instance ended for good
-- they are routed to control (section 9.3).
-- name: ListUnreadInstanceMessages :many
SELECT * FROM messages WHERE space_id = ? AND to_kind = 'instance' AND to_id = ? AND state IN ('stored', 'available') ORDER BY created_at, id;

-- A routed message starts over for its new recipient: stored, not noticed, so control is noticed (or auto-started).
-- name: RouteMessageToControl :execrows
UPDATE messages SET to_kind = 'control', to_id = '', routed_from = sqlc.arg(routed_from), route_reason = sqlc.arg(route_reason), state = 'stored',
  available_at = NULL, delivered_via = '', notice_command = '', noticed_at = NULL, version = version + 1
WHERE id = sqlc.arg(id) AND version = sqlc.arg(version) AND state IN ('stored', 'available');

-- The instances with unread instance messages (the end check at central start, and a space-wide re-check); an empty
-- space_id means every space.
-- name: ListInstancesWithUnreadMessages :many
SELECT DISTINCT space_id, to_id FROM messages WHERE to_kind = 'instance' AND state IN ('stored', 'available')
  AND (CAST(sqlc.arg(space_id) AS TEXT) = '' OR space_id = sqlc.arg(space_id));
