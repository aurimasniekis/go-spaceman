package control

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

// Auto-start leaves a parked control to its wait and says so once per wait, not on every sweep.
func TestControlWantedLogsAParkedControlOnce(t *testing.T) {
	e := newPeopleEnv(t)
	var logs bytes.Buffer
	e.sv.log = slog.New(slog.NewTextHandler(&logs, nil))
	e.sv.Limit = func(context.Context, string, string) int64 { return 1 }
	park := func(run, wait string, created int) {
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json,
			created_at, created_by, updated_at) VALUES (?, 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_c', 'stopped',
			'exited', '{}', ?, 't', 0)`, run, created)
		e.exec(`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at,
			created_at, updated_at) VALUES (?, 'spc_a', ?, 'control', 'control', 'nod_1', 'ins_c', 'claude-code', '{}', 0, ?, 0)`, wait, run, created)
	}
	sweeps := func() {
		for range 4 {
			e.sv.ControlWanted(e.ctx, "spc_a")
		}
	}
	lines := func() int { return strings.Count(logs.String(), "it is parked at a usage limit") }

	park("run_a", "lwt_a", 1)
	sweeps()
	if n := lines(); n != 1 {
		t.Fatalf("%d log lines for one wait, want 1:\n%s", n, logs.String())
	}
	e.exec(`UPDATE limit_waits SET state = 'resumed' WHERE id = 'lwt_a'`)
	park("run_b", "lwt_b", 2)
	sweeps()
	if n := lines(); n != 2 {
		t.Fatalf("%d log lines after a second wait, want 2:\n%s", n, logs.String())
	}
}
