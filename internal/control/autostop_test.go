package control

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// asEnv is a hand-back env with only the auto-stop on (5 minutes) and one finished worker idle at turn 1.
type asEnv struct {
	*hbEnv
	stopped []string
	reasons []string
	stopErr error
}

func newASEnv(t *testing.T) *asEnv {
	e := &asEnv{hbEnv: newHBEnv(t)}
	e.lim[limits.WorkerIdleWatchdog] = 0
	e.lim[limits.WorkerStopAfterHandback] = 5
	e.run.Status, e.run.Turn = "idle", 1
	e.task.Status = queue.Review
	e.w.stop = func(_ context.Context, r *fleet.Run, reason string) error {
		if e.stopErr != nil {
			return e.stopErr
		}
		e.stopped = append(e.stopped, r.ID)
		e.reasons = append(e.reasons, reason)
		return nil
	}
	return e
}

func (e *asEnv) wantStops(n, told int) {
	e.t.Helper()
	if len(e.stopped) != n || len(e.told) != told {
		e.t.Fatalf("got %d stops and %d notices, want %d and %d", len(e.stopped), len(e.told), n, told)
	}
}

// A worker idle with its task in review, blocked or done is stopped N minutes after the first pass that saw it, once,
// through interrupt's reason, and control gets one batched notice.
func TestAutoStopAfterHandback(t *testing.T) {
	for _, st := range []string{queue.Review, queue.Blocked, queue.Done, queue.Failed, queue.Cancelled} {
		e := newASEnv(t)
		e.task.Status = st
		e.pass(0)
		e.pass(4 * time.Minute)
		e.wantStops(0, 0)
		e.pass(time.Minute)
		e.wantStops(1, 1)
		if e.reasons[0] != "auto-stop: task handed back" || !strings.Contains(e.subjects[0], "Stopped 1 finished worker run") ||
			!strings.Contains(e.told[0], "run_w") || !strings.Contains(e.told[0], "tsk_1") || !strings.Contains(e.told[0], st) {
			t.Fatalf("%s: reason %q notice %q %q", st, e.reasons[0], e.subjects[0], e.told[0])
		}
	}
}

// A task that is gone or assigned to another run counts as handed back.
func TestAutoStopTaskGone(t *testing.T) {
	e := newASEnv(t)
	e.task.AssigneeRun = "run_other"
	e.pass(0)
	e.pass(5 * time.Minute)
	e.wantStops(1, 1)
	if !strings.Contains(e.told[0], "task gone or reassigned") {
		t.Fatalf("notice %q", e.told[0])
	}
}

// Several runs stopped in one pass make one notice.
func TestAutoStopBatchesNotice(t *testing.T) {
	e := newASEnv(t)
	e.w.workers = func(context.Context, string) ([]*fleet.Run, map[string]*queue.Task, error) {
		a, b := *e.run, *e.run
		a.ID, b.ID = "run_a", "run_b"
		return []*fleet.Run{&a, &b}, map[string]*queue.Task{}, nil
	}
	e.pass(0)
	e.pass(5 * time.Minute)
	e.wantStops(2, 1)
	if !strings.Contains(e.subjects[0], "Stopped 2 finished worker runs") {
		t.Fatalf("subject %q", e.subjects[0])
	}
	e.pass(time.Hour)
	e.wantStops(2, 1)
}

// Every guard keeps a run alive and starts its clock over.
func TestAutoStopGuards(t *testing.T) {
	guards := map[string]func(e *asEnv){
		"task running":           func(e *asEnv) { e.task.Status = queue.Running },
		"mid-turn":               func(e *asEnv) { e.run.Status = "working" },
		"at a dialog":            func(e *asEnv) { e.run.Status = "blocked" },
		"usage limit":            func(e *asEnv) { e.run.Limit = &fleet.RunLimit{Kind: "session"} },
		"human open":             func(e *asEnv) { e.wait.HumanOpen = 1 },
		"takeover":               func(e *asEnv) { e.wait.TakenOver = true },
		"blocked, question open": func(e *asEnv) { e.task.Status = queue.Blocked; e.wait.MsgOpen = true },
		"never took turn":        func(e *asEnv) { e.run.Turn = 0 },
		"control run":            func(e *asEnv) { e.run.Kind = "control" },
		"dreamer run":            func(e *asEnv) { e.run.Kind = "dreamer" },
		"kb run":                 func(e *asEnv) { e.run.Kind = "kb" },
		"not running yet":        func(e *asEnv) { e.run.Observed = "starting" },
		"stopping":               func(e *asEnv) { e.run.Desired = "stopped" },
		"task ready":             func(e *asEnv) { e.task.Status = queue.Ready },
	}
	for name, g := range guards {
		e := newASEnv(t)
		g(e)
		e.pass(0)
		e.pass(time.Hour)
		e.pass(time.Hour)
		if len(e.stopped) != 0 || len(e.told) != 0 {
			t.Fatalf("%s: stopped %v, told %d", name, e.stopped, len(e.told))
		}
	}
}

// A blocked worker with an open question to control is held; the countdown starts once the question is closed.
func TestAutoStopBlockedQuestionOpen(t *testing.T) {
	e := newASEnv(t)
	e.task.Status = queue.Blocked
	e.wait.MsgOpen = true
	e.pass(0)
	e.pass(time.Hour)
	e.wantStops(0, 0)
	e.wait.MsgOpen = false
	e.pass(time.Minute) // the stretch starts here
	e.pass(4 * time.Minute)
	e.wantStops(0, 0)
	e.pass(time.Minute)
	e.wantStops(1, 1)
	// An open message does not hold a task in review.
	e = newASEnv(t)
	e.wait.MsgOpen = true
	e.pass(0)
	e.pass(5 * time.Minute)
	e.wantStops(1, 1)
}

// A guard that lifts mid-stretch restarts the clock: the full N minutes count from the next pass that sees the run
// finished again.
func TestAutoStopClockRestarts(t *testing.T) {
	e := newASEnv(t)
	e.pass(0)
	e.pass(4 * time.Minute)
	e.task.Status = queue.Running // control sent it back
	e.pass(time.Minute)
	e.task.Status = queue.Review
	e.pass(time.Minute) // a new stretch begins
	e.pass(4 * time.Minute)
	e.wantStops(0, 0)
	e.pass(time.Minute)
	e.wantStops(1, 1)

	// A new turn (or an edit of the task) also starts over.
	e = newASEnv(t)
	e.pass(0)
	e.pass(4 * time.Minute)
	e.run.Turn++
	e.pass(time.Minute)
	e.task.Version++
	e.pass(4 * time.Minute)
	e.pass(4 * time.Minute)
	e.wantStops(0, 0)
	e.pass(time.Minute)
	e.wantStops(1, 1)
}

// An in-flight tool call counts as working, even when the program reports idle.
func TestAutoStopToolInFlight(t *testing.T) {
	e := newASEnv(t)
	e.w.toolStarted("run_w", "spaceman_task_set_status")
	e.pass(0)
	e.pass(time.Hour)
	e.wantStops(0, 0)
	e.w.toolFinished("run_w")
	e.pass(0)
	e.pass(5 * time.Minute)
	e.wantStops(1, 1)
}

// 0 turns it off and forgets stretches; a refused stop (the run began a turn meanwhile) tells nobody and retries.
func TestAutoStopOffAndRefused(t *testing.T) {
	e := newASEnv(t)
	e.lim[limits.WorkerStopAfterHandback] = 0
	e.pass(0)
	e.pass(time.Hour)
	e.wantStops(0, 0)
	if len(e.w.stops) != 0 {
		t.Fatalf("stretches kept while off: %d", len(e.w.stops))
	}
	e.lim[limits.WorkerStopAfterHandback] = 5
	e.stopErr = errors.New("the run is not idle any more")
	e.pass(0)
	e.pass(5 * time.Minute)
	e.pass(time.Minute)
	e.wantStops(0, 0)
	e.stopErr = nil
	e.pass(time.Minute)
	e.wantStops(1, 1)
}

// A restart of central starts the clock over.
func TestAutoStopRestartStartsOver(t *testing.T) {
	e := newASEnv(t)
	e.pass(0)
	e.pass(4 * time.Minute)
	e.restart()
	e.w.stop = func(_ context.Context, r *fleet.Run, reason string) error {
		e.stopped = append(e.stopped, r.ID)
		return nil
	}
	e.pass(time.Minute)
	e.pass(4 * time.Minute)
	e.wantStops(0, 0)
	e.pass(time.Minute)
	e.wantStops(1, 1)
}

// The real stopFinished reads the run and its task again, and calls StopRun in mode interrupt as the auto-stop actor.
type stopCall struct {
	actor        audit.Actor
	id, mode, rs string
}

func (e *asEnv) realStop() *[]stopCall {
	var calls []stopCall
	e.w.stop = e.w.stopFinished
	e.w.reread = func(context.Context, *fleet.Run) (*fleet.Run, *queue.Task, error) {
		r, t := *e.run, *e.task
		return &r, &t, nil
	}
	e.w.stopRun = func(_ context.Context, a audit.Actor, id, mode, reason string) error {
		calls = append(calls, stopCall{a, id, mode, reason})
		return nil
	}
	return &calls
}

func TestStopFinishedRereads(t *testing.T) {
	// Each change after the pass read the run (the pass's copy is idle at turn 1 with its task in review) refuses the stop.
	changes := map[string]func(e *asEnv){
		"turn advanced":      func(e *asEnv) { e.run.Turn++ },
		"began working":      func(e *asEnv) { e.run.Status = "working" },
		"limit hit":          func(e *asEnv) { e.run.Limit = &fleet.RunLimit{Kind: "session"} },
		"taken over":         func(e *asEnv) { e.run.Takeover = &fleet.Takeover{} },
		"no longer observed": func(e *asEnv) { e.run.Observed = "exited" },
		"stop requested":     func(e *asEnv) { e.run.Desired = "stopped" },
		"task running again": func(e *asEnv) { e.task.Status = queue.Running },
		"task ready again":   func(e *asEnv) { e.task.Status = queue.Ready },
	}
	for name, change := range changes {
		e := newASEnv(t)
		calls := e.realStop()
		e.pass(0)
		stale := *e.run
		change(e)
		if err := e.w.stop(context.Background(), &stale, autoStopReason); err == nil || len(*calls) != 0 {
			t.Fatalf("%s: err %v, %d stops", name, err, len(*calls))
		}
	}
	// Unchanged: one stop, interrupt, as the auto-stop actor, with the reason.
	e := newASEnv(t)
	calls := e.realStop()
	e.pass(0)
	e.pass(5 * time.Minute)
	if len(*calls) != 1 || (*calls)[0] != (stopCall{AutoStopActor, "run_w", "interrupt", autoStopReason}) {
		t.Fatalf("calls %+v", *calls)
	}
	// A run that went from idle to done is still stoppable.
	e = newASEnv(t)
	calls = e.realStop()
	stale := *e.run
	e.run.Status = "done"
	if err := e.w.stop(context.Background(), &stale, autoStopReason); err != nil || len(*calls) != 1 {
		t.Fatalf("done: %v %d", err, len(*calls))
	}
}

// A run with a running task and a review task is judged by the running one (tasksByRun) and not stopped.
func TestAutoStopSeveralTasksPerRun(t *testing.T) {
	e := newASEnv(t)
	e.w.workers = func(context.Context, string) ([]*fleet.Run, map[string]*queue.Task, error) {
		r := *e.run
		review := &queue.Task{ID: "tsk_review", Title: "Reviewed", Status: queue.Review, AssigneeRun: "run_w", Version: 1}
		running := &queue.Task{ID: "tsk_running", Title: "Active", Status: queue.Running, AssigneeRun: "run_w", Version: 1}
		return []*fleet.Run{&r}, tasksByRun([]*queue.Task{review, running}), nil
	}
	e.pass(0)
	e.pass(time.Hour)
	e.pass(time.Hour)
	e.wantStops(0, 0)
}

// An armed account switch or a limit wait keeps the stop back, and the stretch stays for the next pass.
func TestAutoStopWhileMoving(t *testing.T) {
	e := newASEnv(t)
	e.moving = true
	e.pass(0)
	e.pass(time.Hour)
	e.wantStops(0, 0)
	e.moving = false
	e.pass(time.Minute)
	e.wantStops(1, 1)
}

// The limit going to 0 in the middle of a stretch forgets it; raising it again starts a full clock.
func TestAutoStopLimitZeroMidStretch(t *testing.T) {
	e := newASEnv(t)
	e.pass(0)
	e.pass(4 * time.Minute)
	e.lim[limits.WorkerStopAfterHandback] = 0
	e.pass(time.Minute)
	e.wantStops(0, 0)
	e.lim[limits.WorkerStopAfterHandback] = 5
	e.pass(time.Minute) // a new stretch
	e.pass(4 * time.Minute)
	e.wantStops(0, 0)
	e.pass(time.Minute)
	e.wantStops(1, 1)
}

// Every finished worker is stopped or reported: with auto-stop on, no finished-worker notice for a status it stops;
// with the limit at 0, the notice is back.
func TestFinishedNoticeGatedByAutoStop(t *testing.T) {
	for _, st := range []string{queue.Done, queue.Failed, queue.Cancelled} {
		e := newASEnv(t)
		e.lim[limits.WorkerIdleWatchdog] = 10
		e.lim[limits.WorkerStopAfterHandback] = 30 // later than the notice would come
		e.task.Status = st
		e.pass(0)
		e.pass(20 * time.Minute)
		if len(e.told) != 0 {
			t.Fatalf("%s: noticed while auto-stop is on: %q", st, e.told)
		}
		e.lim[limits.WorkerStopAfterHandback] = 0
		e.pass(0)
		e.pass(10 * time.Minute)
		if len(e.told) != 1 || !strings.Contains(e.subjects[0], "idle with its task "+st) {
			t.Fatalf("%s: with the limit at 0: %q", st, e.subjects)
		}
	}
}
