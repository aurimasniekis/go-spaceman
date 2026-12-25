package fleet

import (
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

func (e *parkEnv) drain(mode string) *Node {
	e.t.Helper()
	n, err := e.svc.DrainNode(e.ctx, holdActor, "nod_1", mode, "test")
	if err != nil {
		e.t.Fatalf("drain %s: %v", mode, err)
	}
	return n
}

func (e *parkEnv) lift() *Node {
	e.t.Helper()
	n, err := e.svc.LiftNodeDrain(e.ctx, holdActor, "nod_1")
	if err != nil {
		e.t.Fatalf("lift: %v", err)
	}
	return n
}

func (e *parkEnv) waits() int { return e.count(`SELECT count(*) FROM limit_waits`) }

// A draining node takes no new launch, whoever asks, and takes them again once the drain is lifted. With wait its live
// runs go on. Draining twice, or lifting no drain, changes nothing.
func TestDrainWait(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 2)
	e.status("run_w", "working", 2)
	if before, err := e.svc.GetNode(e.ctx, "nod_1"); err != nil || before.EffectiveState != "active" {
		t.Fatalf("before the drain: %v %+v", err, before)
	}
	n := e.drain(DrainWait)
	if n.State != "active" || n.EffectiveState != "draining" {
		t.Fatalf("draining node: state %q, effective %q", n.State, n.EffectiveState)
	}
	if n.Drain == nil || n.Drain.Mode != DrainWait || !n.Drain.StartedAt.Equal(e.clk.Now()) || n.Drain.Deadline != nil || n.LiveRuns != 1 {
		t.Fatalf("draining %+v, %d live", n.Drain, n.LiveRuns)
	}
	if again := e.drain(DrainWait); again.Version != n.Version {
		t.Fatal("draining twice wrote the node twice")
	}
	launch := LaunchInput{Kind: "worker", Role: "implementor", Harness: "claude-code", InstanceID: ids.New(ids.Instance), Prompt: "p", AccountRef: "acc_1"}
	_, err := e.svc.LaunchRun(e.ctx, holdActor, "spc_a", launch)
	if !IsNodeDraining(err) || apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Fatalf("launch on a draining node: %v", err)
	}
	if _, err := e.svc.RestartRun(e.ctx, holdActor, "run_w", RestartNow, ""); !IsNodeDraining(err) {
		t.Fatalf("restart on a draining node: %v", err)
	}
	e.status("run_w", "idle", 3)
	e.clk.Advance(time.Hour)
	e.due()
	if e.stops("run_w") != 0 || e.waits() != 0 {
		t.Fatal("wait stopped a live run")
	}
	e.end("run_w", proto.RunExited, "exited")
	if n, err := e.svc.GetNode(e.ctx, "nod_1"); err != nil || n.LiveRuns != 0 {
		t.Fatalf("%d live runs, %v", n.LiveRuns, err)
	}
	n = e.lift()
	if n.Drain != nil {
		t.Fatalf("lifted %+v", n.Drain)
	}
	if again := e.lift(); again.Version != n.Version {
		t.Fatal("lifting no drain wrote the node")
	}
	e.grantLease()
	if _, err := e.svc.LaunchRun(e.ctx, holdActor, "spc_a", launch); err != nil {
		t.Fatalf("launch after the drain: %v", err)
	}
	if _, err := e.svc.DrainNode(e.ctx, holdActor, "nod_1", "", ""); apperr.CodeOf(err) != apperr.CodeInvalid {
		t.Fatalf("no mode: %v", err)
	}
	if e.count(`SELECT count(*) FROM audit_events WHERE action IN ('node.drain_started', 'node.drain_lifted')`) != 2 {
		t.Fatal("a drain and its lifting are audited once each")
	}
}

// park stops an idle run at once and a working one at its idle point; both wait until the drain is lifted, also when
// somebody asks for a resume, and then continue their sessions.
func TestDrainParkAtIdle(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_c", "control", "running", 2)
	e.status("run_c", "idle", 2)
	e.running("run_w", "worker", "running", 2)
	e.task("tsk_1", "run_w", "running")
	e.status("run_w", "working", 2)

	n := e.drain(DrainPark)
	if n.Drain.Deadline == nil || !n.Drain.Deadline.Equal(e.clk.Now().Add(restartArmMax)) {
		t.Fatalf("draining %+v", n.Drain)
	}
	if at := e.nextAt(); !at.Equal(e.clk.Now()) {
		t.Fatalf("the job is due at %v", at)
	}
	e.due()
	if e.stops("run_c") != 1 || e.stops("run_w") != 0 {
		t.Fatalf("stops: control %d, worker %d", e.stops("run_c"), e.stops("run_w"))
	}
	e.status("run_w", "idle", 3)
	if w := e.waitOf("run_w"); e.stops("run_w") != 1 || w.Cause != WaitCausePlannedRestart || w.TaskID != "tsk_1" || w.SessionID != "ses_run_w" {
		t.Fatalf("parked %+v", w)
	}
	for _, id := range []string{"run_c", "run_w"} {
		e.end(id, proto.RunExited, "interrupted")
		if r := e.observed(id); r.EndReason != EndPlannedRestart {
			t.Fatalf("%s ended %q", id, r.EndReason)
		}
	}
	e.due()
	for _, id := range []string{"run_c", "run_w"} {
		w := e.waitOf(id)
		if w.State != WaitWaiting || w.LastError != WaitNodeDraining {
			t.Fatalf("%s: %+v", id, w)
		}
		if _, err := e.svc.ResumeLimitWait(e.ctx, holdActor, "spc_a", w.ID); apperr.CodeOf(err) != apperr.CodePrecondition {
			t.Fatalf("%s resumed on a draining node: %v", id, err)
		}
	}

	e.lift()
	if n := e.due(); n != 2 {
		t.Fatalf("resumed %d", n)
	}
	for _, id := range []string{"run_c", "run_w"} {
		if newID, p := e.launchOf(e.instance(id)); newID == id || p.SessionID != "ses_"+id || p.Prompt != plannedRestartPrompt {
			t.Fatalf("%s: launch %s %+v", id, newID, p)
		}
	}
}

// Without an idle point a run is interrupted at the deadline, whatever its space's state, and an armed restart of it is
// taken over. A run that can't come back, or that a person has taken over, is left alone, and the job does not spin on it.
func TestDrainParkDeadline(t *testing.T) {
	e := newParkEnv(t)
	for _, id := range []string{"run_w", "run_r", "run_done", "run_t"} {
		e.running(id, "worker", "running", 2)
		e.status(id, "working", 2)
	}
	e.running("run_kb", "kb", "running", 2)
	e.task("tsk_1", "run_done", "done")
	e.exec(`INSERT INTO run_takeovers (id, run_id, space_id, holder, started_at, expires_at) VALUES ('tko_1', 'run_t', 'spc_a', 'usr_1', 0, ?)`, e.us(24*time.Hour))
	armed := e.restart("run_r", RestartWhenIdle)
	e.exec(`UPDATE spaces SET state = 'paused', pause_mode = 'hold' WHERE id = 'spc_a'`)
	n := e.drain(DrainPark)
	e.due()
	e.clk.Advance(restartArmMax - time.Second)
	e.due()
	if e.stops("run_w")+e.stops("run_r") != 0 {
		t.Fatal("stopped before the deadline")
	}
	if at := e.nextAt(); !at.Equal(*n.Drain.Deadline) {
		t.Fatalf("next %v, want the deadline %v", at, n.Drain.Deadline)
	}
	e.clk.Advance(time.Second)
	e.due()
	if e.stops("run_w") != 1 || e.stops("run_r") != 1 || e.waitOf("run_r").ID != armed.ID {
		t.Fatalf("at the deadline: %d and %d stops", e.stops("run_w"), e.stops("run_r"))
	}
	for _, id := range []string{"run_done", "run_kb", "run_t"} {
		if e.stops(id) != 0 {
			t.Errorf("%s was stopped", id)
		}
	}
	if at := e.nextAt(); !at.After(e.clk.Now()) {
		t.Fatalf("the job spins: next %v, now %v", at, e.clk.Now())
	}
}

// park leaves a run with an armed switch to the switch, and the runs of a relocating space to the relocation, also past
// the deadline.
func TestDrainParkLeavesSwitchingAndRelocating(t *testing.T) {
	for _, c := range []struct{ name, set, unset string }{
		{"armed switch", `INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, cause, limit_kind,
			state, created_at, updated_at) VALUES ('asw_1', 'spc_a', 'ins_1', 'implementor', 'worker', 'claude-code', 'run_w', 'acc_1', 'operator', '', 'pending', 0, 0)`,
			`UPDATE account_switches SET state = 'cancelled' WHERE id = 'asw_1'`},
		{"relocating space", `UPDATE spaces SET desired_node_id = 'nod_1' WHERE id = 'spc_a'`,
			`UPDATE spaces SET desired_node_id = NULL WHERE id = 'spc_a'`},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newParkEnv(t)
			e.running("run_w", "worker", "running", 2)
			e.status("run_w", "working", 2)
			e.exec(c.set)
			e.drain(DrainPark)
			e.due()
			e.clk.Advance(restartArmMax)
			e.due()
			if e.stops("run_w") != 0 || e.waits() != 0 {
				t.Fatalf("parked: %d stops, %d waits", e.stops("run_w"), e.waits())
			}
			e.exec(c.unset)
			e.clk.Advance(drainEvery)
			e.due()
			if e.stops("run_w") != 1 {
				t.Fatal("not parked once nothing else decides about it")
			}
		})
	}
}

// stop ends every live run for good, of any kind. A drain can change its mode: runs parked before still come back.
func TestDrainStop(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_i", "worker", "running", 2)
	e.status("run_i", "idle", 2)
	e.running("run_w", "worker", "running", 2)
	e.status("run_w", "working", 2)
	e.running("run_kb", "kb", "running", 2)
	started := e.drain(DrainPark).Drain.StartedAt
	e.due()
	e.end("run_i", proto.RunExited, "interrupted")
	e.clk.Advance(time.Minute)
	n := e.drain(DrainStop)
	if n.Drain.Mode != DrainStop || n.Drain.Deadline != nil || !n.Drain.StartedAt.Equal(started) {
		t.Fatalf("draining %+v", n.Drain)
	}
	e.due()
	for _, id := range []string{"run_w", "run_kb"} {
		if e.stops(id) != 1 {
			t.Fatalf("%s: %d stops", id, e.stops(id))
		}
		e.end(id, proto.RunExited, "interrupted")
	}
	e.lift()
	if n := e.due(); n != 1 {
		t.Fatalf("resumed %d", n)
	}
	if id, _ := e.launchOf(e.instance("run_i")); id == "run_i" {
		t.Fatal("the parked run did not come back")
	}
}

// Lifting a drain before a run was parked leaves it running, and nothing of the drain is left on it.
func TestDrainLiftedEarly(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 2)
	e.status("run_w", "working", 2)
	e.drain(DrainPark)
	e.due()
	e.lift()
	e.status("run_w", "idle", 3)
	e.clk.Advance(time.Hour)
	e.due()
	if e.stops("run_w") != 0 || e.waits() != 0 {
		t.Fatal("a lifted drain stopped the run")
	}
}

// A worker does its whole task in its first turn. One interrupted there at the drain's deadline, in the middle of a tool call,
// keeps its conversation when the drain is lifted, and again when the next drain stops it before it finished a turn.
func TestDrainParkByForceKeepsTheConversation(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 0)
	e.task("tsk_1", "run_w", "running")
	e.status("run_w", "working", 0)
	run := "run_w"
	for range 2 {
		e.drain(DrainPark)
		e.due()
		e.clk.Advance(restartArmMax)
		e.due()
		if e.stops(run) != 1 {
			t.Fatalf("%s not interrupted at the deadline", run)
		}
		e.end(run, proto.RunExited, "killed")
		e.lift()
		e.grantLease()
		e.due()
		id, p := e.launchOf(e.instance("run_w"))
		if id == run || !p.Resume || p.SessionID != "ses_run_w" || p.Prompt != plannedRestartPrompt {
			t.Fatalf("%s came back as %s without its conversation: %+v", run, id, p)
		}
		if ev := e.events[len(e.events)-1]; ev.Change != LimitWaitResumed || ev.Fresh {
			t.Fatalf("control hears %+v", ev)
		}
		run = id
		e.exec(`UPDATE runs SET session_id = 'ses_run_w', observed = 'running', status = 'working' WHERE id = ?`, run)
	}
}

// Codex names its session itself, maybe only in the report of the run's end. A run that has none by then, or never got to
// its prompt, starts over: its prompt and control say so.
func TestDrainParkSessionAtTheEnd(t *testing.T) {
	for _, c := range []struct{ name, status, session string }{
		{"named at the end", "working", "ses_late"},
		{"never named", "working", ""},
		{"never at its prompt", "", "ses_unused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newParkEnv(t)
			e.running("run_w", "worker", "running", 0)
			e.exec(`UPDATE runs SET session_id = '', status = ? WHERE id = 'run_w'`, c.status)
			e.drain(DrainPark)
			e.clk.Advance(restartArmMax)
			e.due()
			if w := e.waitOf("run_w"); w.SessionID != "" {
				t.Fatalf("parked %+v", w)
			}
			if _, err := e.svc.applyReport(e.ctx, "nod_1", proto.RunReport{RunID: "run_w", SpaceID: "spc_a", Generation: 1, State: proto.RunExited,
				Reason: "killed", SessionID: c.session, ObservedAt: e.clk.Now()}); err != nil {
				t.Fatal(err)
			}
			e.lift()
			e.grantLease()
			e.due()
			_, p := e.launchOf(e.instance("run_w"))
			ev := e.events[len(e.events)-1]
			if kept := c.name == "named at the end"; p.Resume != kept || ev.Fresh == kept || ev.Relocated {
				t.Fatalf("launch %+v, control hears %+v", p, ev)
			}
			if ev.Fresh && (!strings.HasPrefix(p.Prompt, "do the task") || !strings.Contains(p.Prompt, "earlier work on this task may exist in your worktree")) {
				t.Fatalf("prompt %q", p.Prompt)
			}
		})
	}
}
