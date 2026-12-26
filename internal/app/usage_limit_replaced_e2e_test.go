package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// ADR-0079 (simulated: a scripted node, central on a fake clock). A parked control is left to its wait, but a control
// someone else launches replaces it once the node reports that one running: after it stopped, waiting work starts
// control again as the newer instance, and the old session is never resumed. A wait central left open before this rule
// ("stale") neither blocks nor resumes. A launch that is refused, or that fails before it runs ("failed"), keeps the
// wait, a wait due while the other control is still starting is put off ("starting"), and a worker's launch is no
// replacement ("unreplaced").
func TestUsageLimitReplacedControl(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"unreplaced", "replaced", "stale", "failed", "starting"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			testReplacedControl(t, mode)
		})
	}
}

func testReplacedControl(t *testing.T, mode string) {
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	e := newFleetEnvClock(t, clk, func(c *config.Config) { c.Limits.ControlAutostart = 1 })
	e.enroll()
	ctx := context.Background()
	n, sp := hvNode(t, e, "ulreplaced", proto.MinorUsageLimit, false)
	exec := func(q string, args ...any) {
		t.Helper()
		if err := e.c.Store.W().TxNamed(ctx, "seed", func(tx *store.Tx) error { _, err := tx.SQL.ExecContext(ctx, q, args...); return err }); err != nil {
			t.Fatal(err)
		}
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var c int
		if err := e.c.Store.ReadDB().QueryRowContext(ctx, q, args...).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	controls := func() int { return count(`SELECT count(*) FROM runs WHERE space_id = ? AND kind = 'control'`, sp.ID) }
	launch := fleet.LaunchInput{Role: "ctl", Kind: "control", Harness: "claude-code", Prompt: "be control"}
	var reset time.Time
	var parked string
	send := func(r *fleet.Run, gen int64, rep proto.RunReport) {
		t.Helper()
		rep.RunID, rep.SpaceID, rep.Generation, rep.ObservedAt = r.ID, sp.ID, gen, time.Now().UTC()
		n.send(t, proto.TypeRunReport, rep)
		eventually(t, "report "+rep.State, func() bool { return e.run1(r.ID).Observed == rep.State })
	}
	report := func(r *fleet.Run, gen int64, state, session string, limit *proto.RunLimit) {
		t.Helper()
		reason := ""
		if state == proto.RunExited {
			reason = "exited"
		}
		send(r, gen, proto.RunReport{State: state, Reason: reason, Status: "idle", Turn: 3, SessionID: session, Limit: limit})
	}
	heartbeat := func() {
		t.Helper()
		n.send(t, proto.TypeHeartbeat, proto.Heartbeat{Leases: []proto.LeaseState{}})
		eventually(t, "lease", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	}
	due := func() {
		t.Helper()
		if _, err := e.c.Fleet.LimitWaitsDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	runsOf := func(instance string) int {
		return count(`SELECT count(*) FROM runs WHERE space_id = ? AND instance_id = ?`, sp.ID, instance)
	}
	// The hold is out of the way, as for a launch on another account.
	clearHold := func() {
		exec(`UPDATE usage_limits SET cleared_at = ?, cleared_by = 'test' WHERE space_id = ?`, clk.Now().UnixMicro(), sp.ID)
		clk.Set(clk.Now().Add(time.Minute))
		heartbeat()
	}
	resumesAtReset := func() {
		t.Helper()
		clk.Set(reset.Add(2 * time.Minute))
		heartbeat()
		eventually(t, "resumed", func() bool {
			due()
			w, err := e.c.Fleet.LimitWaitForRun(ctx, parked)
			if err != nil || w == nil {
				t.Fatalf("wait: %+v %v", w, err)
			}
			return w.State == fleet.WaitResumed
		})
	}

	// Control reaches its weekly limit and is parked for a day and a half.
	old, gen := launchGen(t, e, n, sp.ID, launch)
	parked = old.ID
	reset = clk.Now().Add(36 * time.Hour)
	limit := &proto.RunLimit{Kind: proto.LimitSevenDay, ResetsAt: &reset, Since: clk.Now()}
	report(old, gen, proto.RunRunning, "ses-old", limit)
	report(old, gen, proto.RunExited, "ses-old", limit)
	eventually(t, "control parked", func() bool {
		w, _ := e.c.Fleet.LimitWaitForRun(ctx, old.ID)
		return w != nil && e.run1(old.ID).Observed == proto.RunExited
	})
	wait := func() *fleet.LimitWait {
		t.Helper()
		w, err := e.c.Fleet.LimitWaitForRun(ctx, old.ID)
		if err != nil || w == nil {
			t.Fatalf("wait: %+v %v", w, err)
		}
		return w
	}
	if _, _, err := e.c.Messages.Send(ctx, admin, sp.ID, messages.From{Kind: "operator", ID: "usr_admin"},
		messages.SendInput{To: "control", Subject: "Next step"}); err != nil {
		t.Fatal(err)
	}
	sweep := func() {
		t.Helper()
		if err := e.c.Notifier.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Parked and not replaced: auto-start leaves control to its wait.
	sweep()
	sweep()
	if c := controls(); c != 1 {
		t.Fatalf("auto-start launched beside a parked control: %d control runs", c)
	}

	if mode == "unreplaced" {
		// A worker launched beside the parked control replaces nothing.
		clearHold()
		worker, wgen := launchGen(t, e, n, sp.ID, fleet.LaunchInput{Role: "dev", Kind: "worker", Harness: "claude-code", Prompt: "work"})
		report(worker, wgen, proto.RunRunning, "ses-worker", nil)
		if w := wait(); w.State != fleet.WaitWaiting {
			t.Fatalf("a worker's launch settled control's wait: %+v", w)
		}
		resumesAtReset()
		if c := runsOf(old.InstanceID); c != 2 {
			t.Fatalf("%d runs of the parked control's instance, want the parked one and its resume", c)
		}
		return
	}

	// A person launches another control. While the parked account is held the launch is refused: the wait stays.
	if _, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, launch); err == nil {
		t.Fatal("a launch into the held account went through")
	}
	if w := wait(); w.State != fleet.WaitWaiting {
		t.Fatalf("a refused launch settled the wait: %+v", w)
	}
	clearHold()
	newer, newGen := launchGen(t, e, n, sp.ID, launch)
	// Accepted is not yet running: the wait stays until the node says so.
	if w := wait(); w.State != fleet.WaitWaiting {
		t.Fatalf("an accepted launch settled the wait: %+v", w)
	}
	// The supervisor may restart a control that ended by itself; stop whatever it started, as idling does.
	stopRestarted := func(reason string) {
		t.Helper()
		time.Sleep(500 * time.Millisecond)
		latest, err := e.c.Fleet.LatestControlRun(ctx, sp.ID)
		if err != nil {
			t.Fatal(err)
		}
		if latest.ID == newer.ID {
			return
		}
		if _, err := e.c.Fleet.StopRun(ctx, admin, latest.ID, "kill", "test"); err != nil {
			t.Fatal(err)
		}
		send(latest, newGen, proto.RunReport{State: proto.RunExited, Reason: reason})
	}

	switch mode {
	case "failed":
		send(newer, newGen, proto.RunReport{State: proto.RunFailed, Error: "harness missing"})
		stopRestarted("stopped before start")
		if w := wait(); w.State != fleet.WaitWaiting {
			t.Fatalf("a failed launch settled the wait: %+v", w)
		}
		before := controls()
		sweep()
		if c := controls(); c != before {
			t.Fatalf("auto-start launched beside a parked control after a failed launch: %d control runs, had %d", c, before)
		}
		resumesAtReset()
		if c := runsOf(old.InstanceID); c != 2 {
			t.Fatalf("%d runs of the parked control's instance, want the parked one and its resume", c)
		}
		return
	case "starting":
		send(newer, newGen, proto.RunReport{State: proto.RunStarting})
		clk.Set(reset.Add(2 * time.Minute))
		heartbeat()
		due()
		if w := wait(); w.State != fleet.WaitWaiting || w.LastError != fleet.WaitControlStarting {
			t.Fatalf("a wait due while another control starts: %+v", w)
		}
		if c := runsOf(old.InstanceID); c != 1 {
			t.Fatalf("resumed beside a starting control: %d runs of its instance", c)
		}
		// The put-off wait claims nothing: the starting control is still wanted.
		if d := e.run1(newer.ID).Desired; d != "running" {
			t.Fatalf("the starting control is wanted %q", d)
		}
		report(newer, newGen, proto.RunRunning, "ses-new", nil)
		if w := wait(); w.State != fleet.WaitCancelled || w.LastError != fleet.WaitSuperseded {
			t.Fatalf("the replaced control's wait: %+v", w)
		}
		return
	}

	report(newer, newGen, proto.RunRunning, "ses-new", nil)
	if w := wait(); w.State != fleet.WaitCancelled || w.LastError != fleet.WaitSuperseded {
		t.Fatalf("the replaced control's wait: %+v", w)
	}
	if c := count(`SELECT count(*) FROM audit_events WHERE action = 'limit_wait.cancelled' AND target_id = ?`, wait().ID); c != 1 {
		t.Fatalf("%d audit events for the superseded wait", c)
	}
	// The wait as a central without that rule left it. Every later control launch supersedes it again, so it is put back
	// before each thing it must not affect.
	leaveStale := func() {
		t.Helper()
		if mode == "stale" {
			exec(`UPDATE limit_waits SET state = 'waiting', last_error = '' WHERE run_id = ?`, old.ID)
		}
	}
	report(newer, newGen, proto.RunExited, "ses-new", nil)
	stopRestarted("exited")

	// Work waits for control: it starts, as the newer instance.
	leaveStale()
	before := controls()
	sweep()
	if c := controls(); c != before+1 {
		t.Fatalf("auto-start didn't start control: %d control runs, had %d", c, before)
	}
	started, err := e.c.Fleet.LatestControlRun(ctx, sp.ID)
	if err != nil || started.InstanceID != newer.InstanceID {
		t.Fatalf("auto-start: %+v %v, want instance %s", started, err, newer.InstanceID)
	}
	if _, err := e.c.Fleet.StopRun(ctx, admin, started.ID, "kill", "test"); err != nil {
		t.Fatal(err)
	}
	report(started, newGen, proto.RunExited, "ses-new", nil)
	eventually(t, "started control ended", func() bool { return e.run1(started.ID).Observed == proto.RunExited })

	// At the reset the replaced control is not resumed, even with no control live.
	leaveStale()
	clk.Set(reset.Add(2 * time.Minute))
	n.send(t, proto.TypeHeartbeat, proto.Heartbeat{Leases: []proto.LeaseState{}})
	if _, err := e.c.Fleet.LimitWaitsDue(ctx); err != nil {
		t.Fatal(err)
	}
	if w := wait(); w.State != fleet.WaitCancelled || w.LastError != fleet.WaitSuperseded {
		t.Fatalf("the replaced control's wait at the reset: %+v", w)
	}
	if c := count(`SELECT count(*) FROM runs WHERE space_id = ? AND instance_id = ?`, sp.ID, old.InstanceID); c != 1 {
		t.Fatalf("the replaced control was resumed: %d runs of its instance", c)
	}
}
