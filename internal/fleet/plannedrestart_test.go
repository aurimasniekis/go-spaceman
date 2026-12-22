package fleet

import (
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

func (e *parkEnv) restart(run, when string) *LimitWait {
	e.t.Helper()
	w, err := e.svc.RestartRun(e.ctx, holdActor, run, when, "test")
	if err != nil {
		e.t.Fatalf("restart %s: %v", run, err)
	}
	return w
}

// status reports a live run's program status and turn.
func (e *parkEnv) status(run, status string, turn uint64) {
	e.t.Helper()
	if _, err := e.svc.applyReport(e.ctx, "nod_1", proto.RunReport{RunID: run, SpaceID: "spc_a", Generation: 1, State: proto.RunRunning, Status: status,
		Turn: turn, SessionID: "ses_" + run, ObservedAt: e.clk.Now()}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *parkEnv) stops(run string) int {
	return e.count(`SELECT count(*) FROM node_commands WHERE run_id = ? AND kind = ?`, run, proto.CmdStop)
}

// A restart at idle leaves a working run alone until its turn ends, then stops it and resumes it as a new run of the
// same instance with its session and task (a task in review included). Asking twice is one restart.
func TestPlannedRestartAtIdle(t *testing.T) {
	for _, status := range []string{"running", "blocked", "review"} {
		t.Run(status, func(t *testing.T) {
			e := newParkEnv(t)
			e.running("run_w", "worker", "running", 0)
			e.task("tsk_1", "run_w", status)
			e.status("run_w", "working", 0)

			w := e.restart("run_w", "")
			if w.Cause != WaitCausePlannedRestart || w.LastError != WaitForIdle || !w.ResumeAt.Equal(e.clk.Now().Add(restartArmMax)) || w.TaskID != "" {
				t.Fatalf("armed %+v", w)
			}
			if again := e.restart("run_w", RestartWhenIdle); again.ID != w.ID || again.Version != w.Version {
				t.Fatalf("asked twice: %+v", again)
			}
			if at := e.nextAt(); !at.Equal(w.ResumeAt) {
				t.Fatalf("next %v", at)
			}
			e.clk.Advance(time.Minute)
			if n := e.due(); n != 0 || e.stops("run_w") != 0 {
				t.Fatalf("acted on a working run: %d, %d stops", n, e.stops("run_w"))
			}

			e.status("run_w", "idle", 1) // its first turn ends: there is a session to resume now
			if p := e.waitOf("run_w"); p.LastError != "" || p.TaskID != "tsk_1" || p.SessionID != "ses_run_w" || !p.ReleaseAt.Valid || e.stops("run_w") != 1 {
				t.Fatalf("parked %+v, %d stops", p, e.stops("run_w"))
			}
			e.end("run_w", proto.RunExited, "interrupted")
			if r := e.observed("run_w"); r.EndReason != EndPlannedRestart {
				t.Fatalf("end reason %q", r.EndReason)
			}
			if n := e.due(); n != 1 {
				t.Fatalf("resumed %d", n)
			}
			newID, p := e.launchOf(e.instance("run_w"))
			if newID == "run_w" || !p.Resume || p.SessionID != "ses_run_w" || p.Prompt != plannedRestartPrompt {
				t.Fatalf("launch %s %+v", newID, p)
			}
			if got := e.wait(w.ID); got.State != WaitResumed || got.NewRunID != newID {
				t.Fatalf("resumed %+v", got)
			}
			if e.count(`SELECT count(*) FROM tasks WHERE id = 'tsk_1' AND assignee_run = ? AND status = ?`, newID, status) != 1 {
				t.Fatal("the task did not follow the run")
			}
			if e.count(`SELECT count(*) FROM account_switches`) != 0 {
				t.Fatal("a planned restart used the switch budget")
			}
		})
	}
}

// Without an idle point the run is interrupted at the deadline; without a finished turn it starts over with its prompt.
func TestPlannedRestartDeadline(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 0)
	e.status("run_w", "working", 0)
	w := e.restart("run_w", RestartWhenIdle)
	e.clk.Advance(restartArmMax - time.Second)
	e.due()
	if e.stops("run_w") != 0 {
		t.Fatal("stopped before the deadline")
	}
	e.clk.Advance(time.Second)
	e.due()
	if e.stops("run_w") != 1 || e.wait(w.ID).LastError != "" {
		t.Fatalf("not stopped at the deadline: %+v", e.wait(w.ID))
	}
	e.end("run_w", proto.RunExited, "interrupted")
	if n := e.due(); n != 1 {
		t.Fatalf("resumed %d", n)
	}
	if _, p := e.launchOf(e.instance("run_w")); p.Resume || !strings.HasPrefix(p.Prompt, "do the task") || !strings.HasSuffix(p.Prompt, plannedRestartFreshPrompt) {
		t.Fatalf("launch %+v", p)
	}
}

// now stops a working run at once, also when a restart at idle is already armed; an idle run needs no waiting.
func TestPlannedRestartNow(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 2)
	e.status("run_w", "working", 2)
	armed := e.restart("run_w", RestartWhenIdle)
	if w := e.restart("run_w", RestartNow); w.ID != armed.ID || w.LastError != "" || e.stops("run_w") != 1 {
		t.Fatalf("now %+v, %d stops", w, e.stops("run_w"))
	}
	if e.restart("run_w", RestartNow); e.stops("run_w") != 1 {
		t.Fatal("stopped twice")
	}
	e.running("run_i", "control", "running", 2)
	e.status("run_i", "idle", 2)
	if w := e.restart("run_i", RestartWhenIdle); w.LastError != "" || w.ReleaseAt != nil || e.stops("run_i") != 1 {
		t.Fatalf("idle control %+v, %d stops", w, e.stops("run_i"))
	}
}

// A run that ends by itself while its restart is armed comes back; one somebody stops does not.
func TestPlannedRestartRunEnds(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 2)
	e.status("run_w", "working", 2)
	e.restart("run_w", RestartWhenIdle)
	e.end("run_w", proto.RunExited, EndStoppedByRestart)
	if w := e.waitOf("run_w"); w.Cause != WaitCausePlannedRestart || w.LastError != "" || w.ResumeAt != e.clk.Now().UnixMicro() {
		t.Fatalf("wait %+v", w)
	}
	if n := e.due(); n != 1 {
		t.Fatalf("resumed %d", n)
	}

	// Stopped by an operator, and by something that stops runs without going through StopRun.
	e.running("run_s", "worker", "running", 2)
	e.status("run_s", "working", 2)
	e.restart("run_s", RestartWhenIdle)
	if _, err := e.svc.StopRun(e.ctx, holdActor, "run_s", "", ""); err != nil {
		t.Fatal(err)
	}
	e.running("run_d", "worker", "running", 2)
	e.status("run_d", "working", 2)
	e.restart("run_d", RestartWhenIdle)
	e.exec(`UPDATE runs SET desired = 'stopped' WHERE id = 'run_d'`)
	for _, id := range []string{"run_s", "run_d"} {
		e.end(id, proto.RunExited, "interrupted")
		if w := e.waitOf(id); w.State != WaitCancelled || w.LastError != WaitRunStopped {
			t.Fatalf("%s: %+v", id, w)
		}
		if r := e.observed(id); r.EndReason == EndPlannedRestart || r.EndReason == EndUsageLimit {
			t.Fatalf("%s: end reason %q", id, r.EndReason)
		}
	}
	if n := e.due(); n != 0 {
		t.Fatalf("resumed %d stopped runs", n)
	}
}

// Cancelling an armed restart calls it off: the run and its task go on, and the run can be parked or restarted later.
// A release is no cancel: it is refused while the run is alive.
func TestPlannedRestartCalledOff(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 2)
	e.task("tsk_1", "run_w", "running")
	e.status("run_w", "working", 2)
	w := e.restart("run_w", RestartWhenIdle)
	if _, err := e.svc.ResumeLimitWait(e.ctx, holdActor, "spc_a", w.ID); apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Fatalf("resumed a live run: %v", err)
	}
	if _, err := e.svc.ReleaseLimitWait(e.ctx, holdActor, "spc_a", w.ID); apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Fatalf("released a live run: %v", err)
	}
	got, err := e.svc.CancelRestart(e.ctx, holdActor, "run_w")
	if err != nil || got.ID != w.ID || got.State != WaitCancelled {
		t.Fatalf("cancel %+v %v", got, err)
	}
	if _, err := e.svc.CancelRestart(e.ctx, holdActor, "run_w"); apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Fatalf("cancelled nothing: %v", err)
	}
	e.status("run_w", "idle", 3)
	if e.stops("run_w") != 0 || len(e.releases) != 0 {
		t.Fatalf("%d stops, releases %v", e.stops("run_w"), e.releases)
	}
	if again := e.restart("run_w", RestartWhenIdle); again.ID == w.ID || e.stops("run_w") != 1 {
		t.Fatalf("restart again %+v", again)
	}
}

// An armed restart also parks a run at its usage limit, so the limit's own park neither races it nor makes the job
// spin; a limit after a planned restart is a new wait that control hears about.
func TestPlannedRestartAndUsageLimit(t *testing.T) {
	e := newParkEnv(t)
	e.limited("run_w", "worker", proto.LimitSevenDay, dur(72*time.Hour), 0, 2)
	w := e.restart("run_w", RestartWhenIdle)
	if at := e.nextAt(); !at.Equal(w.ResumeAt) {
		t.Fatalf("next %v, want the deadline %v", at, w.ResumeAt)
	}
	if n := e.due(); n != 0 || e.stops("run_w") != 0 {
		t.Fatalf("the limit parked an armed run (%d)", n)
	}

	e = newParkEnv(t)
	e.running("run_o", "worker", "running", 2)
	e.exec(`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, release_at, state,
		new_run_id, attempts, cause, created_at, updated_at) VALUES ('lwt_old', 'spc_a', 'run_o', 'worker', 'implementor', 'nod_1', ?, 'claude-code',
		'{"prompt":"the original"}', 0, 5, 'resumed', 'run_n', 4, 'planned_restart', 0, 0)`, e.instance("run_o"))
	e.exec(`UPDATE runs SET observed = 'exited', desired = 'stopped' WHERE id = 'run_o'`)
	e.limited("run_n", "worker", proto.LimitFiveHour, dur(3*time.Hour), 0, 2)
	e.end("run_n", proto.RunExited, "exited")
	n := e.waitOf("run_n")
	if n.Cause != "" || n.Attempts != 0 || n.ReleaseAt.Int64 == 5 || !strings.Contains(n.LaunchJson, "the original") {
		t.Fatalf("limit wait %+v", n)
	}
	if ev := e.events[len(e.events)-1]; ev.Change != LimitWaitParked || ev.Repark {
		t.Fatalf("event %+v", ev)
	}
}

func TestPlannedRestartRefused(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_kb", "kb", "running", 1)
	e.running("run_dr", "dreamer", "running", 1)
	e.running("run_st", "worker", "stopped", 1)
	e.running("run_w", "worker", "running", 1)
	refused := func(run, when string, code apperr.Code) {
		t.Helper()
		if _, err := e.svc.RestartRun(e.ctx, holdActor, run, when, ""); apperr.CodeOf(err) != code {
			t.Errorf("%s: %v, want %s", run, err, code)
		}
	}
	refused("run_kb", "", apperr.CodePrecondition)
	refused("run_dr", RestartNow, apperr.CodePrecondition)
	refused("run_st", "", apperr.CodePrecondition)
	refused("run_none", "", apperr.CodeNotFound)
	refused("run_w", "later", apperr.CodeInvalid)
	e.exec(`UPDATE spaces SET state = 'paused', pause_mode = 'hold' WHERE id = 'spc_a'`)
	refused("run_w", "", apperr.CodePrecondition)
	e.exec(`UPDATE spaces SET state = 'active', pause_mode = '' WHERE id = 'spc_a'`)
	e.exec(`UPDATE execution_leases SET state = 'revoked' WHERE space_id = 'spc_a'`)
	refused("run_w", "", apperr.CodeUnavailable)
	if e.count(`SELECT count(*) FROM limit_waits`) != 0 || e.stops("run_w") != 0 {
		t.Error("a refused restart left something behind")
	}
}

// A cancel that arrives after the run reached its idle point is refused: the run is resumed and keeps its task.
func TestPlannedRestartCancelTooLate(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 2)
	e.task("tsk_1", "run_w", "running")
	e.status("run_w", "working", 2)
	w := e.restart("run_w", RestartWhenIdle)
	e.status("run_w", "idle", 3)
	tooLate := func() {
		t.Helper()
		if _, err := e.svc.CancelRestart(e.ctx, holdActor, "run_w"); apperr.CodeOf(err) != apperr.CodePrecondition {
			t.Fatalf("cancelled too late: %v", err)
		}
	}
	tooLate() // parked, the run still stopping
	e.end("run_w", proto.RunExited, "interrupted")
	tooLate() // ended, not resumed yet
	if n := e.due(); n != 1 || len(e.releases) != 0 {
		t.Fatalf("resumed %d, releases %v", n, e.releases)
	}
	tooLate()
	if got := e.wait(w.ID); got.State != WaitResumed {
		t.Fatalf("wait %+v", got)
	}
}

// An armed restart leaves its run alone, at an idle report and at its deadline, while the run could not start again, and
// goes on once it could.
func TestPlannedRestartHeld(t *testing.T) {
	for _, c := range []struct{ name, hold, free string }{
		{"paused", `UPDATE spaces SET state = 'paused', pause_mode = 'hold' WHERE id = 'spc_a'`, `UPDATE spaces SET state = 'active', pause_mode = '' WHERE id = 'spc_a'`},
		{"relocating", `UPDATE spaces SET desired_node_id = 'nod_1' WHERE id = 'spc_a'`, `UPDATE spaces SET desired_node_id = NULL WHERE id = 'spc_a'`},
		{"lease", `UPDATE execution_leases SET state = 'revoked' WHERE space_id = 'spc_a'`, `UPDATE execution_leases SET state = 'active' WHERE space_id = 'spc_a'`},
		{"takeover", `INSERT INTO run_takeovers (id, run_id, space_id, holder, started_at, expires_at) VALUES ('tko_1', 'run_w', 'spc_a', 'usr_1', 0, 9000000000000000)`,
			`UPDATE run_takeovers SET ended_at = 1 WHERE id = 'tko_1'`},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newParkEnv(t)
			e.running("run_w", "worker", "running", 2)
			e.status("run_w", "working", 2)
			w := e.restart("run_w", RestartWhenIdle)
			e.exec(c.hold)
			e.status("run_w", "idle", 3)
			e.clk.Advance(restartArmMax)
			e.due()
			got := e.wait(w.ID)
			if e.stops("run_w") != 0 || got.LastError != WaitForIdle || got.ResumeAt != e.clk.Now().Add(restartArmMax).UnixMicro() {
				t.Fatalf("held: %+v, %d stops", got, e.stops("run_w"))
			}
			e.exec(c.free)
			e.status("run_w", "idle", 4)
			if e.stops("run_w") != 1 || e.wait(w.ID).LastError != "" {
				t.Fatalf("freed: %+v, %d stops", e.wait(w.ID), e.stops("run_w"))
			}
		})
	}
}

// A takeover holds back a restart at idle, also for a run that is idle when asked; its end lets the restart go on, and
// now does not wait for it.
func TestPlannedRestartTakeover(t *testing.T) {
	e := newParkEnv(t)
	take := func(run string) {
		e.running(run, "worker", "running", 2)
		e.status(run, "idle", 2)
		e.exec(`INSERT INTO run_takeovers (id, run_id, space_id, holder, started_at, expires_at) VALUES (?, ?, 'spc_a', 'usr_1', 0, 9000000000000000)`, "tko_"+run, run)
	}
	take("run_w")
	if w := e.restart("run_w", RestartWhenIdle); w.LastError != WaitForIdle || e.stops("run_w") != 0 {
		t.Fatalf("stopped under a takeover: %+v", w)
	}
	if _, err := e.svc.EndTakeover(e.ctx, holdActor, "run_w", "tko_run_w"); err != nil {
		t.Fatal(err)
	}
	if e.stops("run_w") != 1 || e.waitOf("run_w").LastError != "" {
		t.Fatalf("not restarted at the takeover's end: %+v", e.waitOf("run_w"))
	}

	take("run_n")
	if w := e.restart("run_n", RestartNow); w.LastError != "" || e.stops("run_n") != 1 {
		t.Fatalf("now %+v", w)
	}
}

// now refuses to stop a run that could not start again, also when a restart is armed.
func TestPlannedRestartNowHeld(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 2)
	e.status("run_w", "working", 2)
	e.restart("run_w", RestartWhenIdle)
	e.exec(`UPDATE spaces SET state = 'paused', pause_mode = 'hold' WHERE id = 'spc_a'`)
	if _, err := e.svc.RestartRun(e.ctx, holdActor, "run_w", RestartNow, ""); apperr.CodeOf(err) != apperr.CodePrecondition || e.stops("run_w") != 0 {
		t.Fatalf("now in a paused space: %v", err)
	}
}

// Somebody stopping the run wins over its armed restart at the deadline, also without the run's end report.
func TestPlannedRestartDueStopped(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 2)
	e.status("run_w", "working", 2)
	w := e.restart("run_w", RestartWhenIdle)
	e.exec(`UPDATE runs SET desired = 'stopped' WHERE id = 'run_w'`)
	e.clk.Advance(restartArmMax)
	e.due()
	if got := e.wait(w.ID); got.State != WaitCancelled || got.LastError != WaitRunStopped || e.stops("run_w") != 0 {
		t.Fatalf("%+v, %d stops", got, e.stops("run_w"))
	}
}

// A run that is moving to another account, one parked by another wait and one whose space is relocating are not
// restarted.
func TestPlannedRestartRefusedElsewhere(t *testing.T) {
	e := newParkEnv(t)
	refused := func(run, want string) {
		t.Helper()
		_, err := e.svc.RestartRun(e.ctx, holdActor, run, "", "")
		if apperr.CodeOf(err) != apperr.CodePrecondition || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", run, err, want)
		}
	}
	e.running("run_m", "worker", "running", 2)
	e.exec(`INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, to_account_id, cause, limit_kind,
		state, created_at, updated_at) VALUES ('asw_1', 'spc_a', ?, 'implementor', 'worker', 'claude-code', 'run_m', 'acc_1', 'acc_2', 'operator', '', 'pending', 0, 0)`, e.instance("run_m"))
	refused("run_m", "another account")

	e.running("run_p", "worker", "running", 2)
	e.exec(`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, state, created_at, updated_at)
		VALUES ('lwt_p', 'spc_a', 'run_p', 'worker', 'implementor', 'nod_1', ?, 'claude-code', '{}', 0, 'waiting', 0, 0)`, e.instance("run_p"))
	refused("run_p", "parked")

	e.running("run_r", "worker", "running", 2)
	e.exec(`UPDATE spaces SET desired_node_id = 'nod_1' WHERE id = 'spc_a'`)
	refused("run_r", "relocating")
	if e.stops("run_m")+e.stops("run_p")+e.stops("run_r") != 0 {
		t.Error("a refused restart stopped a run")
	}
}

// Restarting a run that was itself restarted keeps the original prompt, not the resume note it was launched with.
func TestPlannedRestartTwiceKeepsPrompt(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_w", "worker", "running", 0)
	e.status("run_w", "working", 0)
	restart := func(run string) string {
		t.Helper()
		e.restart(run, RestartNow)
		e.end(run, proto.RunExited, "interrupted")
		if n := e.due(); n != 1 {
			t.Fatalf("resumed %d", n)
		}
		id, p := e.launchOf(e.instance("run_w"))
		if !strings.HasPrefix(p.Prompt, "do the task") || strings.Count(p.Prompt, plannedRestartFreshPrompt) != 1 {
			t.Fatalf("prompt %q", p.Prompt)
		}
		return id
	}
	next := restart("run_w")
	e.exec(`UPDATE runs SET observed = 'running' WHERE id = ?`, next)
	restart(next)
}

// A run whose task finished while its restart waited is not restarted: the restart is settled as task_moved, and a live
// run is left running with no wait, so a later usage limit can still park it.
func TestPlannedRestartTaskFinished(t *testing.T) {
	gaveUp := func(e *parkEnv, id string) {
		e.t.Helper()
		if n := e.count(`SELECT count(*) FROM audit_events WHERE action = 'limit_wait.cancelled' AND json_extract(details_json, '$.reason') = 'task_moved'
			AND json_extract(details_json, '$.task_id') = 'tsk_1'`); n != 1 || len(e.events) != 0 {
			e.t.Fatalf("%s: %d audit events, told %+v", id, n, e.events)
		}
		runs := e.count(`SELECT count(*) FROM runs`)
		e.clk.Advance(restartArmMax)
		if n := e.due(); n != 0 || e.count(`SELECT count(*) FROM runs`) != runs {
			e.t.Fatalf("%s: acted again: %d", id, n)
		}
	}
	arm := func(t *testing.T, status string) (*parkEnv, *LimitWait) {
		e := newParkEnv(t)
		e.running("run_w", "worker", "running", 2)
		e.task("tsk_1", "run_w", "running")
		e.status("run_w", "working", 2)
		w := e.restart("run_w", RestartWhenIdle)
		e.exec(`UPDATE tasks SET status = ? WHERE id = 'tsk_1'`, status)
		return e, w
	}
	for _, c := range []struct {
		name, status string
		act          func(*parkEnv)
	}{
		{"idle", "done", func(e *parkEnv) { e.status("run_w", "idle", 3) }},
		{"deadline", "failed", func(e *parkEnv) { e.clk.Advance(restartArmMax); e.due() }},
		{"now", "cancelled", func(e *parkEnv) {
			if w := e.restart("run_w", RestartNow); w.State != WaitCancelled || w.LastError != WaitTaskMoved {
				e.t.Fatalf("now %+v", w)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _ := arm(t, c.status)
			c.act(e)
			if n := e.count(`SELECT count(*) FROM limit_waits`); n != 0 || e.stops("run_w") != 0 {
				t.Fatalf("%d waits, %d stops", n, e.stops("run_w"))
			}
			gaveUp(e, "run_w")
		})
	}
	t.Run("ended", func(t *testing.T) {
		e, w := arm(t, "done")
		e.end("run_w", proto.RunExited, "exited")
		if got := e.wait(w.ID); got.State != WaitCancelled || got.LastError != WaitTaskMoved {
			t.Fatalf("wait %+v", got)
		}
		if r := e.observed("run_w"); r.EndReason == EndPlannedRestart {
			t.Fatalf("end reason %q", r.EndReason)
		}
		gaveUp(e, "run_w")
	})
	// A run that was itself resumed with a session, and ends before its first turn after its restart was given up: the
	// give-up is not followed by a second wait for the same run (limit_waits has one per run), nor by a resume.
	t.Run("resumed", func(t *testing.T) {
		e := newParkEnv(t)
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at, created_by,
			updated_at) VALUES ('run_p', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'claude-code', ?, 'stopped', 'exited', '{}', 0, 't', 0)`, e.instance("run_w"))
		e.exec(`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, session_id, launch_json, resume_at, state, new_run_id,
			created_at, updated_at) VALUES ('lwt_run_p', 'spc_a', 'run_p', 'worker', 'implementor', 'nod_1', ?, 'claude-code', 'ses_prev', '{}', 0, 'resumed', 'run_w', 0, 0)`,
			e.instance("run_w"))
		e.running("run_w", "worker", "running", 0)
		e.task("tsk_1", "run_w", "running")
		e.status("run_w", "working", 0)
		w := e.restart("run_w", RestartWhenIdle)
		e.exec(`UPDATE tasks SET status = 'done' WHERE id = 'tsk_1'`)
		e.end("run_w", proto.RunExited, "exited")
		if got := e.wait(w.ID); got.State != WaitCancelled || got.LastError != WaitTaskMoved {
			t.Fatalf("wait %+v", got)
		}
		if n := e.count(`SELECT count(*) FROM limit_waits WHERE run_id = 'run_w'`); n != 1 || e.count(`SELECT count(*) FROM runs WHERE instance_id = ?`, e.instance("run_w")) != 2 {
			t.Fatalf("%d waits for run_w, want the cancelled one only", n)
		}
		gaveUp(e, "run_w")
	})
	// Asked for only after the task finished: refused, and nothing is written.
	t.Run("asked", func(t *testing.T) {
		e := newParkEnv(t)
		e.running("run_w", "worker", "running", 2)
		e.task("tsk_1", "run_w", "done")
		_, err := e.svc.RestartRun(e.ctx, holdActor, "run_w", RestartNow, "")
		if apperr.CodeOf(err) != apperr.CodePrecondition || e.count(`SELECT count(*) FROM limit_waits`) != 0 || e.stops("run_w") != 0 {
			t.Fatalf("asked: %v", err)
		}
	})
}
