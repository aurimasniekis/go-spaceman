package fleet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// widenEnv is a switchEnv whose pool has no eligible account at first: acc_2 is held (in another space) for two days,
// so a run limited on acc_1 falls back (no_eligible_account). acc_3 exists but is not bound; binding it widens the pool.
type widenEnv struct {
	*switchEnv
	widened []PoolWidened
}

func newWidenEnv(t *testing.T) *widenEnv {
	t.Helper()
	e := &widenEnv{switchEnv: newSwitchEnv(t)}
	e.hold("ulm_b", "spc_c", "acc_2", "", proto.LimitSevenDay, dur(48*time.Hour), nil)
	e.svc.opts.OnPoolWidenedTx = func(_ context.Context, _ *store.Tx, ev PoolWidened) error {
		e.widened = append(e.widened, ev)
		return nil
	}
	return e
}

// bind binds acc_3 to space A and re-evaluates the space, as the bindings API does after its commit.
func (e *widenEnv) bind() {
	e.t.Helper()
	e.exec(`INSERT INTO space_accounts (space_id, account_id, harness, created_at, created_by) VALUES ('spc_a', 'acc_3', 'claude-code', 2, 't')`)
	e.svc.PoolChanged(e.ctx, PoolChangeBindings, "spc_a")
}

// limitedFellBack makes run (live, on acc_1) reach an unknown-reset limit with status: no eligible account, so its switch
// falls back and it is kept alive.
func (e *widenEnv) limitedFellBack(run, status string) {
	e.t.Helper()
	e.running(run, "worker", 2)
	e.report(run, status, 2, e.limit(proto.LimitUnknown, nil))
	if sw := e.switchOf(run); sw.State != SwitchFellBack || sw.Reason != SwitchNoEligibleAccount {
		e.t.Fatalf("switch %+v, want fell_back no_eligible_account", sw)
	}
}

func (e *widenEnv) widenedAudits() int {
	return e.count(`SELECT count(*) FROM audit_events WHERE action = 'account.pool_widened'`)
}

// The operator's report: a run parked at a limit with an unknown reset waits for the probe (an hour or more); an account
// bound to the space afterwards makes the wait due at once, and the job resumes it on that account in the same round,
// with its session. A second bind finds nothing to do: nothing is written and control isn't told again.
func TestPoolWidenedResumesParkedWait(t *testing.T) {
	e := newWidenEnv(t)
	e.limitedFellBack("run_w", "idle")
	e.task("tsk_1", "run_w", "running")
	e.endRun("run_w", proto.RunExited, "exited", 2)
	w := e.waitOf("run_w")
	if w.ResumeAt < e.clk.Now().Add(time.Hour).UnixMicro() {
		t.Fatalf("wait resumes at +%v, want the probe's hour or later", time.UnixMicro(w.ResumeAt).Sub(e.clk.Now()))
	}
	if n := e.due(); n != 0 {
		t.Fatalf("resumed %d before the bind", n)
	}

	e.clk.Advance(time.Second)
	e.bind()
	if w = e.waitOf("run_w"); w.ResumeAt != e.clk.Now().UnixMicro() || w.State != WaitWaiting {
		t.Fatalf("wait after the bind %+v, want due now", w)
	}
	if n := e.due(); n != 1 {
		t.Fatalf("resumed %d after the bind", n)
	}
	newID, p := e.launchOf(e.instance("run_w"))
	if newID == "run_w" || p.AccountRef != "acc_3" || !p.Resume || p.SessionID != "ses_run_w" {
		t.Fatalf("resume %s %+v, want acc_3 with the session", newID, p)
	}
	if e.widenedAudits() != 1 || len(e.widened) != 1 || len(e.widened[0].Woken) != 1 || e.widened[0].Woken[0].ID != w.ID ||
		len(e.widened[0].Armed) != 0 || e.widened[0].Cause != PoolChangeBindings {
		t.Fatalf("audits %d, events %+v", e.widenedAudits(), e.widened)
	}

	// Binding again (or any other change) with nothing left waiting writes nothing.
	e.svc.PoolChanged(e.ctx, PoolChangeBindings, "spc_a")
	if e.widenedAudits() != 1 || len(e.widened) != 1 {
		t.Fatalf("a repeated bind: audits %d, events %d", e.widenedAudits(), len(e.widened))
	}
}

// A live run kept alive at its limit whose switch fell back for no_eligible_account is switched to the new account: at
// an idle point it is parked at once for the switch (due now, on acc_3); a busy one gets an armed switch that parks it
// at its idle point. Control is told once for both.
func TestPoolWidenedArmsKeptAliveRuns(t *testing.T) {
	e := newWidenEnv(t)
	e.limitedFellBack("run_i", "idle")
	e.limitedFellBack("run_b", "working")
	if e.observed("run_i").Desired != "running" || e.observed("run_b").Desired != "running" {
		t.Fatal("kept-alive runs were stopped before the bind")
	}

	e.bind()
	si := e.switchOf("run_i")
	if si.State != SwitchParked || si.ToAccountID != "acc_3" || si.FromAccountID != "acc_1" {
		t.Fatalf("idle run's switch %+v, want parked to acc_3", si)
	}
	if w := e.waitOf("run_i"); w.SwitchToAccountID != "acc_3" || w.ResumeAt != e.clk.Now().UnixMicro() {
		t.Fatalf("idle run's wait %+v", w)
	}
	if e.observed("run_i").Desired != "stopped" {
		t.Fatal("the idle run was not stopped for its switch")
	}
	sb := e.switchOf("run_b")
	if sb.State != SwitchPending || sb.ToAccountID != "acc_3" || !sb.ArmedUntil.Valid {
		t.Fatalf("busy run's switch %+v, want armed to acc_3", sb)
	}
	if e.observed("run_b").Desired != "running" {
		t.Fatal("a busy run was stopped")
	}
	if len(e.widened) != 1 || len(e.widened[0].Armed) != 2 || len(e.widened[0].Woken) != 0 {
		t.Fatalf("events %+v", e.widened)
	}
	// Another change while the busy run's switch is armed leaves that switch alone.
	e.svc.PoolChanged(e.ctx, PoolChangeRolePool, "spc_a")
	if e.switches("run_b") != 2 || len(e.widened) != 1 {
		t.Fatalf("an armed run was armed again: %d switches, events %d", e.switches("run_b"), len(e.widened))
	}
	e.report("run_b", "idle", 3, nil)
	if sb = e.switchOf("run_b"); sb.State != SwitchParked {
		t.Fatalf("busy run at its idle point: %+v", sb)
	}

	// Nothing more to do: a second change arms nothing and isn't announced.
	e.svc.PoolChanged(e.ctx, PoolChangeBindings, "spc_a")
	if len(e.widened) != 1 || e.switches("run_i") != 2 || e.switches("run_b") != 2 {
		t.Fatalf("a repeated bind: events %d, switches %d/%d", len(e.widened), e.switches("run_i"), e.switches("run_b"))
	}
}

// Failover off: a pool change moves nothing (ADR-0079's wait stands).
func TestPoolWidenedFailoverOff(t *testing.T) {
	e := newWidenEnv(t)
	e.limitedFellBack("run_k", "idle")
	e.limitedFellBack("run_w", "idle")
	e.endRun("run_w", proto.RunExited, "exited", 2)
	before := e.waitOf("run_w")

	e.failoverOn = false
	e.bind()
	if w := e.waitOf("run_w"); w.ResumeAt != before.ResumeAt || w.Version != before.Version {
		t.Fatalf("wait changed with failover off: %+v", w)
	}
	if e.switches("run_k") != 1 || e.observed("run_k").Desired != "running" {
		t.Fatal("a kept-alive run moved with failover off")
	}
	if len(e.widened) != 0 || e.widenedAudits() != 0 {
		t.Fatalf("events %+v", e.widened)
	}
}

// An account bound to the space but outside the role's pool is no account for the role's runs (the role's pool never
// widens): nothing moves. Adding it to the role's pool does.
func TestPoolWidenedRespectsRolePool(t *testing.T) {
	e := newWidenEnv(t)
	e.exec(`INSERT INTO space_role_accounts (space_id, role, account_id, priority, created_at, created_by) VALUES ('spc_a', 'implementor', 'acc_1', 100, 0, 't'),
		('spc_a', 'implementor', 'acc_2', 100, 1, 't')`)
	e.limitedFellBack("run_k", "idle")
	e.limitedFellBack("run_w", "idle")
	e.endRun("run_w", proto.RunExited, "exited", 2)
	before := e.waitOf("run_w")

	e.bind()
	if w := e.waitOf("run_w"); w.ResumeAt != before.ResumeAt {
		t.Fatalf("wait woken for an account outside the role's pool: %+v", w)
	}
	if e.switches("run_k") != 1 || len(e.widened) != 0 {
		t.Fatalf("a run armed for an account outside the role's pool: %d switches, events %+v", e.switches("run_k"), e.widened)
	}

	e.exec(`INSERT INTO space_role_accounts (space_id, role, account_id, priority, created_at, created_by) VALUES ('spc_a', 'implementor', 'acc_3', 100, 2, 't')`)
	e.svc.PoolChanged(e.ctx, PoolChangeRolePool, "spc_a")
	if w := e.waitOf("run_w"); w.ResumeAt != e.clk.Now().UnixMicro() {
		t.Fatalf("wait not woken once acc_3 joined the role's pool: %+v", w)
	}
	if sw := e.switchOf("run_k"); sw.State != SwitchParked || sw.ToAccountID != "acc_3" {
		t.Fatalf("switch %+v", sw)
	}
}

// The daily switch budget still applies: a kept-alive run whose instance spent it is not armed.
func TestPoolWidenedBudgetSpent(t *testing.T) {
	e := newWidenEnv(t)
	e.limitedFellBack("run_k", "idle")
	e.budget = 1
	e.exec(`INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, to_account_id, cause, limit_kind,
		state, created_at, updated_at) VALUES ('asw_old', 'spc_a', ?, 'implementor', 'worker', 'claude-code', 'run_prev', 'acc_2', 'acc_1', 'usage_limit',
		'five_hour', 'succeeded', ?, ?)`, e.instance("run_k"), e.clk.Now().Add(-time.Hour).UnixMicro(), e.clk.Now().UnixMicro())
	e.bind()
	if e.switches("run_k") != 1 || e.observed("run_k").Desired != "running" || len(e.widened) != 0 {
		t.Fatalf("a run past its budget moved: %d switches, events %+v", e.switches("run_k"), e.widened)
	}
}

// A gateway run (Harbor Pilot) has no account to move from: neither its live run nor its wait is touched.
func TestPoolWidenedSkipsGatewayRuns(t *testing.T) {
	e := newWidenEnv(t)
	gw := `{"gateway":{"kind":"harbor-pilot","project_id":"prj_web"},"prompt":"do the task"}`
	e.limited("run_g", "worker", proto.LimitGatewayQuota, dur(3*time.Hour), 0, 2)
	e.exec(`UPDATE runs SET launch_json = ?, status = 'idle' WHERE id = 'run_g'`, gw)
	e.limited("run_p", "worker", proto.LimitGatewayQuota, dur(3*time.Hour), 0, 2)
	e.exec(`UPDATE runs SET launch_json = ?, observed = 'exited', desired = 'stopped' WHERE id = 'run_p'`, gw)
	e.exec(`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, session_id, launch_json, resume_at, state,
		created_at, updated_at) VALUES ('lwt_g', 'spc_a', 'run_p', 'worker', 'implementor', 'nod_1', ?, 'claude-code', 'ses_run_p', ?, ?, 'waiting', 0, 0)`,
		e.instance("run_p"), gw, e.clk.Now().Add(3*time.Hour).UnixMicro())

	e.bind()
	if w := e.waitOf("run_p"); w.ResumeAt != e.clk.Now().Add(3*time.Hour).UnixMicro() {
		t.Fatalf("gateway wait woken: %+v", w)
	}
	if e.switches("run_g") != 0 || e.observed("run_g").Desired != "running" || len(e.widened) != 0 {
		t.Fatalf("gateway run moved: events %+v", e.widened)
	}
}

// An operator clearing the hold of the pool's other account re-evaluates every space the account is bound to: the
// kept-alive run moves to it.
func TestPoolWidenedOnHoldCleared(t *testing.T) {
	e := newWidenEnv(t)
	e.limitedFellBack("run_k", "idle")
	if _, err := e.svc.ClearAccountUsageLimits(e.ctx, holdActor, "acc_2", ""); err != nil {
		t.Fatal(err)
	}
	if sw := e.switchOf("run_k"); sw.State != SwitchParked || sw.ToAccountID != "acc_2" {
		t.Fatalf("switch %+v, want parked to acc_2", sw)
	}
	if len(e.widened) != 1 || e.widened[0].Cause != PoolChangeHoldCleared {
		t.Fatalf("events %+v", e.widened)
	}
}

// The accounts service names the same causes the fleet re-evaluation audits.
func TestPoolChangeCausesMatch(t *testing.T) {
	for a, f := range map[string]string{accounts.PoolChangeBindings: PoolChangeBindings, accounts.PoolChangeRolePool: PoolChangeRolePool,
		accounts.PoolChangeAccountEnable: PoolChangeAccountEnable} {
		if a != f {
			t.Errorf("accounts cause %q, fleet %q", a, f)
		}
	}
	if !strings.HasPrefix(PoolChangeHoldCleared, "hold") {
		t.Error("hold cause")
	}
}
