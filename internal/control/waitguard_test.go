package control

import (
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// openWait is a run's summary with one open event wait (ADR-0123 §9.1).
func openWait() *fleet.RunWaits {
	return &fleet.RunWaits{Open: 1, NextDeadline: tp(wdNow.Add(time.Hour)), Label: "workflow_run owner/repo@1a2b3c4"}
}

// The hand-back check neither reminds nor tells control while the worker's instance has an open wait, and the clock
// starts over once the wait is gone.
func TestHandbackWaitingForEvent(t *testing.T) {
	for _, withWait := range []bool{false, true} {
		e := newHBEnv(t)
		if withWait {
			e.run.Waits = openWait()
		}
		e.pass(0)
		e.endTurn()
		e.pass(time.Minute)
		for range 6 {
			e.pass(10 * time.Minute)
		}
		if withWait {
			e.want(0, 0)
			e.run.Waits = nil // the result arrived: the stretch begins now, not at the wait's start
			e.pass(time.Minute)
			e.pass(9 * time.Minute)
			e.want(0, 0)
			e.pass(time.Minute)
			e.want(1, 0)
		} else {
			e.want(1, 1)
		}
	}
}

// The clock restarts after the result's turn: a result that wakes the worker (a working pass) drops the stretch.
func TestHandbackWaitResultTurnRestartsClock(t *testing.T) {
	e := newHBEnv(t)
	e.run.Waits = openWait()
	e.endTurn()
	e.pass(0)
	e.pass(30 * time.Minute)
	e.run.Waits = nil
	e.pass(time.Minute) // the stretch begins
	e.pass(8 * time.Minute)
	e.run.Status = "working" // the result's turn
	e.pass(time.Minute)
	e.endTurn()
	e.pass(time.Minute) // a new stretch
	e.pass(9 * time.Minute)
	e.want(0, 0)
	e.pass(time.Minute)
	e.want(1, 0)
}

// The failure trigger of the stuck check is held back while an event wait is open.
func TestStuckFailureWaitingForEvent(t *testing.T) {
	for _, withWait := range []bool{false, true} {
		e := newHBEnv(t)
		e.task.Status = queue.Review
		e.run.Failure = "authentication_failed"
		e.endTurn()
		if withWait {
			e.run.Waits = openWait()
		}
		e.pass(0)
		e.pass(time.Minute)
		e.pass(20 * time.Minute)
		if withWait {
			e.want(0, 0)
		} else {
			e.want(0, 1)
		}
	}
}

// The finished-worker notice is held back while an event wait is open and its clock starts when the wait is gone.
func TestFinishedWorkerWaitingForEvent(t *testing.T) {
	e := newHBEnv(t)
	e.endTurn()
	e.task.Status = queue.Done
	e.run.Waits = openWait()
	e.pass(0)
	e.pass(30 * time.Minute)
	e.want(0, 0)
	e.run.Waits = nil
	e.pass(0) // the stretch begins
	e.pass(9 * time.Minute)
	e.want(0, 0)
	e.pass(time.Minute)
	e.want(0, 1)
}

// Auto-stop does not stop a worker that handed its task back while it waits for an event, and its clock starts after.
func TestAutoStopWaitingForEvent(t *testing.T) {
	e := newASEnv(t)
	e.run.Waits = openWait()
	e.pass(0)
	e.pass(30 * time.Minute)
	e.wantStops(0, 0)
	e.run.Waits = nil
	e.pass(0) // the stretch begins
	e.pass(4 * time.Minute)
	e.wantStops(0, 0)
	e.run.Waits = openWait() // another wait opened: the stretch is over again
	e.pass(time.Minute)
	e.run.Waits = nil
	e.pass(0)
	e.pass(4 * time.Minute)
	e.wantStops(0, 0)
	e.pass(time.Minute)
	e.wantStops(1, 1)
}

// A reminded worker that answers the reminder by waiting for an event ends the reminded stretch: once the wait is gone
// (timed out or cancelled, no message), control gets no "did not hand back" notice for the old reminder, and a new
// stretch begins.
func TestHandbackReminderAnsweredByWait(t *testing.T) {
	e := newHBEnv(t)
	e.pass(0)
	e.endTurn()
	e.pass(time.Minute) // the stretch begins
	e.pass(10 * time.Minute)
	e.want(1, 0)
	// The reminder's own turn: the worker opens a wait and ends its turn.
	e.run.Status = "working"
	e.pass(time.Minute)
	e.endTurn()
	e.run.Waits = openWait()
	e.pass(time.Minute)
	e.pass(30 * time.Minute)
	e.want(1, 0)
	// The wait ends without a result turn (cancelled or timed out): the old reminder must not count against the worker.
	e.run.Waits = nil
	e.pass(time.Minute)
	e.pass(15 * time.Minute)
	e.want(2, 0) // a new stretch: its own reminder, never the notice for the old one
	if len(e.subjects) != 0 {
		t.Fatalf("control was told %v", e.subjects)
	}
}
