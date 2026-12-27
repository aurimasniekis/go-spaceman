package control

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// A task control set to blocked before it stopped the worker stays blocked when the run ends, and the run-ended notice
// says so: the end of a run never moves its task back to running.
// A run can have more than one task assigned: the run-ended notice names each with its own status, not only the last one.
func TestRunEndedNamesEveryTask(t *testing.T) {
	e := newPeopleEnv(t)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	e.sv.q = queue.New(e.s, e.aw, e.ch)
	e.sv.Async = false
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
		created_at, created_by, updated_at, observed_at) VALUES ('run_w', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'claude-code', ?, 'ses_w', 3,
		'stopped', 'exited', '{"prompt":"p"}', 0, 't', 0, 0)`, ids.New(ids.Instance))
	e.exec(`INSERT INTO tasks (id, space_id, title, rank, status, assignee_run, created_at, created_by, updated_at) VALUES
		('tsk_x', 'spc_a', 'First', 1, 'running', 'run_w', 0, 't', 0), ('tsk_y', 'spc_a', 'Second', 2, 'blocked', 'run_w', 0, 't', 0)`)
	e.sv.OnRunEnded("run_w")
	bodies := e.controlBodies("spc_a")
	if len(bodies) != 1 || !containsAll(bodies[0], "tsk_x (First) is running.", "tsk_y (Second) is blocked.") {
		t.Fatalf("run-ended notice = %q", bodies)
	}
}

func TestBlockedTaskSurvivesWorkerStopAndRunEnd(t *testing.T) {
	e := newPeopleEnv(t)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	e.sv.q = queue.New(e.s, e.aw, e.ch)
	e.sv.Async = false
	inst := ids.New(ids.Instance)
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
		created_at, created_by, updated_at, observed_at) VALUES ('run_w', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'claude-code', ?, 'ses_w', 3,
		'running', 'running', '{"prompt":"p"}', 0, 't', 0, 0)`, inst)
	e.exec(`INSERT INTO tasks (id, space_id, title, rank, status, assignee_run, created_at, created_by, updated_at, started_at)
		VALUES ('tsk_x', 'spc_a', 'Work', 1, 'running', 'run_w', 0, 't', 0, 0)`)

	ctl := audit.Actor{Type: audit.ActorAgent, ID: "run_ctl"}
	task, err := e.sv.q.Get(e.ctx, "spc_a", "tsk_x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.sv.q.SetStatus(e.ctx, ctl, "spc_a", "tsk_x", task.Version, queue.StatusInput{Status: queue.Blocked, Reason: "waiting for a decision"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sv.fl.StopRun(e.ctx, ctl, "run_w", "interrupt", "control stops the worker"); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE runs SET observed = 'exited' WHERE id = 'run_w'`)
	e.sv.OnRunEnded("run_w")

	got, err := e.sv.q.Get(e.ctx, "spc_a", "tsk_x")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != queue.Blocked {
		t.Fatalf("task is %s after the run ended, want blocked", got.Status)
	}
	bodies := e.controlBodies("spc_a")
	if len(bodies) != 1 || !strings.Contains(bodies[0], "is blocked.") {
		t.Fatalf("run-ended notice = %q, want it to say the task is blocked", bodies)
	}
}
