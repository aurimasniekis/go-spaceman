package control

import (
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
)

// limitedEnv is a space with a live control run on acc_1 whose weekly limit reset one hour ago.
func limitedEnv(t *testing.T) (*peopleEnv, *Watchdog) {
	t.Helper()
	e := newPeopleEnv(t)
	e.perSpace.Store(100)
	e.exec(`DELETE FROM usage_limits`)
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json,
		created_at, created_by, updated_at, limit_kind, limit_resets_at, limit_since) VALUES ('run_ctl', 'spc_a', 'nod_1', 1, 'control', 'control',
		'claude-code', 'ins_c', 'running', 'running', 'idle', '{"account_ref":"acc_1"}', 0, 't', 0, 'seven_day', ?, ?)`,
		e.clk.Now().Add(-time.Hour).UnixMicro(), e.clk.Now().Add(-5*time.Hour).UnixMicro())
	w := NewWatchdog(e.sv)
	w.started = e.clk.Now().Add(-time.Hour) // central has been up long enough
	return e, w
}

// NewWatchdog wires the moving check to the fleet: a run parked in a limit wait is moving, one without a wait is not.
func TestWatchdogMovingWiring(t *testing.T) {
	e := newPeopleEnv(t)
	inst := ids.New(ids.Instance)
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
		created_at, created_by, updated_at, observed_at) VALUES ('run_w', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'claude-code', ?, 'ses_w', 3,
		'running', 'exited', '{"prompt":"p"}', 0, 't', 0, 0)`, inst)
	w := NewWatchdog(e.sv)
	if got, err := w.moving(e.ctx, "run_w"); err != nil || got {
		t.Fatalf("without a wait: %v %v", got, err)
	}
	e.exec(`INSERT INTO limit_waits (id, space_id, run_id, task_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, state, last_error,
		created_at, updated_at) VALUES ('lwt_1', 'spc_a', 'run_w', 'tsk_x', 'worker', 'implementor', 'nod_1', ?, 'claude-code', '{}', 1, 'waiting', '', 0, 0)`, inst)
	if got, err := w.moving(e.ctx, "run_w"); err != nil || !got {
		t.Fatalf("with a wait: %v %v", got, err)
	}
}

func (e *peopleEnv) limitedNotices() []*human.Action {
	e.t.Helper()
	var out []*human.Action
	l, err := e.human.List(e.ctx, "spc_a", human.ListFilter{})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, a := range l {
		if strings.HasPrefix(a.DedupKey, "control-limited:") {
			out = append(out, a)
		}
	}
	return out
}

// A control run still limited a grace and a margin after its known reset gets one notice that names the space, the
// account and the limit kind and nothing else; later passes, and a new watchdog after a restart, raise nothing more.
func TestWatchdogLimitedPastResetNotifiesOnce(t *testing.T) {
	e, w := limitedEnv(t)
	w.checkLimited(e.ctx, "spc_a")
	got := e.limitedNotices()
	if len(got) != 1 {
		t.Fatalf("%d notices, want 1", len(got))
	}
	for _, want := range []string{"In A,", `account "one"`, "weekly usage limit"} {
		if !strings.Contains(got[0].Body, want) {
			t.Errorf("body lacks %q:\n%s", want, got[0].Body)
		}
	}
	w.checkLimited(e.ctx, "spc_a")
	w2 := NewWatchdog(e.sv) // central restarted
	w2.started = e.clk.Now().Add(-time.Hour)
	w2.checkLimited(e.ctx, "spc_a")
	e.clk.Advance(time.Hour)
	w.checkLimited(e.ctx, "spc_a")
	if n := len(e.limitedNotices()); n != 1 {
		t.Fatalf("%d notices after more passes and a restart, want 1", n)
	}
	// A new limit window of the same run is a new episode.
	e.exec(`UPDATE runs SET limit_since = ?, limit_resets_at = ? WHERE id = 'run_ctl'`, e.clk.Now().Add(-2*time.Hour).UnixMicro(), e.clk.Now().Add(-time.Hour).UnixMicro())
	w.checkLimited(e.ctx, "spc_a")
	if n := len(e.limitedNotices()); n != 2 {
		t.Fatalf("%d notices after a new limit window, want 2", n)
	}
}

// Nothing is raised before the grace and the margin, for an unknown reset, with no limit, or when a park, wait or
// armed switch is there.
func TestWatchdogLimitedPastResetSkips(t *testing.T) {
	cases := []struct{ name, sql string }{
		{"reset not yet due", `UPDATE runs SET limit_resets_at = ` + "%d" + ` WHERE id = 'run_ctl'`},
		{"within grace and margin", `UPDATE runs SET limit_resets_at = ` + "%d" + ` WHERE id = 'run_ctl'`},
		{"unknown reset", `UPDATE runs SET limit_resets_at = NULL WHERE id = 'run_ctl'`},
		{"limit cleared", `UPDATE runs SET limit_kind = '', limit_resets_at = NULL, limit_since = NULL WHERE id = 'run_ctl'`},
		{"stopped control run", `UPDATE runs SET desired = 'stopped' WHERE id = 'run_ctl'`},
		{"control run not observed running", `UPDATE runs SET observed = 'exited' WHERE id = 'run_ctl'`},
		// A wait of another, newer control run: only ControlParked sees it (the space's control is parked). An older run's
		// wait is stale, replaced by this run.
		{"wait of a newer control run", `INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at)
			VALUES ('run_old', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_c', 'stopped', 'exited', 'done', '{}', 9000000000000000, 't', 0)` + "\x00" + `INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, created_at, updated_at)
			VALUES ('lw_1', 'spc_a', 'run_old', 'control', 'control', 'nod_1', 'ins_c', 'claude-code', '{}', 0, 0, 0)`},
		// A wait of this run that is not a control wait: only LimitWaitForRun sees it.
		{"wait of this run", `INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, created_at, updated_at)
			VALUES ('lw_2', 'spc_a', 'run_ctl', 'worker', 'worker', 'nod_1', 'ins_c', 'claude-code', '{}', 0, 0, 0)`},
		{"armed switch", `INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, cause, limit_kind, state, created_at, updated_at)
			VALUES ('swi_1', 'spc_a', 'ins_c', 'control', 'control', 'claude-code', 'run_ctl', 'acc_1', 'usage_limit', 'seven_day', 'pending', 0, 0)`},
	}
	for _, c := range cases {
		e, w := limitedEnv(t)
		q := c.sql
		switch c.name {
		case "reset not yet due":
			e.exec(strings.Replace(q, "%d", "?", 1), e.clk.Now().Add(time.Hour).UnixMicro())
		case "within grace and margin":
			e.exec(strings.Replace(q, "%d", "?", 1), e.clk.Now().Add(-fleet.LimitResetGrace).UnixMicro())
		default:
			for _, stmt := range strings.Split(q, "\x00") {
				e.exec(stmt)
			}
		}
		w.checkLimited(e.ctx, "spc_a")
		if n := len(e.limitedNotices()); n != 0 {
			t.Errorf("%s: %d notices, want none", c.name, n)
		}
	}
	// Once the margin has passed, the same run is told.
	e, w := limitedEnv(t)
	e.exec(`UPDATE runs SET limit_resets_at = ? WHERE id = 'run_ctl'`, e.clk.Now().Add(-fleet.LimitResetGrace-limitedNoticeMargin).UnixMicro())
	w.checkLimited(e.ctx, "spc_a")
	if n := len(e.limitedNotices()); n != 1 {
		t.Errorf("after grace and margin: %d notices, want 1", n)
	}
}

// Right after central starts the notice waits out the margin: the fleet's limit-wait job parks a limited run on its
// first round after downtime, so a run it is about to park must not be reported.
func TestWatchdogLimitedPastResetWaitsAfterStart(t *testing.T) {
	e, _ := limitedEnv(t)
	w := NewWatchdog(e.sv)
	w.checkLimited(e.ctx, "spc_a")
	if n := len(e.limitedNotices()); n != 0 {
		t.Fatalf("%d notices at start, want none", n)
	}
	e.clk.Advance(limitedNoticeMargin - time.Second)
	w.checkLimited(e.ctx, "spc_a")
	if n := len(e.limitedNotices()); n != 0 {
		t.Fatalf("%d notices before the margin since start, want none", n)
	}
	e.clk.Advance(time.Second)
	w.checkLimited(e.ctx, "spc_a")
	if n := len(e.limitedNotices()); n != 1 {
		t.Fatalf("%d notices after the margin since start, want 1", n)
	}
}

// A limit kind the fleet has no label for reads as a plain usage limit, never as a raw kind.
func TestWatchdogLimitedPastResetUnknownKind(t *testing.T) {
	e, w := limitedEnv(t)
	e.exec(`UPDATE runs SET limit_kind = 'mystery' WHERE id = 'run_ctl'`)
	w.checkLimited(e.ctx, "spc_a")
	got := e.limitedNotices()
	if len(got) != 1 || !strings.Contains(got[0].Body, "still at a usage limit") || strings.Contains(got[0].Body, "mystery") {
		t.Fatalf("notices %v", got)
	}
}
