package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Resuming runs an agent restart stopped (ADR-0098). herdr-core ends the process of a run whose node agent restarted
// with the reason stopped_by_restart; central sees it as an ordinary exit. A run that ends that way while it is still
// wanted (desired running) is brought back through the limit-wait machinery of ADR-0079 with the cause agent_restart:
// the same instance, --resume of its session, the same worktree, the task pointed at the new run, under the usual
// slot, budget and account checks of a launch. Control hears one message when it resumes, or when SpaceMan gives up.

const (
	// EndStoppedByRestart is the end reason herdr-core gives a process the agent's restart stopped.
	EndStoppedByRestart = "stopped_by_restart"
	// WaitCauseRestart is the cause of a wait written for such a run (limit_waits.cause; '' is a usage limit).
	WaitCauseRestart = "agent_restart"
	// WaitRestartCap is the fixed reason of a wait given up because the run was stopped by a restart too often.
	WaitRestartCap = "restart_cap"

	// restartMaxResumes bounds the automatic resumes of one chain; the next restart gives the task back and tells control.
	restartMaxResumes = 3
	// restartStableAfter is how long a resumed run must have lived for its end not to count against the cap.
	restartStableAfter = 30 * time.Minute
	// restartResumeDelay is the delay before the first resume, doubling with each attempt (the node's agent is still
	// coming up, and a crash loop must not spin).
	restartResumeDelay = 15 * time.Second
)

// restartEndedTx runs in the report transaction of a worker run that ended stopped_by_restart while desired running.
// It writes a wait that resumes the run, or, when it must not be resumed, leaves the run to the ordinary run-ended
// notice (no task, or the task is in review: the work is done and waits for acceptance) or gives it up after the cap
// (the task goes back to the queue ready and unassigned, control is told to relaunch). sessionID and turn are the
// node's latest for the run.
func (svc *Service) restartEndedTx(ctx context.Context, tx *store.Tx, r db.Run, sessionID string, turn int64) error {
	if r.Kind != "worker" && r.Kind != "diagnostic" { // control is restarted by its supervisor
		return nil
	}
	if _, err := tx.Q.GetLimitWaitByRun(ctx, r.ID); err == nil {
		return nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	taskID, err := activeTaskOf(ctx, tx, r.ID)
	if err != nil || taskID == "" {
		return err // nothing to carry on: the run-ended notice tells control
	}
	if t, err := tx.Q.GetTask(ctx, taskID); err != nil {
		return err
	} else if t.Status == "review" {
		return nil // the worker finished: the task keeps waiting for acceptance, and a resume would only restart an idle agent
	}
	now := tx.Now
	w := db.LimitWait{ID: ids.New(ids.LimitWait), SpaceID: r.SpaceID, RunID: r.ID, TaskID: taskID, RunKind: r.Kind, Role: r.Role, NodeID: r.NodeID,
		InstanceID: r.InstanceID, Harness: r.Harness, LaunchJson: r.LaunchJson, Cause: WaitCauseRestart, State: WaitWaiting, Version: 1,
		CreatedAt: now.UnixMicro(), UpdatedAt: now.UnixMicro()}
	// The session to resume: the run's once it finished a turn, or the one it was itself resumed with (a resumed run
	// restarted again before its first turn still has the conversation).
	pr := r
	if sessionID != "" {
		pr.SessionID = sessionID
	}
	pr.Turn = max(pr.Turn, turn)
	if w.SessionID, err = resumableSession(ctx, tx.Q, pr); err != nil {
		return err
	}
	prev, err := tx.Q.GetLimitWaitResumedInto(ctx, db.GetLimitWaitResumedIntoParams{SpaceID: r.SpaceID, NewRunID: r.ID})
	switch {
	case err == nil:
		// Consecutive restarts count against the cap and share one release deadline; a resumed run that lived on for a
		// while starts the count and the deadline again.
		stable := r.StartedAt.Valid && now.Sub(time.UnixMicro(r.StartedAt.Int64)) >= restartStableAfter
		if prev.Cause == WaitCauseRestart && !stable {
			w.Attempts = prev.Attempts
		}
		if !stable && prev.Cause != WaitCausePlannedRestart {
			w.ReleaseAt = prev.ReleaseAt
		}
		// The resumed run was launched with the resume note: a later fresh session needs the original prompt.
		var spec, first LaunchSpec
		if json.Unmarshal([]byte(r.LaunchJson), &spec) == nil && json.Unmarshal([]byte(prev.LaunchJson), &first) == nil {
			spec.Prompt = first.Prompt
			if b, err := json.Marshal(spec); err == nil {
				w.LaunchJson = string(b)
			}
		}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	// Decide whether this wait is resumed or given up at once before touching the instance's other wait: a wait that is
	// given up on the spot must not displace one that still waits.
	old, err := tx.Q.GetActiveLimitWait(ctx, db.GetActiveLimitWaitParams{SpaceID: r.SpaceID, InstanceID: r.InstanceID})
	hasOld := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	capped := w.Attempts >= restartMaxResumes
	if capped && hasOld {
		// Only one wait per instance may be active, so the given-up wait is not written and the existing one stays. The
		// task still goes back to the queue and control is told, as for a written one.
		return svc.restartCappedTx(ctx, tx, w)
	}
	if hasOld {
		if err := svc.settleWaitTx(ctx, tx, old, WaitCancelled, WaitSuperseded, LimitWaitActor); err != nil {
			return err
		}
	}
	if !w.ReleaseAt.Valid {
		w.ReleaseAt = sql.NullInt64{Int64: now.Add(svc.ulSettings(ctx, tx.Q, r.SpaceID).MaxWait).UnixMicro(), Valid: true}
	}
	delay := restartResumeDelay << min(w.Attempts, 6)
	w.ResumeAt = now.Add(delay).UnixMicro()
	if err := tx.Q.InsertLimitWait(ctx, db.InsertLimitWaitParams{ID: w.ID, SpaceID: w.SpaceID, RunID: w.RunID, TaskID: w.TaskID, RunKind: w.RunKind,
		Role: w.Role, NodeID: w.NodeID, InstanceID: w.InstanceID, Harness: w.Harness, SessionID: w.SessionID, LaunchJson: w.LaunchJson,
		ResumeAt: w.ResumeAt, ReleaseAt: w.ReleaseAt, Attempts: w.Attempts, Cause: w.Cause, CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt}); err != nil {
		return err
	}
	if err := svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "created", 1); err != nil {
		return err
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: LimitWaitActor, Action: "limit_wait.parked", Target: audit.Target{Type: "limit_wait", ID: w.ID},
		Details: map[string]any{"space_id": w.SpaceID, "run_id": r.ID, "why": EndStoppedByRestart, "cause": WaitCauseRestart, "task_id": taskID,
			"attempts": w.Attempts, "capped": capped, "resume_at": time.UnixMicro(w.ResumeAt).UTC()}}); err != nil {
		return err
	}
	if capped {
		// Restarted too often: not resumed again. The task goes back to the queue and control is told to relaunch it.
		if err := svc.settleWaitTx(ctx, tx, w, WaitReleased, WaitRestartCap, LimitWaitActor); err != nil {
			return err
		}
		w.State, w.LastError, w.Version = WaitReleased, WaitRestartCap, w.Version+1
		return svc.releaseCappedTx(ctx, tx, w)
	}
	if svc.opts.OnLimitWaitTx != nil {
		if err := svc.opts.OnLimitWaitTx(ctx, tx, LimitWaitEvent{Wait: limitWaitFromRow(w), Change: LimitWaitParked}); err != nil {
			return err
		}
	}
	tx.AfterCommit(svc.wakeDeadlines)
	return nil
}

// restartCappedTx gives up a capped restart wait that is not written, because another wait of the instance is still
// active: it is audited as given up, and the task and control are handled as for a written one.
func (svc *Service) restartCappedTx(ctx context.Context, tx *store.Tx, w db.LimitWait) error {
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: LimitWaitActor, Action: "limit_wait.restart_given_up", Target: audit.Target{Type: "run", ID: w.RunID},
		Details: map[string]any{"space_id": w.SpaceID, "run_id": w.RunID, "task_id": w.TaskID, "reason": WaitRestartCap, "cause": WaitCauseRestart,
			"attempts": w.Attempts}}); err != nil {
		return err
	}
	w.State, w.LastError = WaitReleased, WaitRestartCap
	return svc.releaseCappedTx(ctx, tx, w)
}

// releaseCappedTx gives the task of a capped restart wait back to the queue and tells control.
func (svc *Service) releaseCappedTx(ctx context.Context, tx *store.Tx, w db.LimitWait) error {
	status := ""
	if svc.opts.ReleaseTaskTx != nil {
		var err error
		if status, err = svc.opts.ReleaseTaskTx(ctx, tx, LimitWaitActor, w.TaskID, w.RunID, releaseReason(w)); err != nil {
			return err
		}
	}
	if svc.opts.OnLimitWaitTx != nil {
		return svc.opts.OnLimitWaitTx(ctx, tx, LimitWaitEvent{Wait: limitWaitFromRow(w), Change: LimitWaitReleased, TaskStatus: status})
	}
	return nil
}
