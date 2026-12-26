package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// ADR-0079: a control run replaces a parked one only once the node has reported it running.
func TestControlRan(t *testing.T) {
	for _, c := range []struct {
		name, observed, reason string
		started, ended         int64
		want                   bool
	}{
		{"accepted", proto.RunPending, "", 0, 0, false},
		{"starting", proto.RunStarting, "", 0, 0, false},
		{"running", proto.RunRunning, "", 1, 0, true},
		{"ran and ended", proto.RunExited, "exited", 1, 2, true},
		{"ran and failed", proto.RunFailed, "", 1, 2, true},
		{"ran and lost", proto.RunLost, "", 1, 2, true},
		{"failed launch", proto.RunFailed, "", 2, 2, false},
		{"stopped before start", proto.RunExited, nodeStoppedBeforeStart, 2, 2, false},
		{"restarted before start", proto.RunExited, EndPlannedRestart, 2, 2, false},
		{"restarted after it ran", proto.RunExited, EndPlannedRestart, 1, 2, true},
		{"ran, lost, then stopped", proto.RunExited, nodeStoppedBeforeStart, 1, 2, true},
		{"lost before start, then stopped", proto.RunExited, nodeStoppedBeforeStart, 3, 2, false},
	} {
		r := db.Run{Observed: c.observed, EndReason: c.reason}
		if c.started != 0 {
			r.StartedAt = nullUs(c.started)
		}
		if c.ended != 0 {
			r.EndedAt = nullUs(c.ended)
		}
		if got := controlRan(r); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Another control takes the space's control slot between a resume's claim and its launch: the refused resume keeps the
// wait while that run has not run, and resumes the parked session once it has failed.
func TestControlResumeMeetsAStartingControl(t *testing.T) {
	e := newParkEnv(t)
	e.limited("run_ctl", "control", proto.LimitSevenDay, dur(36*time.Hour), 0, 3)
	e.end("run_ctl", proto.RunExited, "exited")
	w := e.waitOf("run_ctl")

	raced := false
	e.svc.opts.ResolveLaunch = func(_ context.Context, _ string, _ *LaunchInput) (map[string]any, error) {
		if !raced {
			raced = true
			e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json,
				created_at, created_by, updated_at) VALUES ('run_new', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_new',
				'running', 'pending', '{}', ?, 't', 0)`, e.clk.Now().UnixMicro())
		}
		return nil, nil
	}
	e.exec(`UPDATE usage_limits SET cleared_at = 1, cleared_by = 'test'`)
	e.clk.Advance(37 * time.Hour)
	e.due()
	if got := e.wait(w.ID); !raced || got.State != WaitWaiting || got.LastError != WaitControlStarting {
		t.Fatalf("after the refused resume (raced %v): %s %q", raced, got.State, got.LastError)
	}

	e.exec(`UPDATE runs SET observed = 'failed', started_at = 1, ended_at = 1 WHERE id = 'run_new'`)
	e.clk.Advance(limitRetrySoon + time.Second)
	e.due()
	if got := e.wait(w.ID); got.State != WaitResumed {
		t.Fatalf("after the other control failed: %s %q", got.State, got.LastError)
	}
}

// "Restart now" on a replacement still starting ends it with the planned restart's reason, not the node's "stopped
// before start": it never ran, so the parked control keeps its wait in case the relaunch fails too.
func TestRestartedStartingControlKeepsParkedWait(t *testing.T) {
	e := newParkEnv(t)
	e.limited("run_ctl", "control", proto.LimitSevenDay, dur(36*time.Hour), 0, 3)
	e.end("run_ctl", proto.RunExited, "exited")
	w := e.waitOf("run_ctl")
	e.exec(`UPDATE usage_limits SET cleared_at = 1, cleared_by = 'test'`)

	e.clk.Advance(time.Minute)
	// The parked run no longer holds the control slot, as after a launch beside it.
	e.exec(`UPDATE runs SET desired = 'stopped' WHERE id = 'run_ctl'`)
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json,
		created_at, created_by, updated_at) VALUES ('run_new', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', ?,
		'running', 'starting', '{"account_ref":"acc_1","prompt":"be control"}', ?, 't', 0)`, e.instance("run_new"), e.clk.Now().UnixMicro())
	if _, err := e.svc.RestartRun(e.ctx, holdActor, "run_new", RestartNow, ""); err != nil {
		t.Fatal(err)
	}
	e.end("run_new", proto.RunExited, nodeStoppedBeforeStart)
	if r, err := e.s.R().GetRun(e.ctx, "run_new"); err != nil || r.EndReason != EndPlannedRestart {
		t.Fatalf("replacement ended %q (%v), want %s", r.EndReason, err, EndPlannedRestart)
	}
	if got := e.wait(w.ID); got.State != WaitWaiting {
		t.Fatalf("the parked control's wait: %s %q", got.State, got.LastError)
	}
}
