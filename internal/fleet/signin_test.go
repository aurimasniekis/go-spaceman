package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// kreport is freport with a status kind.
func (e *failEnv) kreport(run, status, kind string, turn int, class string) {
	e.t.Helper()
	r := e.observed(run)
	if _, err := e.svc.applyReport(e.ctx, "nod_1", proto.RunReport{RunID: run, SpaceID: "spc_a", Generation: 1, State: proto.RunRunning, Status: status,
		StatusKind: kind, Turn: uint64(turn), SessionID: r.SessionID, Failure: class, ObservedAt: e.clk.Now()}); err != nil { //nolint:gosec // small test values
		e.t.Fatal(err)
	}
}

// ADR-0128: Claude Code reports a 401 as blocked with kind auth. A run with no account to move (a gateway run, or one
// whose class was lost) is told once per turn, also with a transient class and retries on, and never gets a retry
// prompt. A permission prompt, a question and a dialog are not announced.
func TestRunBlockedAtSignInIsToldOnce(t *testing.T) {
	for _, class := range []string{"", "authentication_failed", "server_error"} {
		t.Run("class "+class, func(t *testing.T) {
			e, woken := newErrorEnv(t)
			e.running("run_w", "worker", 2)
			e.exec(`UPDATE runs SET launch_json = '{"gateway":{"name":"gw"}}' WHERE id = 'run_w'`)
			e.freport("run_w", "working", 2, "", true)
			e.clk.Advance(time.Hour)
			for _, kind := range []string{"permission", "question", proto.StatusKindDialog, ""} {
				e.kreport("run_w", "blocked", kind, 3, "")
				e.clk.Advance(time.Hour)
				if e.tellDue() != 0 {
					t.Fatalf("blocked %q was announced", kind)
				}
			}
			*woken = 0
			e.kreport("run_w", "blocked", proto.StatusKindAuth, 3, "")
			if *woken == 0 {
				t.Fatal("a run that stopped at its sign-in prompt didn't wake the deadline loop")
			}
			if class != "" {
				e.kreport("run_w", "blocked", proto.StatusKindAuth, 3, class)
			}
			if e.tellDue() != 0 {
				t.Fatal("told before the class could arrive")
			}
			e.clk.Advance(5 * time.Minute)
			if e.retryDue() != 0 {
				t.Fatal("a prompt was queued for a blocked run")
			}
			if e.tellDue() != 1 || len(e.runFails) != 1 || e.runFails[0].Why != FailureSignIn || e.runFails[0].Class != class {
				t.Fatalf("events %+v", e.runFails)
			}
			e.clk.Advance(24 * time.Hour)
			if e.tellDue() != 0 || e.retryPrompts("run_w") != 0 {
				t.Fatal("told or retried again")
			}
			// Continued by hand and refused again: herdr-core counts a turn each time the status leaves working.
			e.kreport("run_w", "working", "", 3, "")
			e.kreport("run_w", "blocked", proto.StatusKindAuth, 4, "")
			e.clk.Advance(time.Hour)
			if e.tellDue() != 1 {
				t.Fatal("a second refusal was not told")
			}
		})
	}
}

// ADR-0128: a switch an account failure armed doesn't wait for an idle point a run at its sign-in prompt never reaches.
// Nothing is told about the run while it moves.
func TestSignInPromptParksAccountFailureSwitch(t *testing.T) {
	e, _ := newErrorEnv(t)
	e.running("run_w", "worker", 2)
	e.freport("run_w", "working", 2, "", true)
	e.kreport("run_w", "working", "", 2, "authentication_failed")
	if sw := e.switchOf("run_w"); sw.State != SwitchPending {
		t.Fatalf("switch %+v, want armed", sw)
	}
	e.clk.Advance(5 * time.Minute)
	if e.tellDue() != 0 {
		t.Fatal("told while a switch was armed")
	}
	e.kreport("run_w", "blocked", "permission", 2, "authentication_failed")
	if sw := e.switchOf("run_w"); sw.State != SwitchPending {
		t.Fatalf("switch %+v: a permission prompt is no idle point", sw)
	}
	e.kreport("run_w", "blocked", proto.StatusKindAuth, 2, "authentication_failed")
	if sw := e.switchOf("run_w"); sw.State != SwitchParked {
		t.Fatalf("switch %+v, want parked at the sign-in prompt", sw)
	}
	e.clk.Advance(time.Hour)
	if e.tellDue() != 0 {
		t.Fatalf("told about a run that moved: %+v", e.runFails)
	}
}

// ADR-0128: only a switch an account failure armed parks at the sign-in prompt. A usage-limit switch waits for its idle
// point or its cap as before.
func TestSignInPromptLeavesUsageLimitSwitch(t *testing.T) {
	e, _ := newErrorEnv(t)
	e.running("run_w", "worker", 2)
	e.report("run_w", "working", 2, e.limit(proto.LimitFiveHour, dur(3*time.Hour)))
	e.kreport("run_w", "blocked", proto.StatusKindAuth, 3, "")
	if sw := e.switchOf("run_w"); sw.State != SwitchPending || sw.Cause != SwitchCauseUsageLimit {
		t.Fatalf("switch %+v, want the usage-limit switch still armed", sw)
	}
}

// ADR-0128: a drain with park parks a run at its sign-in prompt at once, whether it stops there before or during the
// drain, so it is never announced as one that will not continue.
func TestDrainParksRunAtSignIn(t *testing.T) {
	for _, drainFirst := range []bool{true, false} {
		e, told := newParkEnv(t), 0
		e.svc.opts.OnRunFailureTx = func(context.Context, *store.Tx, RunFailureEvent) error { told++; return nil }
		e.running("run_w", "worker", "running", 2)
		e.status("run_w", "working", 2)
		signIn := func() {
			if _, err := e.svc.applyReport(e.ctx, "nod_1", proto.RunReport{RunID: "run_w", SpaceID: "spc_a", Generation: 1, State: proto.RunRunning,
				Status: "blocked", StatusKind: proto.StatusKindAuth, Turn: 3, SessionID: "ses_run_w", ObservedAt: e.clk.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		if drainFirst {
			e.drain(DrainPark)
			signIn()
		} else {
			signIn()
			e.drain(DrainPark)
			e.due()
		}
		if e.stops("run_w") != 1 || e.waits() != 1 {
			t.Fatalf("drain first %v: %d stops, %d waits, want parked", drainFirst, e.stops("run_w"), e.waits())
		}
		e.clk.Advance(5 * time.Minute)
		if _, err := e.svc.UncontinuedRunsDue(e.ctx); err != nil || told != 0 {
			t.Fatalf("drain first %v: told %d (%v)", drainFirst, told, err)
		}
	}
}
