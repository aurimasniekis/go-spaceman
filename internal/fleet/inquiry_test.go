package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

func inquiryLaunch() InquiryLaunch {
	return InquiryLaunch{RunID: ids.New(ids.Run), SystemText: "fixed system text", Prompt: "fixed prompt", Model: "m1", AccountRef: "acc_1"}
}

// inquiry launches an inquiry run in spc_a and marks it running.
func (e *backEnv) inquiry() string {
	e.t.Helper()
	r, err := e.svc.LaunchInquiry(e.ctx, "spc_a", inquiryLaunch())
	if err != nil {
		e.t.Fatal(err)
	}
	e.exec(`UPDATE runs SET observed = 'running', terminal_id = 'trm_1' WHERE id = ?`, r.ID)
	return r.ID
}

func forbidden(t *testing.T, what string, err error) {
	t.Helper()
	if apperr.CodeOf(err) != apperr.CodeForbidden {
		t.Errorf("%s: %v, want forbidden", what, err)
	}
}

// SM-INQ-005, SM-INQ-019: LaunchInquiry starts a run in a new instance with a new conversation, on the named account, and
// gives it its two fixed texts and nothing a launch otherwise adds. It asks no resolver, account rule or gateway.
func TestLaunchInquiry(t *testing.T) {
	e := newHomeEnv(t)
	asked := func(what string) { t.Errorf("an inquiry launch asked %s", what) }
	e.svc.opts.ResolveLaunch = func(_ context.Context, _ string, in *LaunchInput) (map[string]any, error) {
		asked("launch resolution")
		in.SystemText = "goals, standing instructions, role prompt and memory note"
		return nil, nil
	}
	e.svc.opts.ResolveAccount = func(context.Context, *store.Tx, string, string, string, string, func(string) (bool, error)) (string, error) {
		asked("account resolution")
		return "acc_2", nil
	}
	e.svc.opts.UsageLimitSettings = func(context.Context, *db.Queries, string) UsageLimitSettings {
		asked("the failover settings")
		return UsageLimitSettings{}
	}
	in := inquiryLaunch()
	a, err := e.svc.LaunchInquiry(e.ctx, "spc_a", in)
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.svc.LaunchInquiry(e.ctx, "spc_a", inquiryLaunch())
	if err != nil {
		t.Fatal(err)
	}
	if a.InstanceID == b.InstanceID || a.InstanceID == "" || a.ID != in.RunID {
		t.Errorf("instances %q and %q, run %q, want %q", a.InstanceID, b.InstanceID, a.ID, in.RunID)
	}
	if a.Kind != proto.KindInquiry || a.Role != proto.RoleInquiry || a.Harness != "claude-code" || a.SessionID != "" || a.CreatedBy != "system:inquiries" {
		t.Errorf("run %+v", a)
	}
	cmds, err := e.s.R().ListCommandsByRun(e.ctx, sql.NullString{String: a.ID, Valid: true})
	if err != nil || len(cmds) != 1 {
		t.Fatalf("commands %+v, %v", cmds, err)
	}
	var got proto.LaunchPayload
	if err := json.Unmarshal([]byte(cmds[0].PayloadJson), &got); err != nil {
		t.Fatal(err)
	}
	want := proto.LaunchPayload{Harness: "claude-code", Role: proto.RoleInquiry, Kind: proto.KindInquiry, InstanceID: a.InstanceID, Prompt: "fixed prompt",
		SystemText: "fixed system text", Model: "m1", AccountRef: "acc_1"}
	gj, _ := json.Marshal(got)
	wj, _ := json.Marshal(want)
	if string(gj) != string(wj) {
		t.Errorf("launch payload %s, want %s", gj, wj)
	}

	// Only an agent with the locked launch gets it (SM-INQ-006).
	if _, err := e.svc.hub.materialize(e.ctx, cmds[0], "nod_1", proto.MinorInquiry-1); !errors.Is(err, ErrNodeTooOld) {
		t.Errorf("sending the launch to an older node: %v, want ErrNodeTooOld", err)
	}
	e.svc.hub.Secrets = func(context.Context, *Run) (map[string]string, error) {
		return map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "tok"}, nil
	}
	msg, err := e.svc.hub.materialize(e.ctx, cmds[0], "nod_1", proto.MinorInquiry)
	if err != nil {
		t.Fatalf("sending the launch: %v", err)
	}
	var sent proto.LaunchPayload
	if err := json.Unmarshal(msg.Payload, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.RunToken == "" || sent.Secrets["CLAUDE_CODE_OAUTH_TOKEN"] != "tok" || sent.Gateway != nil || sent.HarnessVersion != "" {
		t.Errorf("sent launch: token %v, %d secrets, gateway %v", sent.RunToken != "", len(sent.Secrets), sent.Gateway)
	}

	for what, change := range map[string]func(*InquiryLaunch){
		"no account": func(l *InquiryLaunch) { l.AccountRef = "" }, "no model": func(l *InquiryLaunch) { l.Model = "" },
		"no run ID": func(l *InquiryLaunch) { l.RunID = "" }, "no run ID but text": func(l *InquiryLaunch) { l.RunID = "run_x" },
		"no prompt": func(l *InquiryLaunch) { l.Prompt = "" }, "no system text": func(l *InquiryLaunch) { l.SystemText = "" },
	} {
		l := inquiryLaunch()
		change(&l)
		if _, err := e.svc.LaunchInquiry(e.ctx, "spc_a", l); apperr.CodeOf(err) != apperr.CodeInvalid {
			t.Errorf("%s: %v, want invalid", what, err)
		}
	}
	runs := e.count(`SELECT count(*) FROM runs`)
	if _, err := e.svc.LaunchInquiry(e.ctx, "spc_a", in); apperr.CodeOf(err) != apperr.CodeConflict || e.count(`SELECT count(*) FROM runs`) != runs {
		t.Errorf("a run ID used before: %v", err)
	}
	e.exec(`UPDATE spaces SET state = 'paused' WHERE id = 'spc_a'`)
	if _, err := e.svc.LaunchInquiry(e.ctx, "spc_a", inquiryLaunch()); apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Errorf("in a paused space: %v", err)
	}
}

// SM-INQ-019: an account on hold, disabled, gone or of another harness refuses an inquiry. No other account is tried and the
// hold's probe stays for normal work.
func TestLaunchInquiryAccount(t *testing.T) {
	e := newHomeEnv(t)
	e.hold("ulm_1", "spc_a", "acc_1", "", proto.LimitFiveHour, nil, dur(-time.Minute)) // its probe is due
	e.exec(`UPDATE accounts SET enabled = 0 WHERE id = 'acc_2'`)
	e.exec(`UPDATE accounts SET kind = 'anthropic_api_key' WHERE id = 'acc_3'`) // the locked launch takes a setup token only
	before := e.dump("usage_limits")
	for _, id := range []string{"acc_1", "acc_2", "acc_3", "acc_missing"} {
		l := inquiryLaunch()
		l.AccountRef = id
		if _, err := e.svc.LaunchInquiry(e.ctx, "spc_a", l); !errors.Is(err, ErrInquiryAccount) {
			t.Errorf("%s: %v, want ErrInquiryAccount", id, err)
		}
	}
	if after := e.dump("usage_limits"); after != before {
		t.Errorf("holds changed from %s to %s", before, after)
	}
	if n := e.count(`SELECT count(*) FROM runs`); n != 0 {
		t.Errorf("%d runs", n)
	}
}

// dump is every row of a table as text.
func (e *staleEnv) dump(table string) string {
	e.t.Helper()
	rows, err := e.s.ReadDB().QueryContext(e.ctx, "SELECT * FROM "+table)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out [][]any
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, vals)
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// SM-INQ-005: LaunchRun, which the API, control, schedules, resumes and every other launcher use, starts no inquiry run: not
// by its kind, not by a role that resolves to it, not under the reserved role name.
func TestLaunchRunRefusesInquiries(t *testing.T) {
	e := newHomeEnv(t)
	launch := func(in LaunchInput) error {
		in.Harness, in.Prompt = "claude-code", "x"
		_, err := e.svc.LaunchRun(e.ctx, audit.System, "spc_a", in)
		return err
	}
	forbidden(t, "by kind", launch(LaunchInput{Kind: proto.KindInquiry, Role: "dev"}))
	forbidden(t, "under the reserved name", launch(LaunchInput{Kind: "worker", Role: proto.RoleInquiry}))
	e.svc.opts.ResolveLaunch = func(_ context.Context, _ string, in *LaunchInput) (map[string]any, error) {
		in.Kind = proto.KindInquiry
		return nil, nil
	}
	forbidden(t, "by a role of the kind", launch(LaunchInput{Role: "dev"}))
	e.svc.opts.ResolveLaunch = nil
	if n := e.count(`SELECT count(*) FROM runs`); n != 0 {
		t.Fatalf("%d runs", n)
	}
	// A space that had a role of the name before it was reserved can still launch it.
	e.exec(`INSERT INTO role_templates (id, slug, name, kind, created_at, created_by, updated_at) VALUES ('rtp_1', 'w', 'W', 'worker', 0, 't', 0)`)
	e.exec(`INSERT INTO space_roles (space_id, name, template_id, created_at, created_by, updated_at) VALUES ('spc_a', 'inquiry', 'rtp_1', 0, 't', 0)`)
	if err := launch(LaunchInput{Kind: "worker", Role: proto.RoleInquiry}); err != nil {
		t.Errorf("a role that had the name: %v", err)
	}
}

// SM-INQ-019: no run of another kind is launched into the instance or the conversation of an inquiry run, live or ended, in
// whichever space; and an inquiry never gets an instance another run has.
func TestLaunchRunNeverContinuesAnInquiry(t *testing.T) {
	e := newHomeEnv(t)
	const session, other = "0f8fad5b-d9cb-469f-a165-70867728950e", "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	id := e.inquiry()
	instance := e.observed(id).InstanceID
	e.exec(`UPDATE runs SET session_id = ? WHERE id = ?`, session, id)
	launch := func(space, kind, instance, session string) (*Run, error) {
		return e.svc.LaunchRun(e.ctx, audit.System, space, LaunchInput{Kind: kind, Role: "dev", Harness: "claude-code", Prompt: "x", InstanceID: instance, SessionID: session})
	}
	runs := e.count(`SELECT count(*) FROM runs`)
	refused := func(when string) {
		t.Helper()
		for _, space := range []string{"spc_a", "spc_b"} {
			for _, kind := range []string{"control", "worker", "kb", "dreamer", "diagnostic"} {
				for what, ids := range map[string][2]string{"instance": {instance, ""}, "session": {"", session}, "both": {instance, session},
					"session in other letters": {"", strings.ToUpper(session)}, "instance in other letters": {"ins_" + strings.ToUpper(strings.TrimPrefix(instance, "ins_")), ""},
					"instance, other session": {instance, other},
					"session, other instance": {ids.New(ids.Instance), session}} {
					if _, err := launch(space, kind, ids[0], ids[1]); !errors.Is(err, errInquiryResume) {
						t.Errorf("%s, %s in %s by %s: %v, want refused", when, kind, space, what, err)
					}
				}
			}
		}
		if n := e.count(`SELECT count(*) FROM runs`); n != runs {
			t.Fatalf("%s: %d runs, want %d", when, n, runs)
		}
	}
	refused("live")
	e.exec(`UPDATE runs SET observed = 'exited', desired = 'stopped', ended_at = 1 WHERE id = ?`, id)
	refused("ended")
	// Its session on another node, as after a relocation, is refused too and not replaced by a fresh one.
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_2', 'n2', 'active', 0, 't', 0)`)
	e.exec(`UPDATE runs SET node_id = 'nod_2' WHERE id = ?`, id)
	refused("on another node")

	// Normal work resumes as before, also while an inquiry run has no session yet.
	e.exec(`UPDATE runs SET session_id = '' WHERE id = ?`, id)
	w, err := launch("spc_a", "worker", "", "")
	if err != nil {
		t.Fatalf("a new worker: %v", err)
	}
	if _, err := launch("spc_a", "worker", w.InstanceID, other); err != nil {
		t.Errorf("a worker's own instance and session: %v", err)
	}
	next := e.inquiry()
	if n := e.count(`SELECT count(*) FROM runs WHERE instance_id = ?`, e.observed(next).InstanceID); n != 1 {
		t.Errorf("%d runs have the new inquiry's instance, want 1", n)
	}
}

// SM-INQ-005, SM-INQ-019: LaunchRun and LaunchInquiry are the only code that creates runs, so a resume, restart, account
// switch or fresh retry can't miss their checks.
func TestRunsAreCreatedInTwoPlaces(t *testing.T) {
	var got []string
	for p, src := range goSources(t) {
		if strings.Contains(src, ".InsertRun(") {
			got = append(got, p)
		}
	}
	slices.Sort(got)
	if want := []string{"internal/fleet/inquiry.go", "internal/fleet/runs.go"}; !slices.Equal(got, want) {
		t.Errorf("runs are created in %v, want %v", got, want)
	}
}

// SM-INQ-005: only the inquiry service may call LaunchInquiry. A caller anywhere else fails here.
func TestOnlyInquiriesLaunchInquiries(t *testing.T) {
	for p, src := range goSources(t) {
		if p != "internal/fleet/inquiry.go" && !strings.HasPrefix(p, "internal/inquiries/") && strings.Contains(src, ".LaunchInquiry") {
			t.Errorf("%s uses LaunchInquiry", p)
		}
	}
}

// goSources is the program's Go code, without tests, by path from the root of the repository.
func goSources(t *testing.T) map[string]string {
	t.Helper()
	root, out := filepath.Join("..", ".."), map[string]string{}
	for _, dir := range []string{"internal", "cmd"} {
		if err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			b, err := os.ReadFile(p)
			out[filepath.ToSlash(rel)] = string(b)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(out) < 100 {
		t.Fatalf("only %d files read", len(out))
	}
	return out
}

// SM-INQ-005: nothing can be typed into an inquiry run and its terminal can't be taken over; it is no worker an incident
// pauses, and is not restarted.
func TestInquiryRunTakesNoInput(t *testing.T) {
	e := newHomeEnv(t)
	id := e.inquiry()
	commands := e.count(`SELECT count(*) FROM node_commands`)
	forbidden(t, "input", e.svc.SendInput(e.ctx, audit.System, id, "hi", false))
	forbidden(t, "forced input", e.svc.SendInput(e.ctx, audit.System, id, "hi", true))
	forbidden(t, "nudge", e.svc.NudgeRun(e.ctx, audit.System, id, "hi", false, "x", nil))
	_, err := e.svc.StartTakeover(e.ctx, audit.System, "me", id)
	forbidden(t, "takeover", err)
	if _, err := e.svc.RestartRun(e.ctx, audit.System, id, RestartNow, ""); apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Errorf("restart: %v", err)
	}
	if err := e.s.W().TxNamed(e.ctx, "test", func(tx *store.Tx) error {
		_, err := e.svc.QueueNotice(e.ctx, tx, id, "hi", false)
		forbidden(t, "notice", err)
		active, err := e.svc.WorkerActive(e.ctx, tx, "spc_a", id)
		if active || err != nil {
			t.Errorf("counted as a worker: %v, %v", active, err)
		}
		if ok, err := e.svc.PauseWorkerTx(e.ctx, tx, audit.System, "spc_a", id, "k", "r"); ok || err != nil {
			t.Errorf("paused: %v, %v", ok, err)
		}
		for what, q := range map[string]func() (string, error){
			"its instance": func() (string, error) {
				return tx.Q.LiveRunOfInstance(e.ctx, db.LiveRunOfInstanceParams{SpaceID: "spc_a", InstanceID: e.observed(id).InstanceID})
			},
			"its role": func() (string, error) {
				return tx.Q.LiveRunOfRole(e.ctx, db.LiveRunOfRoleParams{SpaceID: "spc_a", Role: proto.RoleInquiry})
			},
		} {
			if got, err := q(); err == nil {
				t.Errorf("a human response would go to %s by %s", got, what)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM node_commands`); n != commands {
		t.Errorf("%d commands queued", n-commands)
	}
}

// SM-INQ-019: a usage limit, an account refusal or an API error of an inquiry run stays on the run. The account's holds, the
// space's waits and account switches and the notices to control are as before, and nothing brings the run back.
func TestInquiryRunLeavesAccountsAlone(t *testing.T) {
	e := newHomeEnv(t)
	e.svc.opts.ResolveAccount = accounts.Resolve
	told := func(what string) { t.Errorf("control was told of %s", what) }
	e.svc.opts.OnAccountFailureTx = func(context.Context, *store.Tx, AccountFailureEvent) error { told("an account failure"); return nil }
	e.svc.opts.OnRunFailureTx = func(context.Context, *store.Tx, RunFailureEvent) error { told("a run failure"); return nil }
	e.svc.opts.OnLimitWaitTx = func(context.Context, *store.Tx, LimitWaitEvent) error { told("a wait"); return nil }
	e.hold("ulm_other", "spc_a", "acc_2", "", proto.LimitFiveHour, dur(time.Hour), nil)
	holds := e.dump("usage_limits")
	quiet := func(what string) {
		t.Helper()
		if got := e.dump("usage_limits"); got != holds {
			t.Errorf("%s: holds changed from %s to %s", what, holds, got)
		}
		if n := e.count(`SELECT (SELECT count(*) FROM limit_waits) + (SELECT count(*) FROM account_switches)`); n != 0 {
			t.Errorf("%s: %d waits and switches", what, n)
		}
		if len(e.notices) != 0 {
			t.Errorf("%s: control was told of the limit of %v", what, e.notices)
		}
	}
	rep := func(id, state, status, reason, failure string, turn uint64, l *proto.RunLimit) {
		t.Helper()
		if _, err := e.svc.applyReport(e.ctx, "nod_1", proto.RunReport{RunID: id, SpaceID: "spc_a", Generation: 1, State: state, Status: status, Reason: reason,
			Failure: failure, Turn: turn, Limit: l, TerminalID: "trm_1", ObservedAt: e.clk.Now()}); err != nil {
			t.Fatal(err)
		}
	}

	limited := e.inquiry()
	rep(limited, proto.RunRunning, "idle", "", "", 1, e.limit(proto.LimitFiveHour, dur(3*time.Hour)))
	quiet("at a limit")
	if r := e.observed(limited); r.Limit == nil || r.Limit.Kind != proto.LimitFiveHour {
		t.Errorf("the run's own limit is %+v", r.Limit)
	}
	rep(limited, proto.RunExited, "", "exited", "", 1, nil)
	quiet("ended at a limit")
	if r := e.observed(limited); r.EndReason != EndUsageLimit {
		t.Errorf("end reason %q", r.EndReason)
	}

	for _, failure := range []string{"authentication_failed", "billing_error", "overloaded"} {
		id := e.inquiry()
		rep(id, proto.RunRunning, "error", "", failure, 1, nil)
		quiet(failure)
		if r := e.observed(id); r.Failure != failure {
			t.Errorf("the run's own failure is %q, want %q", r.Failure, failure)
		}
		e.clk.Advance(24 * time.Hour)
		retry, err := e.s.R().ListFailureRetryCandidates(e.ctx, db.ListFailureRetryCandidatesParams{MaxRetries: 5, Lim: 10})
		if err != nil || len(retry) != 0 {
			t.Errorf("%s: retries %d, %v", failure, len(retry), err)
		}
		left, err := e.s.R().ListUncontinuedRuns(e.ctx, db.ListUncontinuedRunsParams{RunID: "", Lim: 10})
		if err != nil || len(left) != 0 {
			t.Errorf("%s: told as uncontinued %d, %v", failure, len(left), err)
		}
		rep(id, proto.RunExited, "", EndStoppedByRestart, "", 1, nil)
		quiet(failure + ", ended by an agent restart")
	}

	// One that never got to work, and a node's agent that stopped it: neither comes back.
	id := e.inquiry()
	rep(id, proto.RunFailed, "", EndStoppedByRestart, "", 0, nil)
	quiet("never started")
	if n := e.count(`SELECT count(*) FROM runs WHERE kind = 'inquiry'`); n != 5 {
		t.Errorf("%d inquiry runs, want the 5 launched here", n)
	}
}

// SM-INQ-019: a clean turn of an inquiry run is no evidence for its account: it ends no hold that normal work put on it, which a
// worker's clean turn does.
func TestInquiryRunEndsNoHold(t *testing.T) {
	for kind, want := range map[string]int{proto.KindInquiry: 1, "worker": 0} {
		t.Run(kind, func(t *testing.T) {
			e := newHomeEnv(t)
			id := e.inquiry()
			e.exec(`UPDATE runs SET kind = ? WHERE id = ?`, kind, id)
			e.hold("ulm_1", "spc_a", "acc_1", "", "authentication_failed", nil, nil)
			turn := func(status string, n uint64) {
				t.Helper()
				if _, err := e.svc.applyReport(e.ctx, "nod_1", proto.RunReport{RunID: id, SpaceID: "spc_a", Generation: 1, State: proto.RunRunning, Status: status, Turn: n,
					TerminalID: "trm_1", ObservedAt: e.clk.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			turn("working", 0)
			e.clk.Advance(time.Minute)
			turn("idle", 1)
			e.clk.Advance(cleanTurnSettle)
			turn("working", 1)
			if n := e.count(`SELECT count(*) FROM usage_limits WHERE id = 'ulm_1' AND cleared_at IS NULL`); n != want {
				t.Errorf("%d open holds, want %d", n, want)
			}
		})
	}
}

// SM-INQ-015: the screen of an inquiry run at a dialog is not stored, and nobody is asked to answer it.
func TestInquiryRunDialogKeepsNoScreen(t *testing.T) {
	e := newHomeEnv(t)
	e.svc.opts.OnRunDialog = func(context.Context, db.Run, RunDialog) { t.Error("told about the dialog") }
	id := e.inquiry()
	d := blockedDialog()
	d.RunID, d.SpaceID, d.Generation, d.Excerpt = id, "spc_a", 1, "the held answer"
	if err := e.svc.runDialog(e.ctx, "nod_1", d); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM run_dialogs WHERE run_id = ? AND excerpt = ''`, id); n != 1 {
		t.Errorf("%d dialogs without a screen, want 1", n)
	}
}

// SM-INQ-009: central keeps the settings check of an ended inquiry run, the first one, and no other run's.
func TestInquirySettingsCheckIsKept(t *testing.T) {
	e := newHomeEnv(t)
	report := func(run, state, settings string) {
		t.Helper()
		if _, err := e.svc.applyReport(e.ctx, "nod_1", proto.RunReport{RunID: run, SpaceID: "spc_a", Generation: 1, State: state, TerminalID: "trm_1", InquirySettings: settings}); err != nil {
			t.Fatal(err)
		}
	}
	kept := func(run string) string {
		t.Helper()
		r, err := e.s.R().GetRun(e.ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		return r.InquirySettings
	}
	run := e.inquiry()
	report(run, proto.RunRunning, proto.InquirySettingsNone)
	if got := kept(run); got != "" {
		t.Errorf("a live run has the check %q", got)
	}
	report(run, proto.RunExited, "") // the end alone, then the check, as after a lost connection
	report(run, proto.RunExited, proto.InquirySettingsFetchFailed)
	report(run, proto.RunExited, proto.InquirySettingsNone)
	if got := kept(run); got != proto.InquirySettingsFetchFailed {
		t.Errorf("kept %q, want the first check", got)
	}
	run = e.inquiry()
	report(run, proto.RunExited, "something new")
	if got := kept(run); got != proto.InquirySettingsUnexpected {
		t.Errorf("a check this version does not know is kept as %q", got)
	}
	e.running("run_w", "worker", 1)
	report("run_w", proto.RunExited, proto.InquirySettingsNone)
	if got := kept("run_w"); got != "" {
		t.Errorf("a worker has the check %q", got)
	}
	s := &session{minor: proto.MinorInquiry - 1}
	if got := s.report(proto.RunReport{InquirySettings: proto.InquirySettingsNone}).InquirySettings; got != "" {
		t.Errorf("an older session's check is taken: %q", got)
	}
}
