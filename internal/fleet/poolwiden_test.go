package fleet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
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

// A hold closed because its known reset passed frees its account like any clear: the pools it is in are re-evaluated, so
// the kept-alive run moves to it (svc.accountsFreed in closePassedHolds).
func TestPoolWidenedOnPassedResetClosed(t *testing.T) {
	e := newWidenEnv(t)
	e.limitedFellBack("run_k", "idle")
	e.clk.Advance(48*time.Hour + limitResetGrace + time.Minute)
	if err := e.svc.closePassedHolds(e.ctx, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if by := e.clearedBy("ulm_b"); by != "reset" {
		t.Fatalf("ulm_b cleared by %q, want reset", by)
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

// parkedWait leaves run (live on acc_1, idle) limited with the reset resets (nil: unknown) with no eligible account, then
// ended: it waits for the reset or the probe.
func (e *widenEnv) parkedWait(run string, resets *time.Duration) db.LimitWait {
	e.t.Helper()
	e.running(run, "worker", 2)
	e.report(run, "idle", 2, e.limit(proto.LimitFiveHour, resets))
	e.task("tsk_"+run, run, "running")
	e.endRun(run, proto.RunExited, "exited", 2)
	return e.waitOf(run)
}

// wakeable runs wakeableTx on a wait as the re-evaluation does.
func (e *widenEnv) wakeable(w db.LimitWait) bool {
	e.t.Helper()
	var ok bool
	if err := e.s.W().TxNamed(e.ctx, "wakeable", func(tx *store.Tx) error {
		cur, err := tx.Q.GetLimitWait(e.ctx, w.ID)
		if err != nil {
			return err
		}
		ok, err = e.svc.wakeableTx(e.ctx, tx, cur, e.svc.ulSettings(e.ctx, tx.Q, cur.SpaceID))
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
	return ok
}

// bindQuiet binds acc_3 to space A without re-evaluating.
func (e *widenEnv) bindQuiet() {
	e.t.Helper()
	e.exec(`INSERT INTO space_accounts (space_id, account_id, harness, created_at, created_by) VALUES ('spc_a', 'acc_3', 'claude-code', 2, 't')`)
}

// A wait is woken only with every guard of a switch: a spent daily budget keeps it waiting, and so does a reset within
// usage_limit_wait_if_reset_within; the same wait with budget left and a far reset is woken.
func TestPoolWidenedWaitGuards(t *testing.T) {
	t.Run("budget spent", func(t *testing.T) {
		e := newWidenEnv(t)
		w := e.parkedWait("run_w", dur(2*time.Hour))
		e.budget = 1
		e.exec(`INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, to_account_id, cause, limit_kind,
			state, created_at, updated_at) VALUES ('asw_old', 'spc_a', ?, 'implementor', 'worker', 'claude-code', 'run_prev', 'acc_2', 'acc_1', 'usage_limit',
			'five_hour', 'succeeded', ?, ?)`, e.instance("run_w"), e.clk.Now().Add(-time.Hour).UnixMicro(), e.clk.Now().UnixMicro())
		e.bind()
		if got := e.waitOf("run_w"); got.ResumeAt != w.ResumeAt || len(e.widened) != 0 {
			t.Fatalf("a wait past its budget was woken: %+v, events %+v", got, e.widened)
		}
		e.budget = 2
		e.svc.PoolChanged(e.ctx, PoolChangeBindings, "spc_a")
		if got := e.waitOf("run_w"); got.ResumeAt != e.clk.Now().UnixMicro() {
			t.Fatalf("with budget left the wait is woken: %+v", got)
		}
	})
	t.Run("budget zero", func(t *testing.T) {
		e := newWidenEnv(t)
		w := e.parkedWait("run_w", dur(2*time.Hour))
		e.budget = 0
		e.bind()
		if got := e.waitOf("run_w"); got.ResumeAt != w.ResumeAt {
			t.Fatalf("a wait woken with switching budgeted off: %+v", got)
		}
	})
	t.Run("reset within the window", func(t *testing.T) {
		e := newWidenEnv(t)
		w := e.parkedWait("run_w", dur(10*time.Minute))
		e.bind()
		if got := e.waitOf("run_w"); got.ResumeAt != w.ResumeAt || len(e.widened) != 0 {
			t.Fatalf("a wait about to reset was woken: %+v", got)
		}
		e.within = 5 * time.Minute // the reset is now outside the window
		e.svc.PoolChanged(e.ctx, PoolChangeLimits, "spc_a")
		if got := e.waitOf("run_w"); got.ResumeAt != e.clk.Now().UnixMicro() {
			t.Fatalf("outside the window the wait is woken: %+v", got)
		}
	})
}

// The near-reset window is inclusive: a reset exactly usage_limit_wait_if_reset_within away is waited for (<=), and one
// a moment beyond it wakes the wait.
func TestPoolWidenedNearResetBoundary(t *testing.T) {
	const window = 10 * time.Minute
	for _, tc := range []struct {
		name  string
		reset time.Duration
		want  bool
	}{
		{"just inside", window - time.Second, false},
		{"exactly at the edge", window, false},
		{"just beyond", window + time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWidenEnv(t)
			e.within = window
			w := e.parkedWait("run_w", dur(tc.reset))
			e.bindQuiet()
			if got := e.wakeable(w); got != tc.want {
				t.Fatalf("reset %s away with a %s window: wakeable %v, want %v", tc.reset, window, got, tc.want)
			}
		})
	}
}

// Each condition of wakeableTx keeps a wait asleep, checked on the function itself and through the re-evaluation (whose
// SQL selection has the same filters); undoing it makes the wait wakeable, so each is the only reason.
func TestPoolWidenedWakeableFilters(t *testing.T) {
	for _, tc := range []struct{ name, set string }{
		{"cause", `cause = 'switch_back'`},
		{"last_error", `last_error = 'node_offline'`},
		{"limit kind", ""}, // on the run, below
		{"already due", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWidenEnv(t)
			w := e.parkedWait("run_w", dur(2*time.Hour))
			e.bindQuiet()
			if !e.wakeable(w) {
				t.Fatal("the wait is not wakeable to begin with")
			}
			switch tc.name {
			case "limit kind":
				e.exec(`UPDATE runs SET limit_kind = '' WHERE id = 'run_w'`)
			case "already due":
				e.exec(`UPDATE limit_waits SET resume_at = ? WHERE id = ?`, e.clk.Now().UnixMicro(), w.ID)
			default:
				e.exec(`UPDATE limit_waits SET `+tc.set+` WHERE id = ?`, w.ID)
			}
			if e.wakeable(w) {
				t.Fatal("the wait is wakeable")
			}
			before := e.waitOf("run_w")
			e.svc.PoolChanged(e.ctx, PoolChangeBindings, "spc_a")
			if got := e.waitOf("run_w"); got.ResumeAt != before.ResumeAt || got.Version != before.Version || len(e.widened) != 0 {
				t.Fatalf("the wait was woken: %+v, events %+v", got, e.widened)
			}
			// The selection filters in SQL too, so these waits don't use the batch.
			rows, err := e.s.R().ListWaitingLimitWaitsInSpace(e.ctx, db.ListWaitingLimitWaitsInSpaceParams{SpaceID: "spc_a", ResumeAt: e.clk.Now().UnixMicro(), Limit: 50})
			if err != nil || len(rows) != 0 {
				t.Fatalf("selected %d unwakeable waits (%v)", len(rows), err)
			}
		})
	}
}

// The headroom gate removes an account from a wait's pool as it does from a switch's: an account below the gate is no
// reason to wake a wait.
func TestPoolWidenedHeadroomGateOnWaits(t *testing.T) {
	e := newWidenEnv(t)
	used := map[string]float64{"acc_3": 95}
	e.svc.opts.AccountHeadroom = func(_ context.Context, _ *db.Queries, id string) (float64, time.Time, bool, error) {
		u, ok := used[id]
		return u, time.Time{}, ok, nil
	}
	e.svc.opts.UsageLimitSettings = func(context.Context, *db.Queries, string) UsageLimitSettings {
		return UsageLimitSettings{Failover: true, KeepAliveMax: e.keepMax, WaitIfResetWithin: e.within, SwitchMaxPerDay: e.budget, MinHeadroomPercent: 20}
	}
	w := e.parkedWait("run_w", dur(2*time.Hour))
	e.bind()
	if got := e.waitOf("run_w"); got.ResumeAt != w.ResumeAt || len(e.widened) != 0 {
		t.Fatalf("a wait woken for an account below the headroom gate: %+v", got)
	}
	used["acc_3"] = 10
	e.svc.PoolChanged(e.ctx, PoolChangeLimits, "spc_a")
	if got := e.waitOf("run_w"); got.ResumeAt != e.clk.Now().UnixMicro() {
		t.Fatalf("a wait not woken for an account above the gate: %+v", got)
	}
}

// A run's probe-due account (a last resort of a switch) is no new member of the pool: the re-evaluation arms nothing for
// it, though the run's own decision would choose it.
func TestPoolWidenedIgnoresHeldTarget(t *testing.T) {
	e := newWidenEnv(t)
	e.limitedFellBack("run_k", "idle")
	e.exec(`DELETE FROM usage_limits`)
	e.hold("ulm_p", "spc_c", "acc_2", "", proto.LimitUnknown, nil, dur(-time.Minute)) // its probe is due
	e.svc.PoolChanged(e.ctx, PoolChangeLimits, "spc_a")
	if e.switches("run_k") != 1 || len(e.widened) != 0 || e.observed("run_k").Desired != "running" {
		t.Fatalf("a run armed for a held account: %d switches, events %+v", e.switches("run_k"), e.widened)
	}
	// The same decision of a free account arms it.
	e.exec(`DELETE FROM usage_limits`)
	e.svc.PoolChanged(e.ctx, PoolChangeHoldCleared, "spc_a")
	if sw := e.switchOf("run_k"); sw.ToAccountID != "acc_2" || sw.State != SwitchParked {
		t.Fatalf("switch %+v, want parked to acc_2", sw)
	}
}

// Only runs that are meant to run are re-armed: a run being stopped (desired stopped) is left alone, by the selection and
// by rearmTx itself.
func TestPoolWidenedOnlyDesiredRunning(t *testing.T) {
	e := newWidenEnv(t)
	e.limitedFellBack("run_k", "idle")
	e.bindQuiet()
	e.exec(`UPDATE runs SET desired = 'stopped' WHERE id = 'run_k'`)
	rows, err := e.s.R().ListLimitedLiveRunsInSpace(e.ctx, db.ListLimitedLiveRunsInSpaceParams{SpaceID: "spc_a", Limit: 50})
	if err != nil || len(rows) != 0 {
		t.Fatalf("selected %d runs that are being stopped (%v)", len(rows), err)
	}
	var sw *db.AccountSwitch
	if err := e.s.W().TxNamed(e.ctx, "rearm", func(tx *store.Tx) error {
		var err error
		sw, err = e.svc.rearmTx(e.ctx, tx, "run_k", e.svc.ulSettings(e.ctx, tx.Q, "spc_a"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if sw != nil || e.switches("run_k") != 1 {
		t.Fatalf("a run being stopped was armed: %+v", sw)
	}
	e.svc.PoolChanged(e.ctx, PoolChangeBindings, "spc_a")
	if e.switches("run_k") != 1 || len(e.widened) != 0 {
		t.Fatalf("events %+v", e.widened)
	}
}

// Only account-scoped holds name an account whose spaces are re-evaluated, each once.
func TestClearedAccountsScope(t *testing.T) {
	got := clearedAccounts([]ClearedHold{
		{Scope: LimitScopeAccount, AccountID: "acc_1"}, {Scope: LimitScopeGateway, AccountID: "acc_g", GatewayRef: "prj_x"},
		{Scope: LimitScopeAccount}, {Scope: LimitScopeAccount, AccountID: "acc_1"}, {Scope: LimitScopeAccount, AccountID: "acc_2"}})
	if len(got) != 2 || got[0] != "acc_1" || got[1] != "acc_2" {
		t.Fatalf("accounts %q, want acc_1 and acc_2 once each", got)
	}
}

// Another space's limited runs and waits are never touched, and never named in the event control is told: space C has
// its own pool with a free account, so what a re-evaluation of C would do is seen by re-evaluating C afterwards.
func TestPoolWidenedSpaceIsolation(t *testing.T) {
	e := newWidenEnv(t)
	e.exec(`INSERT INTO space_accounts (space_id, account_id, harness, is_default, created_at, created_by) VALUES ('spc_c', 'acc_1', 'claude-code', 1, 0, 't'),
		('spc_c', 'acc_3', 'claude-code', 0, 0, 't')`)
	// A's own run and wait, and C's: both spaces are limited on acc_1 and C has acc_3 free already.
	e.limitedFellBack("run_a", "idle")
	e.parkedWait("run_aw", dur(2*time.Hour))
	e.limited("run_c", "worker", proto.LimitFiveHour, nil, 0, 2)
	e.limited("run_cw", "worker", proto.LimitFiveHour, dur(2*time.Hour), 0, 2)
	e.exec(`UPDATE runs SET space_id = 'spc_c', status = 'idle' WHERE id IN ('run_c', 'run_cw')`)
	e.exec(`UPDATE runs SET observed = 'exited', desired = 'stopped' WHERE id = 'run_cw'`)
	e.exec(`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, session_id, launch_json, resume_at, state,
		created_at, updated_at) VALUES ('lwt_c', 'spc_c', 'run_cw', 'worker', 'implementor', 'nod_1', ?, 'claude-code', 'ses_run_cw', ?, ?, 'waiting', 0, 0)`,
		e.instance("run_cw"), `{"account_ref":"acc_1","prompt":"do the task"}`, e.clk.Now().Add(3*time.Hour).UnixMicro())

	e.bind() // A only
	if len(e.widened) != 1 || e.widened[0].SpaceID != "spc_a" {
		t.Fatalf("events %+v", e.widened)
	}
	for _, w := range e.widened[0].Woken {
		if w.SpaceID != "spc_a" || w.RunID == "run_cw" {
			t.Fatalf("event names another space's wait %+v", w)
		}
	}
	for _, sw := range e.widened[0].Armed {
		if sw.SpaceID != "spc_a" || sw.FromRunID == "run_c" {
			t.Fatalf("event names another space's switch %+v", sw)
		}
	}
	if w := e.waitOf("run_cw"); w.ResumeAt != e.clk.Now().Add(3*time.Hour).UnixMicro() || e.switches("run_c") != 0 {
		t.Fatalf("space C touched by a change of space A: wait %+v, %d switches", w, e.switches("run_c"))
	}
	if e.switches("run_a") != 2 || e.waitOf("run_aw").ResumeAt != e.clk.Now().UnixMicro() {
		t.Fatal("space A was not re-evaluated")
	}

	// Re-evaluating C does move its runs (so the test above would notice a leak), and names only C's.
	e.svc.PoolChanged(e.ctx, PoolChangeBindings, "spc_c")
	if len(e.widened) != 2 || e.widened[1].SpaceID != "spc_c" || len(e.widened[1].Woken) != 1 || e.widened[1].Woken[0].RunID != "run_cw" ||
		len(e.widened[1].Armed) != 1 || e.widened[1].Armed[0].FromRunID != "run_c" {
		t.Fatalf("events %+v", e.widened)
	}
}

// The operator's incident: runs limited while failover was off have no switch and no wait, only their limit. Binding a
// second account moves nothing; turning failover on does (PoolChangeLimits): the live idle run is parked for a switch
// to the new account and the parked wait is made due.
func TestPoolWidenedFailoverTurnedOn(t *testing.T) {
	e := newWidenEnv(t)
	e.failoverOn = false
	e.running("run_l", "worker", 2)
	e.report("run_l", "idle", 2, e.limit(proto.LimitUnknown, nil))
	e.running("run_p", "worker", 2)
	e.report("run_p", "idle", 2, e.limit(proto.LimitUnknown, nil))
	e.endRun("run_p", proto.RunExited, "exited", 2)
	if e.switches("run_l") != 0 || e.observed("run_l").Limit == nil || e.observed("run_l").Desired != "running" {
		t.Fatalf("with failover off: %d switches, limit %+v", e.switches("run_l"), e.observed("run_l").Limit)
	}
	before := e.waitOf("run_p")

	e.exec(`DELETE FROM usage_limits`) // the operator cleared the holds
	e.bind()
	if e.switches("run_l") != 0 || len(e.widened) != 0 || e.waitOf("run_p").ResumeAt != before.ResumeAt {
		t.Fatal("something moved with failover off")
	}

	e.failoverOn = true
	e.svc.PoolChanged(e.ctx, PoolChangeLimits, "spc_a")
	sw := e.switchOf("run_l")
	if sw.State != SwitchParked || sw.FromAccountID != "acc_1" || sw.ToAccountID == "" || sw.ToAccountID == "acc_1" {
		t.Fatalf("switch %+v, want parked to another account", sw)
	}
	if w := e.waitOf("run_p"); w.ResumeAt != e.clk.Now().UnixMicro() {
		t.Fatalf("parked wait %+v, want due now", w)
	}
	if len(e.widened) != 1 || e.widened[0].Cause != PoolChangeLimits || len(e.widened[0].Armed) != 1 || len(e.widened[0].Woken) != 1 {
		t.Fatalf("events %+v", e.widened)
	}
}

// A run's switch that fell back for no_eligible_account keeps the run's limit (it is kept alive at it), which is what
// selects it after a widening.
func TestFellBackRunKeepsLimit(t *testing.T) {
	e := newWidenEnv(t)
	e.limitedFellBack("run_k", "idle")
	r := e.observed("run_k")
	if r.Limit == nil || r.Desired != "running" || !Live(r.Observed) {
		t.Fatalf("run %+v lost its limit or was stopped", r)
	}
	rows, err := e.s.R().ListLimitedLiveRunsInSpace(e.ctx, db.ListLimitedLiveRunsInSpaceParams{SpaceID: "spc_a", Limit: 50})
	if err != nil || len(rows) != 1 || rows[0].ID != "run_k" {
		t.Fatalf("selected %d runs (%v)", len(rows), err)
	}
}
