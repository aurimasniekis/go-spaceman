package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0090 amendment (pool widening), simulated with a scripted node: a worker reaches a limit with an unknown reset
// while its space has no other account, so its switch falls back and it is kept alive. Binding a second account through
// the accounts service re-evaluates the space at once: the run is parked for a switch to the new account, resumes there
// with its session, and control is told once why.
func TestUsageLimitPoolWidenedSwitches(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	e := newFleetEnvClock(t, clk)
	e.enroll()
	ctx := context.Background()
	n, sp := hvNode(t, e, "ulwiden", proto.MinorUsageLimit, false)
	runLimitWaits(t, e)
	if _, err := e.c.Limits.Set(ctx, admin, sp.ID, 0, limits.Input{Values: map[string]int64{limits.UsageLimitFailover: 1}}); err != nil {
		t.Fatal(err)
	}
	w1, gen, task := assignedWorker(t, e, n, sp.ID, "Wait for an account", "")
	accA := w1.Launch.AccountRef

	limited := &proto.RunLimit{Kind: proto.LimitFiveHour, Since: clk.Now()} // reset unknown
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunRunning, Status: "idle", Turn: 2,
		SessionID: "ses-widen", Limit: limited, ObservedAt: time.Now().UTC()})
	eventually(t, "switch fell back", func() bool {
		l, _ := e.c.Fleet.AccountSwitches(ctx, sp.ID)
		return len(l) == 1 && l[0].State == fleet.SwitchFellBack && l[0].Reason == fleet.SwitchNoEligibleAccount
	})
	if r := e.run1(w1.ID); r.Desired != "running" {
		t.Fatal("the kept-alive run was stopped before the bind")
	}

	accB := bindAnotherClaude(t, e, sp.ID)
	eventually(t, "switch parked on the new account", func() bool {
		l, _ := e.c.Fleet.AccountSwitches(ctx, sp.ID)
		return len(l) == 2 && l[0].State == fleet.SwitchParked && l[0].FromAccountID == accA && l[0].ToAccountID == accB
	})
	n.command(t, w1.ID, proto.CmdStop)
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunExited, Reason: "stopped", Turn: 2,
		SessionID: "ses-widen", Limit: limited, ObservedAt: time.Now().UTC()})
	eventually(t, "resumed", func() bool {
		w, _ := e.c.Fleet.LimitWaitForRun(ctx, w1.ID)
		if w == nil || w.State == fleet.WaitResumed || w.State == fleet.WaitResuming {
			return w != nil
		}
		if w.ResumeAt.After(clk.Now()) {
			clk.Set(w.ResumeAt)
		}
		n.send(t, proto.TypeHeartbeat, proto.Heartbeat{Leases: []proto.LeaseState{}})
		eventually(t, "lease renewed", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
		e.c.Human.Kick()
		return false
	})
	cmd, p := n.launchFor(t, w1.InstanceID, w1.ID)
	if p.AccountRef != accB || !p.Resume || p.SessionID != "ses-widen" {
		t.Fatalf("resume launch %+v", p)
	}
	eventually(t, "task re-pointed", func() bool { return e.task(sp.ID, task.ID).AssigneeRun == cmd.RunID })
	eventually(t, "control told why", func() bool { return systemToControl(t, e, sp.ID, "newly available account") == 1 })
}

// The operator's incident, simulated with a scripted node: a worker reaches a limit while its space has failover off, so
// nothing is decided and it just sits at its limit. A second account is bound (nothing moves: failover is off), then
// failover is turned on in the space's limits: the run is parked for a switch to the new account and resumes there
// with its session.
func TestUsageLimitFailoverTurnedOnSwitches(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	e := newFleetEnvClock(t, clk)
	e.enroll()
	ctx := context.Background()
	n, sp := hvNode(t, e, "ulfailon", proto.MinorUsageLimit, false)
	runLimitWaits(t, e)
	w1, gen, task := assignedWorker(t, e, n, sp.ID, "Switch once failover is on", "")
	accA := w1.Launch.AccountRef

	limited := &proto.RunLimit{Kind: proto.LimitFiveHour, Since: clk.Now()} // reset unknown
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunRunning, Status: "idle", Turn: 2,
		SessionID: "ses-failon", Limit: limited, ObservedAt: time.Now().UTC()})
	eventually(t, "limit recorded", func() bool { r := e.run1(w1.ID); return r.Limit != nil })
	if l, _ := e.c.Fleet.AccountSwitches(ctx, sp.ID); len(l) != 0 {
		t.Fatalf("switches %+v with failover off", l)
	}

	accB := bindAnotherClaude(t, e, sp.ID)
	time.Sleep(200 * time.Millisecond)
	if l, _ := e.c.Fleet.AccountSwitches(ctx, sp.ID); len(l) != 0 {
		t.Fatalf("a bind moved a run with failover off: %+v", l)
	}

	if _, err := e.c.Limits.Set(ctx, admin, sp.ID, 0, limits.Input{Values: map[string]int64{limits.UsageLimitFailover: 1}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "switch parked on the new account", func() bool {
		l, _ := e.c.Fleet.AccountSwitches(ctx, sp.ID)
		return len(l) == 1 && l[0].State == fleet.SwitchParked && l[0].FromAccountID == accA && l[0].ToAccountID == accB
	})
	n.command(t, w1.ID, proto.CmdStop)
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunExited, Reason: "stopped", Turn: 2,
		SessionID: "ses-failon", Limit: limited, ObservedAt: time.Now().UTC()})
	eventually(t, "resumed", func() bool {
		w, _ := e.c.Fleet.LimitWaitForRun(ctx, w1.ID)
		if w == nil || w.State == fleet.WaitResumed || w.State == fleet.WaitResuming {
			return w != nil
		}
		if w.ResumeAt.After(clk.Now()) {
			clk.Set(w.ResumeAt)
		}
		n.send(t, proto.TypeHeartbeat, proto.Heartbeat{Leases: []proto.LeaseState{}})
		eventually(t, "lease renewed", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
		e.c.Human.Kick()
		return false
	})
	cmd, p := n.launchFor(t, w1.InstanceID, w1.ID)
	if p.AccountRef != accB || !p.Resume || p.SessionID != "ses-failon" {
		t.Fatalf("resume launch %+v", p)
	}
	eventually(t, "task re-pointed", func() bool { return e.task(sp.ID, task.ID).AssigneeRun == cmd.RunID })
	eventually(t, "control told why", func() bool { return systemToControl(t, e, sp.ID, "newly available account") == 1 })
}
