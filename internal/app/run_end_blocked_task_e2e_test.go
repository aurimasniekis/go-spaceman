package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// block marks a task blocked, as its worker or control does.
func (e *fleetEnv) block(spaceID, id string) {
	e.t.Helper()
	tk := e.task(spaceID, id)
	if _, err := e.c.Queue.SetStatus(context.Background(), admin, spaceID, id, tk.Version, queue.StatusInput{Status: queue.Blocked,
		Reason: "waiting for a decision"}); err != nil {
		e.t.Fatal(err)
	}
}

// A worker with a blocked task is stopped by its agent's restart, and the run that resumes it fails before it works: the
// real exit reports park it and then start it in a fresh session, and both runs get the task, still blocked
// (resumableTask, RepointRunTaskTx as wired).
func TestBlockedTaskFollowsAgentRestartAndFailedResume(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	e := newFleetEnvClock(t, clk)
	e.enroll()
	n, sp := hvNode(t, e, "blockedrestart", proto.MinorUsageLimit, false)
	runLimitWaits(t, e)
	w1, gen, task := assignedWorker(t, e, n, sp.ID, "Restart me", "")
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunRunning, Status: "idle", Turn: 2,
		SessionID: "ses-blocked", ObservedAt: time.Now().UTC()})
	eventually(t, "turn recorded", func() bool { return e.run1(w1.ID).Turn == 2 })
	e.block(sp.ID, task.ID)

	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunExited, Reason: fleet.EndStoppedByRestart,
		Turn: 2, SessionID: "ses-blocked", ObservedAt: time.Now().UTC()})
	eventually(t, "ended", func() bool { return e.run1(w1.ID).EndedAt != nil })
	// reconnected moves central's clock past a resume's delay and brings the node back, as its agent does: the hello
	// gets it a current lease, and the waits for it are looked at.
	reconnected := func(old *rawNode) *rawNode {
		_ = old.conn.Close(websocket.StatusNormalClosure, "agent restarts")
		clk.Advance(15 * time.Minute)
		e.c.Human.Kick()
		return dialRawNodeHello(t, e, parkHello())
	}
	n2 := reconnected(n)
	cmd, p := n2.launchFor(t, w1.InstanceID, w1.ID)
	if !p.Resume || p.SessionID != "ses-blocked" {
		t.Fatalf("resume launch %+v", p)
	}
	eventually(t, "task re-pointed", func() bool { return e.task(sp.ID, task.ID).AssigneeRun == cmd.RunID })
	if tk := e.task(sp.ID, task.ID); tk.Status != queue.Blocked {
		t.Fatalf("task after the resume: %s", tk.Status)
	}

	// The resume doesn't work: the run ends before it reports working.
	n2.send(t, proto.TypeRunReport, proto.RunReport{RunID: cmd.RunID, SpaceID: sp.ID, Generation: cmd.Generation, State: proto.RunExited, Reason: "exited",
		ObservedAt: time.Now().UTC()})
	eventually(t, "ended", func() bool { return e.run1(cmd.RunID).EndedAt != nil })
	// The retry is due at once, on the node as it is.
	e.c.Human.Kick()
	cmd2, p2 := n2.launchFor(t, w1.InstanceID, w1.ID, cmd.RunID)
	if p2.Resume || p2.SessionID == "ses-blocked" {
		t.Fatalf("retry launch %+v", p2)
	}
	eventually(t, "task re-pointed again", func() bool { return e.task(sp.ID, task.ID).AssigneeRun == cmd2.RunID })
	if tk := e.task(sp.ID, task.ID); tk.Status != queue.Blocked {
		t.Fatalf("task after the fresh start: %s", tk.Status)
	}
	if c := systemToControl(t, e, sp.ID, "run ended"); c != 0 {
		t.Fatalf("control got %d run-ended notices for runs SpaceMan carries on", c)
	}
}

// A worker at its usage limit with a blocked task is parked by the real exit report: the task stays blocked and its own.
// At the reset nothing is resumed for a blocked task, and it is not marked anything else.
func TestBlockedTaskOfRunParkedAtLimit(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	e := newFleetEnvClock(t, clk)
	e.enroll()
	ctx := context.Background()
	n, sp := hvNode(t, e, "blockedpark", proto.MinorUsageLimit, false)
	runLimitWaits(t, e)
	w1, gen, task := assignedWorker(t, e, n, sp.ID, "Park me blocked", "")
	since := clk.Now()
	reset := since.Add(3 * 24 * time.Hour)
	limited := &proto.RunLimit{Kind: proto.LimitSevenDay, ResetsAt: &reset, Since: since}
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunRunning, Status: "working", Turn: 2,
		SessionID: "ses-park", ObservedAt: time.Now().UTC()})
	eventually(t, "turn recorded", func() bool { return e.run1(w1.ID).Turn == 2 })
	e.block(sp.ID, task.ID)
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunRunning, Status: "idle", Turn: 2,
		SessionID: "ses-park", Limit: limited, ObservedAt: time.Now().UTC()})
	n.command(t, w1.ID, proto.CmdStop)
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunExited, Reason: "stopped", Turn: 2,
		SessionID: "ses-park", Limit: limited, ObservedAt: time.Now().UTC()})
	eventually(t, "parked", func() bool { return e.run1(w1.ID).EndReason == fleet.EndUsageLimit })
	wait, err := e.c.Fleet.LimitWaitForRun(ctx, w1.ID)
	if err != nil || wait == nil || wait.TaskID != task.ID {
		t.Fatalf("wait %+v %v", wait, err)
	}
	if tk := e.task(sp.ID, task.ID); tk.Status != queue.Blocked || tk.AssigneeRun != w1.ID {
		t.Fatalf("parked task %+v", tk)
	}
	clk.Set(reset.Add(2 * time.Minute))
	e.c.Human.Kick()
	eventually(t, "wait given up", func() bool {
		w, _ := e.c.Fleet.LimitWaitForRun(ctx, w1.ID)
		return w != nil && w.State != fleet.WaitWaiting && w.State != fleet.WaitResuming
	})
	w, _ := e.c.Fleet.LimitWaitForRun(ctx, w1.ID)
	if w.NewRunID != "" || w.LastError != fleet.WaitTaskMoved {
		t.Fatalf("wait after the reset %+v", w)
	}
	if tk := e.task(sp.ID, task.ID); tk.Status != queue.Blocked || tk.AssigneeRun != w1.ID {
		t.Fatalf("task after the reset %+v", tk)
	}
	if c := systemToControl(t, e, sp.ID, "parked at its usage limit"); c != 1 {
		t.Fatalf("control got %d parked messages", c)
	}
}
