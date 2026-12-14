package control

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// Finished worker check (ADR-0119 decision 3, limit worker_idle_watchdog_minutes): a live worker run that sits idle
// while the task it was given is finished (done, failed or cancelled: control's own decision) still holds a run slot
// and has nothing left to do. Control is told once per run and task status, so it stops the run or gives it more work,
// and reminded once more when the run is still open and idle as long again. The notices are messages to control, so
// they reach it like any message: at its prompt, or queued into a working turn (notice_while_working, ADR-0110).
// While auto-stop is on (worker_stop_after_handback_minutes > 0) it stops these workers, so the notice is only for
// them when it is off (ADR-0120). A task in review is not covered: it is already waiting on control (the watchdog's backlog), and its worker may be
// needed for changes. Nothing is typed into the worker.

// finishedMark is one idle stretch of a worker run whose task is finished. In memory only: after a restart of central
// the stretch starts over, and the notice's key keeps control from being told twice.
type finishedMark struct {
	space  string
	task   string
	status string
	since  time.Time
	told   int       // notices sent in this stretch: the first, then one reminder
	toldAt time.Time // when the last one was sent
}

// finishedTask reports whether a task status is final: nothing is left for its worker.
func finishedTask(status string) bool {
	return status == queue.Done || status == queue.Failed || status == queue.Cancelled
}

// finishedRun advances one live worker run's finished stretch.
func (w *Watchdog) finishedRun(ctx context.Context, spaceID string, r *fleet.Run, t *queue.Task, n time.Duration, now time.Time) {
	// Every finished worker is either stopped or reported (ADR-0120): while auto-stop is on, it stops a worker whose task
	// has a status it covers, so only a status it does not cover is reported; with the limit at 0, all are.
	stopsIt := t != nil && autoStopCovers(t.Status) && w.limit(ctx, spaceID, limits.WorkerStopAfterHandback) > 0
	w.mu.Lock()
	idle := (r.Status == "idle" || r.Status == "done") && r.Limit == nil
	if a := w.acts[r.ID]; a != nil && a.inflight > 0 {
		idle = false
	}
	// An account-level failure on an idle run is the stuck notice's (stuckRun): one notice, not two.
	if !idle || t == nil || !finishedTask(t.Status) || stopsIt || accountClasses[r.Failure] || waitingForEvent(r) {
		delete(w.finished, r.ID) // working again, limited, or its task is not finished: the stretch is over
		w.mu.Unlock()
		return
	}
	m := w.finished[r.ID]
	if m == nil || m.task != t.ID || m.status != t.Status {
		m = &finishedMark{space: spaceID, task: t.ID, status: t.Status, since: now}
		w.finished[r.ID] = m
	}
	due := m.told == 0 && now.Sub(m.since) >= n || m.told == 1 && now.Sub(m.toldAt) >= n
	if !due {
		w.mu.Unlock()
		return
	}
	m.told++
	m.toldAt = now
	since, again := m.since, m.told > 1
	w.mu.Unlock()
	mins := int64(now.Sub(since) / w.sv.IdleUnit)
	key, subject, still := "worker-finished:"+r.ID+":"+t.ID+":"+t.Status, "Worker run "+r.ID+" is idle with its task "+t.Status, ""
	if again {
		key, subject, still = key+":again", "Still open: "+subject, " (a reminder: it is still open)"
	}
	w.sv.log.Info("watchdog: control told of an idle worker with a finished task", slog.String("space.id", spaceID),
		slog.String(obs.FieldRunID, r.ID), slog.String("task.status", t.Status), slog.Bool("reminder", again))
	w.tell(ctx, spaceID, key, subject,
		fmt.Sprintf("Worker run %s (role %s) has been idle for %d minutes, and its task %s (%s) is %s%s. The run is still open and "+
			"holds a run slot. If it has nothing more to do, stop it with spaceman_worker_stop (mode interrupt keeps its session "+
			"resumable); otherwise message it with its next step.", r.ID, r.Role, mins, t.ID, t.Title, t.Status, still))
}

// forgetFinished drops a space's finished stretches of runs not in live (all of them when live is nil).
func (w *Watchdog) forgetFinished(spaceID string, live map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, m := range w.finished {
		if m.space == spaceID && !live[id] {
			delete(w.finished, id)
		}
	}
}
