package control

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// SM-INQ-015: control hears nothing of an inquiry run that ended, its error text least of all. A diagnostic run's end is told.
func TestInquiryRunEndIsNotTold(t *testing.T) {
	for kind, want := range map[string]int{"inquiry": 0, "diagnostic": 1} {
		t.Run(kind, func(t *testing.T) {
			e := newPeopleEnv(t)
			e.sv.msgs = messages.New(e.s, e.aw, e.ch)
			e.sv.q = queue.New(e.s, e.aw, e.ch)
			e.sv.Async = false
			e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, error, launch_json,
				created_at, created_by, updated_at) VALUES ('run_i', 'spc_a', 'nod_1', 1, ?, 'inquiry', 'claude-code', ?, 'running', 'failed', 'the held answer', '{}', 0, 't', 0)`,
				kind, ids.New(ids.Instance))
			e.sv.OnRunEnded("run_i")
			if got := e.controlBodies("spc_a"); len(got) != want {
				t.Errorf("control was told %q, want %d messages", got, want)
			}
		})
	}
}
