package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Parking and resuming (ADR-0079 decisions 4–6, UL-7). A run that outlives the keep-alive at its usage limit is stopped
// and parked; one that ends or is lost while at its limit is parked too. Parking writes a durable limit wait in the
// transaction that decides it. The wait's deadline job resumes it at the reset (or at the hold's probe) as a new run of
// the same instance under the space's current lease, with --resume of its session, and points its task at the new
// run. A worker's wait that is not resumed by its release time gives its task back to the queue; control's never is.
//
// The job is one deadline on central's shared timer. A round reads only what is due, writes only for those rows, and
// resumes at most limitResumeBatch waits; when more are due, the next round waits limitResumeSpacing, so a reset that
// frees many runs at once doesn't start them all at once. A wait that cannot resume yet (node away, space paused or
// full, account still held) moves its resume time on with a fixed reason, so it never makes the timer spin; the node's
// hello and the space's resume bring such waits forward at once, and so, with failover on, does a change that gives the
// wait's pool an eligible account (PoolChanged, poolwiden.go). One refused for want of a worker slot is woken when a slot
// is held for it (nodeslots.go).

// Wait states.
const (
	WaitWaiting   = "waiting"
	WaitResuming  = "resuming"
	WaitResumed   = "resumed"
	WaitReleased  = "released"
	WaitCancelled = "cancelled"
)

// Fixed reasons a wait records in last_error (never raw error text).
const (
	WaitNodeOffline     = "node_offline"
	WaitUpstreamDown    = "upstream_unavailable"
	WaitSpacePaused     = "space_paused"
	WaitSpaceRelocating = "space_relocating"
	WaitSpaceFull       = "space_full"
	WaitAccountHeld     = "account_held"
	WaitRunEnding       = "run_not_ended"
	WaitControlStarting = "control_starting"
	WaitLaunchFailed    = "launch_failed"
	WaitInterrupted     = "interrupted"
	WaitSuperseded      = "superseded"
	WaitTaskMoved       = "task_moved"
	WaitRunStopped      = "run_stopped"
	WaitSpaceArchived   = "space_archived"
	WaitMaxWait         = "max_wait"
	WaitReleasedByOp    = "operator"
)

const (
	// DefaultLimitMaxWait is how long a parked worker waits before its task is released (Q2: 7 days).
	DefaultLimitMaxWait = 7 * 24 * time.Hour
	// limitResumeSlack is how long after a known reset a parked run resumes.
	limitResumeSlack = 2 * time.Minute
	// limitRunResetGrace is how long after its own known reset a live run may still hold a limit before it is parked:
	// Claude Code's auto-continue normally clears the limit within a minute or two, so a limit still open after the
	// grace means the run idles at an empty prompt (ADR-0079 decision 4, amended).
	limitRunResetGrace = 10 * time.Minute
	// limitGatewayKeepAlive is how long a gateway run whose reset is unknown is kept alive before it is parked.
	limitGatewayKeepAlive = 30 * time.Minute
	// limitResumeBatch bounds the resumes per round; limitResumeSpacing is the pause before the next round when more are due.
	limitResumeBatch   = 5
	limitResumeSpacing = 10 * time.Second
	// limitWaitBatch bounds the releases, parks and recoveries per round.
	limitWaitBatch = 50
	// Retry delays of a wait that couldn't resume yet.
	limitRetryNode = 15 * time.Minute
	// limitRetryUpstream is the retry of a launch refused as unavailable for a cause other than the node's lease (Harbor
	// Pilot's budget status with on_budget_status_unavailable: refuse): usually brief, and nothing wakes it earlier.
	limitRetryUpstream = 5 * time.Minute
	limitRetrySoon     = 2 * time.Minute
	limitRetryPaused   = time.Hour
	limitRetryFailed   = 10 * time.Minute
	// limitResumingStale is how long a wait may stay resuming before it is taken for stuck (a resume takes seconds).
	limitResumingStale = 10 * time.Minute
)

// LimitWaitActor resumes, releases and parks runs at their usage limits.
var LimitWaitActor = audit.Actor{Type: audit.ActorSystem, ID: "usage-limit"}

// LimitWaitEvent is a change of a limit wait that control may need to hear about (Options.OnLimitWaitTx).
type LimitWaitEvent struct {
	Wait LimitWait
	// Change is parked, resumed or released.
	Change string
	// Repark is a park of a run that a wait had resumed: the same wait goes on (its release time and attempts carry
	// forward), so control isn't told again.
	Repark bool
	// NewRunID is the run a resume started; Fresh says it started a new conversation, with its original prompt. Relocated
	// says why: the space moved node since. Otherwise there was no conversation to resume, or resuming it failed before.
	NewRunID  string
	Fresh     bool
	Relocated bool
	// FirstResume is the first resume of the wait's chain (attempts was 0), the one control hears about.
	FirstResume bool
	// TaskStatus is, on a release, the task's status after it was given back (ready, or review: only unassigned); ""
	// when the task was not the run's any more and was left alone.
	TaskStatus string
	// Switch is the account switch a park or resume belongs to (ADR-0090): control hears one message per switch, at its
	// resume, instead of the parked and resumed messages.
	Switch *AccountSwitch
	// PoolExhausted is set on a park when every account of the run's pool is limited (ADR-0090 decision 7): the wait
	// resumes at the pool's earliest reset.
	PoolExhausted *PoolExhausted
}

// Limit-wait changes.
const (
	LimitWaitParked   = "parked"
	LimitWaitResumed  = "resumed"
	LimitWaitReleased = "released"
	// LimitWaitResumeFailed is a wait written for a resumed run whose --resume failed before it started working: it starts
	// again in a fresh session.
	LimitWaitResumeFailed = "resume_failed"
)

// limitWaitJob is the job's in-memory state.
type limitWaitJob struct {
	mu sync.Mutex
	// started is when this process started: a wait resuming since before then was left by a stopped central.
	started time.Time
	// recovered is set after the first round recovered such waits; recoverAt is when stuck resumes are looked for again.
	recovered bool
	recoverAt time.Time
	// spacedUntil holds the next resume round back after one that hit limitResumeBatch.
	spacedUntil time.Time
	// drainAt is when the runs a drain could not stop yet are looked at again (drain.go); zero: now.
	drainAt time.Time
	// backFull is when the switch-back pass last looked at every candidate, backPass when it last ran (ADR-0105).
	backFull, backPass time.Time
}

// errResumeAborted ends a resume's launch transaction without a run: the wait's task moved meanwhile.
var errResumeAborted = errors.New("the wait's task moved")

// errNodeNotConnected marks the launch refusal that is about the space's node having no valid execution lease, so a limit
// wait can tell it from the other CodeUnavailable refusals (Harbor Pilot budget status, or any
// future pre-launch check).
var errNodeNotConnected = errors.New("node not connected")

// nodeNotConnectedError is that refusal: an apperr.Error (same code and text) that also matches errNodeNotConnected.
type nodeNotConnectedError struct{ err *apperr.Error }

func (e nodeNotConnectedError) Error() string      { return e.err.Error() }
func (e nodeNotConnectedError) Unwrap() error      { return e.err }
func (nodeNotConnectedError) Is(target error) bool { return target == errNodeNotConnected }

// parkKind reports whether runs of a kind are parked and resumed. KB support and dreamer runs are started on demand
// by their own schedulers, so they are neither stopped at the keep-alive nor brought back.
func parkKind(kind string) bool { return kind == "control" || kind == "worker" || kind == "diagnostic" }

func gatewayLimit(kind string) bool {
	return kind == proto.LimitGatewayQuota || kind == proto.LimitGatewayBudget
}

func (svc *Service) ulSettings(ctx context.Context, q *db.Queries, spaceID string) UsageLimitSettings {
	ul := UsageLimitSettings{KeepAliveMax: DefaultLimitKeepAliveMax, MaxWait: DefaultLimitMaxWait, NotifyAfter: DefaultLimitNotifyAfter}
	if svc.opts.UsageLimitSettings != nil {
		ul = svc.opts.UsageLimitSettings(ctx, q, spaceID)
	}
	if ul.KeepAliveMax <= 0 {
		ul.KeepAliveMax = DefaultLimitKeepAliveMax
	}
	if ul.MaxWait <= 0 {
		ul.MaxWait = DefaultLimitMaxWait
	}
	return ul
}

// parkAt is when a live run at its limit is parked (ADR-0079 decision 4): at once when its known reset is further away
// than the keep-alive; otherwise, with a known reset, at the reset plus limitRunResetGrace (the run's own auto-continue
// had its chance) or when it has waited the keep-alive, whichever is first; after 30 minutes for a gateway limit with no
// reset; for an unknown reset when it has waited the keep-alive.
func parkAt(r db.Run, keepAliveMax time.Duration) time.Time {
	since := time.UnixMicro(r.UpdatedAt)
	if r.LimitSince.Valid {
		since = time.UnixMicro(r.LimitSince.Int64)
	}
	switch {
	case r.LimitResetsAt.Valid && time.UnixMicro(r.LimitResetsAt.Int64).Sub(since) > keepAliveMax:
		return since
	case r.LimitResetsAt.Valid:
		return minTime(since.Add(keepAliveMax), time.UnixMicro(r.LimitResetsAt.Int64).Add(limitRunResetGrace))
	case !r.LimitResetsAt.Valid && gatewayLimit(r.LimitKind):
		return since.Add(limitGatewayKeepAlive)
	}
	return since.Add(keepAliveMax)
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// waitResumeAt is when a new wait resumes: after the known reset; else at the hold's probe; else with backoff from 1 h,
// doubling with each attempt, capped at the keep-alive. A gateway limit whose hold is no longer open resumes now: the
// gateway's hold is opened with the limit, so it was cleared (Harbor Pilot recovered, UL-8). Never before now.
func waitResumeAt(now time.Time, lim limitState, hold *db.UsageLimit, attempts int64, keepAliveMax time.Duration) time.Time {
	var at time.Time
	switch {
	case lim.resets.Valid:
		at = time.UnixMicro(lim.resets.Int64).Add(limitResumeSlack)
	case hold == nil && gatewayLimit(lim.kind):
		at = now
	case hold != nil && hold.ResetsAt.Valid:
		at = time.UnixMicro(hold.ResetsAt.Int64).Add(limitResumeSlack)
	case hold != nil && hold.CheckAt.Valid:
		at = time.UnixMicro(hold.CheckAt.Int64)
	default:
		d := limitProbeFirst
		for i := int64(0); i < attempts && d < keepAliveMax; i++ {
			d *= 2
		}
		at = now.Add(min(d, max(keepAliveMax, limitProbeFirst)))
	}
	if at.Before(now) {
		return now
	}
	return at
}

// parkTx writes the limit wait of a run that ends, or is stopped, at its usage limit, in the transaction that decides
// it; why is recorded in the audit. It writes nothing for a run of a kind that isn't parked, a run without a limit, or
// one that already has a wait. A run that a wait had resumed carries that wait's release time and attempts forward, so
// the maximum wait and the backoff don't start again; control isn't told about such a re-park. A wait another run of
// the same instance left waiting is superseded.
func (svc *Service) parkTx(ctx context.Context, tx *store.Tx, r db.Run, lim limitState, why string) (*db.LimitWait, error) {
	return svc.parkWithTx(ctx, tx, r, lim, why, nil)
}

// parkWithTx is parkTx, for an account switch (sw, ADR-0090) when sw is set: the wait is due at once and resumes on
// the switch's target account, and the switch is parked with it.
//
// A switch-back (ADR-0105) parks a run that is at no limit: its wait has the cause switch_back, starts its own release
// time and attempts, and holds no usage limit.
func (svc *Service) parkWithTx(ctx context.Context, tx *store.Tx, r db.Run, lim limitState, why string, sw *db.AccountSwitch) (*db.LimitWait, error) {
	back := sw != nil && sw.Cause == SwitchCauseSwitchBack
	refused := sw != nil && sw.Cause == SwitchCauseAccountFailure // ADR-0111: no limit either
	if !parkKind(r.Kind) || lim.kind == "" && !back && !refused {
		return nil, nil
	}
	if _, err := tx.Q.GetLimitWaitByRun(ctx, r.ID); err == nil {
		return nil, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// Decide whether the run's task is finished before touching the instance's other wait: a wait that is given up
	// at once must not displace one that still waits.
	taskID, finished, err := parkTaskOf(ctx, tx, r)
	if err != nil {
		return nil, err
	}
	old, err := tx.Q.GetActiveLimitWait(ctx, db.GetActiveLimitWaitParams{SpaceID: r.SpaceID, InstanceID: r.InstanceID})
	hasOld := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if finished && hasOld {
		// Only one wait per instance may be active, so the given-up wait is not written; the existing one stays. The
		// caller sees a cancelled wait. A switch of the run ends with it. Control is told nothing (and the pool
		// notice is dropped with the park message it would ride on): no wait is left to promise a resume.
		if sw != nil {
			if _, _, err := svc.moveSwitchTx(ctx, tx, *sw, SwitchCancelled, WaitTaskMoved, nil); err != nil {
				return nil, err
			}
		}
		return &db.LimitWait{SpaceID: r.SpaceID, RunID: r.ID, RunKind: r.Kind, InstanceID: r.InstanceID, TaskID: taskID,
			State: WaitCancelled, LastError: WaitTaskMoved}, nil
	}
	if hasOld {
		if err := svc.settleWaitTx(ctx, tx, old, WaitCancelled, WaitSuperseded, LimitWaitActor); err != nil {
			return nil, err
		}
	}
	ul := svc.ulSettings(ctx, tx.Q, r.SpaceID)
	now := tx.Now
	w := db.LimitWait{ID: ids.New(ids.LimitWait), SpaceID: r.SpaceID, RunID: r.ID, RunKind: r.Kind, Role: r.Role, NodeID: r.NodeID,
		InstanceID: r.InstanceID, Harness: r.Harness, LaunchJson: r.LaunchJson, State: WaitWaiting, Version: 1, CreatedAt: now.UnixMicro(), UpdatedAt: now.UnixMicro()}
	if back {
		w.Cause = WaitCauseSwitchBack
	}
	if refused {
		w.Cause = WaitCauseAccountFailure
	}
	prev, err := tx.Q.GetLimitWaitResumedInto(ctx, db.GetLimitWaitResumedIntoParams{SpaceID: r.SpaceID, NewRunID: r.ID})
	repark := err == nil
	switch {
	case repark:
		// The task isn't carried: the lookup below finds it only while it is still this run's. A switch-back is not a
		// new wait for the same limit: its release time and attempts start afresh.
		// Neither is a limit after a planned restart (ADR-0127), which control has to hear about.
		planned := prev.Cause == WaitCausePlannedRestart
		if !back && !planned {
			w.Attempts, w.ReleaseAt = prev.Attempts, prev.ReleaseAt
		}
		repark = !planned
		// The resumed run was launched with the resume note: a later fresh session needs the original prompt.
		var spec, first LaunchSpec
		if json.Unmarshal([]byte(r.LaunchJson), &spec) == nil && json.Unmarshal([]byte(prev.LaunchJson), &first) == nil {
			spec.Prompt = first.Prompt
			if b, err := json.Marshal(spec); err == nil {
				w.LaunchJson = string(b)
			}
		}
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	if r.Kind != "control" {
		if !w.ReleaseAt.Valid {
			w.ReleaseAt = sql.NullInt64{Int64: now.Add(ul.MaxWait).UnixMicro(), Valid: true}
		}
		w.TaskID = taskID
	}
	// A run at its limit keeps its session, also before its first finished turn: it took its prompt, so the harness saved
	// the conversation (limitSwitchSession). A switch-back moves a run that is at no limit.
	if back {
		w.SessionID, err = resumableSession(ctx, tx.Q, r)
	} else {
		w.SessionID, _, err = limitSwitchSession(ctx, tx.Q, r)
	}
	if err != nil {
		return nil, err
	}
	var hold *db.UsageLimit
	if scope, account, gw, ok := limitScope(r, lim.kind); ok && lim.kind != "" {
		if u, err := tx.Q.GetOpenUsageLimit(ctx, db.GetOpenUsageLimitParams{SpaceID: r.SpaceID, Scope: scope, AccountID: account, GatewayRef: gw, Kind: lim.kind}); err == nil {
			hold, w.UsageLimitID = &u, u.ID
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	resumeAt := waitResumeAt(now, lim, hold, w.Attempts, ul.KeepAliveMax)
	var exhausted *PoolExhausted
	if scope, _, _, ok := limitScope(r, lim.kind); sw == nil && ok && scope == LimitScopeAccount {
		// Every account of the pool limited: wait for the earliest reset of the pool, not this account's own.
		if resumeAt, exhausted, err = svc.poolWaitTx(ctx, tx, ul, r.SpaceID, r.Harness, r.Role, resumeAt); err != nil {
			return nil, err
		}
	}
	w.ResumeAt = resumeAt.UnixMicro()
	if sw != nil {
		// A switch resumes at once on its target (ADR-0090 decision 1).
		w.ResumeAt, w.SwitchToAccountID, w.AccountSwitchID = now.UnixMicro(), sw.ToAccountID, sw.ID
	}
	if err := tx.Q.InsertLimitWait(ctx, db.InsertLimitWaitParams{ID: w.ID, SpaceID: w.SpaceID, RunID: w.RunID, TaskID: w.TaskID, RunKind: w.RunKind,
		Role: w.Role, NodeID: w.NodeID, InstanceID: w.InstanceID, Harness: w.Harness, SessionID: w.SessionID, LaunchJson: w.LaunchJson,
		UsageLimitID: w.UsageLimitID, ResumeAt: w.ResumeAt, ReleaseAt: w.ReleaseAt, Attempts: w.Attempts, SwitchToAccountID: w.SwitchToAccountID,
		AccountSwitchID: w.AccountSwitchID, Cause: w.Cause, CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt}); err != nil {
		return nil, err
	}
	if err := svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "created", 1); err != nil {
		return nil, err
	}
	details := map[string]any{"space_id": w.SpaceID, "run_id": r.ID, "kind": lim.kind, "why": why, "task_id": w.TaskID, "repark": repark,
		"resume_at": time.UnixMicro(w.ResumeAt).UTC()}
	if sw != nil {
		details["account_switch_id"], details["switch_to_account_id"] = sw.ID, sw.ToAccountID
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: LimitWaitActor, Action: "limit_wait.parked", Target: audit.Target{Type: "limit_wait", ID: w.ID},
		Details: details}); err != nil {
		return nil, err
	}
	var evSwitch *AccountSwitch
	if sw != nil {
		if err := svc.switchParkedTx(ctx, tx, *sw, w.ID); err != nil {
			return nil, err
		}
	}
	if finished {
		// Nothing is left to resume: give the wait up now, and tell control nothing (it would promise a resume message
		// that never comes). A switch is cancelled with it.
		cur, err := tx.Q.GetLimitWait(ctx, w.ID)
		if err != nil {
			return nil, err
		}
		if err := svc.settleWaitTx(ctx, tx, cur, WaitCancelled, WaitTaskMoved, LimitWaitActor); err != nil {
			return nil, err
		}
		w.State, w.LastError = WaitCancelled, WaitTaskMoved
		return &w, nil
	}
	if sw != nil {
		if evSwitch, err = svc.switchOfWait(ctx, tx.Q, w); err != nil {
			return nil, err
		}
	}
	if svc.opts.OnLimitWaitTx != nil {
		if err := svc.opts.OnLimitWaitTx(ctx, tx, LimitWaitEvent{Wait: limitWaitFromRow(w), Change: LimitWaitParked, Repark: repark, Switch: evSwitch, PoolExhausted: exhausted}); err != nil {
			return nil, err
		}
	}
	tx.AfterCommit(svc.wakeDeadlines)
	return &w, nil
}

// parkGivenUpStop is the stop message of a run whose park was given up because its task is finished.
const parkGivenUpStop = "SpaceMan stops the run; its task is already finished, so it is not resumed"

// parkTaskOf is the task a wait for run r records, and whether it is finished. The task still being worked on wins over
// a finished one that was touched later. With none active, the assigned task is recorded: if it is done, failed or
// cancelled the wait is given up as task_moved instead of resuming a worker that has nothing to do. A control run
// carries no task.
func parkTaskOf(ctx context.Context, tx *store.Tx, r db.Run) (id string, finished bool, err error) {
	if r.Kind == "control" {
		return "", false, nil
	}
	if id, err = activeTaskOf(ctx, tx, r.ID); err != nil || id != "" {
		return id, false, err
	}
	if id, err = assignedTaskOf(ctx, tx, r.ID); err != nil || id == "" {
		return id, false, err
	}
	t, err := tx.Q.GetTask(ctx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	return id, err == nil && (t.Status == "done" || t.Status == "failed" || t.Status == "cancelled"), nil
}

// assignedTaskOf returns the task assigned to a run in any status, or "".
func assignedTaskOf(ctx context.Context, tx *store.Tx, runID string) (string, error) {
	id, err := tx.Q.GetTaskIDForRun(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// activeTaskOf returns the task assigned to a run that is still being worked on (running, blocked or in review), or "". A running task wins over a blocked
// one, and that over one in review, whatever was updated last.
func activeTaskOf(ctx context.Context, tx *store.Tx, runID string) (string, error) {
	var id string
	err := tx.SQL.QueryRowContext(ctx, `SELECT id FROM tasks WHERE assignee_run = ? AND status IN ('running', 'blocked', 'review')
		ORDER BY CASE status WHEN 'running' THEN 0 WHEN 'blocked' THEN 1 ELSE 2 END, updated_at DESC, id LIMIT 1`, runID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// resumeFailedTx handles a resumed run that ended (failed, or exited) before it reported working or finished a turn: its --resume didn't work
// (a session file gone or unreadable). It writes a new wait for the run that starts it again at once in a fresh
// session with its original prompt, and control is told once. Only a resume that used a session gets this: a fresh
// start that fails is an ordinary failure, so a wait gets at most one fresh retry. A worker gets one only while its task
// is still one a resume carries on (resumableTask), or when it never had a task: otherwise (finished, handed back, back
// in the queue or no longer its own) no retry is written, and control gets only the ordinary run-ended message.
func (svc *Service) resumeFailedTx(ctx context.Context, tx *store.Tx, r db.Run) error {
	prev, err := tx.Q.GetLimitWaitResumedInto(ctx, db.GetLimitWaitResumedIntoParams{SpaceID: r.SpaceID, NewRunID: r.ID})
	if errors.Is(err, sql.ErrNoRows) || err == nil && prev.SessionID == "" {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := tx.Q.GetActiveLimitWait(ctx, db.GetActiveLimitWaitParams{SpaceID: r.SpaceID, InstanceID: r.InstanceID}); err == nil {
		return nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	taskID, _, err := parkTaskOf(ctx, tx, r) // "" for a control run
	if err != nil {
		return err
	}
	if taskID != "" {
		if t, err := tx.Q.GetTask(ctx, taskID); err != nil || !resumableTask(t.Status, prev.Cause) {
			return err
		}
	} else if prev.TaskID != "" {
		return nil // the task it was resumed with is no longer its own
	}
	now := tx.Now.UnixMicro()
	w := db.LimitWait{ID: ids.New(ids.LimitWait), SpaceID: r.SpaceID, RunID: r.ID, RunKind: r.Kind, Role: r.Role, NodeID: r.NodeID,
		InstanceID: r.InstanceID, Harness: r.Harness, LaunchJson: prev.LaunchJson, UsageLimitID: prev.UsageLimitID, ResumeAt: now,
		ReleaseAt: prev.ReleaseAt, State: WaitWaiting, Attempts: prev.Attempts, Cause: prev.Cause, FreshRetry: 1, Version: 1, CreatedAt: now, UpdatedAt: now,
		TaskID: taskID}
	// A switch's resume that failed starts fresh on the account it moved to (ADR-0090 §3.4 step 5), not the old one.
	if prev.SwitchToAccountID != "" {
		var spec LaunchSpec
		if json.Unmarshal([]byte(r.LaunchJson), &spec) == nil && spec.AccountRef != "" {
			w.SwitchToAccountID = spec.AccountRef
		}
	}
	if err := tx.Q.InsertLimitWait(ctx, db.InsertLimitWaitParams{ID: w.ID, SpaceID: w.SpaceID, RunID: w.RunID, TaskID: w.TaskID, RunKind: w.RunKind,
		Role: w.Role, NodeID: w.NodeID, InstanceID: w.InstanceID, Harness: w.Harness, LaunchJson: w.LaunchJson, UsageLimitID: w.UsageLimitID,
		ResumeAt: w.ResumeAt, ReleaseAt: w.ReleaseAt, Attempts: w.Attempts, SwitchToAccountID: w.SwitchToAccountID, Cause: w.Cause, FreshRetry: w.FreshRetry,
		CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt}); err != nil {
		return err
	}
	if err := svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "created", 1); err != nil {
		return err
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: LimitWaitActor, Action: "limit_wait.parked", Target: audit.Target{Type: "limit_wait", ID: w.ID},
		Details: map[string]any{"space_id": w.SpaceID, "run_id": r.ID, "why": "resume_failed", "task_id": w.TaskID, "previous_wait": prev.ID}}); err != nil {
		return err
	}
	if svc.opts.OnLimitWaitTx != nil {
		if err := svc.opts.OnLimitWaitTx(ctx, tx, LimitWaitEvent{Wait: limitWaitFromRow(w), Change: LimitWaitResumeFailed}); err != nil {
			return err
		}
	}
	tx.AfterCommit(svc.wakeDeadlines)
	return nil
}

// wakeHoldWaitsTx makes the waits a cleared hold may have kept waiting due now, in the clear's transaction: those parked
// under it, and those put off because an account was held whose launch would use the hold's account (or gateway). The
// job resumes them on its next round, bounded as usual; nothing is launched here (review S1).
func (svc *Service) wakeHoldWaitsTx(ctx context.Context, tx *store.Tx, u db.UsageLimit) error {
	rows, err := tx.Q.ListHoldWaitsToWake(ctx, db.ListHoldWaitsToWakeParams{Now: tx.NowMicros(), UsageLimitID: u.ID, Lim: limitWaitBatch})
	if err != nil || len(rows) == 0 {
		return err
	}
	woke := false
	for _, w := range rows {
		if w.UsageLimitID != u.ID {
			var spec LaunchSpec
			if json.Unmarshal([]byte(w.LaunchJson), &spec) != nil {
				continue
			}
			gw := spec.Gateway != nil && spec.Gateway.Kind != ""
			if u.Scope == LimitScopeAccount && (gw || spec.AccountRef != u.AccountID) || u.Scope == LimitScopeGateway && !gw {
				continue
			}
		}
		if err := svc.deferWaitTx(ctx, tx, w, tx.Now, w.LastError); err != nil {
			return err
		}
		woke = true
	}
	if woke {
		tx.AfterCommit(svc.wakeDeadlines)
	}
	return nil
}

// settleWaitTx ends a waiting (or resuming) wait as released or cancelled, with a fixed reason, audited.
func (svc *Service) settleWaitTx(ctx context.Context, tx *store.Tx, w db.LimitWait, state, reason string, actor audit.Actor) error {
	n, err := tx.Q.UpdateLimitWait(ctx, db.UpdateLimitWaitParams{State: state, ResumeAt: w.ResumeAt, NewRunID: w.NewRunID, Attempts: w.Attempts,
		LastError: reason, Now: tx.NowMicros(), ID: w.ID, Version: w.Version})
	if err != nil || n == 0 {
		return err
	}
	if err := svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "updated", w.Version+1); err != nil {
		return err
	}
	svc.instanceMayEndTx(tx, w.SpaceID, w.InstanceID)
	tx.AfterCommit(svc.slotsChanged)
	// A switch whose wait is given up ends with it, for the wait's reason.
	if err := svc.settleSwitchTx(ctx, tx, w.AccountSwitchID, SwitchCancelled, reason); err != nil {
		return err
	}
	action := "limit_wait.cancelled"
	if state == WaitReleased {
		action = "limit_wait.released"
	}
	_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: action, Target: audit.Target{Type: "limit_wait", ID: w.ID},
		Details: map[string]any{"space_id": w.SpaceID, "run_id": w.RunID, "task_id": w.TaskID, "reason": reason}})
	return err
}

// controlRan reports whether the node ever reported the control run running. Only such a run replaces a parked control
// (ADR-0079): until then the launch may still fail, and the parked control must keep its wait. A launch that fails, or
// is stopped before it starts, gets a started_at too, in the very report that ends it: a run that started before it
// ended has run, however it ended. Otherwise its end tells, and a planned restart of a run still starting replaces the
// node's "stopped before start" with its own reason.
func controlRan(r db.Run) bool {
	switch {
	case !r.StartedAt.Valid:
		return false
	case !r.EndedAt.Valid || r.StartedAt.Int64 < r.EndedAt.Int64:
		return true
	}
	return r.Observed != proto.RunFailed && r.EndReason != nodeStoppedBeforeStart && r.EndReason != EndPlannedRestart
}

// controlSuccessors looks at the control runs newer than a parked one: whether any of them has run (the parked control
// is replaced), and those that haven't.
func controlSuccessors(ctx context.Context, q *db.Queries, runID string) (replaced bool, others []db.Run, err error) {
	newer, err := q.ListControlRunsAfter(ctx, runID)
	if err != nil {
		return false, nil, err
	}
	for _, n := range newer {
		if controlRan(n) {
			replaced = true
		} else {
			others = append(others, n)
		}
	}
	return replaced, others, nil
}

// supersedeControlWaitsTx gives up the open waits of control runs older than r, in the transaction of the report that
// says r is running: r replaces them, so neither auto-start nor the reset must still wait for, or resume, the old one.
func (svc *Service) supersedeControlWaitsTx(ctx context.Context, tx *store.Tx, actor audit.Actor, r db.Run) error {
	waits, err := tx.Q.ListActiveControlLimitWaits(ctx, r.SpaceID)
	if err != nil {
		return err
	}
	for _, w := range waits {
		newer, err := tx.Q.ListControlRunsAfter(ctx, w.RunID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(newer, func(n db.Run) bool { return n.ID == r.ID }) {
			continue
		}
		if err := svc.settleWaitTx(ctx, tx, w, WaitCancelled, WaitSuperseded, actor); err != nil {
			return err
		}
	}
	return nil
}

// deferWaitTx puts a wait off until at with a fixed reason. Every caller changes something (a due wait moves to a later
// time, a woken one to now, a resuming one back to waiting), so a wait that isn't due is never written.
func (svc *Service) deferWaitTx(ctx context.Context, tx *store.Tx, w db.LimitWait, at time.Time, reason string) error {
	n, err := tx.Q.UpdateLimitWait(ctx, db.UpdateLimitWaitParams{State: WaitWaiting, ResumeAt: at.UnixMicro(), NewRunID: w.NewRunID, Attempts: w.Attempts,
		LastError: reason, Now: tx.NowMicros(), ID: w.ID, Version: w.Version})
	if err != nil || n == 0 {
		return err
	}
	if reason != w.LastError {
		tx.AfterCommit(svc.slotsChanged) // a run that asked for a slot or kept one may not any more (ADR-0131)
	}
	return svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "updated", w.Version+1)
}

// LimitResetGrace is how long after its known reset a live run may still hold a limit before SpaceMan parks it. The
// control watchdog flags a run still limited only after this plus its own threshold, so it never races the park.
const LimitResetGrace = limitRunResetGrace

// NextLimitWait is when the limit-wait job is next due: a wait to resume (no earlier than the stampede spacing allows),
// a wait to release, a limited run to park, a draining node's run to stop, or the recovery of stuck resumes.
func (svc *Service) NextLimitWait(ctx context.Context) (time.Time, error) {
	q := svc.s.R()
	now := svc.opts.Clock.Now()
	svc.lw.mu.Lock()
	recovered, spaced := svc.lw.recovered, svc.lw.spacedUntil
	svc.lw.mu.Unlock()
	var next time.Time
	if !recovered {
		next = now // the first round recovers what a stopped central left resuming
	}
	earlier := func(at time.Time) {
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	due, err := q.NextLimitWaitDue(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if due > 0 {
		at := time.UnixMicro(due)
		if at.Before(spaced) {
			at = spaced
		}
		earlier(at)
	}
	rel, err := q.NextLimitWaitRelease(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if rel > 0 {
		earlier(time.UnixMicro(rel))
	}
	armed, err := q.NextArmedAccountSwitch(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if armed > 0 {
		earlier(time.UnixMicro(armed))
	}
	back, err := svc.nextSwitchBack(ctx, q, now)
	if err != nil {
		return time.Time{}, err
	}
	earlier(back)
	drain, err := svc.nextDrain(ctx, q, now)
	if err != nil {
		return time.Time{}, err
	}
	earlier(drain)
	expiry, err := svc.NextHoldExpiry(ctx)
	if err != nil {
		return time.Time{}, err
	}
	earlier(expiry)
	runs, err := q.ListLimitedLiveRuns(ctx, maxLimitRows)
	if err != nil {
		return time.Time{}, err
	}
	settings := map[string]UsageLimitSettings{}
	for _, r := range runs {
		if moving, err := svc.armedMove(ctx, q, r.ID); err != nil {
			return time.Time{}, err
		} else if moving {
			continue // its switch (armed_until above) or planned restart (its wait) parks it
		}
		ul, ok := settings[r.SpaceID]
		if !ok {
			ul = svc.ulSettings(ctx, q, r.SpaceID)
			settings[r.SpaceID] = ul
		}
		earlier(parkAt(r, ul.KeepAliveMax))
	}
	if next.IsZero() {
		return time.Time{}, nil
	}
	if next.Before(now) {
		return now, nil
	}
	return next, nil
}

// LimitWaitsDue is the limit-wait deadline job: it recovers resumes a stopped central left behind, releases waits
// whose maximum wait passed, stops or parks the runs of draining nodes, parks limited runs that outlived the keep-alive, and resumes due waits, control first,
// then the oldest (Q6), at most limitResumeBatch per round. It returns how many waits and runs it acted on.
func (svc *Service) LimitWaitsDue(ctx context.Context) (int, error) {
	now := svc.opts.Clock.Now()
	done := 0
	var errs []error
	svc.lw.mu.Lock()
	recoverDue := !svc.lw.recovered || !svc.lw.recoverAt.After(now)
	svc.lw.mu.Unlock()
	if recoverDue {
		n, err := svc.recoverStuckWaits(ctx, now)
		done += n
		errs = append(errs, err)
	}
	n, err := svc.releaseDueWaits(ctx, now)
	done += n
	errs = append(errs, err)
	n, err = svc.drainRuns(ctx, now)
	done += n
	errs = append(errs, err)
	n, err = svc.parkArmedRuns(ctx, now)
	done += n
	errs = append(errs, err)
	n, err = svc.parkDueRuns(ctx, now)
	done += n
	errs = append(errs, err)
	n, err = svc.switchBackRuns(ctx, now)
	done += n
	errs = append(errs, err)
	n, err = svc.resumeDueWaits(ctx, now)
	done += n
	errs = append(errs, err)
	n, err = svc.expireHolds(ctx, now)
	done += n
	errs = append(errs, err)
	errs = append(errs, svc.closePassedHolds(ctx, now))
	return done, errors.Join(errs...)
}

// recoverStuckWaits returns waits left resuming to waiting, due now. A resume commits its run and the wait's resumed
// state in one transaction, so a wait still resuming started no run: a central that stopped between the claim and the
// launch left it (rows from before this process started), or a resume whose cleanup failed (rows resuming for longer
// than limitResumingStale).
func (svc *Service) recoverStuckWaits(ctx context.Context, now time.Time) (int, error) {
	svc.lw.mu.Lock()
	cutoff := svc.lw.started
	if c := now.Add(-limitResumingStale); c.After(cutoff) {
		cutoff = c
	}
	svc.lw.recovered, svc.lw.recoverAt = true, now.Add(limitResumingStale)
	svc.lw.mu.Unlock()
	rows, err := svc.s.R().ListStuckLimitWaits(ctx, db.ListStuckLimitWaitsParams{UpdatedAt: cutoff.UnixMicro(), Limit: limitWaitBatch})
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	n := 0
	err = svc.s.W().TxNamed(ctx, "fleet.limit_wait_recover", func(tx *store.Tx) error {
		n = 0
		for _, w := range rows {
			cur, err := tx.Q.GetLimitWait(ctx, w.ID)
			if err != nil {
				return err
			}
			if cur.State != WaitResuming || cur.Version != w.Version {
				continue
			}
			at, reason, err := svc.slotWaitTx(ctx, tx, cur, tx.Now, WaitInterrupted)
			if err != nil {
				return err
			}
			if err := svc.deferWaitTx(ctx, tx, cur, at, reason); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if n > 0 {
		svc.opts.Log.Info("limit waits recovered from an interrupted resume", slog.Int("count", n))
	}
	return n, err
}

// releaseDueWaits gives up on workers whose maximum wait passed: their tasks go back to the queue.
func (svc *Service) releaseDueWaits(ctx context.Context, now time.Time) (int, error) {
	rows, err := svc.s.R().ListLimitWaitsToRelease(ctx, sql.NullInt64{Int64: now.UnixMicro(), Valid: true})
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for i, w := range rows {
		if i == limitWaitBatch {
			break
		}
		ok, err := svc.release(ctx, LimitWaitActor, w.ID, WaitMaxWait, false)
		if err != nil {
			errs = append(errs, err)
		} else if ok {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// release ends a waiting wait as released: its task (if it is still the parked run's) goes back to the queue, ready
// and unassigned, and control is told once. manual is an operator's release: any wait still waiting, control's too.
func (svc *Service) release(ctx context.Context, actor audit.Actor, waitID, reason string, manual bool) (bool, error) {
	released := false
	err := svc.s.W().TxNamed(ctx, "fleet.limit_wait_release", func(tx *store.Tx) error {
		released = false
		w, err := tx.Q.GetLimitWait(ctx, waitID)
		if err != nil {
			return err
		}
		if w.State != WaitWaiting {
			if manual {
				return apperr.New(apperr.CodePrecondition, "the wait is %s; only a waiting wait can be released", w.State)
			}
			return nil
		}
		if restartArmed(w) {
			return apperr.New(apperr.CodePrecondition, "the run is still alive and waits to be restarted; cancel the restart instead of releasing it")
		}
		if !manual && (!w.ReleaseAt.Valid || w.ReleaseAt.Int64 > tx.NowMicros()) {
			return nil
		}
		if err := svc.settleWaitTx(ctx, tx, w, WaitReleased, reason, actor); err != nil {
			return err
		}
		taskStatus := ""
		if w.TaskID != "" && svc.opts.ReleaseTaskTx != nil {
			if taskStatus, err = svc.opts.ReleaseTaskTx(ctx, tx, actor, w.TaskID, w.RunID, releaseReason(w)); err != nil {
				return err
			}
		}
		w.State, w.LastError, w.Version = WaitReleased, reason, w.Version+1
		if svc.opts.OnLimitWaitTx != nil {
			if err := svc.opts.OnLimitWaitTx(ctx, tx, LimitWaitEvent{Wait: limitWaitFromRow(w), Change: LimitWaitReleased, TaskStatus: taskStatus}); err != nil {
				return err
			}
		}
		released = true
		return nil
	})
	return released, err
}

// parkDueRuns stops the limited runs that outlived the keep-alive and parks them (ADR-0079 decision 4).
func (svc *Service) parkDueRuns(ctx context.Context, now time.Time) (int, error) {
	q := svc.s.R()
	runs, err := q.ListLimitedLiveRuns(ctx, maxLimitRows)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	settings := map[string]UsageLimitSettings{}
	for _, r := range runs {
		if n == limitWaitBatch {
			break
		}
		ul, ok := settings[r.SpaceID]
		if !ok {
			ul = svc.ulSettings(ctx, q, r.SpaceID)
			settings[r.SpaceID] = ul
		}
		if parkAt(r, ul.KeepAliveMax).After(now) {
			continue
		}
		if moving, err := svc.armedMove(ctx, q, r.ID); err != nil {
			errs = append(errs, err)
			continue
		} else if moving {
			continue // an armed switch (parkArmedRuns) or planned restart parks it at its idle point
		}
		why := "keep_alive_max"
		if r.LimitResetsAt.Valid && !time.UnixMicro(r.LimitResetsAt.Int64).Add(limitRunResetGrace).After(now) {
			why = "reset_passed"
		}
		parked := false
		err := svc.s.W().TxNamed(ctx, "fleet.limit_park", func(tx *store.Tx) error {
			parked = false
			cur, err := tx.Q.GetRun(ctx, r.ID)
			if err != nil {
				return err
			}
			// Only the run as it was read: a report since (a clear, an end) decides instead.
			if cur.Version != r.Version || cur.Desired != "running" || !Live(cur.Observed) || cur.LimitKind == "" {
				return nil
			}
			w, err := svc.parkTx(ctx, tx, cur, storedLimit(cur), why)
			if err != nil || w == nil {
				return err
			}
			msg := "SpaceMan parks the run at its usage limit; it resumes at the reset"
			if w.State == WaitCancelled {
				msg = parkGivenUpStop // its task is finished: nothing resumes
			}
			if w.State == WaitCancelled && w.ID == "" {
				// No wait row is written for it (another wait of the instance stays), so nothing else audits the give-up; a
				// written one is audited as cancelled (a switch's is audited with the switch).
				if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: LimitWaitActor, Action: "limit_wait.park_given_up", Target: audit.Target{Type: "run", ID: cur.ID},
					Details: map[string]any{"space_id": cur.SpaceID, "run_id": cur.ID, "kind": cur.LimitKind, "why": why, "task_id": w.TaskID, "reason": WaitTaskMoved}}); err != nil {
					return err
				}
			}
			if err := svc.stopRunTx(ctx, tx, cur, "interrupt", msg); err != nil {
				return err
			}
			parked = true
			return nil
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if parked {
			n++
			svc.hub.Kick(r.NodeID)
		}
	}
	return n, errors.Join(errs...)
}

// resumeDueWaits resumes due waits in order, control first, then the oldest, at most limitResumeBatch per round.
func (svc *Service) resumeDueWaits(ctx context.Context, now time.Time) (int, error) {
	rows, err := svc.s.R().ListDueLimitWaits(ctx, db.ListDueLimitWaitsParams{ResumeAt: now.UnixMicro(), Limit: limitResumeBatch + 1})
	if err != nil {
		return 0, err
	}
	more := len(rows) > limitResumeBatch
	if more {
		rows = rows[:limitResumeBatch]
	}
	svc.lw.mu.Lock()
	svc.lw.spacedUntil = time.Time{}
	if more {
		svc.lw.spacedUntil = now.Add(limitResumeSpacing)
	}
	svc.lw.mu.Unlock()
	n := 0
	var errs []error
	for _, w := range rows {
		// A refusal moves the wait on with its reason; an error here is a failure to record anything, which the deadline
		// loop retries with backoff rather than at once.
		r, err := svc.resume(ctx, LimitWaitActor, w.ID, false)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if r != nil {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// wakeWaits brings forward the waits of a space that were put off for reason (the cause is gone), so the job looks at
// them now. It reads first and writes only when such a wait exists.
func (svc *Service) wakeWaits(ctx context.Context, spaceIDs []string, reason string) {
	woke := false
	for _, id := range spaceIDs {
		rows, err := svc.s.R().ListDeferredLimitWaits(ctx, db.ListDeferredLimitWaitsParams{SpaceID: id, LastError: reason, ResumeAt: svc.now().UnixMicro(),
			Limit: limitWaitBatch})
		if err != nil {
			continue
		}
		rows = append(rows, svc.unplacedWaits(ctx, id, reason)...)
		if len(rows) == 0 {
			continue
		}
		err = svc.s.W().TxNamed(ctx, "fleet.limit_wait_wake", func(tx *store.Tx) error {
			for _, w := range rows {
				cur, err := tx.Q.GetLimitWait(ctx, w.ID)
				if err != nil {
					return err
				}
				if cur.State != WaitWaiting || cur.LastError != w.LastError || cur.ResumeAt <= tx.NowMicros() {
					continue
				}
				if err := svc.deferWaitTx(ctx, tx, cur, tx.Now, cur.LastError); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			svc.opts.Log.Warn("wake limit waits", obs.Err(err))
			continue
		}
		woke = true
	}
	if woke {
		svc.wakeDeadlines()
	}
}

// unplacedWaits are the parked runs of a space that wait for a worker slot although the space has no place for one any
// more (it ran out while the space was paused or its node away, ADR-0131): when that cause goes, nothing else would wake
// them before their next retry.
func (svc *Service) unplacedWaits(ctx context.Context, spaceID, gone string) []db.LimitWait {
	if gone != WaitSpacePaused && gone != WaitNodeOffline && gone != WaitNodeDraining {
		return nil
	}
	if _, err := svc.s.R().GetNodeSlotRequest(ctx, spaceID); !errors.Is(err, sql.ErrNoRows) {
		return nil // the deal wakes them when a slot is held
	}
	rows, err := svc.s.R().ListDeferredLimitWaits(ctx, db.ListDeferredLimitWaitsParams{SpaceID: spaceID, LastError: WaitNodeFull,
		ResumeAt: svc.now().UnixMicro(), Limit: limitWaitBatch})
	if err != nil {
		return nil
	}
	return rows
}

// wakeWaitsOnNode is called after a node's hello granted its leases: waits put off because the node was away resume now.
// leaseFor wakes the waits of a space whose lapsed lease is granted again, but a plain renewal wakes nothing, and a wait
// is also put off with node_offline when the lease is granted again while the wait is mid-resume. The hello's wake is
// the nudge for that, so it stays. (A launch refused as unavailable for another cause is upstream_unavailable and is not
// woken by a hello.)
func (svc *Service) wakeWaitsOnNode(ctx context.Context, nodeID string) {
	svc.wakeNodeWaits(ctx, nodeID, WaitNodeOffline)
}

// wakeNodeWaits is wakeWaits for every space on a node.
func (svc *Service) wakeNodeWaits(ctx context.Context, nodeID, reason string) {
	sps, err := svc.s.R().ListSpacesByNode(ctx, nodeID)
	if err != nil {
		return
	}
	ids := make([]string, 0, len(sps))
	for _, sp := range sps {
		ids = append(ids, sp.ID)
	}
	svc.wakeWaits(ctx, ids, reason)
}

// resumeOutcome classifies a refused resume: retry later with a reason, or give the wait up.
func resumeOutcome(err error, now time.Time) (at time.Time, reason string, cancel bool) {
	if h, ok := AsHold(err); ok {
		switch {
		case h.Until.IsZero():
			return now.Add(limitRetryPaused), WaitAccountHeld, false
		case h.Known:
			return h.Until.Add(limitResumeSlack), WaitAccountHeld, false
		}
		return h.Until, WaitAccountHeld, false
	}
	if errors.Is(err, errResumeAborted) {
		return now, WaitTaskMoved, true
	}
	if IsNodeDraining(err) {
		return now.Add(limitRetryNode), WaitNodeDraining, false
	}
	if IsNodeFull(err) {
		return now.Add(limitRetrySlot), WaitNodeFull, false // its hold wakes it
	}
	switch apperr.CodeOf(err) {
	case apperr.CodeRateLimited:
		return now.Add(limitRetrySoon), WaitSpaceFull, false
	case apperr.CodeUnavailable:
		if errors.Is(err, errNodeNotConnected) {
			return now.Add(limitRetryNode), WaitNodeOffline, false
		}
		// Not the lease: Harbor Pilot's budget status (or a future pre-launch check), which a node hello doesn't fix.
		return now.Add(limitRetryUpstream), WaitUpstreamDown, false
	case apperr.CodeConflict:
		return now, WaitSuperseded, true
	}
	return now.Add(limitRetryFailed), WaitLaunchFailed, false
}

// resumableTask reports whether a task in this status is still carried on by a resumed run: running, and for an
// agent-restart wait also blocked (the agent only restarted). A planned restart (ADR-0127) brings back a run that was
// alive, whatever it was waiting for: its task may be in review too.
func resumableTask(status, cause string) bool {
	if cause == WaitCausePlannedRestart {
		return status == "running" || status == "blocked" || status == "review"
	}
	return status == "running" || status == "blocked" && cause == WaitCauseRestart
}

// resumeCheckTx decides, in the claim transaction, whether a wait can resume now: "" when it can, otherwise a fixed
// reason and when to look again, or cancel when it never will.
func (svc *Service) resumeCheckTx(ctx context.Context, tx *store.Tx, w db.LimitWait) (reason string, at time.Time, cancel bool, err error) {
	now := tx.Now
	// A newer control run that has run replaced the parked one (a wait central left open before it superseded waits). One
	// still starting may yet fail: the wait is put off, never a second live control.
	if w.RunKind == "control" {
		replaced, others, err := controlSuccessors(ctx, tx.Q, w.RunID)
		switch {
		case err != nil:
			return "", now, false, err
		case replaced:
			return WaitSuperseded, now, true, nil
		case slices.ContainsFunc(others, func(n db.Run) bool { return Live(n.Observed) }):
			return WaitControlStarting, now.Add(limitRetrySoon), false, nil
		}
	}
	old, err := tx.Q.GetRun(ctx, w.RunID)
	if err != nil {
		return "", now, false, err
	}
	// The parked run is stopped first; its instance may not have two runs.
	if !ended(old.Observed) {
		return WaitRunEnding, now.Add(limitRetrySoon), false, nil
	}
	sp, err := tx.Q.GetSpace(ctx, w.SpaceID)
	if err != nil {
		return "", now, false, err
	}
	switch {
	case sp.State == "archived":
		return WaitSpaceArchived, now, true, nil
	case sp.State == "paused":
		return WaitSpacePaused, now.Add(limitRetryPaused), false, nil
	case sp.DesiredNodeID.Valid:
		return WaitSpaceRelocating, now.Add(limitRetrySoon), false, nil
	}
	if n, err := tx.Q.GetNode(ctx, sp.NodeID); err != nil {
		return "", now, false, err
	} else if n.DrainMode != "" {
		return WaitNodeDraining, now.Add(limitRetryNode), false, nil // lifting the drain wakes it
	}
	if w.TaskID != "" {
		t, err := tx.Q.GetTask(ctx, w.TaskID)
		// Only a task still being run is carried on: one handed back (review), finished or blocked has nothing for a
		// resumed session to do, and the resume would redo or change work that was handed back. (An agent-restart wait still
		// carries on a blocked task: the agent only restarted.)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (t.AssigneeRun != w.RunID || !resumableTask(t.Status, w.Cause)) {
			return WaitTaskMoved, now, true, nil
		} else if err != nil {
			return "", now, false, err
		}
	}
	// Someone started the instance again meanwhile: that run carries on, not this wait.
	if id, err := tx.Q.LiveRunOfInstance(ctx, db.LiveRunOfInstanceParams{SpaceID: w.SpaceID, InstanceID: w.InstanceID}); err == nil && id != "" {
		return WaitSuperseded, now, true, nil
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", now, false, err
	}
	lease, err := tx.Q.GetLease(ctx, w.SpaceID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (lease.State != "active" || !now.Before(time.UnixMicro(lease.ExpiresAt)) || lease.NodeID != sp.NodeID) {
		return WaitNodeOffline, now.Add(limitRetryNode), false, nil
	} else if err != nil {
		return "", now, false, err
	}
	return "", now, false, nil
}

// resume resumes one wait as a new run of its instance: with --resume of its session on the same node, or a fresh
// session when the space has moved node since (control is told). The new run, the wait's resumed state and the task's
// new assignee commit together in the launch transaction. manual is an operator's "resume now": it doesn't wait for the
// resume time, and a refusal is returned and leaves the wait as it was (with the reason). It returns the new run, or nil
// when the wait didn't resume.
func (svc *Service) resume(ctx context.Context, actor audit.Actor, waitID string, manual bool) (*Run, error) {
	var w db.LimitWait
	var sp db.Space
	claimed := false
	poolResolve := false
	err := svc.s.W().TxNamed(ctx, "fleet.limit_wait_claim", func(tx *store.Tx) error {
		claimed = false
		poolResolve = false
		var err error
		if w, err = tx.Q.GetLimitWait(ctx, waitID); err != nil {
			return err
		}
		if w.State != WaitWaiting {
			if manual {
				return apperr.New(apperr.CodePrecondition, "the wait is %s; only a waiting wait can be resumed", w.State)
			}
			return nil
		}
		if !manual && w.ResumeAt > tx.NowMicros() {
			return nil
		}
		if restartArmed(w) {
			if manual {
				return apperr.New(apperr.CodePrecondition, "the run is still alive and restarts at its next idle point; restart it now instead")
			}
			return svc.restartDueTx(ctx, tx, w)
		}
		reason, at, cancel, err := svc.resumeCheckTx(ctx, tx, w)
		switch {
		case err != nil:
			return err
		case cancel:
			return svc.settleWaitTx(ctx, tx, w, WaitCancelled, reason, actor)
		case reason != "" && manual:
			return apperr.New(apperr.CodePrecondition, "the run can't resume now: %s", waitReasonText(reason))
		case reason != "":
			if at, reason, err = svc.slotWaitTx(ctx, tx, w, at, reason); err != nil {
				return err
			}
			return svc.deferWaitTx(ctx, tx, w, at, reason)
		}
		// A switch's target is re-resolved (ADR-0090 §3.4 step 4): held or gone, the next eligible account takes its
		// place; none left, the run waits for its reset. An operator's "resume now" goes on either way. A switch-back
		// goes only to its origin, or stays on the run's account (ADR-0105).
		check := svc.switchResumeCheckTx
		if w.Cause == WaitCauseSwitchBack {
			check = svc.switchBackResumeCheckTx
		}
		if goOn, err := check(ctx, tx, &w); err != nil {
			return err
		} else if !goOn && !manual {
			return nil
		}
		if sp, err = tx.Q.GetSpace(ctx, w.SpaceID); err != nil {
			return err
		}
		// A resume with failover on that isn't a switch goes through the run's pool. A role's pool never widens, so when
		// the parked run's account has left it, the launch doesn't name that account: the pool picks.
		var spec LaunchSpec
		direct := json.Unmarshal([]byte(w.LaunchJson), &spec) == nil && (spec.Gateway == nil || spec.Gateway.Kind == "")
		if direct && spec.AccountRef != "" && w.SwitchToAccountID == "" && svc.ulSettings(ctx, tx.Q, w.SpaceID).Failover {
			scoped, err := accounts.RoleScoped(ctx, tx, w.SpaceID, w.Harness, w.Role)
			if err != nil {
				return err
			}
			if scoped {
				pool, err := accounts.PoolAccounts(ctx, tx, w.SpaceID, w.Harness, w.Role)
				if err != nil {
					return err
				}
				poolResolve = !slices.Contains(pool, spec.AccountRef)
			}
		}
		// The parked run has ended: it no longer holds the space's single control slot (or anything else) as wanted.
		if old, err := tx.Q.GetRun(ctx, w.RunID); err != nil {
			return err
		} else if old.Desired != "stopped" {
			if _, err := tx.Q.SetRunDesired(ctx, db.SetRunDesiredParams{Desired: "stopped", UpdatedAt: tx.NowMicros(), ID: old.ID}); err != nil {
				return err
			}
			if err := svc.record(ctx, tx, old.SpaceID, "run", old.ID, "updated", old.Version+1); err != nil {
				return err
			}
		}
		// Nor does a newer control that ended without ever running, which would otherwise keep that slot.
		if w.RunKind == "control" {
			_, others, err := controlSuccessors(ctx, tx.Q, w.RunID)
			if err != nil {
				return err
			}
			for _, o := range others {
				if o.Desired == "stopped" {
					continue
				}
				if _, err := tx.Q.SetRunDesired(ctx, db.SetRunDesiredParams{Desired: "stopped", UpdatedAt: tx.NowMicros(), ID: o.ID}); err != nil {
					return err
				}
				if err := svc.record(ctx, tx, o.SpaceID, "run", o.ID, "updated", o.Version+1); err != nil {
					return err
				}
			}
		}
		n, err := tx.Q.UpdateLimitWait(ctx, db.UpdateLimitWaitParams{State: WaitResuming, ResumeAt: w.ResumeAt, NewRunID: "", Attempts: w.Attempts,
			LastError: w.LastError, Now: tx.NowMicros(), ID: w.ID, Version: w.Version})
		if err != nil || n == 0 {
			return err
		}
		w.State, w.Version, w.UpdatedAt = WaitResuming, w.Version+1, tx.NowMicros()
		claimed = true
		return svc.record(ctx, tx, w.SpaceID, "limit_wait", w.ID, "updated", w.Version)
	})
	if err != nil || !claimed {
		return nil, err
	}
	fresh := sp.NodeID != w.NodeID
	in, err := waitLaunch(w, fresh)
	if err == nil {
		if poolResolve && w.SwitchToAccountID == "" && in.AccountRef != "" {
			in.AccountRef = ""
		}
		in.waitID = w.ID
		in.inTx = func(ctx context.Context, tx *store.Tx, runID string) error {
			return svc.resumedTx(ctx, tx, actor, w, runID, fresh)
		}
		resumeKey := "usage_limit_resume"
		switch w.Cause {
		case WaitCauseRestart:
			resumeKey = "agent_restart_resume"
		case WaitCausePlannedRestart:
			resumeKey = "planned_restart_resume"
		case WaitCauseSwitchBack:
			resumeKey = "switch_back_resume"
		}
		in.manifest = map[string]any{resumeKey: map[string]any{"limit_wait_id": w.ID, "parked_run_id": w.RunID, "session_resumed": in.SessionID != "",
			"relocated": fresh}}
		if w.SwitchToAccountID != "" {
			in.manifest["account_switch"] = map[string]any{"id": w.AccountSwitchID, "to": w.SwitchToAccountID}
		}
		var r *Run
		if r, err = svc.LaunchRun(ctx, actor, w.SpaceID, in); err == nil {
			svc.opts.Log.Info("parked run resumed", slog.String("limit_wait.id", w.ID), slog.String(obs.FieldRunID, r.ID), slog.Bool("fresh", in.SessionID == ""),
				slog.Bool("relocated", fresh))
			return r, nil
		}
	}
	// Refused: back to waiting with the reason, or given up.
	at, reason, cancel := resumeOutcome(err, svc.opts.Clock.Now())
	if manual && !cancel {
		at = time.UnixMicro(w.ResumeAt)
	}
	if rerr := svc.s.W().TxNamed(ctx, "fleet.limit_wait_retry", func(tx *store.Tx) error {
		cur, err := tx.Q.GetLimitWait(ctx, w.ID)
		if err != nil || cur.State != WaitResuming {
			return err
		}
		// A control launched while this resume was on its way holds the control slot: until it has run, the parked control
		// is not replaced.
		if cancel && reason == WaitSuperseded && cur.RunKind == "control" {
			replaced, others, err := controlSuccessors(ctx, tx.Q, cur.RunID)
			if err != nil {
				return err
			}
			if !replaced && len(others) > 0 {
				next := tx.Now.Add(limitRetrySoon)
				if manual {
					next = time.UnixMicro(cur.ResumeAt)
				}
				return svc.deferWaitTx(ctx, tx, cur, next, WaitControlStarting)
			}
		}
		if cancel {
			return svc.settleWaitTx(ctx, tx, cur, WaitCancelled, reason, actor)
		}
		at, reason, err := svc.slotWaitTx(ctx, tx, cur, at, reason)
		if err != nil {
			return err
		}
		return svc.deferWaitTx(ctx, tx, cur, at, reason)
	}); rerr != nil {
		return nil, errors.Join(err, rerr)
	}
	if manual {
		return nil, err
	}
	// The refusal is recorded on the wait (its reason and next time): it is not the job's failure.
	svc.opts.Log.Info("limit wait not resumed", slog.String("limit_wait.id", w.ID), slog.String("reason", reason), obs.Err(err))
	return nil, nil
}

// waitReasonText words a wait's fixed reason for a refusal.
func waitReasonText(reason string) string {
	switch reason {
	case WaitRunEnding:
		return "the parked run has not ended yet"
	case WaitControlStarting:
		return "another control run is starting"
	case WaitSpacePaused:
		return "the space is paused"
	case WaitSpaceRelocating:
		return "the space is relocating"
	case WaitNodeOffline:
		return "the space's node is not connected"
	case WaitNodeDraining:
		return "the space's node is being drained"
	case WaitNodeFull:
		return "the space's node has no free worker slot for this space"
	case WaitUpstreamDown:
		return "an upstream service the launch needs is unavailable"
	}
	return reason
}

// resumePrompt is what a resumed run is told. A resumed session continues; a fresh one (the space moved node) gets its
// original prompt again first.
const (
	resumePrompt = "SpaceMan paused you at your usage limit; it has reset. Continue the task you were working on; check spaceman_messages first."
	// switchPrompt and switchFreshPrompt are a switch's (ADR-0090 §3.4 step 4).
	switchPrompt = "SpaceMan moved this session to another subscription account because the previous one reached its usage limit. Continue " +
		"the task; do not repeat completed work. Check spaceman_messages first."
	switchFreshPrompt = "SpaceMan moved you to another subscription account because the previous one reached its usage limit. Your previous " +
		"session could not be resumed or never started (the space moved to another node, resuming it failed, or it never started), so this is a fresh session. " +
		"Continue the task from the state of the workspace; check spaceman_messages first."
	// restartPrompt and restartFreshPrompt are an agent-restart resume's (ADR-0098).
	restartPrompt = "The node's agent restarted and stopped your process; SpaceMan resumed your session. Continue the task you were working on " +
		"from where you left off (your worktree is as it was). " + cutOff + " Check spaceman_messages first."
	restartFreshPrompt = "The node's agent restarted and stopped your previous process, and that session could not be resumed (the space moved to " +
		"another node, it had no conversation yet, or resuming it failed), so this is a fresh session. " + earlierWork
	// plannedRestartPrompt and plannedRestartFreshPrompt are a planned restart's (ADR-0127).
	plannedRestartPrompt = "SpaceMan restarted your process because an operator asked for it, and resumed your session. Nothing else changed: " +
		"continue what you were doing from where you left off without repeating completed work (your worktree is as it was; background processes " +
		"ended), and if you were waiting (for a reply, a review or a person), keep waiting. " + cutOff + " Check spaceman_messages first."
	plannedRestartFreshPrompt = "SpaceMan restarted your process because an operator asked for it. Your previous session could not be resumed (it " +
		"had no conversation yet, resuming it failed, or the space moved to another node), so this is a fresh session. " + earlierWork
	// cutOff is in both resume prompts of a stopped run: it may have been stopped in the middle of a command.
	cutOff = "A command that was running when you were stopped was cut off: check what it did before you run it again."
	// earlierWork ends the prompt of a run that lost its conversation when it was stopped.
	earlierWork = "You don't have that conversation, but earlier work on this task may exist in your worktree. Look before you " +
		"start (git status, git log, uncommitted files), keep that work and continue from it; don't start over. Check spaceman_messages first."
	// switchBackPrompt and switchBackFreshPrompt are a switch-back's (ADR-0105); switchBackStayPrompt and
	// switchBackStayFreshPrompt a switch-back whose origin could no longer take the run, so it stays on its account.
	switchBackPrompt = "SpaceMan moved this session back to its original subscription account, whose usage limit has reset. Nothing else " +
		"changed: continue what you were doing without repeating completed work, and if you were waiting (for a reply, a review or a person), " +
		"keep waiting. Check spaceman_messages first."
	switchBackFreshPrompt = "SpaceMan moved you back to your original subscription account, whose usage limit has reset. Your previous " +
		"session could not be resumed (the space moved to another node, or resuming it failed), so this is a fresh session. Continue the task " +
		"from the state of the workspace; check spaceman_messages first."
	switchBackStayPrompt = "SpaceMan stopped this session to move it back to its original subscription account, but that account could no " +
		"longer take it, so the session continues on the same account. Nothing else changed: continue what you were doing, and if you were " +
		"waiting, keep waiting. Check spaceman_messages first."
	switchBackStayFreshPrompt = "SpaceMan stopped your previous session to move it back to its original subscription account, and that " +
		"session could not be resumed (the space moved to another node, or resuming it failed), so this is a fresh session on the same " +
		"account. Continue the task from the state of the workspace; check spaceman_messages first."
	freshPrompt = "SpaceMan paused your previous session at a usage limit, and the limit has reset. That session could not be resumed (the " +
		"space moved to another node, or resuming it failed), so this is a fresh session. Continue the task from the state of the workspace; " +
		"check spaceman_messages first."
)

// WithoutFreshNote is a run's prompt without the note a resume that started a fresh session put after it (waitLaunch).
func WithoutFreshNote(prompt string) string {
	for _, note := range []string{freshPrompt, switchFreshPrompt, restartFreshPrompt, plannedRestartFreshPrompt, switchBackFreshPrompt, switchBackStayFreshPrompt} {
		prompt, _, _ = strings.Cut(prompt, "\n\n"+note)
	}
	return prompt
}

// waitLaunch is the launch that resumes a wait: the parked run's instance, role, account and workspace, the model and
// settings its launch chose over the role and profile (ADR-0125), and its session unless fresh.
func waitLaunch(w db.LimitWait, fresh bool) (LaunchInput, error) {
	var spec LaunchSpec
	if err := json.Unmarshal([]byte(w.LaunchJson), &spec); err != nil {
		return LaunchInput{}, fmt.Errorf("limit wait %s: launch: %w", w.ID, err)
	}
	in := LaunchInput{Kind: w.RunKind, Role: w.Role, Harness: w.Harness, InstanceID: w.InstanceID, Model: spec.ModelOverride, Settings: spec.SettingsOverride,
		Workspace: spec.Workspace, Worktree: spec.Worktree, AccountRef: spec.AccountRef, Prompt: resumePrompt, RequirePoolMember: true}
	again := freshPrompt
	switch w.Cause {
	case WaitCauseRestart:
		in.Prompt, again = restartPrompt, restartFreshPrompt
	case WaitCausePlannedRestart:
		in.Prompt, again = plannedRestartPrompt, plannedRestartFreshPrompt
	case WaitCauseSwitchBack:
		in.Prompt, again = switchBackStayPrompt, switchBackStayFreshPrompt
	}
	// A resume that isn't a move goes home when the parked run's account stood in for another that can take it now
	// (ADR-0118). A switch-back that fell back resumes where it was (ADR-0105 decision 5).
	in.ReturnHome = w.SwitchToAccountID == "" && w.Cause != WaitCauseSwitchBack
	if w.SwitchToAccountID != "" {
		// An account switch (ADR-0090): the launch names the target; the launch transaction still resolves it.
		in.AccountRef, in.Prompt, again = w.SwitchToAccountID, switchPrompt, switchFreshPrompt
		if w.Cause == WaitCauseSwitchBack {
			in.Prompt, again = switchBackPrompt, switchBackFreshPrompt
		}
	}
	switch {
	case fresh || w.SessionID == "":
		// Relocated, a resume that failed, or a run with no conversation to resume: it starts over with its prompt.
		in.Prompt = spec.Prompt + "\n\n" + again
	default:
		in.SessionID = w.SessionID
	}
	return in, nil
}

// resumedTx runs inside the launch transaction of a resume: the wait becomes resumed with its new run, the task points
// at the new run, and control is told. A task that moved meanwhile aborts the launch.
func (svc *Service) resumedTx(ctx context.Context, tx *store.Tx, actor audit.Actor, w db.LimitWait, runID string, fresh bool) error {
	cur, err := tx.Q.GetLimitWait(ctx, w.ID)
	if err != nil {
		return err
	}
	if cur.State != WaitResuming || cur.Version != w.Version {
		return apperr.New(apperr.CodeConflict, "the wait changed while it was resuming")
	}
	// The instance must not have another live run: one started between the claim and this launch carries on instead.
	if n, err := tx.Q.CountOtherLiveRunsOfInstance(ctx, db.CountOtherLiveRunsOfInstanceParams{SpaceID: w.SpaceID, InstanceID: w.InstanceID, ID: runID}); err != nil {
		return err
	} else if n > 0 {
		return apperr.New(apperr.CodeConflict, "the instance has another live run")
	}
	if w.TaskID != "" && svc.opts.RepointTaskTx != nil {
		ok, err := svc.opts.RepointTaskTx(ctx, tx, actor, w.TaskID, w.RunID, runID)
		if err != nil {
			return err
		}
		if !ok {
			return errResumeAborted
		}
	}
	if _, err := tx.Q.UpdateLimitWait(ctx, db.UpdateLimitWaitParams{State: WaitResumed, ResumeAt: cur.ResumeAt, NewRunID: runID, Attempts: cur.Attempts + 1,
		LastError: "", Now: tx.NowMicros(), ID: cur.ID, Version: cur.Version}); err != nil {
		return err
	}
	if err := svc.record(ctx, tx, cur.SpaceID, "limit_wait", cur.ID, "updated", cur.Version+1); err != nil {
		return err
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "limit_wait.resumed", Target: audit.Target{Type: "limit_wait", ID: cur.ID},
		Details: map[string]any{"space_id": cur.SpaceID, "run_id": cur.RunID, "new_run_id": runID, "task_id": cur.TaskID, "fresh_session": fresh || cur.SessionID == "",
			"relocated": fresh}}); err != nil {
		return err
	}
	sw, err := svc.switchResumedTx(ctx, tx, cur, runID)
	if err != nil {
		return err
	}
	if svc.opts.OnLimitWaitTx != nil {
		first := cur.Attempts == 0
		cur.State, cur.NewRunID, cur.Attempts, cur.LastError, cur.Version = WaitResumed, runID, cur.Attempts+1, "", cur.Version+1
		return svc.opts.OnLimitWaitTx(ctx, tx, LimitWaitEvent{Wait: limitWaitFromRow(cur), Change: LimitWaitResumed, NewRunID: runID,
			Fresh: fresh || cur.SessionID == "", Relocated: fresh, FirstResume: first, Switch: sw})
	}
	return nil
}

// ResumeLimitWait resumes a parked run now (an operator's "resume now"), whatever its resume time: through the same
// checks and launch as the job, so a held account, a full space or an absent node refuses it with the reason, and the
// wait keeps waiting.
func (svc *Service) ResumeLimitWait(ctx context.Context, actor audit.Actor, spaceID, waitID string) (*LimitWait, error) {
	if err := svc.waitInSpace(ctx, spaceID, waitID); err != nil {
		return nil, err
	}
	if _, err := svc.resume(ctx, actor, waitID, true); err != nil {
		return nil, err
	}
	return svc.getWait(ctx, waitID)
}

// ReleaseLimitWait gives up on a parked run now (an operator's release): its task, if it is still the run's, goes back
// to the queue, ready and unassigned, and control is told. Control's wait can be released this way too: nothing then
// brings control back but its usual start. A planned restart whose run is still alive is refused: it is called off with
// CancelRestart, so that giving up and cancelling never stand in for each other.
func (svc *Service) ReleaseLimitWait(ctx context.Context, actor audit.Actor, spaceID, waitID string) (*LimitWait, error) {
	if err := svc.waitInSpace(ctx, spaceID, waitID); err != nil {
		return nil, err
	}
	if _, err := svc.release(ctx, actor, waitID, WaitReleasedByOp, true); err != nil {
		return nil, err
	}
	return svc.getWait(ctx, waitID)
}

var errWaitNotFound = apperr.New(apperr.CodeNotFound, "limit wait not found in this space")

func (svc *Service) waitInSpace(ctx context.Context, spaceID, waitID string) error {
	w, err := svc.s.R().GetLimitWait(ctx, waitID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && w.SpaceID != spaceID {
		return errWaitNotFound
	}
	return err
}

func (svc *Service) getWait(ctx context.Context, waitID string) (*LimitWait, error) {
	w, err := svc.s.R().GetLimitWait(ctx, waitID)
	if err != nil {
		return nil, err
	}
	out := limitWaitFromRow(w)
	return &out, nil
}

// LimitWaitForRun returns the wait a run was parked in, or nil.
func (svc *Service) LimitWaitForRun(ctx context.Context, runID string) (*LimitWait, error) {
	w, err := svc.s.R().GetLimitWaitByRun(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	out := limitWaitFromRow(w)
	return &out, nil
}

// ControlWait returns the wait the space's control is parked in at a usage limit, or nil. A wait whose control was
// replaced by a newer control run that has run doesn't count.
func (svc *Service) ControlWait(ctx context.Context, spaceID string) (*LimitWait, error) {
	w, err := controlWait(ctx, svc.s.R(), spaceID)
	if err != nil || w == nil {
		return nil, err
	}
	out := limitWaitFromRow(*w)
	return &out, nil
}

func controlWait(ctx context.Context, q *db.Queries, spaceID string) (*db.LimitWait, error) {
	waits, err := q.ListActiveControlLimitWaits(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	for _, w := range slices.Backward(waits) {
		replaced, _, err := controlSuccessors(ctx, q, w.RunID)
		if err != nil {
			return nil, err
		}
		if !replaced {
			return &w, nil
		}
	}
	return nil, nil
}

// ControlParked reports whether the space's control is parked at a usage limit: its wait brings it back, so auto-start
// leaves it alone.
func (svc *Service) ControlParked(ctx context.Context, spaceID string) (bool, error) {
	w, err := svc.ControlWait(ctx, spaceID)
	return w != nil, err
}

// releaseReason is the status reason a released wait gives its task.
func releaseReason(w db.LimitWait) string {
	switch w.Cause {
	case WaitCauseRestart:
		return "its run was stopped by an agent restart and could not be resumed"
	case WaitCausePlannedRestart:
		return "its run was stopped for a planned restart and could not be resumed"
	case WaitCauseSwitchBack:
		return "its run was stopped to move back to its original account and could not be resumed"
	}
	return "its run waited for a usage limit to reset for too long"
}
