package queue

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// SM-INQ-005: no task is given to an inquiry run.
func TestInquiryRunsTakeNoTasks(t *testing.T) {
	f := newFx(t)
	must(t, f.s.W().TxNamed(f.ctx, "seed", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, `INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at, created_by, updated_at) VALUES
			('run_i', 'spc_a', 'nod_1', 1, 'inquiry', 'inquiry', 'claude-code', 'ins_i', 'running', 'running', '{}', 0, 't', 0),
			('run_w', 'spc_a', 'nod_1', 1, 'worker', 'dev', 'claude-code', 'ins_w', 'running', 'running', '{}', 0, 't', 0)`)
		return err
	}))
	task := f.add(CreateInput{Title: "a"})
	assign := func(run string) error {
		_, err := f.svc.Update(f.ctx, op, "spc_a", task.ID, task.Version, UpdateInput{Title: task.Title, Priority: task.Priority, AssigneeRun: run})
		return err
	}
	if err := assign("run_i"); apperr.CodeOf(err) != apperr.CodeForbidden || f.get(task.ID).AssigneeRun != "" {
		t.Errorf("to an inquiry run: %v", err)
	}
	must(t, assign("run_w"))
}
