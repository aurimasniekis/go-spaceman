package control

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
)

// An idle control run is not stopped while a response it inherited still waits for it: the response was delivered to an
// earlier control run that ended without acknowledging it, so the run that started after the delivery has not seen it.
// The wait is measured from the run's start (runSince), not from the zero time. Once this run has noticed the response,
// nothing waits and the idle stop goes ahead.
func TestIdleStopKeepsControlWithInheritedResponse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		noticed bool // this run gave the response its notice
		stopped bool
	}{
		{"inherited and never acknowledged: control stays", false, false},
		{"noticed by this run: the idle stop goes ahead", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPeopleEnv(t)
			e.sv.msgs = messages.New(e.s, e.aw, e.ch)
			e.sv.Limit = func(_ context.Context, _, key string) int64 {
				if key == limits.ControlIdleStop {
					return 30
				}
				return 0
			}
			t.Cleanup(func() {
				e.sv.idleMu.Lock()
				defer e.sv.idleMu.Unlock()
				for id, timer := range e.sv.idle {
					timer.Stop()
					delete(e.sv.idle, id)
				}
			})
			started := e.clk.Now().Add(-time.Hour)
			e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, turn, started_at,
				launch_json, created_at, created_by, updated_at) VALUES ('run_ctl', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_c',
				'running', 'running', 'idle', 3, ?, '{}', 0, 't', 0)`, started.UnixMicro())
			e.exec(`INSERT INTO human_actions (id, space_id, type, title, requester_kind, requester_run, rank, status, outcome, created_at, created_by, updated_at)
				VALUES ('hum_r', 'spc_a', 'question', 'Which?', 'agent', 'run_w', 1, 'resolved', 'answered', 0, 't', 0)`)
			// Delivered to the earlier control run, before this one started; never acknowledged.
			noticed := "NULL"
			if tc.noticed {
				noticed = fmt.Sprint(started.Add(time.Minute).UnixMicro())
			}
			e.exec(`INSERT INTO human_notifications (id, action_id, space_id, target_run, target_kind, kind, state, created_at, delivered_at, noticed_at, wake)
				VALUES ('hnt_r', 'hum_r', 'spc_a', '', 'control', 'resolved', 'delivered', 0, ?, `+noticed+`, 1)`, started.Add(-time.Minute).UnixMicro())

			e.sv.idleCheck(e.ctx, "run_ctl", 3)

			r, err := e.sv.fl.GetRun(e.ctx, "run_ctl")
			if err != nil {
				t.Fatal(err)
			}
			if stopped := r.Desired != "running"; stopped != tc.stopped {
				t.Fatalf("stopped %v (desired %q), want %v", stopped, r.Desired, tc.stopped)
			}
			e.sv.idleMu.Lock()
			armed := e.sv.idle["run_ctl"] != nil
			e.sv.idleMu.Unlock()
			if armed != !tc.stopped {
				t.Fatalf("idle timer armed %v, want %v", armed, !tc.stopped)
			}
		})
	}
}
