package fleet

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Ordered evidence for ADR-0111 (PR review round 2). The runner advances a run's turn counter at every working-to-idle
// transition, a turn that stops with a StopFailure included, and the class reaches central over the hook bridge,
// separately from the status. These tests play turns as the runner reports them.

// realTurn plays one turn of run as the node reports it: working (the node clears a held class when a turn starts and
// repeats failure_cleared), a minute of work, then idle with the turn counter advanced. A class (if any) arrives in a
// report of its own after the idle one: the order the review found unsafe.
func (e *failEnv) realTurn(run, class string) {
	e.t.Helper()
	t := int(e.rawRun(run).Turn)
	e.freport(run, "working", t, "", true)
	e.clk.Advance(time.Minute)
	e.freport(run, "idle", t+1, "", true)
	if class != "" {
		e.freport(run, "idle", t+1, class, false)
	}
}

// nextTurnStarts sends the working report that starts run's next turn, a settle time after the last one ended.
func (e *failEnv) nextTurnStarts(run string) {
	e.t.Helper()
	e.clk.Advance(cleanTurnSettle)
	e.freport(run, "working", int(e.rawRun(run).Turn), "", true)
}

// runningOn seeds a live run on account like running does.
func (e *failEnv) runningOn(id, kind, account string, turn int) {
	e.t.Helper()
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
		created_at, created_by, updated_at, observed_at) VALUES (?, 'spc_a', 'nod_1', 1, ?, 'implementor', 'claude-code', ?, ?, ?, 'running', 'running', ?, 0, 't', 0, 0)`,
		id, kind, e.instance(id), "ses_"+id, turn, `{"account_ref":"`+account+`","prompt":"do the task","model":"m1"}`)
}

// failureHold opens an account-failure hold as openFailureHoldTx does.
func (e *failEnv) failureHold(id, space, account, class string) {
	e.t.Helper()
	e.hold(id, space, account, "", class, nil, nil)
	e.exec(`UPDATE usage_limits SET source = 'stop_failure', seen_at = ? WHERE id = ?`, e.clk.Now().UnixMicro(), id)
}

func (e *failEnv) retryPrompts(run string) int {
	return e.count(`SELECT count(*) FROM node_commands WHERE run_id = ? AND kind = ? AND payload_json LIKE '%temporary API error%'`, run, proto.CmdInput)
}

// Must-fix 1, the reviewer's scratch scenario: a run at overloaded whose retry turns fail again, the turn advancing as
// the runner does. Before the fix every failed retry turn reset the episode: 6 rounds sent 6 prompts and control heard
// nothing. Now the episode gets failureRetryMax prompts, control is told once, and the retries stop.
func TestFailureRetryCapWithAdvancingTurns(t *testing.T) {
	e := newFailEnv(t)
	e.running("run_w", "worker", 2)
	e.realTurn("run_w", "overloaded")
	// Each round: the retry job runs, and a prompt it typed starts a turn that fails again.
	sent := 0
	for range 6 {
		e.clk.Advance(5 * time.Minute)
		if _, err := e.svc.FailureRetriesDue(e.ctx); err != nil {
			t.Fatal(err)
		}
		if n := e.retryPrompts("run_w"); n != sent {
			sent = n
			e.realTurn("run_w", "overloaded")
		}
	}
	if n := e.retryPrompts("run_w"); n != failureRetryMax {
		t.Fatalf("%d retry prompts, want %d", n, failureRetryMax)
	}
	if len(e.runFails) != 1 || e.runFails[0].Why != FailureRetriesExhausted || e.runFails[0].Retries != failureRetryMax {
		t.Fatalf("control events %+v", e.runFails)
	}
	if r := e.rawRun("run_w"); r.FailureRetries != failureRetryMax || !r.FailureSince.Valid {
		t.Fatalf("episode %d retries, since %v", r.FailureRetries, r.FailureSince)
	}

	// A turn that finishes cleanly ends the episode, but only once the next turn starts a settle time later: its own
	// idle report proves nothing.
	e.realTurn("run_w", "")
	if r := e.rawRun("run_w"); r.FailureRetries == 0 {
		t.Fatal("the clean turn's own idle report ended the episode")
	}
	e.nextTurnStarts("run_w")
	if r := e.rawRun("run_w"); r.FailureRetries != 0 || r.FailureSince.Valid {
		t.Fatalf("episode not reset: %d %v", r.FailureRetries, r.FailureSince)
	}
	e.clk.Advance(time.Minute)
	e.freport("run_w", "idle", int(e.rawRun("run_w").Turn)+1, "", true)
	e.freport("run_w", "idle", int(e.rawRun("run_w").Turn), "server_error", false)
	e.clk.Advance(5 * time.Minute)
	if n, _ := e.svc.FailureRetriesDue(e.ctx); n != 1 {
		t.Fatal("a new episode got no retry")
	}
}

// A class that arrives late, after a notice already started the next turn (inside the settle time), is attributed by
// the node to the turn in progress: the failed turn before it is never taken for a clean one.
func TestFailureLateClassIsNotACleanTurn(t *testing.T) {
	e := newFailEnv(t)
	e.running("run_w", "worker", 2)
	e.realTurn("run_w", "overloaded")
	e.clk.Advance(5 * time.Minute)
	if n, _ := e.svc.FailureRetriesDue(e.ctx); n != 1 {
		t.Fatal("no first retry")
	}
	// The retry turn fails; its idle report arrives, a notice starts the next turn a second later, then the class.
	tn := int(e.rawRun("run_w").Turn)
	e.freport("run_w", "working", tn, "", true)
	e.clk.Advance(time.Minute)
	e.freport("run_w", "idle", tn+1, "", true)
	e.clk.Advance(time.Second)
	e.freport("run_w", "working", tn+1, "", true)
	e.freport("run_w", "working", tn+1, "overloaded", false)
	if r := e.rawRun("run_w"); r.FailureRetries != 1 || !r.FailureSince.Valid {
		t.Fatalf("a start inside the settle time reset the episode: %d %v", r.FailureRetries, r.FailureSince)
	}
}

// Must-fix 2, the reviewer's scratch scenario: run_x is refused, so acc_1 is held in its space and another space's
// hold exists too. run_w on acc_1 then starts a turn and reports idle at turn+1 before its class arrives: before the
// fix that idle report cleared every hold (1 -> 0, the other space's as evidence, never reopened). Now a turn's own
// idle report is never evidence, and run_w's later turns aren't either once it was refused.
func TestAccountFailureIdleBeforeClassKeepsHolds(t *testing.T) {
	e := newFailEnv(t)
	e.failureHold("ulm_b", "spc_b", "acc_1", "authentication_failed")
	e.running("run_x", "kb", 2) // a kb run is never moved: it stays on acc_1
	e.realTurn("run_x", "authentication_failed")
	if e.failureHolds("acc_1") != 2 {
		t.Fatalf("holds %d, want 2", e.failureHolds("acc_1"))
	}
	e.running("run_w", "kb", 2)
	tn := int(e.rawRun("run_w").Turn)
	e.freport("run_w", "working", tn, "", true)
	e.clk.Advance(time.Minute)
	e.freport("run_w", "idle", tn+1, "", true) // the failed turn's idle report, its class still on the way
	if e.failureHolds("acc_1") != 2 {
		t.Fatal("a failed turn's idle report cleared the holds")
	}
	e.freport("run_w", "idle", tn+1, "authentication_failed", false)
	// The hook of the next failure is lost: its turn looks clean. The refused run is no evidence about its account.
	e.realTurn("run_w", "")
	e.nextTurnStarts("run_w")
	e.realTurn("run_x", "")
	e.nextTurnStarts("run_x")
	if e.failureHolds("acc_1") != 2 {
		t.Fatal("a refused run's own turn cleared the holds")
	}
	if r := e.rawRun("run_w"); r.AccountRefused != 1 {
		t.Fatalf("run_w not marked refused: %+v", r.AccountRefused)
	}
}

// The evidence clauses, one at a time: each of them alone keeps a turn from counting as clean.
func TestCleanTurnEvidence(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ended := sql.NullInt64{Int64: now.Add(-cleanTurnSettle).UnixMicro(), Valid: true}
	base := func() (db.Run, proto.RunReport, string) {
		return db.Run{Status: "idle", Turn: 3, TurnEndedAt: ended}, proto.RunReport{State: proto.RunRunning, Status: "working", Turn: 3}, ""
	}
	if r, rep, f := base(); !cleanTurnEvidence(r, rep, f, now) {
		t.Fatal("the plain case is not evidence")
	}
	if r, rep, f := base(); func() bool { r.Status = "done"; return !cleanTurnEvidence(r, rep, f, now) }() {
		t.Fatal("done is an idle point too")
	}
	type mut = func(r *db.Run, rep *proto.RunReport, f *string)
	cases := map[string]mut{
		"report ends the run":    func(_ *db.Run, rep *proto.RunReport, _ *string) { rep.State = proto.RunExited },
		"report idle":            func(_ *db.Run, rep *proto.RunReport, _ *string) { rep.Status = "idle" },
		"background working":     func(_ *db.Run, rep *proto.RunReport, _ *string) { rep.StatusKind = proto.StatusKindBackground },
		"stored status working":  func(r *db.Run, _ *proto.RunReport, _ *string) { r.Status = "working" },
		"stored status blocked":  func(r *db.Run, _ *proto.RunReport, _ *string) { r.Status = "blocked" },
		"a turn passed unseen":   func(_ *db.Run, rep *proto.RunReport, _ *string) { rep.Turn = 4 },
		"no turn ended":          func(r *db.Run, _ *proto.RunReport, _ *string) { r.TurnEndedAt = sql.NullInt64{} },
		"inside the settle time": func(r *db.Run, _ *proto.RunReport, _ *string) { r.TurnEndedAt.Int64++ },
		"stored class":           func(r *db.Run, _ *proto.RunReport, _ *string) { r.Failure = "overloaded" },
		"stored limit":           func(r *db.Run, _ *proto.RunReport, _ *string) { r.LimitKind = proto.LimitFiveHour },
		"reported limit": func(_ *db.Run, rep *proto.RunReport, _ *string) {
			rep.Limit = &proto.RunLimit{Kind: proto.LimitFiveHour}
		},
		"reported class": func(_ *db.Run, _ *proto.RunReport, f *string) { *f = "billing_error" },
	}
	for name, mut := range cases {
		r, rep, f := base()
		mut(&r, &rep, &f)
		if cleanTurnEvidence(r, rep, f, now) {
			t.Errorf("%s: counted as a clean turn", name)
		}
	}
	if r, rep, f := base(); func() bool {
		rep.Limit = &proto.RunLimit{Kind: proto.LimitFiveHour, Cleared: true}
		return !cleanTurnEvidence(r, rep, f, now)
	}() {
		t.Error("a cleared limit is no limit")
	}
}

// The hold ends on ordered evidence from a run that was never refused: the next turn of a run on the account starts a
// settle time after a turn that carried no class. Its own space's hold names the run, another space's is evidence.
func TestAccountWorksClearsOnOrderedEvidence(t *testing.T) {
	e := newFailEnv(t)
	e.failureHold("ulm_a", "spc_a", "acc_1", "authentication_failed")
	e.failureHold("ulm_b", "spc_b", "acc_1", "billing_error")
	e.running("run_v", "kb", 2)
	e.realTurn("run_v", "")
	if e.failureHolds("acc_1") != 2 {
		t.Fatal("a turn's own idle report cleared the holds")
	}
	// A report that carries a class with the next turn's start is no evidence either.
	e.clk.Advance(cleanTurnSettle)
	e.freport("run_v", "working", int(e.rawRun("run_v").Turn), "overloaded", false)
	if e.failureHolds("acc_1") != 2 {
		t.Fatal("a start carrying a class cleared the holds")
	}
	e.clk.Advance(time.Minute)
	e.freport("run_v", "idle", int(e.rawRun("run_v").Turn)+1, "", true)
	e.realTurn("run_v", "")
	e.nextTurnStarts("run_v")
	if e.failureHolds("acc_1") != 0 {
		t.Fatalf("holds %d after ordered evidence", e.failureHolds("acc_1"))
	}
	if by := e.limitRow("ulm_a").ClearedBy; by != "run:run_v" {
		t.Fatalf("own space's hold cleared by %q", by)
	}
	if by := e.limitRow("ulm_b").ClearedBy; by != ClearedByEvidence {
		t.Fatalf("other space's hold cleared by %q", by)
	}
}

// widenedOf records the pool re-evaluations of e.
func widenedOf(e *failEnv) *[]PoolWidened {
	var out []PoolWidened
	e.svc.opts.OnPoolWidenedTx = func(_ context.Context, _ *store.Tx, ev PoolWidened) error {
		out = append(out, ev)
		return nil
	}
	return &out
}

// limitedOnAcc2 makes run_l, on acc_2, reach a seven-day limit while acc_1 is held and acc_3 unbound: no eligible
// account, so its switch falls back and it is kept alive.
func (e *failEnv) limitedOnAcc2() {
	e.t.Helper()
	e.runningOn("run_l", "worker", "acc_2", 2)
	e.report("run_l", "working", 2, e.limit(proto.LimitSevenDay, dur(48*time.Hour)))
	if sw := e.switchOf("run_l"); sw.State != SwitchFellBack || sw.Reason != SwitchNoEligibleAccount {
		e.t.Fatalf("switch %+v, want fell_back no_eligible_account", sw)
	}
}

// The account works again: the pools it is in are re-evaluated, so a run kept alive at its limit for want of an
// eligible account is moved to it.
func TestAccountWorksReevaluatesPool(t *testing.T) {
	e := newFailEnv(t)
	widened := widenedOf(e)
	e.failureHold("ulm_b", "spc_b", "acc_1", "authentication_failed")
	e.limitedOnAcc2()
	e.running("run_v", "kb", 2)
	e.realTurn("run_v", "")
	e.nextTurnStarts("run_v")
	if e.failureHolds("acc_1") != 0 {
		t.Fatal("hold not cleared")
	}
	if len(*widened) != 1 || len((*widened)[0].Armed) != 1 || (*widened)[0].Armed[0].ToAccountID != "acc_1" || (*widened)[0].Cause != PoolChangeHoldCleared {
		t.Fatalf("pool re-evaluations %+v", *widened)
	}
}

// Should-fix 3: a hold that expires frees its account like any clear: the pools it is in are re-evaluated.
func TestAccountFailureHoldExpiryReevaluatesPool(t *testing.T) {
	e := newFailEnv(t)
	widened := widenedOf(e)
	e.failureHold("ulm_b", "spc_b", "acc_1", "authentication_failed")
	e.limitedOnAcc2()
	e.clk.Advance(AccountFailureHoldMax)
	if n, err := e.svc.expireHolds(e.ctx, e.clk.Now()); err != nil || n != 1 {
		t.Fatalf("expired %d %v", n, err)
	}
	if len(*widened) != 1 || len((*widened)[0].Armed) != 1 || (*widened)[0].Armed[0].ToAccountID != "acc_1" {
		t.Fatalf("pool re-evaluations %+v", *widened)
	}
}

// Should-fix 5: a run moved off a refused account that found no account at its resume waits; an account that joins its
// pool afterwards wakes it, as it does a usage-limit wait, and it resumes there.
func TestPoolWidenedWakesAccountFailureWait(t *testing.T) {
	e := newFailEnv(t)
	widened := widenedOf(e)
	e.running("run_w", "worker", 2)
	e.freport("run_w", "idle", 2, "authentication_failed", false)
	if w := e.waitOf("run_w"); w.Cause != WaitCauseAccountFailure || w.SwitchToAccountID != "acc_2" {
		t.Fatalf("wait %+v", w)
	}
	e.hold("ulm_2", "spc_c", "acc_2", "", proto.LimitSevenDay, dur(48*time.Hour), nil)
	e.endRun("run_w", proto.RunExited, "stopped", 2)
	e.clk.Advance(limitRetrySoon)
	if n := e.due(); n != 0 {
		t.Fatalf("resumed %d with no account left", n)
	}
	w := e.waitOf("run_w")
	if w.State != WaitWaiting || w.SwitchToAccountID != "" || w.ResumeAt <= e.clk.Now().UnixMicro() {
		t.Fatalf("wait %+v, want waiting with no target", w)
	}
	e.exec(`INSERT INTO space_accounts (space_id, account_id, harness, created_at, created_by) VALUES ('spc_a', 'acc_3', 'claude-code', 2, 't')`)
	e.svc.PoolChanged(e.ctx, PoolChangeBindings, "spc_a")
	if len(*widened) != 1 || len((*widened)[0].Woken) != 1 || (*widened)[0].Woken[0].ID != w.ID {
		t.Fatalf("pool re-evaluations %+v", *widened)
	}
	if n := e.due(); n != 1 {
		t.Fatalf("resumed %d", n)
	}
	if newID, p := e.launchOf(e.instance("run_w")); newID == "run_w" || p.AccountRef != "acc_3" {
		t.Fatalf("resume %s %+v", newID, p)
	}
}

// The refused account anchors the pool's order: in a space with no default account the switch still finds the pool's
// next account. The hold publishes usage_limit.reached.
func TestAccountFailureSwitchAnchorsOnRefusedAccount(t *testing.T) {
	e := newFailEnv(t)
	e.exec(`UPDATE space_accounts SET is_default = 0 WHERE space_id = 'spc_a'`)
	e.running("run_n", "worker", 2)
	e.freport("run_n", "working", 2, "authentication_failed", false)
	if sw := e.switchOf("run_n"); sw.State != SwitchPending || sw.ToAccountID != "acc_2" {
		t.Fatalf("switch %+v", sw)
	}
	if n := e.count(`SELECT count(*) FROM event_outbox WHERE subject LIKE '%.fleet.usage_limit.reached' AND json_extract(payload_json, '$.account_id') = 'acc_1'`); n != 1 {
		t.Fatalf("%d usage_limit.reached events", n)
	}
}

// A run busy at its transient class, or at a usage limit, or not live and wanted, gets no retry prompt.
func TestFailureRetryGuards(t *testing.T) {
	ok := db.Run{Status: "idle", Desired: "running", Observed: proto.RunRunning}
	if !failureRetryable(ok) {
		t.Fatal("an idle live run is not retryable")
	}
	for name, mut := range map[string]func(*db.Run){
		"working":  func(r *db.Run) { r.Status = "working" },
		"stopped":  func(r *db.Run) { r.Desired = "stopped" },
		"ended":    func(r *db.Run) { r.Observed = proto.RunExited },
		"at limit": func(r *db.Run) { r.LimitKind = proto.LimitFiveHour },
	} {
		r := ok
		mut(&r)
		if failureRetryable(r) {
			t.Errorf("%s: retryable", name)
		}
	}
	e := newFailEnv(t)
	e.running("run_w", "worker", 2)
	e.freport("run_w", "working", 2, "overloaded", false) // the class while the turn still works
	e.clk.Advance(time.Hour)
	if at, _ := e.svc.NextFailureRetry(e.ctx); !at.IsZero() {
		t.Fatalf("a busy run is due at %v", at)
	}
	if n, err := e.svc.FailureRetriesDue(e.ctx); n != 0 || err != nil || e.retryPrompts("run_w") != 0 {
		t.Fatalf("a busy run got a retry: %d %v", n, err)
	}
}
