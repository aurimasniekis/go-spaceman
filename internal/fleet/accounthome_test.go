package fleet

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// ADR-0118: a run on a stand-in account that failover chose at its launch (no switch row) goes home like one a
// usage-limit switch moved.

// newHomeEnv is backEnv with central's account resolution: acc_1 is the space default (home), acc_2 the stand-in.
func newHomeEnv(t *testing.T) *backEnv {
	t.Helper()
	e := newBackEnv(t)
	e.svc.opts.ResolveAccount = accounts.Resolve
	return e
}

var autostartActor = audit.Actor{Type: audit.ActorSystem, ID: "control-autostart"}

// failedOverControl launches control while acc_1 is held (reset in 3 h), as the auto-start does with the last run's
// account acc_1: failover puts it on acc_2, with no account switch. It returns the run, live and idle after a turn.
func (e *backEnv) failedOverControl() string {
	e.t.Helper()
	e.hold("ulm_home", "spc_a", "acc_1", "", proto.LimitFiveHour, dur(3*time.Hour), nil)
	r, err := e.svc.LaunchRun(e.ctx, autostartActor, "spc_a", LaunchInput{Kind: "control", Role: "control", Harness: "claude-code", Prompt: "go",
		AccountRef: "acc_1", RequirePoolMember: true})
	if err != nil {
		e.t.Fatal(err)
	}
	if r.Launch.AccountRef != "acc_2" {
		e.t.Fatalf("control launched on %q, want the stand-in acc_2", r.Launch.AccountRef)
	}
	e.inst[r.ID] = r.InstanceID
	e.exec(`UPDATE runs SET observed = 'running', session_id = 'ses_ctl' WHERE id = ?`, r.ID)
	e.report(r.ID, "working", 0, nil)
	e.report(r.ID, "idle", 1, nil)
	if n := e.count(`SELECT count(*) FROM account_switches`); n != 0 {
		e.t.Fatalf("%d switches, want none (failover at launch)", n)
	}
	return r.ID
}

// Regression (operator report 2026-12-04): an idle control that failover put on the stand-in at its launch goes back
// to the default account at its next idle point after the reset, and the job finds it too.
func TestSwitchBackOfControlFailedOverAtLaunch(t *testing.T) {
	t.Run("idle point", func(t *testing.T) {
		e := newHomeEnv(t)
		run := e.failedOverControl()
		e.report(run, "working", 1, nil)
		e.report(run, "idle", 2, nil)
		if n := e.backs(run); n != 0 {
			t.Fatalf("switched back before the reset: %d", n)
		}
		e.afterReset()
		e.report(run, "working", 2, nil)
		e.report(run, "idle", 3, nil)
		sw := e.switchOf(run)
		if sw.Cause != SwitchCauseSwitchBack || sw.State != SwitchParked || sw.FromAccountID != "acc_2" || sw.ToAccountID != "acc_1" {
			t.Fatalf("switch-back %+v", sw)
		}
		e.endRun(run, proto.RunExited, "stopped", 3)
		e.clk.Advance(limitRetrySoon)
		if n := e.due(); n != 1 {
			t.Fatalf("resumed %d", n)
		}
		home, p := e.launchOf(e.instance(run))
		if home == run || p.AccountRef != "acc_1" || !p.Resume || p.SessionID != "ses_ctl" {
			t.Fatalf("switch-back launch %s %+v", home, p)
		}
		// Home: nothing more to do.
		e.exec(`UPDATE runs SET observed = 'running' WHERE id = ?`, home)
		e.report(home, "working", 0, nil)
		e.report(home, "idle", 1, nil)
		e.clk.Advance(switchBackRecheck)
		e.due()
		if n := e.backs(home); n != 0 {
			t.Fatalf("a run at home was switched again: %d", n)
		}
	})
	t.Run("job", func(t *testing.T) {
		e := newHomeEnv(t)
		run := e.failedOverControl()
		e.afterReset()
		e.due()
		if sw := e.switchOf(run); sw.Cause != SwitchCauseSwitchBack || sw.ToAccountID != "acc_1" {
			t.Fatalf("switch-back %+v", sw)
		}
	})
	t.Run("off", func(t *testing.T) {
		e := newHomeEnv(t)
		e.back = false
		run := e.failedOverControl()
		e.afterReset()
		e.report(run, "working", 1, nil)
		e.report(run, "idle", 2, nil)
		e.due()
		if n := e.backs(run); n != 0 {
			t.Fatalf("switched back with the setting off: %d", n)
		}
	})
}

// A plain usage-limit resume (no switch) of a run on a stand-in goes home when home can take it; a switch-back that fell
// back does not (ADR-0105 decision 5).
func TestWaitLaunchReturnsHome(t *testing.T) {
	for _, c := range []struct {
		cause, to string
		want      bool
	}{{"", "", true}, {WaitCauseRestart, "", true}, {WaitCauseAccountFailure, "", true}, {"", "acc_2", false},
		{WaitCauseSwitchBack, "acc_1", false}, {WaitCauseSwitchBack, "", false}} {
		w := waitRow(c.cause, c.to)
		in, err := waitLaunch(w, false)
		if err != nil {
			t.Fatal(err)
		}
		if in.ReturnHome != c.want {
			t.Errorf("cause %q to %q: ReturnHome %v, want %v", c.cause, c.to, in.ReturnHome, c.want)
		}
	}
}

// An agent restart's resume of a control on the stand-in starts on home once home has reset.
func TestRestartResumeGoesHome(t *testing.T) {
	e := newHomeEnv(t)
	run := e.failedOverControl()
	e.afterReset()
	e.exec(`UPDATE usage_limits SET cleared_at = ?`, e.clk.Now().UnixMicro())
	w := waitRow(WaitCauseRestart, "")
	w.InstanceID, w.RunKind, w.Role, w.LaunchJson = e.instance(run), "control", "control", `{"account_ref":"acc_2","prompt":"go"}`
	in, _ := waitLaunch(w, false)
	e.exec(`UPDATE runs SET observed = 'exited', desired = 'stopped' WHERE id = ?`, run)
	r, err := e.svc.LaunchRun(e.ctx, LimitWaitActor, "spc_a", in)
	if err != nil {
		t.Fatal(err)
	}
	if r.Launch.AccountRef != "acc_1" {
		t.Fatalf("resumed on %q, want home acc_1", r.Launch.AccountRef)
	}
}

func waitRow(cause, to string) db.LimitWait {
	return db.LimitWait{ID: "lmw_1", Cause: cause, SwitchToAccountID: to, LaunchJson: `{"account_ref":"acc_2","prompt":"go"}`, RunKind: "control",
		Role: "control", Harness: "claude-code", InstanceID: "ins_x", SessionID: "ses_ctl"}
}

// homeAccount's evidence and where its walk stops.
func TestHomeAccount(t *testing.T) {
	e := newHomeEnv(t)
	seed := func(id, inst, account, createdBy, manifest string, at time.Duration) {
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
			manifest_json, created_at, created_by, updated_at, observed_at) VALUES (?, 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', ?, 's', 1,
			'stopped', 'exited', ?, ?, ?, ?, 0, 0)`, id, inst, `{"account_ref":"`+account+`"}`, manifest, e.us(at), createdBy)
	}
	fo := `{"account_failover":{"from":"acc_1","to":"acc_2","reason":"usage_limit"}}`
	home := func(inst, current string) string {
		t.Helper()
		h, err := homeAccount(e.ctx, e.s.R(), "spc_a", inst, current)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	// Evidence on an older run, carried by SpaceMan's own relaunches.
	seed("run_a1", "ins_a", "acc_2", "system:usage-limit", fo, 1*time.Minute)
	seed("run_a2", "ins_a", "acc_2", "system:control-supervisor", "{}", 2*time.Minute)
	seed("run_a3", "ins_a", "acc_2", "system:control-autostart", "{}", 3*time.Minute)
	if h := home("ins_a", "acc_2"); h != "acc_1" {
		t.Errorf("relaunched stand-in: home %q, want acc_1", h)
	}
	if h := home("ins_a", "acc_1"); h != "" {
		t.Errorf("another current account: home %q, want none", h)
	}
	// A person's launch on the stand-in in between: its account was chosen.
	seed("run_b1", "ins_b", "acc_2", "system:usage-limit", fo, 1*time.Minute)
	seed("run_b2", "ins_b", "acc_2", "user:usr_op", "{}", 2*time.Minute)
	if h := home("ins_b", "acc_2"); h != "" {
		t.Errorf("operator-chosen account: home %q, want none", h)
	}
	// A run on another account in between ends the walk with no home: the move onto acc_2 may be a choice, and a
	// person's launch on acc_2 since is one (ADR-0122: only an instance SpaceMan launched on acc_2 from its first run
	// has the default as home).
	seed("run_c1", "ins_c", "acc_2", "system:usage-limit", fo, 1*time.Minute)
	seed("run_c2", "ins_c", "acc_1", "system:usage-limit", "{}", 2*time.Minute)
	seed("run_c3", "ins_c", "acc_2", "system:control-supervisor", "{}", 3*time.Minute)
	if h := home("ins_c", "acc_2"); h != "" {
		t.Errorf("moved with no record: home %q, want none", h)
	}
	seed("run_c4", "ins_c", "acc_2", "user:usr_op", "{}", 4*time.Minute)
	if h := home("ins_c", "acc_2"); h != "" {
		t.Errorf("chosen since: home %q, want none", h)
	}
	// An instance never on the account says nothing about it.
	if h := home("ins_c", "acc_3"); h != "" {
		t.Errorf("not on acc_3: home %q, want none", h)
	}
	// Carried forward from the instance's first run, which SpaceMan launched on acc_2 by itself (no record): the default.
	seed("run_n1", "ins_n", "acc_2", "system:control-autostart", "{}", 1*time.Minute)
	if h := home("ins_n", "acc_2"); h != "acc_1" {
		t.Errorf("first run automatic on acc_2: home %q, want the default acc_1", h)
	}
	if h := home("ins_n", "acc_1"); h != "" {
		t.Errorf("on the default: home %q, want none", h)
	}
	// A person's launch with failover is evidence (it is checked before the launcher).
	seed("run_d1", "ins_d", "acc_2", "user:usr_op", fo, 1*time.Minute)
	if h := home("ins_d", "acc_2"); h != "acc_1" {
		t.Errorf("operator launch that failed over: home %q, want acc_1", h)
	}
	// A settled usage-limit switch to the account names its origin; an operator switch doesn't.
	seed("run_e1", "ins_e", "acc_2", "system:usage-limit", "{}", 1*time.Minute)
	e.exec(`INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, to_account_id, cause, limit_kind,
		state, origin_account_id, created_at, updated_at) VALUES ('asw_e', 'spc_a', 'ins_e', 'control', 'control', 'claude-code', 'run_x', 'acc_1', 'acc_2',
		'usage_limit', 'five_hour', 'succeeded', 'acc_1', 0, 0)`)
	if h := home("ins_e", "acc_2"); h != "acc_1" {
		t.Errorf("switched: home %q, want acc_1", h)
	}
	e.exec(`UPDATE account_switches SET cause = 'operator' WHERE id = 'asw_e'`)
	if h := home("ins_e", "acc_2"); h != "" {
		t.Errorf("operator switch: home %q, want none", h)
	}
	if h := home("", "acc_2"); h != "" {
		t.Errorf("no instance: home %q", h)
	}
}

// A role pool's best tier is the home of a carried-forward stand-in for that role (ADR-0122): homeAccount asks
// accounts.Preferred with the run's role, so a pool naming acc_3 gives acc_3 (passing "" would give the default acc_1).
func TestHomeAccountRolePool(t *testing.T) {
	for _, c := range []struct{ name, best, other, current, want string }{
		{"best tier elsewhere", "acc_3", "acc_2", "acc_2", "acc_3"},
		{"stand-in is the best tier", "acc_2", "acc_3", "acc_2", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newHomeEnv(t)
			e.exec(`INSERT INTO space_accounts (space_id, account_id, harness, created_at, created_by) VALUES ('spc_a', 'acc_3', 'claude-code', 1, 't')`)
			e.exec(`INSERT INTO space_role_accounts (space_id, role, account_id, priority, created_at, created_by) VALUES ('spc_a', 'control', ?, 10, 0, 't'),
				('spc_a', 'control', ?, 100, 0, 't')`, c.best, c.other)
			// The instance's only run: SpaceMan's own auto-start on acc_2, with no record of a choice.
			e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
				manifest_json, created_at, created_by, updated_at, observed_at) VALUES ('run_p1', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_p', 's', 1,
				'stopped', 'exited', '{"account_ref":"acc_2"}', '{}', ?, 'system:control-autostart', 0, 0)`, e.us(time.Minute))
			h, err := homeAccount(e.ctx, e.s.R(), "spc_a", "ins_p", c.current)
			if err != nil {
				t.Fatal(err)
			}
			if h != c.want {
				t.Fatalf("home %q, want %q", h, c.want)
			}
		})
	}
}

func TestLaunchFailoverFrom(t *testing.T) {
	for _, c := range []struct{ manifest, to, want string }{
		{`{"account_failover":{"from":"acc_1","to":"acc_2"}}`, "acc_2", "acc_1"},
		{`{"account_failover":{"from":"acc_1","to":"acc_2"}}`, "acc_3", ""},
		{`{"account_failover":{"from":"acc_2","to":"acc_2"}}`, "acc_2", ""},
		{`{}`, "acc_2", ""},
		{`not json`, "acc_2", ""},
	} {
		if got := launchFailoverFrom(c.manifest, c.to); got != c.want {
			t.Errorf("launchFailoverFrom(%s, %s) = %q, want %q", c.manifest, c.to, got, c.want)
		}
	}
}

func TestAutomaticLaunch(t *testing.T) {
	for in, want := range map[string]bool{"system": true, "system:usage-limit": true, "policy:x": true, "user:usr_1": false, "token:atk_1": false,
		"agent:run_1": false, "t": false, "systemd:x": false} {
		if got := automaticLaunch(in); got != want {
			t.Errorf("automaticLaunch(%q) = %v, want %v", in, got, want)
		}
	}
}

// homeOf is homeAccount of an instance's runs on account, read outside a transaction.
func (e *backEnv) homeOf(run, account string) string {
	e.t.Helper()
	home, err := homeAccount(e.ctx, e.s.R(), "spc_a", e.instance(run), account)
	if err != nil {
		e.t.Fatal(err)
	}
	return home
}

// A usage-limit switch of a control that failover put on the stand-in at its launch records the account it stands in
// for (the chain's origin), not the stand-in (chainOriginTx uses homeAccount).
func TestChainOriginOfFailedOverRun(t *testing.T) {
	e := newHomeEnv(t)
	run := e.failedOverControl()
	for _, c := range []struct{ from, want string }{{"acc_2", "acc_1"}, {"acc_1", "acc_1"}, {"acc_3", "acc_3"}} {
		var got string
		err := e.s.W().TxNamed(e.ctx, "test", func(tx *store.Tx) error {
			r, err := tx.Q.GetRun(e.ctx, run)
			if err != nil {
				return err
			}
			got, err = chainOriginTx(e.ctx, tx, r, c.from)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("origin of a switch from %s: %q, want %q", c.from, got, c.want)
		}
	}
}

// Only a settled usage-limit switch to the account names its home (here acc_3): a pending or cancelled one doesn't, and
// the run, which SpaceMan alone moved to acc_2, has the space's default acc_1 as home.
func TestHomeAccountSwitchState(t *testing.T) {
	for _, c := range []struct {
		state string
		want  string
	}{{SwitchSucceeded, "acc_3"}, {SwitchFailed, "acc_3"}, {SwitchPending, ""}, {SwitchParked, ""}, {SwitchCancelled, ""}} {
		t.Run(c.state, func(t *testing.T) {
			e := newHomeEnv(t)
			newID := e.movedAway()
			e.exec(`UPDATE account_switches SET state = ?, origin_account_id = 'acc_3' WHERE from_run_id = 'run_w'`, c.state)
			if got := e.homeOf(newID, "acc_2"); got != c.want {
				t.Fatalf("home %q, want %q", got, c.want)
			}
		})
	}
}

// An account a person (or an agent) named when launching the instance after a usage-limit switch to it is kept: the
// switch no longer says what it stands in for. SpaceMan's own later launches don't change that.
func TestHomeAccountKeepsAccountNamedAfterSwitch(t *testing.T) {
	for _, c := range []struct{ createdBy, want string }{{"system:limit-wait", "acc_1"}, {"usr_1", ""}, {"agent:run_x", ""}} {
		t.Run(c.createdBy, func(t *testing.T) {
			e := newHomeEnv(t)
			newID := e.movedAway()
			if got := e.homeOf(newID, "acc_2"); got != "acc_1" {
				t.Fatalf("before: home %q, want acc_1", got)
			}
			e.exec(`UPDATE runs SET created_by = ?, created_at = ? WHERE id = ?`, c.createdBy, e.us(time.Minute), newID)
			if got := e.homeOf(newID, "acc_2"); got != c.want {
				t.Fatalf("home %q, want %q", got, c.want)
			}
		})
	}
}

// The job's candidates are the runs on a stand-in only: an idle run on its own account is left out.
func TestSwitchBackCandidatesOnlyStandIns(t *testing.T) {
	e := newHomeEnv(t)
	newID := e.movedAway()
	e.running("run_own", "worker", 2)
	e.exec(`UPDATE runs SET status = 'idle' WHERE id = 'run_own'`)
	got, err := e.svc.switchBackCandidates(e.ctx, e.s.R())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].RunID != newID || got[0].OriginAccountID != "acc_1" {
		t.Fatalf("candidates %+v, want only %s", got, newID)
	}
}

// A restart of a control on the stand-in goes home only when home is eligible: bound, enabled, not held and with headroom;
// otherwise it stays on the stand-in as failover from home. It never fails the launch (an unbound or disabled home
// would refuse in the resolver).
func TestRestartResumeStaysWhenHomeIneligible(t *testing.T) {
	for _, c := range []struct {
		name   string
		break_ func(e *backEnv, usage map[string]float64)
	}{
		{"unbound", func(e *backEnv, _ map[string]float64) {
			e.exec(`DELETE FROM space_accounts WHERE space_id = 'spc_a' AND account_id = 'acc_1'`)
		}},
		{"disabled", func(e *backEnv, _ map[string]float64) { e.exec(`UPDATE accounts SET enabled = 0 WHERE id = 'acc_1'`) }},
		{"held", func(e *backEnv, _ map[string]float64) {
			e.hold("ulm_again", "spc_a", "acc_1", "", proto.LimitFiveHour, dur(5*time.Hour), nil)
		}},
		{"below headroom", func(_ *backEnv, usage map[string]float64) { usage["acc_1"] = 95 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newHomeEnv(t)
			usage := map[string]float64{}
			e.svc.opts.UsageLimitSettings = func(context.Context, *db.Queries, string) UsageLimitSettings {
				return UsageLimitSettings{Failover: true, SwitchBack: true, MinHeadroomPercent: 20, SwitchMaxPerDay: e.budget}
			}
			e.svc.opts.AccountHeadroom = func(_ context.Context, _ *db.Queries, id string) (float64, time.Time, bool, error) {
				u, ok := usage[id]
				return u, time.Time{}, ok, nil
			}
			run := e.failedOverControl()
			e.afterReset()
			e.exec(`UPDATE usage_limits SET cleared_at = ?`, e.clk.Now().UnixMicro())
			c.break_(e, usage)
			w := waitRow(WaitCauseRestart, "")
			w.InstanceID, w.RunKind, w.Role, w.LaunchJson = e.instance(run), "control", "control", `{"account_ref":"acc_2","prompt":"go"}`
			in, _ := waitLaunch(w, false)
			e.exec(`UPDATE runs SET observed = 'exited', desired = 'stopped' WHERE id = ?`, run)
			r, err := e.svc.LaunchRun(e.ctx, LimitWaitActor, "spc_a", in)
			if err != nil {
				t.Fatal(err)
			}
			if r.Launch.AccountRef != "acc_2" {
				t.Fatalf("resumed on %q, want the stand-in acc_2", r.Launch.AccountRef)
			}
			var manifest string
			_ = e.s.ReadDB().QueryRowContext(e.ctx, `SELECT manifest_json FROM runs WHERE id = ?`, r.ID).Scan(&manifest)
			if strings.Contains(manifest, "account_home") || !strings.Contains(manifest, `"from":"acc_1"`) {
				t.Fatalf("manifest %s", manifest)
			}
		})
	}
}

// With failover off, the headroom gate alone doesn't send a restart home: ReturnHome needs failover and switching back.
func TestRestartResumeStaysWithFailoverOff(t *testing.T) {
	e := newHomeEnv(t)
	e.svc.opts.UsageLimitSettings = func(context.Context, *db.Queries, string) UsageLimitSettings {
		return UsageLimitSettings{Failover: e.failoverOn, SwitchBack: true, MinHeadroomPercent: 20, SwitchMaxPerDay: e.budget}
	}
	e.svc.opts.AccountHeadroom = func(context.Context, *db.Queries, string) (float64, time.Time, bool, error) {
		return 10, time.Time{}, true, nil
	}
	run := e.failedOverControl()
	e.afterReset()
	e.exec(`UPDATE usage_limits SET cleared_at = ?`, e.clk.Now().UnixMicro())
	e.failoverOn = false
	w := waitRow(WaitCauseRestart, "")
	w.InstanceID, w.RunKind, w.Role, w.LaunchJson = e.instance(run), "control", "control", `{"account_ref":"acc_2","prompt":"go"}`
	in, _ := waitLaunch(w, false)
	e.exec(`UPDATE runs SET observed = 'exited', desired = 'stopped' WHERE id = ?`, run)
	r, err := e.svc.LaunchRun(e.ctx, LimitWaitActor, "spc_a", in)
	if err != nil {
		t.Fatal(err)
	}
	if r.Launch.AccountRef != "acc_2" {
		t.Fatalf("resumed on %q, want acc_2 (failover off)", r.Launch.AccountRef)
	}
}

// ReturnHome's gated(home) (ADR-0118): the home account has a hold whose probe is due, so the last-resort pass of
// switchTargetTx (which counts only the holds that still refuse) would take home. Only gated(home), which refuses an
// account that any open hold still counts, keeps the restart on the stand-in; otherwise the manifest would record an
// account_home and the launch would claim acc_1's probe.
func TestRestartResumeStaysOnStandInWhenHomeProbeDue(t *testing.T) {
	e := newHomeEnv(t)
	run := e.failedOverControl()
	// acc_1's hold loses its reset and its probe comes due: a launch on acc_1 would claim the probe.
	e.exec(`UPDATE usage_limits SET resets_at = NULL, check_at = ? WHERE id = 'ulm_home'`, e.clk.Now().UnixMicro())
	w := waitRow(WaitCauseRestart, "")
	w.InstanceID, w.RunKind, w.Role, w.LaunchJson = e.instance(run), "control", "control", `{"account_ref":"acc_2","prompt":"go"}`
	in, _ := waitLaunch(w, false)
	e.exec(`UPDATE runs SET observed = 'exited', desired = 'stopped' WHERE id = ?`, run)
	r, err := e.svc.LaunchRun(e.ctx, LimitWaitActor, "spc_a", in)
	if err != nil {
		t.Fatal(err)
	}
	if r.Launch.AccountRef != "acc_2" {
		t.Fatalf("resumed on %q, want the stand-in acc_2 while home's probe is due", r.Launch.AccountRef)
	}
	var manifest string
	_ = e.s.ReadDB().QueryRowContext(e.ctx, `SELECT manifest_json FROM runs WHERE id = ?`, r.ID).Scan(&manifest)
	if strings.Contains(manifest, "account_home") || strings.Contains(manifest, "usage_limit_probe") || !strings.Contains(manifest, `"from":"acc_1"`) {
		t.Fatalf("manifest %s, want failover from acc_1 and no account_home", manifest)
	}
}

// ReturnHome also needs usage_limit_switch_back: with it off, a restart of a control on the stand-in stays there (even
// though home is eligible) and records no account_home (the CHANGELOG's "with switching back off").
func TestRestartResumeStaysWithSwitchBackOff(t *testing.T) {
	e := newHomeEnv(t)
	e.back = false
	run := e.failedOverControl()
	e.afterReset()
	e.exec(`UPDATE usage_limits SET cleared_at = ?`, e.clk.Now().UnixMicro())
	w := waitRow(WaitCauseRestart, "")
	w.InstanceID, w.RunKind, w.Role, w.LaunchJson = e.instance(run), "control", "control", `{"account_ref":"acc_2","prompt":"go"}`
	in, _ := waitLaunch(w, false)
	e.exec(`UPDATE runs SET observed = 'exited', desired = 'stopped' WHERE id = ?`, run)
	r, err := e.svc.LaunchRun(e.ctx, LimitWaitActor, "spc_a", in)
	if err != nil {
		t.Fatal(err)
	}
	if r.Launch.AccountRef != "acc_2" {
		t.Fatalf("resumed on %q, want the stand-in acc_2 (switch-back off)", r.Launch.AccountRef)
	}
	var manifest string
	_ = e.s.ReadDB().QueryRowContext(e.ctx, `SELECT manifest_json FROM runs WHERE id = ?`, r.ID).Scan(&manifest)
	if strings.Contains(manifest, "account_home") || strings.Contains(manifest, "account_failover") {
		t.Fatalf("manifest %s, want no evidence of a home account", manifest)
	}
}

// namedSince counts a launch on the account itself: a person's launch on another account after a switch to this one
// doesn't say this account was chosen, so the switch still names its origin as home.
func TestHomeAccountIgnoresNamedLaunchOnAnotherAccount(t *testing.T) {
	e := newHomeEnv(t)
	newID := e.movedAway()
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
		manifest_json, created_at, created_by, updated_at, observed_at)
		SELECT 'run_p', space_id, node_id, 1, kind, role, harness, instance_id, session_id, turn, 'stopped', 'exited', ?, '{}', ?, 'usr_1', 0, 0
		FROM runs WHERE id = ?`, `{"account_ref":"acc_3","prompt":"go"}`, e.us(time.Minute), newID)
	if got := e.homeOf(newID, "acc_2"); got != "acc_1" {
		t.Fatalf("home %q, want acc_1: a person's launch on acc_3 doesn't name the stand-in acc_2", got)
	}
}

// namedSince's time test is strict: a launch made at the instant of the switch is not after it.
func TestNamedSinceIsAfterTheSwitch(t *testing.T) {
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC).UnixMicro()
	for _, c := range []struct {
		name      string
		createdAt int64
		want      bool
	}{{"before", at - 1, false}, {"at", at, false}, {"after", at + 1, true}} {
		runs := []db.Run{{ID: "run_x", CreatedAt: c.createdAt, CreatedBy: "usr_1", LaunchJson: `{"account_ref":"acc_2","prompt":"go"}`}}
		if got := namedSince(runs, "acc_2", at); got != c.want {
			t.Errorf("%s: namedSince %v, want %v", c.name, got, c.want)
		}
	}
}

// Regression (operator report 2026-12-12): an instance relaunched by SpaceMan more times than one page of its runs since
// failover put it on the stand-in still goes home. The reported control had been auto-started 81 times on the stand-in, each
// naming the last run's account, and homeAccount read only the newest 25 runs, so the evidence was out of reach, every
// auto-start kept the stand-in and the idle switch-back never found the run.
func TestHomeAccountPastOnePage(t *testing.T) {
	e := newHomeEnv(t)
	seed := func(id, inst, account, createdBy, manifest string, at time.Duration) {
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
			manifest_json, created_at, created_by, updated_at, observed_at) VALUES (?, 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', ?, 's', 1,
			'stopped', 'exited', ?, ?, ?, ?, 0, 0)`, id, inst, `{"account_ref":"`+account+`"}`, manifest, e.us(at), createdBy)
	}
	home := func(inst string) string {
		t.Helper()
		h, err := homeAccount(e.ctx, e.s.R(), "spc_a", inst, "acc_2")
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	const relaunches = homeWalkPage + 7
	fo := `{"account_failover":{"from":"acc_1","to":"acc_2","reason":"usage_limit"}}`
	// Failover at the first launch, then many auto-starts carrying acc_2 by name.
	seed("run_f0", "ins_f", "acc_1", "system:control-autostart", "{}", 0)
	seed("run_f1", "ins_f", "acc_2", "system:control-autostart", fo, time.Minute)
	for i := range relaunches {
		seed(fmt.Sprintf("run_f%03d", i+2), "ins_f", "acc_2", "system:control-autostart", "{}", time.Duration(i+2)*time.Minute)
	}
	if h := home("ins_f"); h != "acc_1" {
		t.Errorf("stand-in after %d relaunches: home %q, want acc_1", relaunches, h)
	}
	// The same chain with a person's launch on acc_2 right after the failover: chosen, however far back.
	seed("run_g1", "ins_g", "acc_2", "system:control-autostart", fo, time.Minute)
	seed("run_g2", "ins_g", "acc_2", "user:usr_op", "{}", 2*time.Minute)
	for i := range relaunches {
		seed(fmt.Sprintf("run_g%03d", i+3), "ins_g", "acc_2", "system:control-autostart", "{}", time.Duration(i+3)*time.Minute)
	}
	if h := home("ins_g"); h != "" {
		t.Errorf("chosen by a person %d runs back: home %q, want none", relaunches, h)
	}
	// A usage-limit switch to acc_2 names its origin unless a person launched on acc_2 after it, even more than a page
	// of runs back.
	e.exec(`INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, to_account_id, cause, limit_kind,
		state, origin_account_id, created_at, updated_at) VALUES ('asw_h', 'spc_a', 'ins_h', 'control', 'control', 'claude-code', 'run_x', 'acc_1', 'acc_2',
		'usage_limit', 'five_hour', 'succeeded', 'acc_1', ?, 0)`, e.us(30*time.Second))
	seed("run_h1", "ins_h", "acc_2", "system:usage-limit", "{}", time.Minute)
	seed("run_h2", "ins_h", "acc_2", "user:usr_op", "{}", 2*time.Minute)
	for i := range relaunches {
		seed(fmt.Sprintf("run_h%03d", i+3), "ins_h", "acc_2", "system:control-autostart", "{}", time.Duration(i+3)*time.Minute)
	}
	if h := home("ins_h"); h != "" {
		t.Errorf("named after the switch %d runs back: home %q, want none", relaunches, h)
	}
	e.exec(`UPDATE runs SET created_by = 'system:control-autostart' WHERE id = 'run_h2'`)
	if h := home("ins_h"); h != "acc_1" {
		t.Errorf("switched, then relaunched: home %q, want acc_1", h)
	}
}

// lockedBuf is a log sink safe for the service's goroutines.
type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// Central logs the account a launch chose and why (the investigation found nothing about it in the log): a restart that goes home
// names the stand-in it left; a launch that fails over names the account it replaced and the reason.
func TestLaunchLogsAccountChoice(t *testing.T) {
	e := newHomeEnv(t)
	buf := &lockedBuf{}
	e.svc.opts.Log = slog.New(slog.NewJSONHandler(buf, nil))
	run := e.failedOverControl()
	if s := buf.String(); !strings.Contains(s, `"msg":"run account chosen"`) || !strings.Contains(s, `"account.id":"acc_2"`) ||
		!strings.Contains(s, `"account.failover_from":"acc_1"`) || !strings.Contains(s, `"account.failover_reason":"usage_limit"`) {
		t.Fatalf("failover launch log: %s", s)
	}
	e.afterReset()
	e.exec(`UPDATE usage_limits SET cleared_at = ?`, e.clk.Now().UnixMicro())
	w := waitRow(WaitCauseRestart, "")
	w.InstanceID, w.RunKind, w.Role, w.LaunchJson = e.instance(run), "control", "control", `{"account_ref":"acc_2","prompt":"go"}`
	in, _ := waitLaunch(w, false)
	e.exec(`UPDATE runs SET observed = 'exited', desired = 'stopped' WHERE id = ?`, run)
	r, err := e.svc.LaunchRun(e.ctx, LimitWaitActor, "spc_a", in)
	if err != nil {
		t.Fatal(err)
	}
	if s := buf.String(); !strings.Contains(s, `"spaceman.run_id":"`+r.ID+`"`) || !strings.Contains(s, `"account.requested":"acc_2"`) ||
		!strings.Contains(s, `"account.home_from":"acc_2"`) {
		t.Fatalf("restart log: %s", s)
	}
}

// The idle switch-back finds a control relaunched on the stand-in more times than one page of runs.
func TestSwitchBackAfterManyRelaunches(t *testing.T) {
	e := newHomeEnv(t)
	run := e.failedOverControl()
	inst := e.instance(run)
	// Older runs of the instance, auto-started on acc_2 after the failover: move the failed-over run back in time and
	// put the relaunches between it and the live run.
	e.exec(`UPDATE runs SET created_at = 1 WHERE id = ?`, run)
	live := run
	for i := range homeWalkPage + 3 {
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
			manifest_json, created_at, created_by, updated_at, observed_at) VALUES (?, 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', ?, 'ses_ctl', 1,
			'stopped', 'exited', '{"account_ref":"acc_2"}', '{}', ?, 'system:control-autostart', 0, 0)`, fmt.Sprintf("run_r%03d", i), inst, 2+i)
	}
	e.afterReset()
	e.report(live, "working", 1, nil)
	e.report(live, "idle", 2, nil)
	if sw := e.switchOf(live); sw.Cause != SwitchCauseSwitchBack || sw.ToAccountID != "acc_1" {
		t.Fatalf("switch-back %+v", sw)
	}
}

// countingDB counts the queries a homeAccount call makes, by sqlc query name.
type countingDB struct {
	db.DBTX
	names map[string]int
}

func (c *countingDB) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if i := strings.Index(q, "-- name: "); i >= 0 {
		name, _, _ := strings.Cut(q[i+len("-- name: "):], " ")
		c.names[name]++
	}
	return c.DBTX.QueryContext(ctx, q, args...)
}

func (c *countingDB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	if i := strings.Index(q, "-- name: "); i >= 0 {
		name, _, _ := strings.Cut(q[i+len("-- name: "):], " ")
		c.names[name]++
	}
	return c.DBTX.QueryRowContext(ctx, q, args...)
}

// Regression (review of ADR-0122): after a usage-limit round trip (away, then switch-back) the account the instance
// is back on was chosen, by a person or an operator. The walk reaches the excursion's run on the other account, and
// must not take that for "moved with no record" and send the instance to the preferred account.
func TestHomeAccountKeepsChosenAccountAfterRoundTrip(t *testing.T) {
	e := newHomeEnv(t)
	seed := func(id, inst, account, createdBy string, at time.Duration) {
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
			manifest_json, created_at, created_by, updated_at, observed_at) VALUES (?, 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', ?, 's', 1,
			'stopped', 'exited', ?, '{}', ?, ?, 0, 0)`, id, inst, `{"account_ref":"`+account+`"}`, e.us(at), createdBy)
	}
	sw := func(id, inst, from, to, cause, origin string, at time.Duration) {
		e.exec(`INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, to_account_id, cause,
			limit_kind, state, origin_account_id, created_at, updated_at) VALUES (?, 'spc_a', ?, 'control', 'control', 'claude-code', 'run_x', ?, ?, ?,
			'five_hour', 'succeeded', ?, ?, 0)`, id, inst, from, to, cause, origin, e.us(at))
	}
	home := func(inst string) string {
		t.Helper()
		h, err := homeAccount(e.ctx, e.s.R(), "spc_a", inst, "acc_2")
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	// A: a person launched on acc_2 (not the default); acc_2 limited, a usage-limit switch to acc_1, then back.
	seed("run_a1", "ins_a", "acc_2", "user:usr_op", time.Minute)
	seed("run_a2", "ins_a", "acc_1", "system:usage-limit", 2*time.Minute)
	seed("run_a3", "ins_a", "acc_2", "system:usage-limit", 3*time.Minute)
	sw("asw_a1", "ins_a", "acc_2", "acc_1", "usage_limit", "acc_2", 90*time.Second)
	sw("asw_a2", "ins_a", "acc_1", "acc_2", "switch_back", "acc_2", 150*time.Second)
	if h := home("ins_a"); h != "" {
		t.Errorf("person's account after a round trip: home %q, want none", h)
	}
	// B: an operator switched the instance to acc_2, then the same round trip.
	seed("run_b1", "ins_b", "acc_1", "system:control-autostart", time.Minute)
	seed("run_b2", "ins_b", "acc_2", "system:usage-limit", 2*time.Minute)
	seed("run_b3", "ins_b", "acc_1", "system:usage-limit", 3*time.Minute)
	seed("run_b4", "ins_b", "acc_2", "system:usage-limit", 4*time.Minute)
	sw("asw_b1", "ins_b", "acc_1", "acc_2", "operator", "acc_1", 90*time.Second)
	sw("asw_b2", "ins_b", "acc_2", "acc_1", "usage_limit", "acc_2", 150*time.Second)
	sw("asw_b3", "ins_b", "acc_1", "acc_2", "switch_back", "acc_2", 210*time.Second)
	if h := home("ins_b"); h != "" {
		t.Errorf("operator's account after a round trip: home %q, want none", h)
	}
}

// An instance on its preferred account reads one page of runs, however long its history: the idle report, the job's
// candidates and ReturnHome call homeAccount for every such instance.
func TestHomeAccountBoundedOnPreferredAccount(t *testing.T) {
	e := newHomeEnv(t)
	for i := range 3 * homeWalkPage {
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
			manifest_json, created_at, created_by, updated_at, observed_at) VALUES (?, 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_p', 's', 1,
			'stopped', 'exited', '{"account_ref":"acc_1"}', '{}', ?, 'system:control-autostart', 0, 0)`, fmt.Sprintf("run_p%03d", i), e.us(time.Duration(i)*time.Minute))
	}
	cdb := &countingDB{DBTX: e.s.ReadDB(), names: map[string]int{}}
	h, err := homeAccount(e.ctx, db.New(cdb), "spc_a", "ins_p", "acc_1")
	if err != nil || h != "" {
		t.Fatalf("home %q (%v), want none", h, err)
	}
	if n := cdb.names["ListRunsOfInstanceBefore"]; n != 0 {
		t.Errorf("read %d further pages on the preferred account, want none: %v", n, cdb.names)
	}
	if n := cdb.names["ListRecentRunsOfInstance"]; n != 1 {
		t.Errorf("first page read %d times, want once: %v", n, cdb.names)
	}
	// On a stand-in the same history is walked page by page back to the first run (the default is home).
	cdb.names = map[string]int{}
	e.exec(`UPDATE runs SET launch_json = '{"account_ref":"acc_2"}' WHERE instance_id = 'ins_p'`)
	h, err = homeAccount(e.ctx, db.New(cdb), "spc_a", "ins_p", "acc_2")
	if err != nil || h != "acc_1" {
		t.Fatalf("stand-in: home %q (%v), want acc_1", h, err)
	}
	if n := cdb.names["ListRunsOfInstanceBefore"]; n != 3 {
		t.Errorf("stand-in walk read %d further pages, want 3: %v", n, cdb.names)
	}
}
