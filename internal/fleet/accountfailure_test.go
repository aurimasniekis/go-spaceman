package fleet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// failEnv is switchEnv with the account-failure and run-failure hooks recorded (ADR-0111) and the retry setting.
type failEnv struct {
	*switchEnv
	retryAfter time.Duration
	failures   []AccountFailureEvent
	runFails   []RunFailureEvent
}

func newFailEnv(t *testing.T) *failEnv {
	t.Helper()
	e := &failEnv{switchEnv: newSwitchEnv(t), retryAfter: 5 * time.Minute}
	e.svc.opts.UsageLimitSettings = func(context.Context, *db.Queries, string) UsageLimitSettings {
		return UsageLimitSettings{Failover: e.failoverOn, KeepAliveMax: e.keepMax, WaitIfResetWithin: e.within, SwitchMaxPerDay: e.budget,
			FailureRetryAfter: e.retryAfter}
	}
	e.svc.opts.OnAccountFailureTx = func(_ context.Context, _ *store.Tx, ev AccountFailureEvent) error {
		e.failures = append(e.failures, ev)
		return nil
	}
	e.svc.opts.OnRunFailureTx = func(_ context.Context, _ *store.Tx, ev RunFailureEvent) error {
		e.runFails = append(e.runFails, ev)
		return nil
	}
	return e
}

// freport sends a running report for run with status and turn carrying a StopFailure class ("" with cleared: the
// failure ended).
func (e *failEnv) freport(run, status string, turn int, class string, cleared bool) {
	e.t.Helper()
	r := e.observed(run)
	if _, err := e.svc.applyReport(e.ctx, "nod_1", proto.RunReport{RunID: run, SpaceID: "spc_a", Generation: 1, State: proto.RunRunning, Status: status,
		Turn: uint64(turn), SessionID: r.SessionID, Failure: class, FailureCleared: cleared, ObservedAt: e.clk.Now()}); err != nil { //nolint:gosec // small test values
		e.t.Fatal(err)
	}
}

func (e *failEnv) rawRun(id string) db.Run {
	e.t.Helper()
	r, err := e.s.R().GetRun(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// failureHolds counts the open account-failure holds on account.
func (e *failEnv) failureHolds(account string) int {
	return e.count(`SELECT count(*) FROM usage_limits WHERE account_id = ? AND cleared_at IS NULL AND source = 'stop_failure'`, account)
}

// ADR-0111, the whole path: a worker whose turn stops with authentication_failed has its account held (no reset, no
// probe: every launch on it is refused, in every space) and is moved like a usage-limit switch: armed, parked at once
// (it is idle), resumed on the pool's other account with --resume of its session, and verified at its first turn.
// Control hears of the failure once, with the switch it armed.
func TestAccountFailureHoldsAndSwitches(t *testing.T) {
	e := newFailEnv(t)
	e.running("run_w", "worker", 2)
	e.task("tsk_1", "run_w", "running")

	e.freport("run_w", "idle", 2, "authentication_failed", false)
	var u db.UsageLimit
	if err := e.s.ReadDB().QueryRowContext(e.ctx, `SELECT id, kind, source, account_id FROM usage_limits WHERE cleared_at IS NULL`).Scan(&u.ID, &u.Kind, &u.Source, &u.AccountID); err != nil {
		t.Fatal(err)
	}
	u = e.limitRow(u.ID)
	if u.Kind != "authentication_failed" || u.Source != SourceStopFailure || u.AccountID != "acc_1" || u.ResetsAt.Valid || u.CheckAt.Valid || u.FirstRunID != "run_w" {
		t.Fatalf("hold %+v", u)
	}
	if h, err := e.svc.HoldOpen(e.ctx, HoldTarget{AccountID: "acc_1"}); err != nil || h == nil || !strings.Contains(h.Error(), "refused by the provider (authentication_failed)") {
		t.Fatalf("launch on the refused account not refused: %v %v", h, err)
	}
	sw := e.switchOf("run_w")
	if sw.Cause != SwitchCauseAccountFailure || sw.State != SwitchParked || sw.FromAccountID != "acc_1" || sw.ToAccountID != "acc_2" ||
		sw.LimitKind != "authentication_failed" || sw.UsageLimitID != u.ID {
		t.Fatalf("switch %+v", sw)
	}
	w := e.waitOf("run_w")
	if w.Cause != WaitCauseAccountFailure || w.SwitchToAccountID != "acc_2" || w.ResumeAt != e.clk.Now().UnixMicro() || w.SessionID != "ses_run_w" ||
		w.UsageLimitID != "" || w.TaskID != "tsk_1" {
		t.Fatalf("wait %+v", w)
	}
	if r := e.observed("run_w"); r.Desired != "stopped" || r.Failure != "authentication_failed" {
		t.Fatalf("run %+v", r)
	}
	if len(e.failures) != 1 || e.failures[0].Class != "authentication_failed" || !e.failures[0].Held || e.failures[0].Switch == nil ||
		e.failures[0].Switch.State != SwitchPending || e.failures[0].Reason != "" || e.failures[0].AccountID != "acc_1" ||
		!e.failures[0].HoldEndsAt.Equal(e.clk.Now().Add(AccountFailureHoldMax)) {
		t.Fatalf("control events %+v", e.failures)
	}
	// A repeat of the class (every report carries it) does nothing more.
	e.freport("run_w", "idle", 2, "authentication_failed", false)
	if len(e.failures) != 1 || e.switches("run_w") != 1 || e.failureHolds("acc_1") != 1 {
		t.Fatalf("a repeated class acted again: %d events, %d switches", len(e.failures), e.switches("run_w"))
	}

	e.endRun("run_w", proto.RunExited, "stopped", 2)
	e.clk.Advance(limitRetrySoon)
	if n := e.due(); n != 1 {
		t.Fatalf("resumed %d", n)
	}
	newID, p := e.launchOf(e.instance("run_w"))
	if newID == "run_w" || p.AccountRef != "acc_2" || !p.Resume || p.SessionID != "ses_run_w" {
		t.Fatalf("switch launch %s %+v", newID, p)
	}
	ev := e.events[len(e.events)-1]
	if ev.Change != LimitWaitResumed || ev.Switch == nil || ev.Switch.Cause != SwitchCauseAccountFailure || ev.Wait.Cause != WaitCauseAccountFailure {
		t.Fatalf("resume event %+v", ev)
	}
	e.exec(`UPDATE runs SET observed = 'running' WHERE id = ?`, newID)
	e.report(newID, "idle", 1, nil)
	if sw = e.switchOf("run_w"); sw.State != SwitchSucceeded {
		t.Fatalf("switch %+v, want succeeded", sw)
	}
	// The new run works on acc_2: that says nothing about acc_1, whose hold stays.
	if e.failureHolds("acc_1") != 1 {
		t.Fatal("a turn on another account cleared the hold")
	}
	if e.count(`SELECT count(*) FROM audit_events WHERE action = 'usage_limit.account_failure'`) != 1 {
		t.Error("the hold is not audited")
	}
}

// ADR-0111: with no eligible account (the pool's other account is held), the account is still held, the switch falls
// back with no_eligible_account, the run stays where it is (not parked, not stopped), and control is told with the
// reason (its people too: the control hook records it).
func TestAccountFailureNoEligibleAccount(t *testing.T) {
	e := newFailEnv(t)
	e.hold("ulm_2", "spc_a", "acc_2", "", proto.LimitFiveHour, dur(3*time.Hour), nil)
	e.running("run_w", "worker", 2)
	e.freport("run_w", "idle", 2, "billing_error", false)
	if e.failureHolds("acc_1") != 1 {
		t.Fatal("the account is not held")
	}
	sw := e.switchOf("run_w")
	if sw.State != SwitchFellBack || sw.Reason != SwitchNoEligibleAccount || sw.Cause != SwitchCauseAccountFailure || sw.ToAccountID != "" {
		t.Fatalf("switch %+v", sw)
	}
	if r := e.observed("run_w"); r.Desired != "running" || e.count(`SELECT count(*) FROM limit_waits`) != 0 {
		t.Fatalf("the run was parked: %+v", r)
	}
	if len(e.failures) != 1 || e.failures[0].Reason != SwitchNoEligibleAccount || !e.failures[0].Held || e.failures[0].Switch == nil ||
		e.failures[0].Switch.State != SwitchFellBack {
		t.Fatalf("control events %+v", e.failures)
	}
}

// ADR-0111: failover off means no hold and no switch; control is told only.
func TestAccountFailureFailoverOffTellsOnly(t *testing.T) {
	e := newFailEnv(t)
	e.failoverOn = false
	e.running("run_w", "worker", 2)
	e.freport("run_w", "idle", 2, "account_on_hold", false)
	if e.failureHolds("acc_1") != 0 || e.switches("run_w") != 0 || e.count(`SELECT count(*) FROM limit_waits`) != 0 {
		t.Fatal("failover off held or moved")
	}
	if len(e.failures) != 1 || e.failures[0].Held || e.failures[0].Switch != nil || e.failures[0].Reason != SwitchFailoverOff {
		t.Fatalf("control events %+v", e.failures)
	}
	if r := e.observed("run_w"); r.Desired != "running" {
		t.Fatal("the run was stopped")
	}
}

// ADR-0111: a gateway run's StopFailure class is not about one of our accounts: nothing is held, moved or told.
func TestAccountFailureGatewayRunUntouched(t *testing.T) {
	e := newFailEnv(t)
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
		created_at, created_by, updated_at, observed_at) VALUES ('run_g', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'claude-code', ?, 'ses_g', 1,
		'running', 'running', ?, 0, 't', 0, 0)`, e.instance("run_g"), `{"gateway":{"kind":"harbor-pilot","project_id":"prj_web"},"prompt":"do the task"}`)
	e.freport("run_g", "idle", 1, "authentication_failed", false)
	if e.count(`SELECT count(*) FROM usage_limits`) != 0 || e.switches("run_g") != 0 || len(e.failures) != 0 {
		t.Fatalf("gateway run acted on: %d events", len(e.failures))
	}
	if r := e.observed("run_g"); r.Failure != "authentication_failed" || r.Desired != "running" {
		t.Fatalf("run %+v", r)
	}
}

// ADR-0111: a switch armed while the run was still busy is cancelled when the failure ends (the run started a new turn)
// before its idle point; the hold stays.
func TestAccountFailureClearedCancelsArmedSwitch(t *testing.T) {
	e := newFailEnv(t)
	e.running("run_w", "worker", 2)
	e.freport("run_w", "working", 2, "authentication_failed", false)
	if sw := e.switchOf("run_w"); sw.State != SwitchPending || !sw.ArmedUntil.Valid {
		t.Fatalf("switch %+v, want armed", sw)
	}
	e.freport("run_w", "working", 2, "", true)
	if sw := e.switchOf("run_w"); sw.State != SwitchCancelled || sw.Reason != SwitchFailureCleared {
		t.Fatalf("switch %+v, want cancelled", sw)
	}
	e.freport("run_w", "idle", 2, "", true)
	if r := e.observed("run_w"); r.Desired != "running" || e.count(`SELECT count(*) FROM limit_waits`) != 0 {
		t.Fatal("a cancelled switch parked the run")
	}
	if e.failureHolds("acc_1") != 1 {
		t.Fatal("the hold went with the switch")
	}
	// The armed deadline finds nothing to park.
	e.clk.Advance(switchArmMax)
	if n, err := e.svc.parkArmedRuns(e.ctx, e.clk.Now()); err != nil || n != 0 {
		t.Fatalf("parked %d %v", n, err)
	}
}

// ADR-0111: an armed account-failure switch that reaches its arm cap without an idle point parks the run, as a
// usage-limit switch does; a usage-limit report on the run doesn't cancel it.
func TestAccountFailureArmCapParks(t *testing.T) {
	e := newFailEnv(t)
	e.running("run_w", "worker", 2)
	e.freport("run_w", "working", 2, "oauth_org_not_allowed", false)
	e.clk.Advance(switchArmMax)
	if n, err := e.svc.parkArmedRuns(e.ctx, e.clk.Now()); err != nil || n != 1 {
		t.Fatalf("parked %d %v", n, err)
	}
	if sw := e.switchOf("run_w"); sw.State != SwitchParked {
		t.Fatalf("switch %+v", sw)
	}
}

// ADR-0111: the account-failure switch shares the daily switch budget with usage-limit switches: a spent budget falls
// back with budget_spent (the account is still held), and a 0 budget never moves.
func TestAccountFailureSwitchBudget(t *testing.T) {
	e := newFailEnv(t)
	e.budget = 1
	e.running("run_a", "worker", 2)
	e.armAndPark("run_a") // a usage-limit switch of run_a's instance uses the budget
	e.inst["run_b"] = e.instance("run_a")
	e.running("run_b", "worker", 2)
	e.freport("run_b", "idle", 2, "authentication_failed", false)
	if sw := e.switchOf("run_b"); sw.State != SwitchFellBack || sw.Reason != SwitchBudgetSpent {
		t.Fatalf("switch %+v, want budget_spent", sw)
	}
	if e.failureHolds("acc_1") != 1 || len(e.failures) != 1 || e.failures[0].Reason != SwitchBudgetSpent {
		t.Fatalf("hold %d events %+v", e.failureHolds("acc_1"), e.failures)
	}

	e2 := newFailEnv(t)
	e2.budget = 0
	e2.running("run_c", "worker", 2)
	e2.freport("run_c", "idle", 2, "authentication_failed", false)
	if sw := e2.switchOf("run_c"); sw.State != SwitchFellBack || sw.Reason != SwitchBudgetSpent {
		t.Fatalf("switch %+v", sw)
	}
	// The account-failure switch counts against the budget too.
	e3 := newFailEnv(t)
	e3.budget = 1
	e3.running("run_d", "worker", 2)
	e3.freport("run_d", "idle", 2, "authentication_failed", false)
	if used, err := e3.svc.s.R().CountAccountSwitchesSince(e3.ctx, db.CountAccountSwitchesSinceParams{SpaceID: "spc_a", InstanceID: e3.instance("run_d")}); err != nil || used != 1 {
		t.Fatalf("budget used %d %v", used, err)
	}
}

// ADR-0111: a control run is moved too; a kb run (never parked) isn't, and its account is still held.
func TestAccountFailureRunNotMovable(t *testing.T) {
	e := newFailEnv(t)
	e.running("run_k", "kb", 2)
	e.freport("run_k", "idle", 2, "authentication_failed", false)
	if e.switches("run_k") != 0 || e.failureHolds("acc_1") != 1 || len(e.failures) != 1 || e.failures[0].Reason != SwitchRunNotMovable {
		t.Fatalf("events %+v", e.failures)
	}
}

// ADR-0111: the hold ends when a run on the account that was never refused shows a turn finished with no failure (here
// and in another space, as evidence; ordered evidence: TestAccountWorksClearsOnOrderedEvidence), when the account's
// secret is rotated, and at the latest after AccountFailureHoldMax. The refused run's own turns never end it.
func TestAccountFailureHoldClears(t *testing.T) {
	e := newFailEnv(t)
	e.failoverOn = true
	e.failureHold("ulm_b", "spc_b", "acc_1", "authentication_failed")
	e.running("run_w", "worker", 2)
	e.freport("run_w", "working", 2, "authentication_failed", false) // armed, not parked: the run is busy
	e.freport("run_w", "working", 2, "", true)                       // a new turn started
	e.realTurn("run_w", "")                                          // and finished, then another
	e.nextTurnStarts("run_w")
	if e.failureHolds("acc_1") != 2 {
		t.Fatalf("holds %d, want 2: the refused run is no evidence", e.failureHolds("acc_1"))
	}
	e.running("run_v", "kb", 2)
	e.realTurn("run_v", "")
	e.nextTurnStarts("run_v")
	if e.failureHolds("acc_1") != 0 {
		t.Fatal("a clean turn left the account held")
	}
	if by := e.limitRow("ulm_b").ClearedBy; by != ClearedByEvidence {
		t.Fatalf("other space's hold cleared by %q", by)
	}

	// Secret rotation.
	e.hold("ulm_c", "spc_a", "acc_2", "", "billing_error", nil, nil)
	e.hold("ulm_d", "spc_a", "acc_2", "", proto.LimitFiveHour, dur(time.Hour), nil)
	if err := e.svc.AccountSecretRotated(e.ctx, "acc_2"); err != nil {
		t.Fatal(err)
	}
	if u := e.limitRow("ulm_c"); !u.ClearedAt.Valid || u.ClearedBy != ClearedBySecretRotated {
		t.Fatalf("hold %+v", u)
	}
	if u := e.limitRow("ulm_d"); u.ClearedAt.Valid {
		t.Fatal("a secret rotation cleared a usage-limit hold")
	}

	// Expiry.
	e.hold("ulm_e", "spc_a", "acc_3", "", "account_on_hold", nil, nil)
	e.exec(`UPDATE usage_limits SET seen_at = ? WHERE id = 'ulm_e'`, e.clk.Now().UnixMicro())
	if at, err := e.svc.NextHoldExpiry(e.ctx); err != nil || at.After(e.clk.Now().Add(AccountFailureHoldMax)) {
		t.Fatalf("next expiry %v %v", at, err)
	}
	e.clk.Advance(AccountFailureHoldMax - time.Minute)
	if _, err := e.svc.expireHolds(e.ctx, e.clk.Now()); err != nil || e.limitRow("ulm_e").ClearedAt.Valid {
		t.Fatalf("expired early: %v", err)
	}
	e.clk.Advance(2 * time.Minute)
	if _, err := e.svc.expireHolds(e.ctx, e.clk.Now()); err != nil || e.limitRow("ulm_e").ClearedBy != ClearedByExpiry {
		t.Fatalf("not expired: %v %+v", err, e.limitRow("ulm_e"))
	}
}

// ADR-0111: an operator can clear an account's failure holds by kind.
func TestAccountFailureOperatorClearsByKind(t *testing.T) {
	e := newFailEnv(t)
	e.hold("ulm_a", "spc_a", "acc_1", "", "authentication_failed", nil, nil)
	res, err := e.svc.ClearAccountUsageLimits(e.ctx, holdActor, "acc_1", "authentication_failed")
	if err != nil || len(res.Cleared) != 1 {
		t.Fatalf("clear %+v %v", res, err)
	}
}

// ADR-0111: overloaded and server_error hold nothing and move nothing. A run still idle at one retryAfter later gets one
// retry prompt (an idle-gated notice); an episode gets two, then the class coming back tells control once. A finished
// turn ends the episode.
func TestFailureRetryOverloaded(t *testing.T) {
	e := newFailEnv(t)
	e.running("run_w", "worker", 2)
	e.freport("run_w", "idle", 2, "overloaded", false)
	if e.count(`SELECT count(*) FROM usage_limits`) != 0 || e.switches("run_w") != 0 || len(e.failures) != 0 {
		t.Fatal("a transient class held or moved")
	}
	retries := func() int {
		return e.count(`SELECT count(*) FROM node_commands WHERE run_id = 'run_w' AND kind = ? AND payload_json LIKE '%temporary API error%'`, proto.CmdInput)
	}
	if at, err := e.svc.NextFailureRetry(e.ctx); err != nil || !at.Equal(e.clk.Now().Add(5*time.Minute)) {
		t.Fatalf("next retry %v %v", at, err)
	}
	if n, err := e.svc.FailureRetriesDue(e.ctx); err != nil || n != 0 || retries() != 0 {
		t.Fatalf("retried early %d %v", n, err)
	}
	e.clk.Advance(5 * time.Minute)
	if n, err := e.svc.FailureRetriesDue(e.ctx); err != nil || n != 1 || retries() != 1 {
		t.Fatalf("retry %d %v (%d)", n, err, retries())
	}
	if n, _ := e.svc.FailureRetriesDue(e.ctx); n != 0 || retries() != 1 {
		t.Fatal("one failure got two retries")
	}
	if at, _ := e.svc.NextFailureRetry(e.ctx); !at.IsZero() {
		t.Fatalf("next retry %v after the retry", at)
	}
	// The retry starts a turn that fails again: a second retry.
	e.freport("run_w", "working", 2, "", true)
	e.clk.Advance(time.Minute)
	e.freport("run_w", "idle", 2, "server_error", false)
	e.clk.Advance(5 * time.Minute)
	if n, _ := e.svc.FailureRetriesDue(e.ctx); n != 1 || retries() != 2 {
		t.Fatalf("second retry %d", retries())
	}
	if len(e.runFails) != 0 {
		t.Fatalf("control told early %+v", e.runFails)
	}
	// And fails a third time: control is told once, no third retry.
	e.freport("run_w", "working", 2, "", true)
	e.freport("run_w", "idle", 2, "overloaded", false)
	e.clk.Advance(time.Hour)
	if n, _ := e.svc.FailureRetriesDue(e.ctx); n != 0 || retries() != 2 {
		t.Fatal("a third retry")
	}
	if len(e.runFails) != 1 || e.runFails[0].Why != FailureRetriesExhausted || e.runFails[0].Retries != 2 || e.runFails[0].Class != "overloaded" ||
		e.runFails[0].Since.IsZero() {
		t.Fatalf("control events %+v", e.runFails)
	}
	if e.count(`SELECT count(*) FROM usage_limits`) != 0 || e.rawRun("run_w").LimitKind != "" {
		t.Fatal("exhausted retries held the account or limited the run")
	}
	// A finished turn ends the episode once the next turn starts: the next failure gets its retries again.
	e.freport("run_w", "working", 2, "", true)
	e.freport("run_w", "idle", 3, "", true)
	if r := e.rawRun("run_w"); r.FailureRetries == 0 {
		t.Fatal("the turn's own idle report ended the episode")
	}
	e.clk.Advance(cleanTurnSettle)
	e.freport("run_w", "working", 3, "", true)
	e.freport("run_w", "idle", 3, "", true)
	if r := e.rawRun("run_w"); r.FailureRetries != 0 || r.FailureSince.Valid {
		t.Fatalf("episode not reset: %+v", r)
	}
	e.freport("run_w", "idle", 3, "overloaded", false)
	e.clk.Advance(5 * time.Minute)
	if n, _ := e.svc.FailureRetriesDue(e.ctx); n != 1 {
		t.Fatal("a new episode got no retry")
	}
}

// ADR-0111: retries off (0), a busy run, and a run whose notice is refused (its terminal taken over) get no retry; a
// refused one starts its idle time again so the job doesn't spin.
func TestFailureRetrySkips(t *testing.T) {
	e := newFailEnv(t)
	e.retryAfter = 0
	e.running("run_w", "worker", 2)
	e.freport("run_w", "idle", 2, "overloaded", false)
	e.clk.Advance(time.Hour)
	if at, _ := e.svc.NextFailureRetry(e.ctx); !at.IsZero() {
		t.Fatal("retries off still scheduled")
	}
	if n, _ := e.svc.FailureRetriesDue(e.ctx); n != 0 {
		t.Fatal("retries off retried")
	}
	e.retryAfter = 5 * time.Minute
	e.exec(`INSERT INTO run_takeovers (id, run_id, space_id, holder, started_at, expires_at) VALUES ('tko_1', 'run_w', 'spc_a', 'usr_1', 0, ?)`,
		e.clk.Now().Add(time.Hour).UnixMicro())
	if n, err := e.svc.FailureRetriesDue(e.ctx); n != 0 || err != nil {
		t.Fatalf("taken over run retried %d %v", n, err)
	}
	if at, _ := e.svc.NextFailureRetry(e.ctx); !at.Equal(e.clk.Now().Add(5 * time.Minute)) {
		t.Fatalf("refused retry not deferred: %v", at)
	}
}

// ADR-0111: verification_required needs a person: control is told once per episode and nothing is held or moved.
func TestFailureVerificationRequiredTellsControl(t *testing.T) {
	e := newFailEnv(t)
	e.running("run_w", "worker", 2)
	e.freport("run_w", "idle", 2, "verification_required", false)
	e.freport("run_w", "idle", 2, "verification_required", false)
	if len(e.runFails) != 1 || e.runFails[0].Why != FailureNeedsPerson || e.runFails[0].Class != "verification_required" {
		t.Fatalf("control events %+v", e.runFails)
	}
	if e.count(`SELECT count(*) FROM usage_limits`) != 0 || e.switches("run_w") != 0 || len(e.failures) != 0 {
		t.Fatal("verification_required held or moved")
	}
}

// A class that arrives in a report that still says working, before the drain parks the run, is told as a run that comes
// back: the park follows with a later report.
func TestAccountFailureBeforeDrainPark(t *testing.T) {
	for _, c := range []struct {
		mode string
		want bool
	}{{DrainPark, true}, {DrainWait, false}} {
		t.Run(c.mode, func(t *testing.T) {
			e := newFailEnv(t)
			e.budget = -1 // no switch
			e.running("run_w", "worker", 2)
			e.freport("run_w", "working", 2, "", false)
			e.drain(c.mode)
			e.freport("run_w", "working", 2, "authentication_failed", false)
			if len(e.failures) != 1 || e.failures[0].DrainParks != c.want || e.stops("run_w") != 0 {
				t.Fatalf("told %+v, %d stops; want parks %v", e.failures, e.stops("run_w"), c.want)
			}
		})
	}
}

// A run that ends in the report that carries the class is told too, as a run that does not come back.
func TestAccountFailureOfRunEndingInSameReport(t *testing.T) {
	e := newFailEnv(t)
	e.budget = -1
	e.running("run_w", "worker", 2)
	e.drain(DrainPark)
	r := e.observed("run_w")
	if _, err := e.svc.applyReport(e.ctx, "nod_1", proto.RunReport{RunID: "run_w", SpaceID: "spc_a", Generation: 1, State: proto.RunExited, Reason: "exited",
		Status: "error", Turn: 3, SessionID: r.SessionID, Failure: "authentication_failed", ObservedAt: e.clk.Now()}); err != nil {
		t.Fatal(err)
	}
	if len(e.failures) != 1 || e.failures[0].Run.ID != "run_w" || e.failures[0].DrainParks {
		t.Fatalf("told %+v", e.failures)
	}
}

// The report that carries the failure class can also be the one that parks the run on a draining node: control is told
// after the park, so it sees that the run comes back.
func TestAccountFailureToldAfterDrainPark(t *testing.T) {
	e := newFailEnv(t)
	parked := false
	e.svc.opts.OnAccountFailureTx = func(ctx context.Context, tx *store.Tx, ev AccountFailureEvent) error {
		w, err := tx.Q.GetLimitWaitByRun(ctx, ev.Run.ID)
		parked = err == nil && w.State == WaitWaiting
		return nil
	}
	e.budget = -1 // no switch, so control is told at once
	e.running("run_w", "worker", 2)
	e.freport("run_w", "working", 2, "", false)
	e.drain(DrainPark)
	e.freport("run_w", "error", 3, "authentication_failed", false)
	if e.stops("run_w") != 1 || !parked {
		t.Fatalf("%d stops, parked when told: %v", e.stops("run_w"), parked)
	}
}
