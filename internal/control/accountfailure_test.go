package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/eventbus"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

func (e *peopleEnv) accountFailure(ev fleet.AccountFailureEvent) {
	e.t.Helper()
	if err := e.s.W().TxNamed(e.ctx, "account-failure", func(tx *store.Tx) error { return e.sv.OnAccountFailureTx(e.ctx, tx, ev) }); err != nil {
		e.t.Fatal(err)
	}
}

func (e *peopleEnv) runFailure(ev fleet.RunFailureEvent) {
	e.t.Helper()
	if err := e.s.W().TxNamed(e.ctx, "run-failure", func(tx *store.Tx) error { return e.sv.OnRunFailureTx(e.ctx, tx, ev) }); err != nil {
		e.t.Fatal(err)
	}
}

func (e *peopleEnv) failureNotices(spaceID string) []*human.Action {
	e.t.Helper()
	l, err := e.human.List(e.ctx, spaceID, human.ListFilter{})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []*human.Action
	for _, a := range l {
		if strings.HasPrefix(a.DedupKey, "account-failure:") {
			out = append(out, a)
		}
	}
	return out
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

// ADR-0111: a refused run that is being moved is not announced yet (its resume is); one that stays is announced once,
// naming the class and why it stays, and with the account held and no account to move to, the space's people get one
// informational action per account, class and day, saying when the hold ends on its own. Failover off tells control
// only; control's own refusal is told to the people, never to control. No secret or error text is in any of it.
func TestAccountFailureNotices(t *testing.T) {
	e := newPeopleEnv(t)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	run := func(id, kind string) *fleet.Run {
		return &fleet.Run{ID: id, SpaceID: "spc_a", Kind: kind, Role: "implementor", Observed: "running"}
	}
	ends := e.clk.Now().Add(fleet.AccountFailureHoldMax)

	e.accountFailure(fleet.AccountFailureEvent{Run: run("run_1", "worker"), Class: "authentication_failed", AccountID: "acc_1", Held: true, HoldEndsAt: ends,
		Switch: &fleet.AccountSwitch{ID: "asw_1", State: fleet.SwitchPending}})
	if n := len(e.controlBodies("spc_a")); n != 0 || len(e.failureNotices("spc_a")) != 0 {
		t.Fatalf("an armed move was announced (%d)", n)
	}

	ev := fleet.AccountFailureEvent{Run: run("run_2", "worker"), Class: "authentication_failed", AccountID: "acc_1", Held: true, HoldEndsAt: ends,
		Switch: &fleet.AccountSwitch{ID: "asw_2", State: fleet.SwitchFellBack}, Reason: fleet.SwitchNoEligibleAccount}
	e.accountFailure(ev)
	e.accountFailure(ev)
	got := e.controlBodies("spc_a")
	if len(got) != 1 || !containsAll(got[0], "run_2", `account "one"`, "authentication_failed", "no other account of its pool", ends.Format(time.RFC3339)) {
		t.Fatalf("control messages %q", got)
	}
	notices := e.failureNotices("spc_a")
	if len(notices) != 1 || !containsAll(notices[0].Title, `"one"`, "authentication_failed") ||
		!containsAll(notices[0].Body, "expires on its own at "+ends.Format(time.RFC3339), "rotating its secret ends the hold") {
		t.Fatalf("people notices %+v", notices)
	}

	e.accountFailure(fleet.AccountFailureEvent{Run: run("run_3", "worker"), Class: "billing_error", AccountID: "acc_2", Reason: fleet.SwitchFailoverOff})
	got = e.controlBodies("spc_a")
	if len(got) != 2 || !containsAll(got[1], "run_3", "failover is off", "The account is not held") {
		t.Fatalf("control messages %q", got)
	}
	if len(e.failureNotices("spc_a")) != 1 {
		t.Fatal("failover off told the people")
	}

	// A run its draining node will park comes back by itself, although it has no wait yet.
	e.accountFailure(fleet.AccountFailureEvent{Run: run("run_4", "worker"), Class: "billing_error", AccountID: "acc_2", Reason: fleet.SwitchFailoverOff,
		DrainParks: true})
	if got = e.controlBodies("spc_a"); len(got) != 3 || !containsAll(got[2], "run_4", "restarts this run by itself", "don't relaunch or reassign", "If the drain is lifted") {
		t.Fatalf("control messages %q", got)
	}

	e.accountFailure(fleet.AccountFailureEvent{Run: run("run_c", "control"), Class: "account_on_hold", AccountID: "acc_2", Held: true, HoldEndsAt: ends,
		Reason: fleet.SwitchNoEligibleAccount})
	if len(e.controlBodies("spc_a")) != 3 || len(e.failureNotices("spc_a")) != 2 {
		t.Fatalf("control's own refusal: %d messages, %d notices", len(e.controlBodies("spc_a")), len(e.failureNotices("spc_a")))
	}
}

// ADR-0111: the move of a refused run is told once, at its resume, naming the class and both accounts.
func TestAccountFailureMoveNotice(t *testing.T) {
	e := newPeopleEnv(t)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	sw := &fleet.AccountSwitch{ID: "asw_1", Cause: fleet.SwitchCauseAccountFailure, LimitKind: "authentication_failed", FromAccountID: "acc_1", ToAccountID: "acc_2"}
	w := fleet.LimitWait{ID: "w1", SpaceID: "spc_a", RunID: "run_w1", RunKind: "worker", Role: "implementor", Harness: "claude-code",
		Cause: fleet.WaitCauseAccountFailure, ResumeAt: e.clk.Now(), CreatedAt: e.clk.Now()}
	for _, ev := range []fleet.LimitWaitEvent{{Change: fleet.LimitWaitParked, Switch: sw}, {Change: fleet.LimitWaitResumed, NewRunID: "run_new", Switch: sw},
		{Change: fleet.LimitWaitResumed, NewRunID: "run_new", Switch: sw}} {
		ev.Wait = w
		if err := e.s.W().TxNamed(e.ctx, "wait", func(tx *store.Tx) error { return e.sv.OnLimitWaitTx(e.ctx, tx, ev) }); err != nil {
			t.Fatal(err)
		}
	}
	got := e.controlBodies("spc_a")
	if len(got) != 1 || !containsAll(got[0], "run_w1", `account "one"`, "authentication_failed", "run run_new on account \"two\"", "asw_1") {
		t.Fatalf("messages %q", got)
	}
}

// ADR-0111: retries that ran out and a class that needs a person are each told once.
func TestRunFailureNotices(t *testing.T) {
	e := newPeopleEnv(t)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	r := &fleet.Run{ID: "run_1", SpaceID: "spc_a", Kind: "worker", Role: "implementor", Turn: 3}
	since := e.clk.Now().Add(-20 * time.Minute)
	ev := fleet.RunFailureEvent{Run: r, Class: "overloaded", Why: fleet.FailureRetriesExhausted, Retries: 2, Since: since}
	e.runFailure(ev)
	e.runFailure(ev)
	e.runFailure(fleet.RunFailureEvent{Run: r, Class: "verification_required", Why: fleet.FailureNeedsPerson})
	e.runFailure(fleet.RunFailureEvent{Run: &fleet.Run{ID: "run_c", SpaceID: "spc_a", Kind: "control"}, Class: "overloaded", Why: fleet.FailureRetriesExhausted})
	got := e.controlBodies("spc_a")
	if len(got) != 2 || !containsAll(got[0], "run_1", "overloaded", "2 retry prompt", since.Format(time.RFC3339), "not held") ||
		!containsAll(got[1], "run_1", "verification_required", "only a person") {
		t.Fatalf("messages %q", got)
	}
}

// ADR-0128, fleet and control together: a run that stays stopped at an error is told to control once, with the real
// message, and neither the job's next round nor a restarted central tells it again. This holds the message's key and the
// one the query looks for together.
func TestUncontinuedRunNotice(t *testing.T) {
	var e *peopleEnv
	opts := fleet.Options{OnRunFailureTx: func(ctx context.Context, tx *store.Tx, ev fleet.RunFailureEvent) error {
		return e.sv.OnRunFailureTx(ctx, tx, ev)
	}}
	e = newPeopleEnvOpts(t, opts)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, failure, turn, turn_ended_at,
		launch_json, created_at, created_by, updated_at) VALUES ('run_1', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'claude-code', 'ins_1', 'running',
		'running', 'error', 'invalid_request', 3, ?, '{}', 0, 't', 0)`, e.clk.Now().UnixMicro())
	e.clk.Advance(time.Hour)
	for i := range 3 {
		svc := e.sv.fl
		if i == 2 { // a new process on the same database
			svc = fleet.New(e.s, nil, e.aw, eventbus.New(), e.ch, withClock(opts, e.clk))
		}
		want := 0
		if i == 0 {
			want = 1
		}
		if n, err := svc.UncontinuedRunsDue(e.ctx); err != nil || n != want {
			t.Fatalf("round %d told %d (%v), want %d", i, n, err, want)
		}
		if at, err := svc.NextUncontinuedRun(e.ctx); err != nil || !at.IsZero() {
			t.Fatalf("round %d: next at %v (%v)", i, at, err)
		}
	}
	got := e.controlBodies("spc_a")
	if len(got) != 1 || !containsAll(got[0], "run_1", "invalid_request", "will not continue it", "not one it retries") {
		t.Fatalf("messages %q", got)
	}
	// The other reasons, and an old agent's refusal.
	r := &fleet.Run{ID: "run_2", SpaceID: "spc_a", Kind: "worker", Role: "implementor"}
	for i, tc := range []struct {
		ev    fleet.RunFailureEvent
		parts []string
	}{
		{fleet.RunFailureEvent{Class: "server_error", Why: fleet.FailureRetryRefused, Refused: 3, Refusal: proto.RefusedBusy},
			[]string{"refused the retry prompt 3 time(s)", proto.RefusedBusy, "agent older"}},
		{fleet.RunFailureEvent{Class: "server_error", Why: fleet.FailureRetryNoEffect}, []string{"no new turn started"}},
		{fleet.RunFailureEvent{Class: "overloaded", Why: fleet.FailureRetriesOff}, []string{"retries of temporary API errors are off"}},
		{fleet.RunFailureEvent{Why: fleet.FailureNotRetried}, []string{"no StopFailure class was reported"}},
	} {
		r.Turn = int64(i + 1)
		tc.ev.Run, tc.ev.Since = r, e.clk.Now()
		e.runFailure(tc.ev)
		e.runFailure(tc.ev)
		if got := e.controlBodies("spc_a"); len(got) != i+2 || !containsAll(got[i+1], tc.parts...) {
			t.Fatalf("%s: %q", tc.ev.Why, got)
		}
	}
}

// ADR-0128: the operators are told once per stopped turn that control's own run stays stopped, at an error or at its
// sign-in prompt, also after a restart of central. A dialog is not announced, and neither is a run whose account notice
// already told them.
func TestStoppedControlRunTellsOperators(t *testing.T) {
	var e *peopleEnv
	opts := fleet.Options{OnRunFailureTx: func(ctx context.Context, tx *store.Tx, ev fleet.RunFailureEvent) error {
		return e.sv.OnRunFailureTx(ctx, tx, ev)
	}}
	e = newPeopleEnvOpts(t, opts)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	run := func(id, status, kind, failure string, retries int) {
		t.Helper()
		space := "spc_" + id // a space has one live control
		e.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at)
			SELECT ?, ?, ?, node_id, state, workdir, 0, 't', 0 FROM spaces WHERE id = 'spc_a'`, space, space, space)
		var failureAt any
		if failure != "" {
			failureAt = e.clk.Now().UnixMicro()
		}
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, status_kind, failure,
			failure_at, failure_retries, turn, turn_ended_at, launch_json, created_at, created_by, updated_at) VALUES (?, ?, 'nod_1', 1, 'control',
			'control', 'claude-code', 'ins_' || ?, 'running', 'running', ?, ?, ?, ?, ?, 3, ?, '{}', 0, 't', 0)`, id, space, id, status, kind, failure, failureAt,
			retries, e.clk.Now().UnixMicro())
	}
	run("run_err", "error", "", "invalid_request", 0)
	run("run_auth", "blocked", "auth", "", 0)
	run("run_spent", "error", "", "overloaded", 2) // told when the class came back, not by the job
	run("run_dialog", "blocked", "dialog", "", 0)
	run("run_perm", "blocked", "permission", "", 0)
	run("run_idle", "done", "", "overloaded", 1)
	run("run_people", "blocked", "auth", "authentication_failed", 0)
	e.exec(`INSERT INTO pool_exhausted_notices (space_id, dedup_key, wait_id, title, body, created_at, expires_at)
		VALUES ('spc_run_people', 'account-failure:spc_run_people:acc_1:authentication_failed:20260101', 'run_people', 't', 'b', ?, ?)`,
		e.clk.Now().UnixMicro(), e.clk.Now().Add(48*time.Hour).UnixMicro())
	// The normal path: the account's people notice is raised right away, and the operators are not told twice.
	run("run_raised", "blocked", "auth", "authentication_failed", 0)
	e.accountFailure(fleet.AccountFailureEvent{Run: &fleet.Run{ID: "run_raised", SpaceID: "spc_run_raised", Kind: "control", Turn: 3},
		Class: "authentication_failed", AccountID: "acc_1", Held: true, HoldEndsAt: e.clk.Now().Add(fleet.AccountFailureHoldMax),
		Reason: fleet.SwitchNoEligibleAccount})
	if len(e.failureNotices("spc_run_raised")) != 1 {
		t.Fatal("no people notice was raised")
	}
	// A people notice still pending from before this failure doesn't stand for it.
	run("run_stale", "error", "", "authentication_failed", 0)
	e.exec(`INSERT INTO pool_exhausted_notices (space_id, dedup_key, wait_id, title, body, created_at, expires_at)
		VALUES ('spc_run_stale', 'account-failure:spc_run_stale:acc_1:authentication_failed:20251231', 'run_stale', 't', 'b', ?, ?)`,
		e.clk.Now().Add(-time.Hour).UnixMicro(), e.clk.Now().Add(48*time.Hour).UnixMicro())
	e.clk.Advance(time.Hour)
	for i := range 3 {
		svc := e.sv.fl
		if i == 2 { // a new process on the same database
			svc = fleet.New(e.s, nil, e.aw, eventbus.New(), e.ch, withClock(opts, e.clk))
		}
		want := 0
		if i == 0 {
			want = 3
		}
		if n, err := svc.UncontinuedRunsDue(e.ctx); err != nil || n != want {
			t.Fatalf("round %d told %d (%v), want %d", i, n, err, want)
		}
		if at, err := svc.NextUncontinuedRun(e.ctx); err != nil || !at.IsZero() {
			t.Fatalf("round %d: next at %v (%v)", i, at, err)
		}
	}
	if got := e.controlBodies("spc_run_err"); len(got) != 0 {
		t.Fatalf("control was told about itself: %q", got)
	}
	// The retries that ran out are told where the class is stored; an event of a turn already told sends nothing more.
	spent := fleet.RunFailureEvent{Run: &fleet.Run{ID: "run_spent", SpaceID: "spc_run_spent", Kind: "control", Turn: 3}, Class: "overloaded",
		Why: fleet.FailureRetriesExhausted, Retries: 2}
	e.runFailure(spent)
	e.runFailure(spent)
	e.runFailure(fleet.RunFailureEvent{Run: &fleet.Run{ID: "run_err", SpaceID: "spc_run_err", Kind: "control", Turn: 3}, Why: fleet.FailureNeedsPerson})
	var got []string
	rows, err := e.s.ReadDB().QueryContext(e.ctx, `SELECT body FROM messages WHERE to_kind = 'operators' ORDER BY body`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		got = append(got, b)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || !containsAll(got[0], "run_auth", "sign-in prompt", "terminal then continues it") ||
		!containsAll(got[1], "run_err", "invalid_request", "not one it retries") || !containsAll(got[2], "run_spent", "after 2 retry prompt") ||
		!containsAll(got[3], "run_stale", "authentication_failed") {
		t.Fatalf("messages %q", got)
	}
}

// A failure class that arrives after a drain or a restart parked the run: control is not told that it stays idle, nor
// to relaunch it.
func TestAccountFailureOfParkedRun(t *testing.T) {
	e := newPeopleEnv(t)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at,
		created_by, updated_at) VALUES ('run_1', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'claude-code', 'ins_1', 'stopped', 'exited', '{}', 0, 't', 0)`)
	e.exec(`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, cause, state,
		resume_at, created_at, updated_at) VALUES ('lw_1', 'spc_a', 'run_1', 'worker', 'implementor', 'nod_1', 'ins_1', 'claude-code', '{}',
		?, 'waiting', 0, 0, 0)`, fleet.WaitCausePlannedRestart)
	e.accountFailure(fleet.AccountFailureEvent{Run: &fleet.Run{ID: "run_1", SpaceID: "spc_a", Kind: "worker", Role: "implementor"},
		Class: "authentication_failed", AccountID: "acc_1", Reason: fleet.SwitchRunNotMovable})
	got := e.controlBodies("spc_a")
	if len(got) != 1 || !containsAll(got[0], "run_1", "authentication_failed", "by itself", "don't relaunch") ||
		strings.Contains(got[0], "stays idle") || strings.Contains(got[0], "message or relaunch") {
		t.Fatalf("control messages %q", got)
	}
}
