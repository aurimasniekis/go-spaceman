package control

import (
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
