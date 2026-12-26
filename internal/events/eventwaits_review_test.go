package events

import (
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// A pinned wait with fresh is not answered from the facts: it records nothing for the lookback and is not marked as one,
// while the same wait without fresh is.
func TestFreshDisablesTheLookback(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	cs := x.sub("suites", "github-check-suite", repoVars())
	x.proc(cs, "s1", suiteSubject, suite(t, 1, headSHA, "success", "github-actions"))
	plain := x.wait(eventwaits.Matcher{Kind: "check_suite", Repository: testRepository, HeadSHA: headSHA})
	fresh := x.wait(eventwaits.Matcher{Kind: "check_suite", Repository: testRepository, HeadSHA: headSHA, Fresh: true})
	if !plain.Lookback || plain.State != "matched" {
		t.Fatalf("plain: %+v", plain)
	}
	if fresh.Lookback || fresh.State != "open" {
		t.Fatalf("fresh was treated as a lookback: %+v", fresh)
	}
	// A wait answered at creation is audited as created and as resolved.
	var n int
	must(t, x.s.ReadDB().QueryRowContext(x.ctx, `SELECT count(*) FROM audit_events WHERE action = 'event_wait.resolved' AND target_id = ?`, plain.ID).Scan(&n))
	if n != 1 {
		t.Fatalf("%d resolved audit entries for a wait answered at creation, want 1", n)
	}
}

// A check suite wait with fresh counts only completions first received after the call: one first received before it but
// observed after it (the first observation failed, then a redelivery) does not count.
func TestCheckSuiteFreshCutsByFirstReceive(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	cs := x.sub("suites", "github-check-suite", repoVars())
	x.proc(cs, "early", suiteSubject, suite(t, 1, headSHA, "failure", "github-actions"))
	time.Sleep(2 * time.Millisecond)
	fresh := x.wait(eventwaits.Matcher{Kind: "check_suite", Repository: testRepository, HeadSHA: headSHA, Fresh: true})
	must(t, x.s.W().TxNamed(x.ctx, "forget", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(x.ctx, "DELETE FROM event_facts")
		return err
	}))
	x.proc(cs, "early", suiteSubject, suite(t, 1, headSHA, "failure", "github-actions"))
	if x.state(fresh.ID) != "open" {
		t.Fatal("a completion first received before the call counted for fresh")
	}
	x.proc(cs, "late", suiteSubject, suite(t, 1, headSHA, "success", "github-actions"))
	if w := x.get(fresh.ID); w.State != "matched" || w.Outcome.Result != "success" {
		t.Fatalf("fresh: %+v", w)
	}
}

// When a subscription is rescoped, the repositories it delivered before are no evidence for its new scope: waits it
// covered by evidence resolve as uncovered and new ones are refused.
func TestRescopeDropsCoverageEvidence(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	m := eventwaits.Matcher{Kind: "workflow_run", Repository: "acme/tool", HeadSHA: otherSHA}
	var wide *Subscription
	rows := func() int {
		var n int
		must(t, x.s.ReadDB().QueryRowContext(x.ctx, "SELECT count(*) FROM event_wait_coverage WHERE subscription_id = ?", wide.ID).Scan(&n))
		return n
	}
	wide = x.sub("wide", "github-workflow-run", map[string]string{"account_key": "acme"})
	x.proc(wide, "w2", "evt.github.acme.webhook.workflow_run.completed", ghPayload(t, "pulse-github-workflow_run-completed.json", func(p map[string]any) {
		sub(p, "repository")["full_name"] = "acme/tool"
	}))
	if rows() == 0 {
		t.Fatal("no coverage evidence")
	}
	open := x.wait(m)

	cur, err := x.svc.GetSubscription(x.ctx, "spc_a", wide.ID)
	must(t, err)
	_, err = x.svc.UpdateSubscription(x.ctx, admin, "spc_a", wide.ID, cur.Version, SubscriptionUpdate{Enabled: true, Vars: map[string]string{"account_key": "acme-new"}, Start: &Cursor{Policy: StartNew}})
	must(t, err)
	if n := rows(); n != 0 {
		t.Fatalf("%d evidence rows survived the rescope", n)
	}
	if w := x.get(open.ID); w.State != "uncovered" || w.EndReason != "subscription_changed" {
		t.Fatalf("the open wait kept its cover: %+v", w)
	}
	if _, err := x.tryWait("ins_r", m); apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Fatalf("a new wait was covered by stale evidence: %v", err)
	}
}

// A path entry keeps its first run, but a failure of a later run of the same file for the commit still fails the wait.
func TestPathEntryFailsOnASecondRunOfTheFile(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	ci := x.sub("ci", "github-workflow-run", repoVars())
	w := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, HeadSHA: headSHA,
		Workflows: []string{".github/workflows/ci.yml", ".github/workflows/lint.yml"}})
	x.proc(ci, "r1", runSubject, run(t, 1, 1, headSHA, "success", ".github/workflows/ci.yml", "CI")) // the push trigger
	x.proc(ci, "r2", runSubject, run(t, 2, 1, headSHA, "failure", ".github/workflows/ci.yml", "CI")) // the pull_request trigger
	if g := x.get(w.ID); g.State != "matched" || g.Outcome.Result != "failure" {
		t.Fatalf("a failing second run of the file was ignored: %+v", g)
	}
}
