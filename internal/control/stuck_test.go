package control

import (
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// A run whose limit's reset passed N minutes ago and is still open is reported to control once; a limit still before
// its reset (or past it by less than N), and one with no known reset, are not.
func TestStuckLimitPastReset(t *testing.T) {
	e := newHBEnv(t)
	now := e.clk.Now()
	e.run.Limit = &fleet.RunLimit{Kind: "five_hour", ResetsAt: tp(now.Add(30 * time.Minute)), Since: now.Add(-4 * time.Hour)}
	e.pass(0)
	e.pass(35 * time.Minute) // 5 minutes past the reset, grace is 10
	e.want(0, 0)
	e.pass(6 * time.Minute) // 11 minutes past
	e.want(0, 1)
	if !strings.HasPrefix(e.dedups[0], "worker-stuck:run_w:limit:five_hour:") || !strings.Contains(e.subjects[0], "five_hour") {
		t.Fatalf("notice %q %q", e.dedups[0], e.subjects[0])
	}
	for _, want := range []string{"run_w", "implementor", "tsk_1", "Do the thing", "five_hour", "11 minutes"} {
		if !strings.Contains(e.told[0], want) {
			t.Fatalf("body lacks %q: %s", want, e.told[0])
		}
	}
	for range 5 {
		e.pass(time.Hour)
	}
	e.want(0, 1) // once per episode
	// The limit clears, then a new one opens and passes its reset: a new episode.
	e.run.Limit = nil
	e.pass(time.Minute)
	e.run.Limit = &fleet.RunLimit{Kind: "seven_day", ResetsAt: tp(e.clk.Now().Add(-time.Hour)), Since: e.clk.Now().Add(-2 * time.Hour)}
	e.pass(time.Minute)
	e.want(0, 2)
	if !strings.Contains(e.subjects[1], "seven_day") {
		t.Fatalf("subject %q", e.subjects[1])
	}
}

func TestStuckLimitWithoutResetIsNotFlagged(t *testing.T) {
	e := newHBEnv(t)
	e.run.Limit = &fleet.RunLimit{Kind: "gateway_quota", Since: e.clk.Now().Add(-5 * time.Hour)}
	e.pass(0)
	e.pass(3 * time.Hour)
	e.want(0, 0)
}

// An idle run with a failure class is reported once after N minutes; a working run, or one whose failure cleared, is not.
func TestStuckIdleWithFailure(t *testing.T) {
	e := newHBEnv(t)
	e.task.Status = "blocked" // keep the hand-back reminder out of the way
	e.run.Failure = "authentication_failed"
	e.run.Status = "working"
	e.pass(0)
	e.pass(time.Hour)
	e.want(0, 0) // working: not idle
	e.endTurn()
	e.pass(time.Minute) // idle clock starts
	e.pass(9 * time.Minute)
	e.want(0, 0)
	e.pass(time.Minute)
	e.want(0, 1)
	if !strings.HasPrefix(e.dedups[0], "worker-stuck:run_w:failure:authentication_failed:") || !strings.Contains(e.told[0], "authentication_failed") ||
		!strings.Contains(e.told[0], "10 minutes") || !strings.Contains(e.told[0], "tsk_1") {
		t.Fatalf("notice %q %q", e.dedups[0], e.told[0])
	}
	for range 5 {
		e.pass(time.Hour)
	}
	e.want(0, 1)
	// Cleared, then a different class: a new episode.
	e.run.Failure = ""
	e.pass(time.Minute)
	e.run.Failure = "billing_error"
	e.pass(time.Minute)
	e.pass(10 * time.Minute)
	e.want(0, 2)
}

func TestStuckOffWithTheCheck(t *testing.T) {
	e := newHBEnv(t)
	e.lim["worker_idle_watchdog_minutes"] = 0
	e.run.Limit = &fleet.RunLimit{Kind: "five_hour", ResetsAt: tp(e.clk.Now().Add(-time.Hour)), Since: e.clk.Now().Add(-2 * time.Hour)}
	e.pass(0)
	e.pass(time.Hour)
	e.want(0, 0)
}

// The hand-back's second-stage notice names the run's failure class.
func TestHandbackNoticeNamesFailureClass(t *testing.T) {
	e := newHBEnv(t)
	e.run.Failure = "overloaded"
	e.pass(0)
	e.endTurn()
	e.pass(time.Minute)
	e.pass(10 * time.Minute)
	e.run.Status = "working"
	e.pass(time.Minute)
	e.endTurn()
	e.pass(time.Minute)
	e.pass(10 * time.Minute)
	found := false
	for i, s := range e.subjects {
		if strings.Contains(s, "did not hand back") {
			found = strings.Contains(e.told[i], "failure class: overloaded")
		}
	}
	if !found {
		t.Fatalf("no second-stage notice naming the class: %v %v", e.subjects, e.told)
	}
}
