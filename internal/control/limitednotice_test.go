package control

import (
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/human"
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
	return e, NewWatchdog(e.sv)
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
	NewWatchdog(e.sv).checkLimited(e.ctx, "spc_a") // central restarted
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
		{"limit wait", `INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, created_at, updated_at)
			VALUES ('lw_1', 'spc_a', 'run_ctl', 'control', 'control', 'nod_1', 'ins_c', 'claude-code', '{}', 0, 0, 0)`},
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
			e.exec(strings.Replace(q, "%d", "?", 1), e.clk.Now().Add(-limitedResetGrace).UnixMicro())
		default:
			e.exec(q)
		}
		w.checkLimited(e.ctx, "spc_a")
		if n := len(e.limitedNotices()); n != 0 {
			t.Errorf("%s: %d notices, want none", c.name, n)
		}
	}
	// Once the margin has passed, the same run is told.
	e, w := limitedEnv(t)
	e.exec(`UPDATE runs SET limit_resets_at = ? WHERE id = 'run_ctl'`, e.clk.Now().Add(-limitedResetGrace-limitedNoticeMargin).UnixMicro())
	w.checkLimited(e.ctx, "spc_a")
	if n := len(e.limitedNotices()); n != 1 {
		t.Errorf("after grace and margin: %d notices, want 1", n)
	}
}
