package control

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// Stuck worker runs: a live worker run is invisible to the other checks while it holds an open usage limit (the hand-back
// check, the queue notice and the control watchdog all skip it) and while it sits idle with an account-level failure
// class and no running task (a run whose task is running is the hand-back check's, which names the class). Two
// triggers tell control, once per episode, using the hand-back's threshold (limit worker_idle_watchdog_minutes); a run
// SpaceMan is already moving (limit wait, armed account switch) or an operator has taken over is left alone:
//   - the run's limit has a known reset that passed that long after the park grace (fleet.LimitResetGrace) and the limit is still open (the node never cleared
//     it, or nothing woke the run);
//   - the run is idle (its turn ended) with an account-level failure class (runs.failure) and no running task for that long.
//
// A run whose instance has an open event wait is not flagged for the failure (waiting_for_event, ADR-0123 §9.2); its timeout bounds it.
// A limit with no known reset is never flagged: nothing says when it should have ended.

// stuckMark is one run's current episode of either kind. It lives in the watchdog's memory only, like a hand-back
// stretch. It times the failure grace and stops repeats within a process; the message's dedup key is built from the
// run's own durable data (limit since, finished turns), so a restart of central does not repeat a notice.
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

func (w *Watchdog) forgetStuck(spaceID string, live map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, m := range w.stuck {
		if m.space == spaceID && !live[id] {
			delete(w.stuck, id)
		}
	}
}

// accountClasses are the failure classes that mean the run's account cannot work: nothing but a person or a move to
// another account fixes them. verification_required needs a person too. The transient classes (overloaded, server_error,
// max_output_tokens, unknown) and the request-shaped ones (invalid_request, model_not_found) clear by themselves or
// with the next turn, so they never flag an idle run.
var accountClasses = map[string]bool{
	"authentication_failed": true, "oauth_org_not_allowed": true, "account_on_hold": true, "billing_error": true,
	"cloud_credential_error": true, "verification_required": true,
}

// stuckRun judges one live worker run.
func (w *Watchdog) stuckRun(ctx context.Context, spaceID string, r *fleet.Run, t *queue.Task, n time.Duration, now time.Time) {
	mins := func(d time.Duration) int64 { return int64(d / w.sv.IdleUnit) }
	var what, class, dedup string
	var since time.Time
	var detail string
	switch l := r.Limit; {
	case l != nil:
		if l.ResetsAt == nil || now.Sub(*l.ResetsAt) < fleet.LimitResetGrace+n {
			// SpaceMan parks a limited run itself a grace after the reset: only a run still limited a threshold later is stuck.
			w.clearStuck(r.ID)
			return
		}
		what, class, since = "limit", l.Kind, l.Since
		detail = fmt.Sprintf("has been at its %s usage limit for %d minutes, and the limit's reset passed %d minutes ago but it is still open",
			l.Kind, mins(now.Sub(l.Since)), mins(now.Sub(*l.ResetsAt)))
		// The limit's own first sighting is stored with the run: the key survives a restart of central.
		dedup = "worker-stuck:" + r.ID + ":limit:" + class + ":" + strconv.FormatInt(since.UnixMicro(), 10)
	case accountClasses[r.Failure] && (r.Status == "idle" || r.Status == "done") && (t == nil || t.Status != queue.Running) && !waitingForEvent(r):
		// A run whose task is running is the hand-back check's: its notice names the class.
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
		// Durable: the run, the class and the run's finished turns (it moves when the run works again). The in-memory
		// first sighting only times the grace and is never part of the key.
		dedup = "worker-stuck:" + r.ID + ":failure:" + class + ":" + strconv.FormatInt(r.Turn, 10)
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
	w.mu.Unlock()
	if done {
		return
	}
	if wt, err := w.waits(ctx, spaceID, r.ID); err != nil {
		w.sv.log.Warn("watchdog: read a worker's waits", slog.String(obs.FieldRunID, r.ID), obs.Err(err))
		return
	} else if wt.TakenOver {
		return // an operator is at its terminal: the run is theirs for now, and the notice comes back after the takeover
	}
	if moving, err := w.moving(ctx, r.ID); err != nil {
		w.sv.log.Warn("watchdog: read a worker's moves", slog.String(obs.FieldRunID, r.ID), obs.Err(err))
		return
	} else if moving {
		return // a limit wait or an armed account switch already moves it
	}
	w.mu.Lock()
	m.told = true
	w.mu.Unlock()
	task := "no task"
	if t != nil {
		task = "task " + t.ID + " (" + t.Title + ")"
	}
	body := fmt.Sprintf("Worker run %s (role %s, %s) %s. Check its terminal (spaceman_runs_list for its status), then restart the run, "+
		"move the task to another account's run, or set the task's status yourself.", r.ID, r.Role, task, detail)
	w.tell(ctx, spaceID, dedup, "Worker run "+r.ID+" is stuck ("+class+")", body)
}

func (w *Watchdog) clearStuck(runID string) {
	w.mu.Lock()
	delete(w.stuck, runID)
	w.mu.Unlock()
}
