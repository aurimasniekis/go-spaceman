package fleet

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// The fleet side of sharing a node's worker slots between spaces (ADR-0131; the order is internal/limits/slots.go).

const (
	// WaitNodeFull is the fixed reason of a parked run that waits for a worker slot of its node. It is also the record of
	// that: the runs waiting for a slot are the waits with this reason.
	WaitNodeFull = "node_full"

	// MoveKeepsSlot is how long a run SpaceMan moves or restarts keeps its slot after its end, until its first refusal.
	MoveKeepsSlot = 10 * time.Minute

	// limitRetrySlot is how often a run waiting for a slot asks again, in case nothing woke it.
	limitRetrySlot = 15 * time.Minute
)

// errNodeFull marks the launch refusal of a node without a free worker slot for the space.
var errNodeFull = errors.New("node full")

type nodeFullError struct{ err *apperr.Error }

func (e nodeFullError) Error() string      { return e.err.Error() }
func (e nodeFullError) Unwrap() error      { return e.err }
func (nodeFullError) Is(target error) bool { return target == errNodeFull }

// NodeFull makes err the refusal of a launch for want of a worker slot on the node.
func NodeFull(err *apperr.Error) error { return nodeFullError{err} }

// IsNodeFull reports whether a launch was refused because the node had no free worker slot for the space.
func IsNodeFull(err error) bool { return errors.Is(err, errNodeFull) }

// keptRefusal is a refusal of Options.Admit whose transaction commits.
type keptRefusal struct{ err error }

func (e *keptRefusal) Error() string { return e.err.Error() }
func (e *keptRefusal) Unwrap() error { return e.err }

// KeepOnRefusal makes a refusal of Options.Admit commit what Admit wrote (the space's place for a worker slot), and
// nothing else: the launch has written nothing before Admit. Any other error rolls the launch transaction back.
func KeepOnRefusal(err error) error { return &keptRefusal{err} }

// slotsChanged says that a worker slot may have come free or a waiting space may launch again.
func (svc *Service) slotsChanged() {
	if svc.opts.OnSlotsChanged != nil {
		svc.opts.OnSlotsChanged()
	}
}

// OthersWaitForSlot reports whether another space on the space's node waits for a worker slot.
func (svc *Service) OthersWaitForSlot(ctx context.Context, spaceID string) (bool, error) {
	n, err := svc.s.R().CountOtherNodeSlotRequests(ctx, spaceID)
	return n > 0, err
}

// ControlAtLimit reports whether a space's control is parked or live at a usage limit, so it wouldn't react to a
// message now. A control that waits for its planned restart while it is still alive isn't parked.
func ControlAtLimit(ctx context.Context, q *db.Queries, spaceID string) (bool, error) {
	if n, err := q.CountControlRunsAtLimit(ctx, spaceID); err != nil || n > 0 {
		return n > 0, err
	}
	w, err := controlWait(ctx, q, spaceID)
	return err == nil && w != nil && !restartArmed(*w), err
}

// slotWaitTx decides how a refused resume is put off when the run waits, or waited, for a worker slot. While its space
// can't start it (paused, relocating, its node away or drained, its own limit or budget), it keeps waiting for the slot,
// so the space keeps its place; the hold wakes it. A hold given to it while its refused launch was on its way is taken up
// at once.
func (svc *Service) slotWaitTx(ctx context.Context, tx *store.Tx, w db.LimitWait, at time.Time, reason string) (time.Time, string, error) {
	switch reason {
	case WaitNodeFull:
		r, err := tx.Q.GetNodeSlotRequest(ctx, w.SpaceID)
		if errors.Is(err, sql.ErrNoRows) {
			return at, reason, nil
		}
		if err == nil && r.HoldUntil.Valid && r.HoldWaitID == w.ID {
			at = tx.Now
		}
		return at, reason, err
	case WaitSpacePaused, WaitSpaceRelocating, WaitNodeOffline, WaitNodeDraining, WaitSpaceFull, WaitInterrupted:
		if w.LastError == WaitNodeFull {
			return minTime(at, tx.Now.Add(limitRetrySlot)), WaitNodeFull, nil
		}
	}
	return at, reason, nil
}
