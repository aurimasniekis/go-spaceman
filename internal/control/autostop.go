package control

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// Worker auto-stop after hand-back (ADR-0120, limit worker_stop_after_handback_minutes): a live worker run that sits idle
// at its prompt after it handed its task back (review, blocked or done) or lost it (the task is gone or assigned to
// another run) for N minutes is stopped through the normal StopRun path in mode interrupt, and control gets one
// notification per pass naming the runs stopped. A run in the middle of a turn, at a dialog, at a usage limit, under
// takeover, waiting for a person, or whose task is running again is never stopped, and its clock starts over.

// AutoStopActor stops finished worker runs.
var AutoStopActor = audit.Actor{Type: audit.ActorSystem, ID: "worker-autostop"}

// autoStopReason is the reason recorded with the stop.
const autoStopReason = "auto-stop: task handed back"

// stopMark is one idle stretch of a worker run that handed its task back. It lives in the watchdog's memory only, so a
// restart of central starts every stretch over.
type stopMark struct {
	space   string
	task    string // the task's ID ("": none)
	status  string // the task's status when the stretch began ("": no task)
	version int64
	turn    int64
	since   time.Time
}

// handedBack reports whether a run's task no longer needs its worker: the task is gone or assigned to another run, or
// it is in review, blocked, done, failed or cancelled. Review is deliberate (ADR-0120): the operator approved stopping a
// worker whose task waits in review. The statuses are the finished-worker notice's complement: see autoStopCovers.
func handedBack(t *queue.Task) bool {
	return t == nil || autoStopCovers(t.Status)
}

// autoStopCovers reports whether auto-stop stops a worker whose task has this status. The finished-worker notice
// (finishedRun) covers done, failed and cancelled only while auto-stop is off, so a finished worker is stopped or reported.
func autoStopCovers(status string) bool {
	switch status {
	case queue.Review, queue.Blocked, queue.Done, queue.Failed, queue.Cancelled:
		return true
	}
	return false
}

// autoStopWorkers runs the auto-stop over one space's live worker runs.
func (w *Watchdog) autoStopWorkers(ctx context.Context, spaceID string) {
	n := time.Duration(w.limit(ctx, spaceID, limits.WorkerStopAfterHandback)) * w.sv.IdleUnit
	if n <= 0 {
		w.forgetStops(spaceID, nil)
		return
	}
	runs, tasks, err := w.workers(ctx, spaceID)
	if err != nil {
		w.sv.log.Warn("watchdog: read workers for auto-stop", slog.String("space.id", spaceID), obs.Err(err))
		return
	}
	now := w.sv.clock.Now()
	live := map[string]bool{}
	var stopped, stoppedIDs []string
	for _, r := range runs {
		if r.Kind != agenttools.KindWorker || r.Desired != "running" || r.Observed != "running" {
			continue
		}
		live[r.ID] = true
		if ctx.Err() != nil {
			return
		}
		if line := w.autoStopRun(ctx, spaceID, r, tasks[r.ID], n, now); line != "" {
			stopped = append(stopped, line)
			stoppedIDs = append(stoppedIDs, r.ID)
			delete(live, r.ID) // being stopped: no stretch to keep
		}
	}
	w.forgetStops(spaceID, live)
	if len(stopped) == 0 {
		return
	}
	sort.Strings(stopped)
	sort.Strings(stoppedIDs)
	noun := "worker run"
	if len(stopped) > 1 {
		noun = "worker runs"
	}
	dedup := fmt.Sprintf("worker-autostop:%s:%d:%s", spaceID, now.UnixMicro(), strings.Join(stoppedIDs, ",")) // run IDs only: a task title in the key would make it unstable
	w.tell(ctx, spaceID, dedup, fmt.Sprintf("Stopped %d finished %s", len(stopped), noun),
		fmt.Sprintf("SpaceMan stopped %d finished %s that sat idle after handing their task back (limit worker_stop_after_handback_minutes): %s. "+
			"Nothing is lost: a stopped run keeps its worktree and session, and control can launch a worker again for its task if more work is needed.",
			len(stopped), noun, strings.Join(stopped, "; ")))
}

// autoStopRun advances one live worker run's stretch and stops it when the stretch is n old. It returns a line naming
// the run and its task when it stopped it.
func (w *Watchdog) autoStopRun(ctx context.Context, spaceID string, r *fleet.Run, t *queue.Task, n time.Duration, now time.Time) string {
	// The same notion of idle as the hand-back check: the program's turn ended (idle or done), and none of its SpaceMan
	// tool calls is in flight. A worker at a terminal dialog reports blocked, so it counts as working.
	w.mu.Lock()
	working := r.Status != "idle" && r.Status != "done"
	if a := w.acts[r.ID]; a != nil && a.inflight > 0 {
		working = true
	}
	w.mu.Unlock()
	if working || r.Limit != nil || r.Takeover != nil || r.Turn == 0 || !handedBack(t) || waitingForEvent(r) {
		w.dropStop(r.ID)
		return ""
	}
	wt, err := w.waits(ctx, spaceID, r.ID)
	if err != nil {
		w.sv.log.Warn("watchdog: read a worker's waits", slog.String(obs.FieldRunID, r.ID), obs.Err(err))
		return ""
	}
	// A blocked worker with a question to control still open waits for the answer: the stretch starts once it is
	// answered (or no longer open).
	if wt.HumanOpen > 0 || wt.TakenOver || (t != nil && t.Status == queue.Blocked && wt.MsgOpen) {
		w.dropStop(r.ID)
		return ""
	}
	mark := &stopMark{space: spaceID, turn: r.Turn, since: now}
	if t != nil {
		mark.task, mark.status, mark.version = t.ID, t.Status, t.Version
	}
	w.mu.Lock()
	m := w.stops[r.ID]
	if m == nil || m.task != mark.task || m.status != mark.status || m.version != mark.version || m.turn != mark.turn {
		w.stops[r.ID] = mark // a new stretch: its clock starts now
		w.mu.Unlock()
		return ""
	}
	since := m.since
	w.mu.Unlock()
	if now.Sub(since) < n {
		return ""
	}
	if moving, err := w.moving(ctx, r.ID); err != nil {
		w.sv.log.Warn("watchdog: read a worker's moves", slog.String(obs.FieldRunID, r.ID), obs.Err(err))
		return ""
	} else if moving {
		return "" // a limit wait or an armed account switch already moves it; the stretch stays and the next pass asks again
	}
	if err := w.stop(ctx, r, autoStopReason); err != nil {
		w.sv.log.Info("watchdog: finished worker not stopped", slog.String(obs.FieldRunID, r.ID), obs.Err(err))
		return ""
	}
	w.dropStop(r.ID)
	w.sv.log.Info("watchdog: finished worker stopped", slog.String("space.id", spaceID), slog.String(obs.FieldRunID, r.ID))
	line := fmt.Sprintf("run %s (role %s", r.ID, r.Role)
	if t != nil {
		line += fmt.Sprintf(", task %s %q is %s", t.ID, t.Title, t.Status)
	} else {
		line += ", task gone or reassigned"
	}
	return line + ")"
}

func (w *Watchdog) dropStop(runID string) {
	w.mu.Lock()
	delete(w.stops, runID)
	w.mu.Unlock()
}

// forgetStops drops a space's stretches of runs not in live (all of them when live is nil).
func (w *Watchdog) forgetStops(spaceID string, live map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, m := range w.stops {
		if m.space == spaceID && !live[id] {
			delete(w.stops, id)
		}
	}
}

// stopFinished stops a finished worker run through StopRun (mode interrupt). It reads the run and its task again first:
// one that began a turn, hit a limit, was taken over or ended since the pass read it, or whose task is running (or
// otherwise not handed back) again, is left alone.
func (w *Watchdog) stopFinished(ctx context.Context, r *fleet.Run, reason string) error {
	cur, t, err := w.reread(ctx, r)
	if err != nil {
		return err
	}
	if cur.Desired != "running" || cur.Observed != "running" || cur.Turn != r.Turn || (cur.Status != "idle" && cur.Status != "done") ||
		cur.Limit != nil || cur.Takeover != nil || !handedBack(t) {
		return apperr.New(apperr.CodePrecondition, "the run is not idle any more")
	}
	return w.stopRun(ctx, AutoStopActor, r.ID, "interrupt", reason)
}

// readAgain reads a run and the task it is judged by (nil: none), for stopFinished.
func (w *Watchdog) readAgain(ctx context.Context, r *fleet.Run) (*fleet.Run, *queue.Task, error) {
	cur, err := w.sv.fl.GetRun(ctx, r.ID)
	if err != nil {
		return nil, nil, err
	}
	tasks, _, err := w.sv.q.List(ctx, cur.SpaceID)
	if err != nil {
		return nil, nil, err
	}
	return cur, tasksByRun(tasks)[r.ID], nil
}
