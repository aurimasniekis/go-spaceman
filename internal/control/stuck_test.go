package control

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

func limitAt(e *hbEnv, kind string, resetIn time.Duration, since time.Time) {
	e.run.Limit = &fleet.RunLimit{Kind: kind, ResetsAt: tp(e.clk.Now().Add(resetIn)), Since: since}
}

// A run whose limit's reset passed N minutes ago and is still open is reported to control once; a limit still before
// its reset (or past it by less than N), and one with no known reset, are not.
func TestStuckLimitPastReset(t *testing.T) {
	e := newHBEnv(t)
	now := e.clk.Now()
	since := now.Add(-4 * time.Hour)
	limitAt(e, "five_hour", 30*time.Minute, since)
	e.pass(0)
	e.pass(35 * time.Minute) // 5 minutes past the reset
	e.want(0, 0)
	e.pass(6 * time.Minute) // 11 minutes past: SpaceMan parks the run at 10, so control is not told yet
	e.want(0, 0)
	e.pass(8 * time.Minute) // 19 minutes past: the park grace plus the 10 minute threshold is 20
	e.want(0, 0)
	e.pass(2 * time.Minute) // 21 minutes past
	e.want(0, 1)
	if e.dedups[0] != "worker-stuck:run_w:limit:five_hour:"+strconv.FormatInt(since.UnixMicro(), 10) || !strings.Contains(e.subjects[0], "five_hour") {
		t.Fatalf("notice %q %q", e.dedups[0], e.subjects[0])
	}
	for _, want := range []string{"run_w", "implementor", "tsk_1", "Do the thing", "five_hour", "21 minutes"} {
		if !strings.Contains(e.told[0], want) {
			t.Fatalf("body lacks %q: %s", want, e.told[0])
		}
	}
	if strings.Contains(e.told[0], "Nothing else will tell you") {
		t.Fatalf("body: %s", e.told[0])
	}
	for range 5 {
		e.pass(time.Hour)
	}
	e.want(0, 1) // once per episode
	// The limit clears, then a new one opens and passes its reset: a new episode.
	e.run.Limit = nil
	e.pass(time.Minute)
	limitAt(e, "seven_day", -time.Hour, e.clk.Now().Add(-2*time.Hour))
	e.pass(time.Minute)
	e.want(0, 2)
	if !strings.Contains(e.subjects[1], "seven_day") {
		t.Fatalf("subject %q", e.subjects[1])
	}
}

// A new limit of the same kind (a different first sighting) is a new episode with its own key, without a pass between
// that saw the limit clear; so is a change of the kind with the same first sighting.
func TestStuckLimitEpisodeKeys(t *testing.T) {
	e := newHBEnv(t)
	s1 := e.clk.Now().Add(-4 * time.Hour)
	limitAt(e, "five_hour", -time.Hour, s1)
	e.pass(0)
	e.want(0, 1)
	s2 := s1.Add(time.Hour)
	limitAt(e, "five_hour", -time.Hour, s2) // same kind, new sighting
	e.pass(time.Minute)
	e.want(0, 2)
	limitAt(e, "seven_day", -time.Hour, s2) // new kind, same sighting
	e.pass(time.Minute)
	e.want(0, 3)
	if e.dedups[0] == e.dedups[1] || e.dedups[1] == e.dedups[2] || e.dedups[0] == e.dedups[2] ||
		!strings.HasSuffix(e.dedups[1], ":"+strconv.FormatInt(s2.UnixMicro(), 10)) || !strings.HasPrefix(e.dedups[2], "worker-stuck:run_w:limit:seven_day:") {
		t.Fatalf("keys %v", e.dedups)
	}
	e.pass(time.Minute)
	e.want(0, 3)
}

// A restart of central sends the same key for the same limit episode, so the durable dedup holds it back.
func TestStuckLimitRestartSameKey(t *testing.T) {
	e := newHBEnv(t)
	limitAt(e, "five_hour", -time.Hour, e.clk.Now().Add(-4*time.Hour))
	e.pass(0)
	e.restart()
	e.pass(time.Minute)
	e.want(0, 2)
	if e.dedups[0] != e.dedups[1] {
		t.Fatalf("keys differ across a restart: %v", e.dedups)
	}
}

func TestStuckLimitWithoutResetIsNotFlagged(t *testing.T) {
	e := newHBEnv(t)
	e.run.Limit = &fleet.RunLimit{Kind: "gateway_quota", Since: e.clk.Now().Add(-5 * time.Hour)}
	e.pass(0)
	e.pass(3 * time.Hour)
	e.want(0, 0)
}

// An idle run with an account-level failure class and no running task is reported once after N minutes; a working run,
// or one whose failure cleared, is not.
func TestStuckIdleWithFailure(t *testing.T) {
	e := newHBEnv(t)
	e.task.Status = queue.Review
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
	if e.dedups[0] != "worker-stuck:run_w:failure:authentication_failed:1" || !strings.Contains(e.told[0], "authentication_failed") ||
		!strings.Contains(e.told[0], "10 minutes") || !strings.Contains(e.told[0], "tsk_1") {
		t.Fatalf("notice %q %q", e.dedups[0], e.told[0])
	}
	for range 5 {
		e.pass(time.Hour)
	}
	e.want(0, 1)
	// A different class with no pass between that saw the failure clear: a new episode with a new grace and key.
	e.run.Failure = "billing_error"
	e.pass(time.Minute)
	e.want(0, 1)
	e.pass(10 * time.Minute)
	e.want(0, 2)
	if e.dedups[1] != "worker-stuck:run_w:failure:billing_error:1" {
		t.Fatalf("key %q", e.dedups[1])
	}
	// Cleared, then the same class again after a new turn: a new notice, a new key.
	e.run.Failure = ""
	e.pass(time.Minute)
	e.run.Failure = "billing_error"
	e.endTurn()
	e.pass(time.Minute)
	e.pass(10 * time.Minute)
	e.want(0, 3)
	if e.dedups[2] != "worker-stuck:run_w:failure:billing_error:2" {
		t.Fatalf("key %q", e.dedups[2])
	}
}

// A restart of central, repeated passes and the run working again without finishing a turn send the same key for one
// failure, so the durable dedup collapses them; a newly finished turn that fails again is a new failure.
func TestStuckFailureKeyIsDurable(t *testing.T) {
	e := newHBEnv(t)
	e.task.Status = queue.Blocked
	e.run.Failure = "account_on_hold"
	e.endTurn()
	e.pass(0)
	e.pass(10 * time.Minute)
	e.want(0, 1)
	e.restart()
	e.pass(0)
	e.pass(10 * time.Minute)
	e.want(0, 2)
	e.restart()
	e.pass(0)
	e.run.Status = "working" // working and idle again in the same turn count (a message wakes it, the turn fails)
	e.pass(time.Minute)
	e.run.Status = "idle"
	e.pass(time.Minute)
	e.pass(10 * time.Minute)
	e.want(0, 3)
	for i, d := range e.dedups {
		if d != e.dedups[0] {
			t.Fatalf("key %d %q differs from %q", i, d, e.dedups[0])
		}
	}
	// Another finished turn that fails again is a new failure.
	e.run.Status = "working"
	e.pass(time.Minute)
	e.endTurn()
	e.pass(time.Minute)
	e.pass(10 * time.Minute)
	e.want(0, 4)
	if e.dedups[3] == e.dedups[0] {
		t.Fatalf("same key for a new turn: %v", e.dedups)
	}
}

// Only account-level classes flag an idle run without a running task.
func TestStuckFailureClasses(t *testing.T) {
	for _, c := range []string{"authentication_failed", "oauth_org_not_allowed", "account_on_hold", "billing_error", "cloud_credential_error", "verification_required"} {
		e := newHBEnv(t)
		e.task.Status = queue.Review
		e.run.Failure = c
		e.endTurn()
		e.pass(0)
		e.pass(10 * time.Minute)
		e.want(0, 1)
	}
	for _, c := range []string{"overloaded", "server_error", "max_output_tokens", "unknown", "invalid_request", "model_not_found"} {
		e := newHBEnv(t)
		e.task.Status = queue.Review
		e.run.Failure = c
		e.endTurn()
		e.pass(0)
		e.pass(time.Hour)
		e.want(0, 0)
	}
}

// A run whose task is running is the hand-back check's: control gets exactly one message for one failure, and it names
// the class.
func TestStuckLeavesRunningTaskToHandback(t *testing.T) {
	e := newHBEnv(t)
	e.run.Failure = "authentication_failed"
	e.pass(0)
	e.endTurn()
	e.pass(time.Minute)
	e.pass(10 * time.Minute)
	e.want(1, 0) // the reminder
	e.run.Status = "working"
	e.pass(time.Minute)
	e.endTurn()
	e.pass(time.Minute)
	for range 4 {
		e.pass(10 * time.Minute)
	}
	e.want(1, 1)
	if !strings.HasPrefix(e.dedups[0], "worker-idle:") || !strings.Contains(e.told[0], "authentication_failed") {
		t.Fatalf("notice %q %q", e.dedups[0], e.told[0])
	}
	// No task at all: the stuck check tells control.
	e = newHBEnv(t)
	e.task.AssigneeRun = "run_other"
	e.run.Failure = "authentication_failed"
	e.endTurn()
	e.pass(0)
	e.pass(10 * time.Minute)
	e.want(0, 1)
	if !strings.Contains(e.told[0], "no task") {
		t.Fatalf("body %q", e.told[0])
	}
}

// A run SpaceMan already moves (a limit wait or an armed account switch) is not reported.
func TestStuckSkipsRunsAlreadyMoving(t *testing.T) {
	e := newHBEnv(t)
	e.moving = true
	limitAt(e, "five_hour", -time.Hour, e.clk.Now().Add(-4*time.Hour))
	e.pass(0)
	e.pass(time.Hour)
	e.want(0, 0)
	e.moving = false
	e.pass(time.Minute)
	e.want(0, 1)

	e = newHBEnv(t)
	e.moving = true
	e.task.Status = queue.Review
	e.run.Failure = "billing_error"
	e.endTurn()
	e.pass(0)
	e.pass(time.Hour)
	e.want(0, 0)
}

// A run whose terminal an operator holds is not reported until the takeover ends; a failed read of its waits or of its
// moves holds the notice back too, and the next pass tells.
func TestStuckSkipsTakenOverAndFailedReads(t *testing.T) {
	e := newHBEnv(t)
	limitAt(e, "five_hour", -time.Hour, e.clk.Now().Add(-4*time.Hour))
	e.wait.TakenOver = true
	e.pass(0)
	e.pass(time.Hour)
	e.want(0, 0)
	e.wait.TakenOver = false
	e.w.waits = func(context.Context, string, string) (workerWait, error) {
		return workerWait{}, errors.New("read failed")
	}
	e.pass(time.Minute)
	e.want(0, 0)
	e.wire()
	e.w.moving = func(context.Context, string) (bool, error) { return false, errors.New("read failed") }
	e.pass(time.Minute)
	e.want(0, 0)
	e.wire()
	e.pass(time.Minute)
	e.want(0, 1)
}

// With the watchdog off (limit 0) the stuck marks of the space are dropped, so a later switch-on starts afresh.
func TestStuckForgottenWhenOff(t *testing.T) {
	e := newHBEnv(t)
	e.moving = true
	limitAt(e, "five_hour", -time.Hour, e.clk.Now().Add(-4*time.Hour))
	e.pass(0)
	e.pass(time.Hour)
	if len(e.w.stuck) != 1 {
		t.Fatalf("marks %v, want one", e.w.stuck)
	}
	e.lim[limits.WorkerIdleWatchdog] = 0
	e.pass(time.Minute)
	if len(e.w.stuck) != 0 {
		t.Fatalf("marks %v kept with the check off", e.w.stuck)
	}
}

// Only live worker runs are judged: not control, a run that is not wanted or not observed running.
func TestStuckOnlyLiveWorkers(t *testing.T) {
	for name, mod := range map[string]func(r *fleet.Run){
		"control":  func(r *fleet.Run) { r.Kind = "control" },
		"stopped":  func(r *fleet.Run) { r.Desired = "stopped" },
		"exited":   func(r *fleet.Run) { r.Observed = "exited" },
		"starting": func(r *fleet.Run) { r.Observed = "starting" },
	} {
		e := newHBEnv(t)
		mod(e.run)
		limitAt(e, "five_hour", -time.Hour, e.clk.Now().Add(-4*time.Hour))
		e.pass(0)
		e.pass(time.Hour)
		if len(e.told) != 0 {
			t.Fatalf("%s: told %v", name, e.subjects)
		}
	}
}

// A run that leaves the list loses its episode: back again, a failure's grace starts over.
func TestStuckForgetsGoneRuns(t *testing.T) {
	e := newHBEnv(t)
	e.task.Status = queue.Review
	e.run.Failure = "authentication_failed"
	e.endTurn()
	e.pass(0)
	e.pass(9 * time.Minute)
	e.gone = true
	e.pass(time.Minute)
	e.gone = false
	e.pass(time.Minute) // the clock starts again here
	e.want(0, 0)
	e.pass(9 * time.Minute)
	e.want(0, 0)
	e.pass(time.Minute)
	e.want(0, 1)
}

func TestStuckOffWithTheCheck(t *testing.T) {
	e := newHBEnv(t)
	e.lim["worker_idle_watchdog_minutes"] = 0
	limitAt(e, "five_hour", -time.Hour, e.clk.Now().Add(-2*time.Hour))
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
