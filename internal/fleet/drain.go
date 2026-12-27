package fleet

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Draining a node (ADR-0127, plan §5.3): a person empties it, for example to restart its runner host. A draining node
// takes no new launch (LaunchRun checks it in its transaction), and its live runs go on (wait), are parked at their next
// idle point or at the deadline and come back when the drain is lifted (park), or are stopped for good (stop).
//
// Parking is a planned restart (plannedrestart.go) whose resume is refused while the node drains, with the reason
// node_draining. Nothing is written for a run before it is parked, so lifting or changing a drain leaves the runs it has
// not reached yet as they are. Runs are parked in the transaction of their idle report; the limit-wait job stops or parks
// the others (drainRuns), each in its own transaction.

const (
	// DrainWait lets live runs go on until they end, DrainPark parks them, DrainStop stops them.
	DrainWait = "wait"
	DrainPark = "park"
	DrainStop = "stop"

	// WaitNodeDraining is the fixed reason of a wait that can't resume because its node is being drained.
	WaitNodeDraining = "node_draining"

	// drainEvery is how often the job looks again at live runs a drain has to stop but could not yet.
	drainEvery = time.Minute
)

// DrainActor parks and stops the runs of a draining node; node.drain_started names the person who asked.
var DrainActor = audit.Actor{Type: audit.ActorSystem, ID: "node-drain"}

// NodeDrain is a node's drain, while it has one.
type NodeDrain struct {
	Mode      string     `json:"mode" enum:"wait,park,stop" doc:"What happens to the live runs: wait, they go on until they end; park, they are parked at their next idle point or at the deadline and resume when the drain is lifted; stop, they are stopped and not resumed"`
	StartedAt time.Time  `json:"started_at"`
	Deadline  *time.Time `json:"deadline,omitempty" doc:"Only with park: when runs that found no idle point are interrupted"`
}

func drainOf(r db.Node) *NodeDrain {
	if r.DrainMode == "" {
		return nil
	}
	return &NodeDrain{Mode: r.DrainMode, StartedAt: time.UnixMicro(r.DrainStartedAt.Int64).UTC(), Deadline: microsPtr(r.DrainDeadline)}
}

// errNodeDraining marks the launch refusal of a draining node.
var errNodeDraining = errors.New("node draining")

// nodeDrainingError is that refusal: an apperr.Error that also matches errNodeDraining.
type nodeDrainingError struct{ err *apperr.Error }

func (e nodeDrainingError) Error() string      { return e.err.Error() }
func (e nodeDrainingError) Unwrap() error      { return e.err }
func (nodeDrainingError) Is(target error) bool { return target == errNodeDraining }

// IsNodeDraining reports whether a launch was refused because the space's node is being drained: not a fault, it ends
// when a person lifts the drain.
func IsNodeDraining(err error) bool { return errors.Is(err, errNodeDraining) }

// nodeDraining returns the refusal of a launch on a draining node, or nil.
func nodeDraining(ctx context.Context, q *db.Queries, nodeID string) (refused, err error) {
	n, err := q.GetNode(ctx, nodeID)
	if err != nil || n.DrainMode == "" {
		return nil, err
	}
	return nodeDrainingError{apperr.New(apperr.CodePrecondition, "the space's node is being drained (%s); no new work starts on it until the drain is lifted", n.DrainMode)}, nil
}

// DrainNode starts draining a node, or changes the mode of its drain. Asking for the mode it has changes nothing.
func (svc *Service) DrainNode(ctx context.Context, actor audit.Actor, id, mode, reason string) (*Node, error) {
	if mode != DrainWait && mode != DrainPark && mode != DrainStop {
		return nil, apperr.New(apperr.CodeInvalid, "mode must be wait, park or stop")
	}
	err := svc.s.W().TxNamed(ctx, "fleet.drain_node", func(tx *store.Tx) error {
		n, err := tx.Q.GetNode(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return errNodeNotFound
		} else if err != nil {
			return err
		}
		if n.State == "revoked" {
			return apperr.New(apperr.CodePrecondition, "the node is revoked; there is nothing to drain")
		}
		if n.DrainMode == mode {
			return nil
		}
		started := n.DrainStartedAt
		if n.DrainMode == "" {
			started = sql.NullInt64{Int64: tx.NowMicros(), Valid: true}
		}
		details := map[string]any{"mode": mode, "previous_mode": n.DrainMode, "reason": reason}
		var deadline sql.NullInt64
		if mode == DrainPark {
			at := tx.Now.Add(restartArmMax)
			deadline = sql.NullInt64{Int64: at.UnixMicro(), Valid: true}
			details["deadline"] = at.UTC()
		}
		return svc.setDrainTx(ctx, tx, actor, n, db.SetNodeDrainParams{DrainMode: mode, DrainStartedAt: started, DrainDeadline: deadline},
			"node.drain_started", details)
	})
	if err != nil {
		return nil, err
	}
	return svc.GetNode(ctx, id)
}

// LiftNodeDrain ends a node's drain: launches are admitted again and the runs waiting for it resume, in the batches of
// the limit-wait job. Lifting no drain changes nothing.
func (svc *Service) LiftNodeDrain(ctx context.Context, actor audit.Actor, id string) (*Node, error) {
	lifted := false
	err := svc.s.W().TxNamed(ctx, "fleet.lift_drain", func(tx *store.Tx) error {
		lifted = false
		n, err := tx.Q.GetNode(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return errNodeNotFound
		} else if err != nil || n.DrainMode == "" {
			return err
		}
		lifted = true
		// The runs the drain parked claim their slots from now on (ADR-0131 decision 7).
		if err := tx.Q.StartNodeSlotClaims(ctx, db.StartNodeSlotClaimsParams{Now: tx.NowMicros(), NodeID: id}); err != nil {
			return err
		}
		return svc.setDrainTx(ctx, tx, actor, n, db.SetNodeDrainParams{}, "node.drain_lifted", map[string]any{"mode": n.DrainMode})
	})
	if err != nil {
		return nil, err
	}
	if lifted {
		svc.wakeNodeWaits(ctx, id, WaitNodeDraining)
	}
	return svc.GetNode(ctx, id)
}

func (svc *Service) setDrainTx(ctx context.Context, tx *store.Tx, actor audit.Actor, n db.Node, p db.SetNodeDrainParams, action string, details map[string]any) error {
	p.ID, p.Now = n.ID, tx.NowMicros()
	if _, err := tx.Q.SetNodeDrain(ctx, p); err != nil {
		return err
	}
	if err := svc.record(ctx, tx, "", "node", n.ID, "updated", n.Version+1); err != nil {
		return err
	}
	tx.AfterCommit(func() {
		svc.lw.mu.Lock()
		svc.lw.drainAt = time.Time{} // look at its runs now
		svc.lw.mu.Unlock()
		svc.wakeDeadlines()
		svc.slotsChanged()
	})
	_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: action, Target: audit.Target{Type: "node", ID: n.ID}, Details: details})
	return err
}

// nextDrain is when drainRuns is next due: zero while no drain has a run to stop.
func (svc *Service) nextDrain(ctx context.Context, q *db.Queries, now time.Time) (time.Time, error) {
	nodes, err := q.ListDrainingNodes(ctx)
	if err != nil || len(nodes) == 0 {
		return time.Time{}, err
	}
	if runs, err := q.ListRunsToDrain(ctx); err != nil || len(runs) == 0 {
		return time.Time{}, err
	}
	svc.lw.mu.Lock()
	at := svc.lw.drainAt
	svc.lw.mu.Unlock()
	if at.IsZero() {
		return now, nil
	}
	for _, n := range nodes {
		if d := time.UnixMicro(n.DrainDeadline.Int64); n.DrainDeadline.Valid && d.After(now) {
			at = minTime(at, d)
		}
	}
	return at, nil
}

// drainRuns stops or parks the live runs of draining nodes that are due: every run with stop; with park the idle ones,
// and all once the deadline has passed. A run that must be left alone for now is looked at again after drainEvery.
func (svc *Service) drainRuns(ctx context.Context, now time.Time) (int, error) {
	// Set before the runs are read: a drain started meanwhile resets it, and its runs are looked at in the next round.
	svc.lw.mu.Lock()
	svc.lw.drainAt = now.Add(drainEvery)
	svc.lw.mu.Unlock()
	runs, err := svc.s.R().ListRunsToDrain(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, r := range runs {
		done := false
		err := svc.s.W().TxNamed(ctx, "fleet.drain_run", func(tx *store.Tx) error {
			var err error
			done, err = svc.drainRunTx(ctx, tx, r.ID)
			return err
		})
		if err != nil {
			errs = append(errs, err)
		} else if done {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// drainRunTx does what its node's drain asks for a live run now, and reports whether it was stopped.
func (svc *Service) drainRunTx(ctx context.Context, tx *store.Tx, runID string) (bool, error) {
	r, err := tx.Q.GetRun(ctx, runID)
	if err != nil || r.Desired != "running" || !Live(r.Observed) {
		return false, err
	}
	n, err := tx.Q.GetNode(ctx, r.NodeID)
	if err != nil {
		return false, err
	}
	switch n.DrainMode {
	case DrainStop:
		return true, svc.drainStopTx(ctx, tx, r)
	case DrainPark:
		idle := r.Observed == proto.RunRunning && (idleStatus(r.Status) || stoppedAtSignIn(r.Status, r.StatusKind))
		if idle || !tx.Now.Before(time.UnixMicro(n.DrainDeadline.Int64)) {
			return svc.drainParkTx(ctx, tx, r)
		}
	}
	return false, nil
}

// drainStopTx stops a run for good, as StopRun does: a wait it has is given up.
func (svc *Service) drainStopTx(ctx context.Context, tx *store.Tx, r db.Run) error {
	w, err := tx.Q.GetLimitWaitByRun(ctx, r.ID)
	if err == nil && (w.State == WaitWaiting || w.State == WaitResuming) {
		err = svc.settleWaitTx(ctx, tx, w, WaitCancelled, WaitRunStopped, DrainActor)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	const reason = "the node is being drained"
	if err := svc.stopRunTx(ctx, tx, r, "interrupt", reason); err != nil {
		return err
	}
	tx.AfterCommit(func() { svc.hub.Kick(r.NodeID) })
	_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: DrainActor, Action: "run.stop_requested", Target: audit.Target{Type: "run", ID: r.ID},
		Details: map[string]any{"mode": "interrupt", "reason": reason}})
	return err
}

// drainParkTx parks a run as a planned restart; its resume waits for the drain to be lifted. Left alone, and still
// counted as live, are: a run of a kind that isn't parked and one whose task is finished (they end by themselves; nothing
// would bring them back), one about to move to another account (the move parks it), one a person has taken over, and one
// whose space is relocating (the relocation decides about its runs).
func (svc *Service) drainParkTx(ctx context.Context, tx *store.Tx, r db.Run) (bool, error) {
	if ok, err := svc.drainParksTx(ctx, tx, r); err != nil || !ok {
		return false, err
	}
	w, err := tx.Q.GetLimitWaitByRun(ctx, r.ID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if w, err = svc.armRestartTx(ctx, tx, r); err != nil {
			return false, err
		}
	case err != nil:
		return false, err
	case !restartArmed(w):
		return false, nil // a run has one wait, and this one decides
	}
	return true, svc.parkRestartTx(ctx, tx, &w, r, whyDrain, false)
}

// drainParksTx reports whether a drain with park parks the run: false for those drainParkTx leaves alone, its wait
// apart.
func (svc *Service) drainParksTx(ctx context.Context, tx *store.Tx, r db.Run) (bool, error) {
	if !parkKind(r.Kind) {
		return false, nil
	}
	if on, err := svc.armedSwitch(ctx, tx.Q, r.ID); err != nil || on {
		return false, err
	}
	if _, on, err := activeTakeover(ctx, tx.Q, r.ID, tx.Now); err != nil || on {
		return false, err
	}
	if sp, err := tx.Q.GetSpace(ctx, r.SpaceID); err != nil || sp.DesiredNodeID.Valid {
		return false, err
	}
	_, finished, err := parkTaskOf(ctx, tx, r)
	return err == nil && !finished, err
}

// drainAtIdleTx parks a run of a node drained with park when a report shows it at an idle point, or blocked at its
// sign-in prompt, which it would otherwise sit at until the deadline.
func (svc *Service) drainAtIdleTx(ctx context.Context, tx *store.Tx, runID, status, kind string) error {
	if !idleStatus(status) && !stoppedAtSignIn(status, kind) {
		return nil
	}
	r, err := tx.Q.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	n, err := tx.Q.GetNode(ctx, r.NodeID)
	if err != nil || n.DrainMode != DrainPark {
		return err
	}
	_, err = svc.drainRunTx(ctx, tx, runID)
	return err
}
