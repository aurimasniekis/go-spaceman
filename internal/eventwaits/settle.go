package eventwaits

import (
	"context"
	"errors"
	"slices"

	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// The end of an agent instance (ADR-0123 §9.3). A wait belongs to its agent instance and its result is addressed to the
// instance, so a relaunch of the instance by SpaceMan (limit-wait resume, account switch, switch-back, watchdog restart)
// moves nothing. A relocation never relaunches a run: its runs end, the check waits for it to end, then checks the
// space. Only when the instance has ended for good are its waits cancelled (end reason ended) and its unread results
// routed to control (route reason instance_ended), in one transaction. OnRunEnded fires for every end, including the
// stops that precede a relaunch and a relocation's, so the predicate is explicit; it is checked again at each
// transition that can make it true later, and once at central start. No polling.

// EndReasonEnded is the end reason of a wait cancelled because its instance ended for good.
const EndReasonEnded = "ended"

// Messages writes wait results and routes an ended instance's unread results (messages.Service through an adapter).
type Messages interface {
	// SendResultTx writes a system notification inside tx and returns its ID; a repeat of (sender, dedup key) returns
	// the first one's.
	SendResultTx(ctx context.Context, tx *store.Tx, spaceID, toKind, toID, subject, body, dedupKey string) (string, error)
	// RouteInstanceToControlTx moves the unacknowledged messages to an instance to control, with the route reason
	// instance_ended, and returns how many moved.
	RouteInstanceToControlTx(ctx context.Context, tx *store.Tx, spaceID, instanceID string) (int, error)
}

// deliver is the default delivery hook with Options.Messages: the result message (§6.3) to the wait's recipient (§6.2).
// A result to an instance that has already ended for good (an end check that failed, or a timeout after the end) goes
// on to control in the same transaction, so it is never left unread.
func (svc *Service) deliver(ctx context.Context, tx *store.Tx, w *Wait) (string, error) {
	subject, body := RenderResult(w)
	toKind, toID := ResultRecipient(w)
	id, err := svc.o.Messages.SendResultTx(ctx, tx, w.SpaceID, toKind, toID, subject, body, ResultDedupKey(w.ID))
	if err != nil || toKind != "instance" {
		return id, err
	}
	ended, err := svc.endedTx(ctx, tx, w.SpaceID, w.InstanceID)
	if err != nil || !ended {
		return id, err
	}
	_, err = svc.o.Messages.RouteInstanceToControlTx(ctx, tx, w.SpaceID, w.InstanceID)
	return id, err
}

// endedTx is the §9.3 predicate: no run of the instance is live (fleet.Live), no limit wait of it is waiting or resuming,
// no account switch of it is active, no relocation of the space is in progress, no knowledge-base session of it is new, active or sleeping, and it is not control's instance.
func (svc *Service) endedTx(ctx context.Context, tx *store.Tx, spaceID, instanceID string) (bool, error) {
	c, err := tx.Q.InstanceEndCheck(ctx, db.InstanceEndCheckParams{SpaceID: spaceID, InstanceID: instanceID})
	if err != nil {
		return false, err
	}
	return c.Live == 0 && c.LimitWaits == 0 && c.Switches == 0 && c.Relocations == 0 && c.KbSessions == 0 && c.Control == 0, nil
}

// Settled is what one end check did.
type Settled struct {
	// Ended: the instance has ended for good.
	Ended bool
	// Cancelled counts the open waits cancelled; Routed the unread results moved to control.
	Cancelled, Routed int
}

// SettleInstance runs the end check of one agent instance in one write transaction: when it has ended for good, its
// open waits are cancelled (end reason ended, no result) and its unread instance messages move to control.
func (svc *Service) SettleInstance(ctx context.Context, spaceID, instanceID string) (Settled, error) {
	var out Settled
	if spaceID == "" || instanceID == "" {
		return out, nil
	}
	if work, err := svc.s.R().InstanceHasSettleWork(ctx, db.InstanceHasSettleWorkParams{SpaceID: spaceID, InstanceID: instanceID}); err == nil && work == 0 {
		return out, nil // nothing to cancel or route: no write transaction (Ended stays unset, the instance was not checked)
	}
	err := svc.s.W().TxNamed(ctx, "eventwaits.settle", func(tx *store.Tx) error {
		out = Settled{}
		ended, err := svc.endedTx(ctx, tx, spaceID, instanceID)
		if err != nil || !ended {
			return err
		}
		out.Ended = true
		rows, err := tx.Q.ListOpenEventWaitsOfInstance(ctx, db.ListOpenEventWaitsOfInstanceParams{SpaceID: spaceID, InstanceID: instanceID})
		if err != nil {
			return err
		}
		for _, r := range rows {
			w, _ := fromRow(r)
			w.Outcome = Outcome{Reason: "The agent instance ended."}
			ok, err := svc.resolve(ctx, tx, w, StateCancelled, EndReasonEnded, systemActor)
			if err != nil {
				return err
			}
			if ok {
				out.Cancelled++
			}
		}
		if svc.o.Messages != nil {
			if out.Routed, err = svc.o.Messages.RouteInstanceToControlTx(ctx, tx, spaceID, instanceID); err != nil {
				return err
			}
		}
		if out.Cancelled > 0 && svc.o.Kick != nil {
			tx.AfterCommit(svc.o.Kick)
		}
		return nil
	})
	if err == nil && (out.Cancelled > 0 || out.Routed > 0) {
		svc.o.Log.Info("agent instance ended: waits settled", "space", spaceID, "instance", instanceID, "cancelled", out.Cancelled, "routed", out.Routed)
	}
	return out, err
}

// EndReasonSpaceArchived is the end reason of a wait cancelled because its space was archived.
const EndReasonSpaceArchived = "space_archived"

// CancelSpace cancels every open wait of a space (end reason space_archived, no result message) in one write
// transaction, and returns how many it cancelled. An archived space's agents never run again, so nothing is left to read
// a result and a wait would only sit open until its timeout.
func (svc *Service) CancelSpace(ctx context.Context, spaceID string) (int, error) {
	var n int
	if spaceID == "" {
		return 0, nil
	}
	if open, err := svc.s.R().CountOpenEventWaitsOfSpace(ctx, spaceID); err == nil && open == 0 {
		return 0, nil // nothing to cancel: no write transaction
	}
	err := svc.s.W().TxNamed(ctx, "eventwaits.cancel_space", func(tx *store.Tx) error {
		n = 0
		rows, err := tx.Q.ListOpenEventWaitsOfSpace(ctx, spaceID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			w, _ := fromRow(r)
			w.Outcome = Outcome{Reason: "The space was archived."}
			ok, err := svc.resolve(ctx, tx, w, StateCancelled, EndReasonSpaceArchived, systemActor)
			if err != nil {
				return err
			}
			if ok {
				n++
			}
		}
		if n > 0 && svc.o.Kick != nil {
			tx.AfterCommit(svc.o.Kick)
		}
		return nil
	})
	if err == nil && n > 0 {
		svc.o.Log.Info("space archived: waits cancelled", "space", spaceID, "cancelled", n)
	}
	return n, err
}

// SpaceArchived cancels the open waits of a space that was just archived (fleet's OnSpaceState), under the service's base
// context; a failure is logged, and the waits then end by their timeouts.
func (svc *Service) SpaceArchived(spaceID string) {
	svc.do(func(ctx context.Context) {
		if _, err := svc.CancelSpace(ctx, spaceID); err != nil && ctx.Err() == nil {
			svc.o.Log.Warn("cancelling the waits of an archived space failed", "space", spaceID, "err", err)
		}
	})
}

// SettleSpace runs the end check of every instance of a space (every space when spaceID is "") that has open waits or
// unread instance messages: a relocation that ended, and central's start.
func (svc *Service) SettleSpace(ctx context.Context, spaceID string) error {
	type key struct{ space, instance string }
	var keys []key
	waits, err := svc.s.R().ListInstancesWithOpenEventWaits(ctx, spaceID)
	if err != nil {
		return err
	}
	for _, r := range waits {
		keys = append(keys, key{r.SpaceID, r.InstanceID})
	}
	msgs, err := svc.s.R().ListInstancesWithUnreadMessages(ctx, spaceID)
	if err != nil {
		return err
	}
	for _, r := range msgs {
		if k := (key{r.SpaceID, r.ToID}); !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	var errs []error
	for _, k := range keys {
		if ctx.Err() != nil {
			break
		}
		if _, err := svc.SettleInstance(ctx, k.space, k.instance); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, ctx.Err())...)
}

// do runs f under the service's base context (fleet hooks bring no context of their own).
func (svc *Service) do(f func(ctx context.Context)) {
	f(svc.base)
}

// RunEnded runs the end check of an ended run's instance (fleet's OnRunEnded).
func (svc *Service) RunEnded(runID string) {
	svc.do(func(ctx context.Context) { svc.runEnded(ctx, runID) })
}

func (svc *Service) runEnded(ctx context.Context, runID string) {
	r, err := svc.s.R().GetRun(ctx, runID)
	if err != nil {
		svc.o.Log.Warn("event waits: read the ended run", "run", runID, "error", err.Error())
		return
	}
	if _, err := svc.SettleInstance(ctx, r.SpaceID, r.InstanceID); err != nil {
		svc.o.Log.Warn("event waits: end check", "run", runID, "error", err.Error())
	}
}

// InstanceMayEnd runs the end check after a transition that can make it true (a limit wait released, cancelled or
// failed; an account switch ended; a relocation ended). An empty instanceID checks every instance of the space.
func (svc *Service) InstanceMayEnd(spaceID, instanceID string) {
	svc.do(func(ctx context.Context) { svc.instanceMayEnd(ctx, spaceID, instanceID) })
}

func (svc *Service) instanceMayEnd(ctx context.Context, spaceID, instanceID string) {
	var err error
	if instanceID == "" {
		err = svc.SettleSpace(ctx, spaceID)
	} else {
		_, err = svc.SettleInstance(ctx, spaceID, instanceID)
	}
	if err != nil {
		svc.o.Log.Warn("event waits: end check", "space", spaceID, "error", err.Error())
	}
}
