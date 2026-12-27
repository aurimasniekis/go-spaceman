package inquiries_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/inquiries"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

const version = "2.1.358"

// newScheduled is a service with the real gate and a confirmed account, whose launches leave a run as the fleet does.
func newScheduled(t *testing.T, change func(*inquiries.Settings)) *fx {
	t.Helper()
	f := newFx(t)
	f.confirmed = true
	f.exec("UPDATE nodes SET protocol_minor = 22, capabilities_json = '{\"harnesses\":[{\"kind\":\"claude-code\",\"version\":\"" + version + "\",\"available\":true}]}'")
	must(t, f.svc.ConfirmAccount(f.ctx, admin, space, inquiries.Confirmation{AccountID: acc, NodeID: "nod_1", HarnessVersion: version}))
	f.configure(space, change)
	f.run.during = func(l inquiries.Launch) {
		f.exec("INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, manifest_json, created_at, created_by, updated_at) "+
			"VALUES (?, ?, 'nod_1', 1, 'inquiry', 'inquiry', 'claude-code', ?, 'running', 'running', '{}', '{}', ?, 't', 0)", l.RunID, l.SpaceID, "ins_"+l.RunID, f.clk.Now().UnixMicro())
	}
	return f
}

// ends has the node report a run's end: how, with which settings check, and more columns.
func (f *fx) ends(run, observed, settings, more string) {
	f.t.Helper()
	if more != "" {
		more = ", " + more
	}
	f.exec("UPDATE runs SET observed = ?, exit_code = CASE ? WHEN 'exited' THEN 0 END, inquiry_settings = ?, harness_version = '"+version+"'"+more+" WHERE id = ?", observed, observed, settings, run)
}

// answered records the answer of an inquiry's current run.
func (f *fx) answered(id string) (run string) {
	f.t.Helper()
	run = f.runOf(id)
	ref := inquiries.Ref{InquiryID: id, RunID: run}
	must(f.t, f.svc.RecordFetch(f.ctx, ref))
	must(f.t, f.svc.Record(f.ctx, ref, answer))
	return run
}

func (f *fx) runOf(id string) string {
	return f.column("SELECT run_id FROM inquiries WHERE id = ?", id)
}

func (f *fx) states(ids ...string) string {
	f.t.Helper()
	var out []string
	for _, id := range ids {
		out = append(out, f.column("SELECT state FROM inquiries WHERE id = ?", id))
	}
	return strings.Join(out, " ")
}

func (f *fx) wantStates(want string, ids ...string) {
	f.t.Helper()
	if got := f.states(ids...); got != want {
		f.t.Fatalf("states %q, want %q", got, want)
	}
}

// SM-INQ-017: the oldest question first, one at a time in a space and two on a node, and the next one as soon as a place is
// free. A node, space or account that can't take one costs no run.
func TestSchedule(t *testing.T) {
	t.Parallel()
	f := newScheduled(t, nil)
	f.addSpace("spc_b")
	f.addSpace("spc_c")
	for _, s := range []string{"spc_b", "spc_c"} {
		must(t, f.svc.ConfirmAccount(f.ctx, admin, s, inquiries.Confirmation{AccountID: acc, NodeID: "nod_1", HarnessVersion: version}))
		f.configure(s, nil)
	}
	ask := func(s, key string) string {
		in, _, err := f.svc.Create(f.ctx, alice, s, key, request("q"))
		must(t, err)
		f.clk.Advance(time.Second)
		return in.ID
	}
	a1, a2, b, c := ask(space, "1"), ask(space, "2"), ask("spc_b", "1"), ask("spc_c", "1")
	f.run.notReady = apperr.New(apperr.CodeUnavailable, "the node is away")
	f.svc.Step(f.ctx)
	f.wantStates("queued queued queued queued", a1, a2, b, c)
	if n := f.column("SELECT count(*) FROM inquiry_runs"); n != "0" {
		t.Fatalf("%s runs without a node", n)
	}
	f.run.notReady = nil
	f.svc.Step(f.ctx)
	f.wantStates("running queued running queued", a1, a2, b, c)
	if l := f.run.launched[0]; l.Model != "claude-sonnet-5-6" || l.AccountID != acc {
		t.Errorf("launched %+v", l)
	}
	f.ends(f.answered(a1), "exited", "none", "")
	f.svc.Step(f.ctx)
	f.wantStates("answered running running queued", a1, a2, b, c)
	f.svc.Step(f.ctx)
	if n := len(f.run.launched); n != 3 {
		t.Errorf("%d launches", n)
	}
	// Paused, a space starts nothing and loses nothing.
	f.exec("UPDATE spaces SET state = 'paused' WHERE id = 'spc_c'")
	f.ends(f.answered(b), "exited", "none", "")
	f.svc.Step(f.ctx)
	f.wantStates("answered queued", b, c)
	f.exec("UPDATE spaces SET state = 'active' WHERE id = 'spc_c'")
	f.svc.Step(f.ctx)
	f.wantStates("running", c)
}

// SM-INQ-017: an answer recorded shortly before the run's deadline is released, whether the run has ended by then or is still
// ending, and no second run is started. One that doesn't end is stopped, and its time is up in the end.
func TestAnswerBeforeTheDeadlineIsKept(t *testing.T) {
	t.Parallel()
	for _, ended := range []bool{true, false} {
		f := newScheduled(t, nil)
		in := f.ask(alice, "1")
		f.svc.Step(f.ctx)
		f.clk.Advance(9*time.Minute + 30*time.Second)
		run := f.answered(in.ID)
		if ended {
			f.ends(run, "exited", "none", "")
		}
		f.clk.Advance(31 * time.Second)
		f.svc.Step(f.ctx)
		if !ended {
			f.wantStates("running", in.ID)
			if f.run.wasStopped(run) {
				t.Error("stopped before its grace was over")
			}
			f.clk.Advance(30 * time.Second)
			f.svc.Step(f.ctx)
			if !f.run.wasStopped(run) {
				t.Error("not stopped after its grace")
			}
			f.ends(run, "exited", "none", "")
			f.svc.Step(f.ctx)
		}
		f.wantStates("answered", in.ID)
		if n := f.column("SELECT count(*) FROM inquiry_runs"); n != "1" {
			t.Errorf("ended %v: %s runs", ended, n)
		}
	}
	// Late after a long pause of central, too.
	f := newScheduled(t, nil)
	in := f.ask(alice, "1")
	f.svc.Step(f.ctx)
	f.clk.Advance(9 * time.Minute)
	f.ends(f.answered(in.ID), "exited", "none", "")
	f.clk.Advance(15 * time.Minute)
	f.svc.Step(f.ctx)
	f.wantStates("answered", in.ID)
	// A run that never ends holds its place no longer than that.
	f = newScheduled(t, nil)
	in = f.ask(alice, "1")
	f.svc.Step(f.ctx)
	f.clk.Advance(9*time.Minute + 30*time.Second)
	run := f.answered(in.ID)
	f.clk.Advance(2*time.Minute + time.Second)
	f.svc.Step(f.ctx)
	if f.runOf(in.ID) == run || !f.run.wasStopped(run) {
		t.Error("a run that doesn't end keeps its inquiry")
	}
}

// SM-INQ-017: everything is in the database. A central that starts again goes on with what was queued and running, takes an
// end it missed into account, and gives an inquiry whose run died, or was never launched, one more run.
func TestSchedulerAfterARestart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before func(f *fx, id string)
		after  func(f *fx, id string)
		want   string
		runs   int
		code   string
	}{
		"queued":             {func(*fx, string) {}, nil, "running", 1, ""},
		"running":            {func(f *fx, _ string) { f.svc.Step(f.ctx) }, nil, "running", 1, ""},
		"answered meanwhile": {func(f *fx, id string) { f.svc.Step(f.ctx); f.ends(f.answered(id), "exited", "none", "") }, nil, "answered", 1, ""},
		"died once":          {func(f *fx, id string) { f.svc.Step(f.ctx); f.ends(f.runOf(id), "failed", "", "") }, nil, "running", 2, ""},
		"died twice": {func(f *fx, id string) { f.svc.Step(f.ctx); f.ends(f.runOf(id), "failed", "", "") },
			func(f *fx, id string) { f.ends(f.runOf(id), "exited", "none", ""); f.svc.Step(f.ctx) }, "failed", 2, inquiries.RunFailed},
		"central died before the launch": {func(f *fx, _ string) { f.svc.Step(f.ctx); f.exec("DELETE FROM runs") }, nil, "running", 2, ""},
		"overdue":                        {func(f *fx, _ string) { f.svc.Step(f.ctx); f.clk.Advance(time.Hour) }, nil, "expired", 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newScheduled(t, nil)
			id := f.ask(alice, "k").ID
			tc.before(f, id)
			must(t, f.s.Close())
			f.open()
			f.svc.Step(f.ctx)
			if tc.after != nil {
				tc.after(f, id)
			}
			f.wantStates(tc.want, id)
			if n := f.column("SELECT count(*) FROM inquiry_runs"); n != fmt.Sprint(tc.runs) {
				t.Errorf("%s runs, want %d", n, tc.runs)
			}
			if got := f.get(id).FailureCode; got != tc.code {
				t.Errorf("code %q, want %q", got, tc.code)
			}
		})
	}
}

// SM-INQ-003, SM-INQ-017: a run is killed when its inquiry ends, at its deadline and some time after its answer. A lost stop
// is made again, a run that is still alive keeps its place, and no second run starts beside the first.
func TestRunsThatMustEnd(t *testing.T) {
	t.Parallel()
	f := newScheduled(t, nil)
	stops := func(want int) {
		t.Helper()
		if len(f.run.stopped) != want {
			t.Fatalf("stopped %v, want %d", f.run.stopped, want)
		}
	}
	one := f.ask(alice, "1").ID
	two := f.ask(alice, "2").ID
	f.svc.Step(f.ctx)
	_, err := f.svc.Cancel(f.ctx, alice, space, one)
	must(t, err)
	stops(1)
	// The stop was lost: central starts again and the run is still alive.
	must(t, f.s.Close())
	f.open()
	f.svc.Step(f.ctx)
	stops(2)
	f.svc.Step(f.ctx)
	stops(2)
	f.wantStates("queued", two)
	f.clk.Advance(61 * time.Second)
	f.svc.Step(f.ctx)
	stops(3)
	f.ends(f.runOf(one), "exited", "none", "")
	f.svc.Step(f.ctx)
	f.wantStates("cancelled running", one, two)
	stops(3)

	first := f.runOf(two)
	f.clk.Advance(10 * time.Minute)
	f.svc.Step(f.ctx)
	if !f.run.wasStopped(first) {
		t.Fatal("not killed at its deadline")
	}
	f.wantStates("queued", two)
	f.ends(first, "exited", "none", "")
	f.svc.Step(f.ctx)
	f.wantStates("running", two)

	second := f.answered(two)
	if d := f.svc.Step(f.ctx); d > time.Minute || f.run.wasStopped(second) {
		t.Errorf("next in %s, stopped %v", d, f.run.stopped)
	}
	f.clk.Advance(61 * time.Second)
	f.svc.Step(f.ctx)
	if !f.run.wasStopped(second) {
		t.Error("not killed after its answer")
	}
	f.wantStates("running", two) // what it said waits for its end
	f.ends(second, "exited", "none", "exit_code = 137")
	f.svc.Step(f.ctx)
	f.wantStates("answered", two)
}

// No second run of an inquiry starts beside its first, also where the space has another free place.
func TestNoSecondRunBesideTheFirst(t *testing.T) {
	t.Parallel()
	f := newScheduled(t, func(s *inquiries.Settings) { s.Limits.Running = 2 })
	id := f.ask(alice, "k").ID
	f.svc.Step(f.ctx)
	first := f.runOf(id)
	f.clk.Advance(10 * time.Minute)
	f.svc.Step(f.ctx)
	f.wantStates("queued", id)
	f.ends(first, "exited", "none", "")
	f.svc.Step(f.ctx)
	f.wantStates("running", id)
}

// SM-INQ-009, SM-INQ-018: what a run's end means for its inquiry and its account. A usage limit or a refused account fails the
// inquiry and is tried on no other account; only the settings check blocks one, whatever became of the inquiry.
func TestRunEnds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		observed, settings, more string
		answers, cancel          bool
		want                     inquiries.State
		code, block              string
	}{
		"answered":                     {observed: "exited", settings: "none", answers: true, want: inquiries.Answered},
		"answered, then the limit":     {observed: "exited", settings: "none", more: "limit_kind = 'five_hour'", answers: true, want: inquiries.Answered},
		"no result":                    {observed: "exited", settings: "none", want: inquiries.Running},
		"usage limit":                  {observed: "exited", settings: "none", more: "limit_kind = 'five_hour'", want: inquiries.Failed, code: inquiries.AccountUnavailable},
		"refused account":              {observed: "exited", settings: "none", more: "failure = 'authentication_failed'", want: inquiries.Failed, code: inquiries.AccountUnavailable},
		"refused, no settings fetched": {observed: "exited", settings: "fetch_failed", more: "failure = 'account_on_hold'", want: inquiries.Failed, code: inquiries.AccountUnavailable},
		"a passing error":              {observed: "exited", settings: "none", more: "failure = 'overloaded'", want: inquiries.Running},
		"no settings fetched":          {observed: "exited", settings: "fetch_failed", answers: true, want: inquiries.Running},
		"settings":                     {observed: "exited", settings: "unexpected", answers: true, want: inquiries.Failed, code: inquiries.NotVerified, block: inquiries.BlockOrgSettings},
		"settings and the limit":       {observed: "exited", settings: "unexpected", more: "limit_kind = 'five_hour'", want: inquiries.Failed, code: inquiries.NotVerified, block: inquiries.BlockOrgSettings},
		"settings after a cancel":      {observed: "exited", settings: "unexpected", answers: true, cancel: true, want: inquiries.Cancelled, block: inquiries.BlockOrgSettings},
		"no check":                     {observed: "exited", settings: "missing", answers: true, want: inquiries.Failed, code: inquiries.NotVerified, block: inquiries.BlockNoSettingsCheck},
		"another version":              {observed: "exited", settings: "none", more: "harness_version = '2.1.317'", answers: true, want: inquiries.Running},
		"no source":                    {observed: "failed", more: "error = '" + proto.InquiryNoSource + "'", want: inquiries.Running},
		"lost":                         {observed: "lost", answers: true, want: inquiries.Running},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newScheduled(t, nil)
			id := f.ask(alice, "k").ID
			f.svc.Step(f.ctx)
			run := f.runOf(id)
			if tc.answers {
				f.answered(id)
			}
			if tc.cancel {
				_, err := f.svc.Cancel(f.ctx, alice, space, id)
				must(t, err)
			}
			f.ends(run, tc.observed, tc.settings, tc.more)
			f.svc.Step(f.ctx)
			if in := f.get(id); in.State != tc.want || in.FailureCode != tc.code {
				t.Errorf("%s %q, want %s %q", in.State, in.FailureCode, tc.want, tc.code)
			}
			if tc.want == inquiries.Running && f.runOf(id) == run {
				t.Error("no second run")
			}
			if got := f.column("SELECT coalesce(max(reason), '') FROM inquiry_account_blocks"); got != tc.block {
				t.Errorf("blocked for %q, want %q", got, tc.block)
			}
			notices := f.column("SELECT coalesce(max(title || body), '') FROM pool_exhausted_notices")
			if (notices != "") != (tc.block != "") || strings.Contains(notices, id) {
				t.Errorf("notice %q", notices)
			}
			for _, table := range []string{"usage_limits", "limit_waits", "account_switches"} {
				if n := f.count(table); n != 0 {
					t.Errorf("%d rows in %s", n, table)
				}
			}
			before := f.column("SELECT max(id) FROM audit_events")
			f.svc.Step(f.ctx)
			f.svc.Step(f.ctx)
			if after := f.column("SELECT max(id) FROM audit_events"); after != before {
				t.Error("the end is taken into account again")
			}
		})
	}
}

// A node that comes back can still say that a lost run had settings of an organisation.
func TestLostRunReportsLater(t *testing.T) {
	t.Parallel()
	f := newScheduled(t, nil)
	id := f.ask(alice, "k").ID
	f.svc.Step(f.ctx)
	run := f.runOf(id)
	f.ends(run, "lost", "", "")
	f.svc.Step(f.ctx)
	f.wantStates("running", id)
	f.ends(run, "exited", "unexpected", "")
	f.svc.Step(f.ctx)
	if in := f.get(id); in.State != inquiries.Failed || in.FailureCode != inquiries.Withdrawn || f.count("inquiry_account_blocks") != 1 {
		t.Errorf("%s %q", in.State, in.FailureCode)
	}
}

// SM-INQ-009: three failed settings fetches in a row are told once, and block nothing.
func TestFailedFetchesAreTold(t *testing.T) {
	t.Parallel()
	f := newScheduled(t, nil)
	end := func(settings string) {
		t.Helper()
		id := f.column("SELECT coalesce(max(id), '') FROM inquiries WHERE state = 'running'")
		f.ends(f.runOf(id), "exited", settings, "")
		f.svc.Step(f.ctx)
		f.clk.Advance(time.Second)
	}
	for i := range 4 {
		f.ask(alice, fmt.Sprint(i))
	}
	f.svc.Step(f.ctx)
	for i, step := range []struct {
		settings string
		notices  int
	}{{"fetch_failed", 0}, {"fetch_failed", 0}, {"none", 0}, {"fetch_failed", 0}, {"fetch_failed", 0}, {"fetch_failed", 1}, {"fetch_failed", 1}} {
		end(step.settings)
		if n := f.count("pool_exhausted_notices"); n != step.notices {
			t.Fatalf("after end %d: %d notices, want %d", i, n, step.notices)
		}
	}
	if f.count("inquiry_account_blocks") != 0 {
		t.Error("blocked")
	}
}

// SM-INQ-017: once the reported tokens of 24 hours reach the allowance, nothing new is taken and nothing queued starts.
func TestDailyTokens(t *testing.T) {
	t.Parallel()
	f := newScheduled(t, func(s *inquiries.Settings) { s.Limits.DailyTokens, s.Limits.OpenMinutes = 100, 24*60 })
	use := func(run string, input int) {
		f.exec("INSERT INTO run_usage (run_id, space_id, source, models_json, updated_at) VALUES (?, ?, 'transcript', ?, 0)", run, space, fmt.Sprintf("[{\"model\":\"m\",\"input_tokens\":%d,\"output_tokens\":10,\"cache_write_tokens\":50,\"cache_read_tokens\":9999}]", input))
	}
	one, two := f.ask(alice, "1").ID, f.ask(alice, "2").ID
	f.svc.Step(f.ctx)
	run := f.answered(one)
	use(run, 39)
	three := f.ask(alice, "3").ID
	f.exec("UPDATE run_usage SET models_json = replace(models_json, ':39', ':40')")
	_, _, err := f.svc.Create(f.ctx, alice, space, "4", request("q"))
	wantCode(t, err, apperr.CodeRateLimited)
	f.ends(run, "exited", "none", "")
	f.svc.Step(f.ctx)
	f.wantStates("answered queued queued", one, two, three)
	f.clk.Advance(23*time.Hour + 55*time.Minute)
	f.svc.Step(f.ctx)
	f.wantStates("queued", two)
	f.exec("UPDATE inquiries SET expires_at = expires_at + 3600000000")
	f.clk.Advance(6 * time.Minute)
	f.svc.Step(f.ctx)
	f.wantStates("running", two)
}

// SM-INQ-018, SM-INQ-021, SM-INQ-024: nothing runs before an administrator confirmed the account, and none of what was
// confirmed may have changed.
func TestConfirmedAccount(t *testing.T) {
	t.Parallel()
	f := newScheduled(t, nil)
	gate := func() error {
		return f.s.W().TxNamed(f.ctx, "test.gate", func(tx *store.Tx) error { return inquiries.ConfirmedAccount(f.ctx, tx, space, acc) })
	}
	good := inquiries.Confirmation{AccountID: acc, NodeID: "nod_1", HarnessVersion: version}
	must(t, gate())
	f.exec("INSERT INTO accounts (id, name, kind, secret_enc, secret_rotated_at, created_at, created_by, updated_at) VALUES ('acc_key', 'key', 'anthropic_api_key', x'00', 0, 0, 't', 0)")
	f.exec("INSERT INTO nodes (id, name, state, protocol_minor, capabilities_json, created_at, created_by, updated_at) SELECT 'nod_2', 'n2', 'active', 22, capabilities_json, 0, 't', 0 FROM nodes")
	for what, c := range map[string]inquiries.Confirmation{"an unknown account": {AccountID: "acc_x", NodeID: "nod_1", HarnessVersion: version},
		"an API key": {AccountID: "acc_key", NodeID: "nod_1", HarnessVersion: version}, "another node": {AccountID: acc, NodeID: "nod_2", HarnessVersion: version},
		"another version": {AccountID: acc, NodeID: "nod_1", HarnessVersion: "2.1.317"}} {
		if err := f.svc.ConfirmAccount(f.ctx, admin, space, c); err == nil {
			t.Errorf("%s was confirmed", what)
		}
		must(t, gate())
	}
	for what, change := range map[string][2]string{
		"no confirmation":      {"CREATE TABLE kept AS SELECT * FROM inquiry_accounts; DELETE FROM inquiry_accounts", "INSERT INTO inquiry_accounts SELECT * FROM kept; DROP TABLE kept"},
		"a new credential":     {"UPDATE accounts SET secret_version = 2", "UPDATE accounts SET secret_version = 1"},
		"a disabled account":   {"UPDATE accounts SET enabled = 0", "UPDATE accounts SET enabled = 1"},
		"another node":         {"UPDATE spaces SET node_id = 'nod_2'", "UPDATE spaces SET node_id = 'nod_1'"},
		"a newer version":      {"UPDATE nodes SET capabilities_json = replace(capabilities_json, '2.1.358', '2.1.317')", "UPDATE nodes SET capabilities_json = replace(capabilities_json, '2.1.317', '2.1.358')"},
		"an unknown version":   {"UPDATE nodes SET capabilities_json = replace(capabilities_json, '2.1.358', '9.9.9')", "UPDATE nodes SET capabilities_json = replace(capabilities_json, '9.9.9', '2.1.358')"},
		"an old agent":         {"UPDATE nodes SET protocol_minor = 21", "UPDATE nodes SET protocol_minor = 22"},
		"normal work on it":    {"INSERT INTO space_accounts (space_id, account_id, harness, created_at, created_by) VALUES ('spc_a', 'acc_1', 'claude-code', 0, 't')", "DELETE FROM space_accounts"},
		"a block":              {"INSERT INTO inquiry_account_blocks (account_id, reason, blocked_at) VALUES ('acc_1', 'x', 0)", "DELETE FROM inquiry_account_blocks"},
		"a role named inquiry": {"INSERT INTO role_templates (id, slug, name, kind, created_at, created_by, updated_at) VALUES ('rtp_1', 'r', 'R', 'worker', 0, 't', 0); INSERT INTO space_roles (space_id, name, template_id, created_at, created_by, updated_at) VALUES ('spc_a', 'inquiry', 'rtp_1', 0, 't', 0)", "DELETE FROM space_roles; DELETE FROM role_templates"},
	} {
		f.exec(change[0])
		if err := gate(); apperr.CodeOf(err) != apperr.CodePrecondition {
			t.Errorf("%s: %v", what, err)
		}
		if st, err := f.svc.Account(f.ctx, space); err != nil || st.Problem == "" {
			t.Errorf("%s: no problem is shown: %+v, %v", what, st, err)
		}
		f.exec(change[1])
		if err := gate(); err != nil {
			t.Fatalf("after %s: %v", what, err)
		}
	}
	// Shared with normal work only when that was accepted.
	f.exec("INSERT INTO space_accounts (space_id, account_id, harness, created_at, created_by) VALUES ('spc_a', 'acc_1', 'claude-code', 0, 't')")
	wantCode(t, f.svc.ConfirmAccount(f.ctx, admin, space, good), apperr.CodePrecondition)
	good.Shared = true
	must(t, f.svc.ConfirmAccount(f.ctx, admin, space, good))
	must(t, gate())
	if st, err := f.svc.Account(f.ctx, space); err != nil || st.Problem != "" || st.Confirmed == nil || *st.Confirmed != good || st.ConfirmedBy != admin.ID {
		t.Errorf("%+v, %v", st, err)
	}
	// A restore asks for it again, and a queued inquiry of a space without a confirmation doesn't run.
	id := f.ask(alice, "k").ID
	must(t, f.s.W().TxNamed(f.ctx, "test.restore", func(tx *store.Tx) error { return inquiries.RestoreTx(f.ctx, tx, f.aw, nil) }))
	wantCode(t, gate(), apperr.CodePrecondition)
	f.svc.Step(f.ctx)
	f.wantStates("failed", id)
	set, err := f.svc.GetSettings(f.ctx, space)
	must(t, err)
	set.Enabled = true
	_, err = f.svc.SetSettings(f.ctx, admin, set)
	wantCode(t, err, apperr.CodePrecondition)
}

// The credential goes to the current run of a running inquiry only.
func TestRunAccount(t *testing.T) {
	t.Parallel()
	f := newScheduled(t, nil)
	id := f.ask(alice, "k").ID
	f.svc.Step(f.ctx)
	run := f.runOf(id)
	want := func(run, want string) {
		t.Helper()
		if got, err := f.svc.RunAccount(f.ctx, run); err != nil || got != want {
			t.Errorf("account %q, %v; want %q", got, err, want)
		}
	}
	want(run, acc)
	want("run_other", "")
	_, err := f.svc.Cancel(f.ctx, alice, space, id)
	must(t, err)
	want(run, "")
}

// Run goes on by itself and ends with its context.
func TestRunLoop(t *testing.T) {
	t.Parallel()
	f := newScheduled(t, nil)
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { defer close(done); f.svc.Run(ctx) }()
	id := f.ask(alice, "k").ID
	for deadline := time.Now().Add(10 * time.Second); f.states(id) != "running"; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the question starts no run")
		}
	}
	cancel()
	<-done
}
