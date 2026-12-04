package fleet

import (
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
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
	// A run on another account in between breaks the chain.
	seed("run_c1", "ins_c", "acc_2", "system:usage-limit", fo, 1*time.Minute)
	seed("run_c2", "ins_c", "acc_1", "system:usage-limit", "{}", 2*time.Minute)
	seed("run_c3", "ins_c", "acc_2", "system:control-supervisor", "{}", 3*time.Minute)
	if h := home("ins_c", "acc_2"); h != "" {
		t.Errorf("chain broken by another account: home %q, want none", h)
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
