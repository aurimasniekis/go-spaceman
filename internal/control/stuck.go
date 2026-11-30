package control

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// Stuck worker runs: a live worker run is invisible to the other checks while it holds an open usage limit (the hand-back
// check, the queue notice and the control watchdog all skip it) and while it sits idle with a failure class set. Two
// triggers tell control, once per episode, using the hand-back's threshold (limit worker_idle_watchdog_minutes):
//   - the run's limit has a known reset that passed that long ago and the limit is still open (the node never cleared
//     it, or nothing woke the run);
//   - the run is idle (its turn ended) with a failure class (runs.failure) for that long.
//
// A limit with no known reset is never flagged: nothing says when it should have ended.

// stuckMark is one run's current episode of either kind. It lives in the watchdog's memory only, like a hand-back
// stretch; the durable message dedup key keeps a restart of central from repeating it for the same episode.
type stuckMark struct {
	space string
	what  string    // "limit" or "failure"
	class string    // the limit kind or the failure class
	since time.Time // the limit's first sighting, or the first pass that saw the run idle with the failure
	told  bool
}

// failureNote is the sentence naming a run's failure class for a message to control (empty without one). The class is a
// fixed enum value of the run, never free text.
func failureNote(r *fleet.Run) string {
	if r.Failure == "" {
		return ""
	}
	return " The run's last reported failure class: " + r.Failure + "."
}

// checkStuck tells control about worker runs limited past their reset or idle with a failure class.
func (w *Watchdog) checkStuck(ctx context.Context, spaceID string) {
	n := time.Duration(w.limit(ctx, spaceID, limits.WorkerIdleWatchdog)) * w.sv.IdleUnit
	if n <= 0 {
		w.forgetStuck(spaceID, nil)
		return
	}
	runs, tasks, err := w.workers(ctx, spaceID)
	if err != nil {
		w.sv.log.Warn("watchdog: read stuck workers", slog.String("space.id", spaceID), obs.Err(err))
		return
	}
	now := w.sv.clock.Now()
	live := map[string]bool{}
	for _, r := range runs {
		if r.Kind != agenttools.KindWorker || r.Desired != "running" || r.Observed != "running" {
			continue
		}
		live[r.ID] = true
		if ctx.Err() != nil {
			return
		}
		w.stuckRun(ctx, spaceID, r, tasks[r.ID], n, now)
	}
	w.forgetStuck(spaceID, live)
}

func (w *Watchdog) forgetStuck(spaceID string, live map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, m := range w.stuck {
		if m.space == spaceID && !live[id] {
			delete(w.stuck, id)
		}
	}
}

// stuckRun judges one live worker run.
func (w *Watchdog) stuckRun(ctx context.Context, spaceID string, r *fleet.Run, t *queue.Task, n time.Duration, now time.Time) {
	mins := func(d time.Duration) int64 { return int64(d / w.sv.IdleUnit) }
	var what, class string
	var since time.Time
	var detail string
	switch l := r.Limit; {
	case l != nil:
		if l.ResetsAt == nil || now.Sub(*l.ResetsAt) < n {
			w.clearStuck(r.ID)
			return
		}
		what, class, since = "limit", l.Kind, l.Since
		detail = fmt.Sprintf("has been at its %s usage limit for %d minutes, and the limit's reset passed %d minutes ago but it is still open",
			l.Kind, mins(now.Sub(l.Since)), mins(now.Sub(*l.ResetsAt)))
	case r.Failure != "" && (r.Status == "idle" || r.Status == "done"):
		what, class = "failure", r.Failure
		w.mu.Lock()
		m := w.stuck[r.ID]
		if m == nil || m.what != what || m.class != class {
			m = &stuckMark{space: spaceID, what: what, class: class, since: now}
			w.stuck[r.ID] = m
		}
		since = m.since
		w.mu.Unlock()
		if now.Sub(since) < n {
			return
		}
		detail = fmt.Sprintf("has been idle for %d minutes with the failure class %s", mins(now.Sub(since)), r.Failure)
	default:
		w.clearStuck(r.ID)
		return
	}
	w.mu.Lock()
	m := w.stuck[r.ID]
	if m == nil || m.what != what || m.class != class || !m.since.Equal(since) {
		m = &stuckMark{space: spaceID, what: what, class: class, since: since}
		w.stuck[r.ID] = m
	}
	done := m.told
	m.told = true
	w.mu.Unlock()
	if done {
		return
	}
	task := "no task"
	if t != nil {
		task = "task " + t.ID + " (" + t.Title + ")"
	}
	dedup := "worker-stuck:" + r.ID + ":" + what + ":" + class + ":" + strconv.FormatInt(since.UnixMicro(), 10)
	body := fmt.Sprintf("Worker run %s (role %s, %s) %s. Nothing else will tell you: its limit or failure is not a hand-back SpaceMan can chase. "+
		"Check its terminal (spaceman_runs_list for its status), then restart the run, move the task to another account's run, or set "+
		"the task's status yourself.", r.ID, r.Role, task, detail)
	w.tell(ctx, spaceID, dedup, "Worker run "+r.ID+" is stuck ("+class+")", body)
}

func (w *Watchdog) clearStuck(runID string) {
	w.mu.Lock()
	delete(w.stuck, runID)
	w.mu.Unlock()
}
