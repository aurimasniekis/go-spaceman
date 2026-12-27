package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Restarting one run on purpose (ADR-0127, plan §5.2). A person asks for it; the run is stopped and comes back as a new
// run of the same instance through the limit-wait machinery of ADR-0079, with the cause planned_restart: --resume of its
// session, the same worktree, its task pointed at the new run, under every check of a launch.
//
// The wait is written when the restart is asked for. While it is armed (waiting, with the reason waiting_for_idle) the
// run is still alive and resume_at is the deadline for its idle point; at an idle report, at the deadline or when the
// run ends by itself the wait is parked: it takes the run's session and task as they are then, and the run is stopped.
// From there it is an ordinary wait. An armed restart does not stop its run while the run could not start again (its
// space paused or relocating, its node draining or not connected) or while a person has taken over its terminal: it stays armed, and
// its deadline moves on. Only an armed restart can be cancelled (CancelRestart). A planned restart is not a failure and not an account switch: it counts neither
// toward the cap of ADR-0098 nor toward the switch budget, and a later wait of the chain starts its own release time.

const (
	// WaitCausePlannedRestart is the cause of the wait of a run somebody restarts on purpose.
	WaitCausePlannedRestart = "planned_restart"
	// WaitForIdle is the fixed reason of a planned restart that still waits for its live run's idle point.
	WaitForIdle = "waiting_for_idle"
	// EndPlannedRestart is the end reason of a run SpaceMan stopped for a planned restart.
	EndPlannedRestart = "planned_restart"

	// RestartWhenIdle restarts at the run's next idle point, RestartNow at once.
	RestartWhenIdle = "idle"
	RestartNow      = "now"

	// restartArmMax is how long a planned restart waits for the idle point before the run is interrupted.
	restartArmMax = 10 * time.Minute

	// whyDrain is parkRestartTx's why for a run parked by its node's drain (drain.go).
	whyDrain = "node_drain"
)

// restartArmed reports whether a wait is a planned restart whose run is still alive, waiting for its idle point.
func restartArmed(w db.LimitWait) bool {
	return w.Cause == WaitCausePlannedRestart && w.State == WaitWaiting && w.LastError == WaitForIdle
}

// armedRestart returns the armed planned restart of a run, or nil.
func armedRestart(ctx context.Context, q *db.Queries, runID string) (*db.LimitWait, error) {
	w, err := q.GetLimitWaitByRun(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !restartArmed(w) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return &w, nil
}

// RestartRun restarts a live run on purpose: when is idle (the default: at its next idle point, interrupted after
// restartArmMax) or now. It returns the wait that brings the run back. Asking again while the restart is under way
// changes nothing, except that now ends the wait for the idle point.
func (svc *Service) RestartRun(ctx context.Context, actor audit.Actor, runID, when, reason string) (*LimitWait, error) {
	if when == "" {
		when = RestartWhenIdle
	}
	if when != RestartWhenIdle && when != RestartNow {
		return nil, apperr.New(apperr.CodeInvalid, "when must be idle or now")
	}
	var waitID string
	var givenUp *LimitWait // the restart was dropped instead: its row is gone
	err := svc.s.W().TxNamed(ctx, "fleet.restart_run", func(tx *store.Tx) error {
		givenUp = nil
		r, err := tx.Q.GetRun(ctx, runID)
		if errors.Is(err, sql.ErrNoRows) {
			return errRunNotFound
		} else if err != nil {
			return err
		}
		w, err := tx.Q.GetLimitWaitByRun(ctx, runID)
		switch {
		case err == nil && w.Cause == WaitCausePlannedRestart && (w.State == WaitWaiting || w.State == WaitResuming):
			waitID = w.ID
			if !restartArmed(w) || when != RestartNow || !Live(r.Observed) || r.Desired != "running" {
				return nil // already under way
			}
			if refused, err := svc.restartRefusedTx(ctx, tx, r); err != nil || refused != nil {
				return errors.Join(err, refused)
			}
		case err == nil && (w.State == WaitWaiting || w.State == WaitResuming):
			return apperr.New(apperr.CodePrecondition, "SpaceMan has parked this run already and will resume it; resume its wait instead")
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		default:
			if err := svc.restartAllowedTx(ctx, tx, r); err != nil {
				return err
			}
			if w, err = svc.armRestartTx(ctx, tx, r); err != nil {
				return err
			}
			waitID = w.ID
		}
		if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "run.restart_requested", Target: audit.Target{Type: "run", ID: r.ID},
			Details: map[string]any{"space_id": r.SpaceID, "when": when, "reason": reason, "limit_wait_id": w.ID}}); err != nil {
			return err
		}
		// now is a person's explicit interrupt, like a stop, so a takeover does not hold it back.
		at := when == RestartNow
		if !at && r.Observed == proto.RunRunning && idleStatus(r.Status) {
			_, takenOver, err := activeTakeover(ctx, tx.Q, r.ID, tx.Now)
			if err != nil {
				return err
			}
			at = !takenOver
		}
		if !at {
			return nil
		}
		if err := svc.parkRestartTx(ctx, tx, &w, r, when, false); err != nil {
			return err
		}
		if w.State == WaitCancelled {
			out := limitWaitFromRow(w)
			givenUp = &out
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if givenUp != nil {
		return givenUp, nil
	}
	return svc.getWait(ctx, waitID)
}

// restartAllowedTx refuses a planned restart that could not bring the run back now: nothing is stopped then.
func (svc *Service) restartAllowedTx(ctx context.Context, tx *store.Tx, r db.Run) error {
	if r.Kind == proto.KindInquiry {
		return apperr.New(apperr.CodePrecondition, "inquiry runs are never restarted")
	}
	if !parkKind(r.Kind) {
		return apperr.New(apperr.CodePrecondition, "knowledge-base and dreamer runs are not restarted; they are short, so let this one end")
	}
	if !Live(r.Observed) || r.Desired != "running" {
		return apperr.New(apperr.CodePrecondition, "the run is stopping or has ended; only a live run can be restarted")
	}
	if on, err := svc.armedSwitch(ctx, tx.Q, r.ID); err != nil {
		return err
	} else if on {
		return apperr.New(apperr.CodePrecondition, "the run is about to move to another account, which restarts it")
	}
	if _, finished, err := parkTaskOf(ctx, tx, r); err != nil {
		return err
	} else if finished {
		return apperr.New(apperr.CodePrecondition, "the run's task is finished; there is nothing for a new run to continue")
	}
	refused, err := svc.restartRefusedTx(ctx, tx, r)
	if err != nil {
		return err
	}
	return refused
}

// restartRefusedTx says why the run could not start again if it were stopped now (refused is nil when it could).
func (svc *Service) restartRefusedTx(ctx context.Context, tx *store.Tx, r db.Run) (refused, err error) {
	sp, err := tx.Q.GetSpace(ctx, r.SpaceID)
	if err != nil {
		return nil, err
	}
	switch {
	case sp.State != "active":
		return apperr.New(apperr.CodePrecondition, "the space is %s; the run could not start again", sp.State), nil
	case sp.DesiredNodeID.Valid:
		return apperr.New(apperr.CodePrecondition, "the space is relocating; the run could not start again until it finishes"), nil
	}
	if refused, err := nodeDraining(ctx, tx.Q, sp.NodeID); err != nil || refused != nil {
		return refused, err
	}
	lease, err := tx.Q.GetLease(ctx, r.SpaceID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (lease.State != "active" || !tx.Now.Before(time.UnixMicro(lease.ExpiresAt)) || lease.NodeID != sp.NodeID) {
		return nodeNotConnectedError{apperr.New(apperr.CodeUnavailable, "the space's node is not connected; the run could not start again")}, nil
	}
	return nil, err
}

// restartHeldTx reports whether an armed restart must leave its live run alone for now.
func (svc *Service) restartHeldTx(ctx context.Context, tx *store.Tx, r db.Run) (bool, error) {
	if _, takenOver, err := activeTakeover(ctx, tx.Q, r.ID, tx.Now); err != nil || takenOver {
		return takenOver, err
	}
	refused, err := svc.restartRefusedTx(ctx, tx, r)
	return refused != nil, err
}

// armRestartTx writes the wait of a planned restart: armed, due at the deadline for the idle point.
func (svc *Service) armRestartTx(ctx context.Context, tx *store.Tx, r db.Run) (db.LimitWait, error) {
	now := tx.NowMicros()
	w := db.LimitWait{ID: ids.New(ids.LimitWait), SpaceID: r.SpaceID, RunID: r.ID, RunKind: r.Kind, Role: r.Role, NodeID: r.NodeID, InstanceID: r.InstanceID,
		Harness: r.Harness, LaunchJson: r.LaunchJson, Cause: WaitCausePlannedRestart, State: WaitWaiting, LastError: WaitForIdle,
		ResumeAt: tx.Now.Add(restartArmMax).UnixMicro(), Version: 1, CreatedAt: now, UpdatedAt: now}
	// A run that was itself resumed was launched with a resume note: a fresh session needs the original prompt.
	prev, err := tx.Q.GetLimitWaitResumedInto(ctx, db.GetLimitWaitResumedIntoParams{SpaceID: r.SpaceID, NewRunID: r.ID})
	if err == nil {
		var spec, first LaunchSpec
		if json.Unmarshal([]byte(r.LaunchJson), &spec) == nil && json.Unmarshal([]byte(prev.LaunchJson), &first) == nil {
			spec.Prompt = first.Prompt
			if b, err := json.Marshal(spec); err == nil {
				w.LaunchJson = string(b)
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return w, err
	}
	// Only one wait per instance may be active; one an earlier run left waiting is pointless while this run lives.
	if old, err := tx.Q.GetActiveLimitWait(ctx, db.GetActiveLimitWaitParams{SpaceID: r.SpaceID, InstanceID: r.InstanceID}); err == nil {
		if err := svc.settleWaitTx(ctx, tx, old, WaitCancelled, WaitSuperseded, LimitWaitActor); err != nil {
			return w, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return w, err
	}
	if err := tx.Q.InsertPlannedRestart(ctx, db.InsertPlannedRestartParams{ID: w.ID, SpaceID: w.SpaceID, RunID: w.RunID, RunKind: w.RunKind, Role: w.Role,
		NodeID: w.NodeID, InstanceID: w.InstanceID, Harness: w.Harness, LaunchJson: w.LaunchJson, ResumeAt: w.ResumeAt, LastError: w.LastError,
		Cause: w.Cause, CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt}); err != nil {
		return w, err
	}
	tx.AfterCommit(svc.wakeDeadlines)
	return w, svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "created", 1)
}

// parkRestartTx turns an armed planned restart into a wait that resumes the run: with the run's session and task as
// they are now. A run that hasn't ended is stopped, and its end makes the wait due (restartEndTx); r carries its latest
// session and turn. why is idle, now, deadline, ended or node_drain, for the audit. A run whose task finished meanwhile is not
// restarted (giveUpRestartTx): w is then returned cancelled.
func (svc *Service) parkRestartTx(ctx context.Context, tx *store.Tx, w *db.LimitWait, r db.Run, why string, hasEnded bool) error {
	taskID, finished, err := parkTaskOf(ctx, tx, r)
	if err != nil {
		return err
	}
	if finished {
		return svc.giveUpRestartTx(ctx, tx, w, taskID, hasEnded)
	}
	if w.SessionID, err = interruptedSession(ctx, tx.Q, r); err != nil {
		return err
	}
	if r.Kind != "control" {
		if w.TaskID, err = activeTaskOf(ctx, tx, r.ID); err != nil {
			return err
		}
		w.ReleaseAt = sql.NullInt64{Int64: tx.Now.Add(svc.ulSettings(ctx, tx.Q, r.SpaceID).MaxWait).UnixMicro(), Valid: true}
	}
	// The end report brings the wait forward; until then the job only looks again now and then.
	at := tx.Now.Add(limitRetrySoon)
	if hasEnded {
		at = tx.Now
	}
	w.ResumeAt = at.UnixMicro()
	n, err := tx.Q.ParkPlannedRestart(ctx, db.ParkPlannedRestartParams{SessionID: w.SessionID, TaskID: w.TaskID, ResumeAt: w.ResumeAt, ReleaseAt: w.ReleaseAt,
		Now: tx.NowMicros(), ID: w.ID, Version: w.Version})
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.New(apperr.CodeConflict, "the restart changed meanwhile")
	}
	w.LastError, w.Version, w.UpdatedAt = "", w.Version+1, tx.NowMicros()
	if err := svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "updated", w.Version); err != nil {
		return err
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: LimitWaitActor, Action: "limit_wait.parked", Target: audit.Target{Type: "limit_wait", ID: w.ID},
		Details: map[string]any{"space_id": w.SpaceID, "run_id": r.ID, "why": why, "cause": w.Cause, "task_id": w.TaskID,
			"resume_at": time.UnixMicro(w.ResumeAt).UTC()}}); err != nil {
		return err
	}
	if svc.opts.OnLimitWaitTx != nil {
		if err := svc.opts.OnLimitWaitTx(ctx, tx, LimitWaitEvent{Wait: limitWaitFromRow(*w), Change: LimitWaitParked}); err != nil {
			return err
		}
	}
	if !hasEnded {
		msg := "SpaceMan restarts the run as asked; it continues as a new run"
		if why == whyDrain {
			msg = "the run's node is being drained; it continues as a new run when the drain is lifted"
		}
		if err := svc.stopRunTx(ctx, tx, r, "interrupt", msg); err != nil {
			return err
		}
		tx.AfterCommit(func() { svc.hub.Kick(r.NodeID) })
	}
	tx.AfterCommit(func() {
		svc.opts.Log.Info("run parked for a planned restart", slog.String(obs.FieldSpaceID, r.SpaceID), slog.String(obs.FieldRunID, r.ID), slog.String("reason", why))
		svc.wakeDeadlines()
	})
	return nil
}

// giveUpRestartTx settles an armed planned restart as task_moved: the run's task is finished, so a new run would have
// nothing to do. A live run is left running, not stopped: a restart was asked for, not a stop, and worker auto-stop
// (ADR-0120) treats it like any finished worker. Its wait is deleted then, as by CancelRestart, because a run has at most
// one and may still need it for a usage limit. An ended run keeps its wait, cancelled.
func (svc *Service) giveUpRestartTx(ctx context.Context, tx *store.Tx, w *db.LimitWait, taskID string, hasEnded bool) error {
	w.TaskID = taskID // for the audit and the returned wait
	if hasEnded {
		if err := svc.settleWaitTx(ctx, tx, *w, WaitCancelled, WaitTaskMoved, LimitWaitActor); err != nil {
			return err
		}
	} else {
		if err := tx.Q.DeleteLimitWait(ctx, w.ID); err != nil {
			return err
		}
		if err := svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "deleted", w.Version+1); err != nil {
			return err
		}
		svc.instanceMayEndTx(tx, w.SpaceID, w.InstanceID)
		if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: LimitWaitActor, Action: "limit_wait.cancelled", Target: audit.Target{Type: "limit_wait", ID: w.ID},
			Details: map[string]any{"space_id": w.SpaceID, "run_id": w.RunID, "task_id": w.TaskID, "reason": WaitTaskMoved}}); err != nil {
			return err
		}
	}
	w.State, w.LastError, w.Version, w.UpdatedAt = WaitCancelled, WaitTaskMoved, w.Version+1, tx.NowMicros()
	return nil
}

// restartAtIdleTx parks a run whose planned restart is armed when a report shows it at an idle point.
func (svc *Service) restartAtIdleTx(ctx context.Context, tx *store.Tx, runID, status string) error {
	if !idleStatus(status) {
		return nil
	}
	w, err := armedRestart(ctx, tx.Q, runID)
	if err != nil || w == nil {
		return err
	}
	r, err := tx.Q.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	if r.Desired != "running" || !Live(r.Observed) {
		return nil // somebody stopped it: its end cancels the restart
	}
	if held, err := svc.restartHeldTx(ctx, tx, r); err != nil || held {
		return err
	}
	return svc.parkRestartTx(ctx, tx, w, r, "idle", false)
}

// restartDueTx decides an armed planned restart at its deadline: a run that found no idle point is interrupted, one that
// ended without its report settling the restart comes back, and one somebody stopped does not. A live run that must be
// left alone gets a new deadline.
func (svc *Service) restartDueTx(ctx context.Context, tx *store.Tx, w db.LimitWait) error {
	r, err := tx.Q.GetRun(ctx, w.RunID)
	if err != nil {
		return err
	}
	if r.Desired != "running" {
		return svc.settleWaitTx(ctx, tx, w, WaitCancelled, WaitRunStopped, LimitWaitActor)
	}
	if !ended(r.Observed) {
		if held, err := svc.restartHeldTx(ctx, tx, r); err != nil {
			return err
		} else if held {
			return svc.deferWaitTx(ctx, tx, w, tx.Now.Add(restartArmMax), WaitForIdle)
		}
	}
	return svc.parkRestartTx(ctx, tx, &w, r, "deadline", ended(r.Observed))
}

// restartEndTx runs in the report transaction of a run's end, with r's latest session and turn. A parked planned
// restart is due now. An armed one is parked, since the run is wanted back, unless somebody stopped the run. It
// reports whether the planned restart took the end over, bringing the run back or giving it up, so no other wait is
// written for it.
func (svc *Service) restartEndTx(ctx context.Context, tx *store.Tx, r db.Run) (bool, error) {
	w, err := tx.Q.GetLimitWaitByRun(ctx, r.ID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (w.Cause != WaitCausePlannedRestart || w.State != WaitWaiting) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	switch {
	case !restartArmed(w):
		if w.SessionID == "" {
			// The run's last reports may name a session that wasn't known when it was parked: Codex tells it late.
			if w.SessionID, err = interruptedSession(ctx, tx.Q, r); err != nil {
				return false, err
			}
		}
		if n, err := tx.Q.ParkPlannedRestart(ctx, db.ParkPlannedRestartParams{SessionID: w.SessionID, TaskID: w.TaskID, ResumeAt: tx.NowMicros(),
			ReleaseAt: w.ReleaseAt, Now: tx.NowMicros(), ID: w.ID, Version: w.Version}); err != nil || n == 0 {
			return true, err
		}
		if err := svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "updated", w.Version+1); err != nil {
			return false, err
		}
		tx.AfterCommit(svc.wakeDeadlines)
		return true, nil
	case r.Desired != "running":
		return false, svc.settleWaitTx(ctx, tx, w, WaitCancelled, WaitRunStopped, LimitWaitActor)
	}
	err = svc.parkRestartTx(ctx, tx, &w, r, "ended", true)
	return true, err
}

// CancelRestart calls off the armed planned restart of a run: the run goes on as if nothing had been asked. It only
// cancels: once the run is parked, being stopped or already restarted it is refused and nothing changes, so a cancel
// that comes too late never gives the run up. The wait's row is deleted, because a run has at most one and may still need
// it for a usage limit; the wait is returned as cancelled.
func (svc *Service) CancelRestart(ctx context.Context, actor audit.Actor, runID string) (*LimitWait, error) {
	var out LimitWait
	err := svc.s.W().TxNamed(ctx, "fleet.restart_cancel", func(tx *store.Tx) error {
		w, err := tx.Q.GetLimitWaitByRun(ctx, runID)
		switch {
		case errors.Is(err, sql.ErrNoRows) || err == nil && w.Cause != WaitCausePlannedRestart:
			return apperr.New(apperr.CodePrecondition, "no restart of this run is waiting; there is nothing to cancel")
		case err != nil:
			return err
		case w.State == WaitResumed:
			return apperr.New(apperr.CodePrecondition, "the run has restarted already; it is too late to cancel")
		case w.State == WaitReleased || w.State == WaitCancelled:
			return apperr.New(apperr.CodePrecondition, "the restart is over already; there is nothing to cancel")
		case !restartArmed(w):
			return apperr.New(apperr.CodePrecondition, "the run is already restarting; it is too late to cancel")
		}
		if err := tx.Q.DeleteLimitWait(ctx, w.ID); err != nil {
			return err
		}
		if err := svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "deleted", w.Version+1); err != nil {
			return err
		}
		svc.instanceMayEndTx(tx, w.SpaceID, w.InstanceID)
		if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "run.restart_cancelled", Target: audit.Target{Type: "run", ID: w.RunID},
			Details: map[string]any{"space_id": w.SpaceID, "limit_wait_id": w.ID}}); err != nil {
			return err
		}
		w.State, w.LastError, w.Version, w.UpdatedAt = WaitCancelled, WaitReleasedByOp, w.Version+1, tx.NowMicros()
		out = limitWaitFromRow(w)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
