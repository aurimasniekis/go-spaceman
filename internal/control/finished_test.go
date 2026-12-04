package control

import (
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// ADR-0119 decision 3: a worker run left open and idle after control finished its task (done, failed, cancelled) is
// reported to control once, N minutes after the stretch began, and reminded once N minutes later; nothing is typed
// into the worker. Review, a running
// task, a working run and a run gone from the list are not reported, and a new status starts a new stretch.
func TestFinishedWorkerToldOnce(t *testing.T) {
	e := newHBEnv(t)
	e.endTurn()
	e.task.Status = queue.Done
	e.pass(0) // the stretch begins
	e.pass(9 * time.Minute)
	e.want(0, 0)
	e.pass(time.Minute)
	e.want(0, 1)
	if e.dedups[0] != "worker-finished:run_w:tsk_1:done" || !strings.Contains(e.subjects[0], "idle with its task done") ||
		!strings.Contains(e.told[0], "spaceman_worker_stop") || !strings.Contains(e.told[0], "tsk_1") {
		t.Fatalf("notice %q %q %q", e.dedups[0], e.subjects[0], e.told[0])
	}
	// One reminder as long again, then nothing more.
	e.pass(9 * time.Minute)
	e.want(0, 1)
	e.pass(time.Minute)
	e.want(0, 2)
	if e.dedups[1] != "worker-finished:run_w:tsk_1:done:again" || !strings.HasPrefix(e.subjects[1], "Still open: ") {
		t.Fatalf("reminder %q %q", e.dedups[1], e.subjects[1])
	}
	for range 5 {
		e.pass(time.Hour)
	}
	e.want(0, 2)
	// The run works again (control gave it more), then sits idle again with the task cancelled: a new stretch.
	e.run.Status = "working"
	e.pass(time.Minute)
	e.endTurn()
	e.task.Status = queue.Cancelled
	e.pass(0)
	e.pass(10 * time.Minute)
	e.want(0, 3)
	if e.dedups[2] != "worker-finished:run_w:tsk_1:cancelled" {
		t.Fatalf("new stretch key %q", e.dedups[2])
	}
}

func TestFinishedWorkerGuards(t *testing.T) {
	for name, set := range map[string]func(e *hbEnv){
		"review":  func(e *hbEnv) { e.task.Status = queue.Review }, // waits on control already; its worker may be needed
		"running": func(e *hbEnv) { e.task.Status = queue.Running; e.wait.MsgOpen = true },
		"working": func(e *hbEnv) { e.task.Status = queue.Done; e.run.Status = "working" },
		"gone":    func(e *hbEnv) { e.task.Status = queue.Done; e.gone = true },
		"off":     func(e *hbEnv) { e.task.Status = queue.Done; e.lim[limits.WorkerIdleWatchdog] = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			e := newHBEnv(t)
			e.endTurn()
			set(e)
			for range 4 {
				e.pass(10 * time.Minute)
			}
			for _, s := range e.subjects {
				if strings.Contains(s, "idle with its task") {
					t.Fatalf("told: %v", e.subjects)
				}
			}
		})
	}
}

func (e *hbEnv) finishedTold() int {
	n := 0
	for _, s := range e.subjects {
		if strings.Contains(s, "idle with its task") {
			n++
		}
	}
	return n
}

// Each guard of the finished-worker stretch, one at a time: a SpaceMan tool call in flight, an open usage limit, a run
// reported "done" (still counted as idle), and a task status that changes while the run sits idle (a new stretch).
func TestFinishedWorkerStretchGuards(t *testing.T) {
	t.Run("in flight", func(t *testing.T) {
		e := newHBEnv(t)
		e.endTurn()
		e.task.Status = queue.Done
		e.w.mu.Lock()
		e.w.act("run_w").inflight = 1
		e.w.mu.Unlock()
		for range 4 {
			e.pass(10 * time.Minute)
		}
		if e.finishedTold() != 0 {
			t.Fatalf("told with a tool call in flight: %v", e.subjects)
		}
	})
	t.Run("limit", func(t *testing.T) {
		e := newHBEnv(t)
		e.endTurn()
		e.task.Status = queue.Done
		e.run.Limit = &fleet.RunLimit{Kind: "five_hour", Since: wdNow}
		for range 4 {
			e.pass(10 * time.Minute)
		}
		if e.finishedTold() != 0 {
			t.Fatalf("told for a limited run: %v", e.subjects)
		}
	})
	t.Run("done status", func(t *testing.T) {
		e := newHBEnv(t)
		e.endTurn()
		e.run.Status = "done"
		e.task.Status = queue.Done
		e.pass(0)
		e.pass(10 * time.Minute)
		if e.finishedTold() != 1 {
			t.Fatalf("a run reported done was not told: %v", e.subjects)
		}
	})
	t.Run("status change while idle", func(t *testing.T) {
		e := newHBEnv(t)
		e.endTurn()
		e.task.Status = queue.Done
		e.pass(0)
		e.pass(9 * time.Minute)
		e.task.Status = queue.Failed // a new stretch: its clock starts now
		e.pass(time.Minute)
		if e.finishedTold() != 0 {
			t.Fatalf("told before the new stretch aged: %v", e.subjects)
		}
		e.pass(10 * time.Minute)
		if e.finishedTold() != 1 || e.dedups[0] != "worker-finished:run_w:tsk_1:failed" {
			t.Fatalf("new status: %v %v", e.dedups, e.subjects)
		}
	})
	t.Run("account failure is the stuck notice's", func(t *testing.T) {
		e := newHBEnv(t)
		e.endTurn()
		e.run.Failure = "authentication_failed"
		e.task.Status = queue.Done
		e.pass(0)
		e.pass(10 * time.Minute)
		e.pass(10 * time.Minute)
		if e.finishedTold() != 0 || len(e.subjects) != 1 || !strings.Contains(e.subjects[0], "stuck") {
			t.Fatalf("want only the stuck notice: %v", e.subjects)
		}
	})
}

func TestForgetFinishedPrunesOnlyGoneRunsOfTheSpace(t *testing.T) {
	e := newHBEnv(t)
	e.w.mu.Lock()
	e.w.finished["a"] = &finishedMark{space: "spc_a"}
	e.w.finished["b"] = &finishedMark{space: "spc_a"}
	e.w.finished["c"] = &finishedMark{space: "spc_b"}
	e.w.mu.Unlock()
	e.w.forgetFinished("spc_a", map[string]bool{"a": true})
	e.w.mu.Lock()
	_, a := e.w.finished["a"]
	_, b := e.w.finished["b"]
	_, c := e.w.finished["c"]
	e.w.mu.Unlock()
	if !a || b || !c {
		t.Fatalf("kept a=%v b=%v c=%v, want true false true", a, b, c)
	}
	e.w.forgetFinished("spc_a", nil)
	e.w.mu.Lock()
	_, a = e.w.finished["a"]
	e.w.mu.Unlock()
	if a {
		t.Fatal("nil live keeps a run")
	}
}

// A run's tasks rank running, then other open ones, then finished ones, whatever the list order: a review task listed
// first cannot hide a running one from the hand-back check, and an open task wins over a finished one.
func TestTasksByRunPrecedence(t *testing.T) {
	mk := func(id, st string) *queue.Task { return &queue.Task{ID: id, Status: st, AssigneeRun: "r"} }
	for name, c := range map[string]struct {
		in   []*queue.Task
		want string
	}{
		"review before running": {[]*queue.Task{mk("rev", queue.Review), mk("run", queue.Running)}, "run"},
		"done before running":   {[]*queue.Task{mk("dn", queue.Done), mk("run", queue.Running)}, "run"},
		"done before review":    {[]*queue.Task{mk("dn", queue.Done), mk("rev", queue.Review)}, "rev"},
		"review before done":    {[]*queue.Task{mk("rev", queue.Review), mk("dn", queue.Done)}, "rev"},
		"tie keeps first":       {[]*queue.Task{mk("d1", queue.Done), mk("d2", queue.Failed)}, "d1"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tasksByRun(c.in)["r"]; got == nil || got.ID != c.want {
				t.Fatalf("got %+v, want %s", got, c.want)
			}
		})
	}
	if len(tasksByRun([]*queue.Task{{ID: "x", Status: queue.Running}})) != 0 {
		t.Fatal("a task without a run was mapped")
	}
}
