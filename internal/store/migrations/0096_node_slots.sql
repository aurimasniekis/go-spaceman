-- 0096_node_slots: fair sharing of a node's worker slots between spaces (ADR-0131).
--
-- node_slot_requests: at most one row per space that was refused for want of a worker slot on its node, with the time of
-- the first refusal. The node is the space's, so a relocated space keeps its place. control_asked is 1 while control
-- waits; which parked runs wait is read from limit_waits.last_error ('node_full'). holds counts the holds given
-- (the number is part of the message key), hold_until is set while a free slot is held for the space, and hold_wait_id is
-- the limit wait of the parked run it was given to ('' for control).
--
-- node_slot_reservations: worker slots an administrator keeps for a space on a node.
--
-- limit_waits.fresh_retry marks the wait that starts a run again in a new session after its --resume failed: its run had
-- a slot a moment ago, whatever the wait's cause. slot_claim_from is when a drain was lifted that held the wait back: a
-- moved run's claim on its slot starts then.
--
-- Nothing is backfilled: requests start with the first refusal after the upgrade.

-- +goose Up
CREATE TABLE node_slot_requests (
  space_id      TEXT PRIMARY KEY REFERENCES spaces (id) ON DELETE CASCADE,
  id            TEXT NOT NULL UNIQUE,
  since         INTEGER NOT NULL,
  control_asked INTEGER NOT NULL CHECK (control_asked IN (0, 1)),
  holds         INTEGER NOT NULL DEFAULT 0,
  hold_until    INTEGER,
  hold_wait_id  TEXT NOT NULL DEFAULT '' CHECK (hold_wait_id = '' OR hold_until IS NOT NULL)
) STRICT;

CREATE TABLE node_slot_reservations (
  node_id    TEXT NOT NULL REFERENCES nodes (id) ON DELETE CASCADE,
  space_id   TEXT NOT NULL REFERENCES spaces (id) ON DELETE CASCADE,
  slots      INTEGER NOT NULL CHECK (slots BETWEEN 1 AND 256),
  created_at INTEGER NOT NULL,
  created_by TEXT NOT NULL,
  updated_at INTEGER NOT NULL,
  updated_by TEXT NOT NULL,
  PRIMARY KEY (node_id, space_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX ix_node_slot_reservations_space ON node_slot_reservations (space_id);

ALTER TABLE limit_waits ADD COLUMN fresh_retry INTEGER NOT NULL DEFAULT 0 CHECK (fresh_retry IN (0, 1));
ALTER TABLE limit_waits ADD COLUMN slot_claim_from INTEGER;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
