package events

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

const (
	headSHA       = "6dcb09b5b57875f334f61aebed695e2e4193db5e"
	otherSHA      = "1111111111111111111111111111111111111111"
	reviewSubject = "evt.github.example-org.webhook.pull_request_review.submitted"
	runID         = 30433642
)

var waiter = audit.Actor{Type: audit.ActorAgent, ID: "run_w"}

// waitsFx ingests through Process into a wait service with a recording delivery hook and a fake clock for deadlines.
type waitsFx struct {
	*waitFx
	clk       *clock.Fake
	mu        sync.Mutex
	delivered map[string]int
}

func newWaitsFx(t *testing.T) *waitsFx {
	f := newFx(t)
	x := &waitsFx{clk: clock.NewFake(time.Now()), delivered: map[string]int{}}
	ew := eventwaits.New(f.s, eventwaits.Options{Clock: x.clk, Audit: f.svc.audit, Changes: changefeed.New(nil),
		Deliver: func(_ context.Context, _ *store.Tx, w *eventwaits.Wait) (string, error) {
			x.mu.Lock()
			defer x.mu.Unlock()
			x.delivered[w.ID]++
			return "msg_" + w.ID, nil
		}})
	f.svc.o.Waits = ew
	x.waitFx = &waitFx{fx: f, ew: ew}
	return x
}

func (x *waitsFx) deliveries(id string) int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.delivered[id]
}

// sub creates a subscription from a built-in template without waiting for its consumer: these tests call Process.
func (x *waitsFx) sub(name, slug string, vars map[string]string) *Subscription {
	x.t.Helper()
	ts, err := x.svc.ListTemplates(x.ctx)
	must(x.t, err)
	for _, tm := range ts {
		if tm.Slug == slug {
			s, err := x.svc.CreateSubscription(x.ctx, admin, "spc_a", SubscriptionInput{Name: name, ConnectionID: x.conn.ID, TemplateVersionID: tm.Versions[0].ID, Vars: vars})
			must(x.t, err)
			return s
		}
	}
	x.t.Fatalf("no template %s", slug)
	return nil
}

func (x *waitsFx) custom(name string, def template.Definition, delivery string) *Subscription {
	x.t.Helper()
	if def.Title == "" {
		def.Title = "t"
	}
	s, err := x.svc.CreateSubscription(x.ctx, admin, "spc_a", SubscriptionInput{Name: name, ConnectionID: x.conn.ID, Custom: &def, Delivery: delivery})
	must(x.t, err)
	return s
}

func repoVars() map[string]string {
	return map[string]string{"account_key": "example-org", "repository": testRepository}
}

func (x *waitsFx) tryWait(instance string, m eventwaits.Matcher) (*eventwaits.Created, error) {
	return x.ew.Create(x.ctx, eventwaits.CreateInput{SpaceID: "spc_a", InstanceID: instance, RunID: "run_w", RunKind: "worker", Actor: waiter, Matcher: m,
		Timeout: 30 * time.Minute, Note: "then merge"})
}

func (x *waitsFx) wait(m eventwaits.Matcher) *eventwaits.Wait {
	x.t.Helper()
	c, err := x.tryWait("ins_w", m)
	must(x.t, err)
	return c.Wait
}

func (x *waitsFx) get(id string) *eventwaits.Wait {
	x.t.Helper()
	w, err := x.ew.Get(x.ctx, "spc_a", id)
	must(x.t, err)
	return w
}

func (x *waitsFx) proc(s *Subscription, id, subject string, data []byte) {
	x.t.Helper()
	must(x.t, x.process(s, id, subject, data, Origin{}))
}

// run is a workflow_run.completed payload derived from the fixture.
func run(t *testing.T, id, attempt int, sha, conclusion, path, name string) []byte {
	return ghPayload(t, "pulse-github-workflow_run-completed.json", func(m map[string]any) {
		w := sub(m, "payload", "workflow_run")
		w["id"], w["run_attempt"], w["head_sha"], w["conclusion"], w["path"], w["name"] = id, attempt, sha, conclusion, path, name
	})
}

// runWithStatus is a workflow_run payload that has not completed.
func runWithStatus(t *testing.T, id, attempt int, status string) []byte {
	return ghPayload(t, "pulse-github-workflow_run-completed.json", func(m map[string]any) {
		w := sub(m, "payload", "workflow_run")
		w["id"], w["run_attempt"], w["head_sha"], w["conclusion"], w["status"] = id, attempt, headSHA, nil, status
		w["path"], w["name"] = ".github/workflows/ci.yml", "CI"
	})
}

func suite(t *testing.T, id int, sha, conclusion, app string) []byte {
	return ghPayload(t, "pulse-github-check_suite-completed.json", func(m map[string]any) {
		c := sub(m, "payload", "check_suite")
		c["id"], c["head_sha"], c["conclusion"] = id, sha, conclusion
		sub(c, "app")["slug"] = app
	})
}

func review(t *testing.T, id int, state string) []byte {
	return ghPayload(t, "pulse-github-pull_request_review-submitted.json", func(m map[string]any) {
		r := sub(m, "payload", "review")
		r["id"], r["state"] = id, state
	})
}

func (x *waitsFx) state(id string) string { return x.get(id).State }

// Done when: a fake Pulse event resolves a wait through Process, also when the template filters the event out (a
// success under the default failures-only CI subscription), exactly once, with the fixed fields in its outcome.
func TestProcessResolvesWorkflowRunWaits(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	ci := x.sub("ci", "github-workflow-run", repoVars())
	bySHA := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, HeadSHA: headSHA})
	byRun := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: "Example-Org/Tool", RunID: runID})
	byPR := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, PullRequest: 7})
	other := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, HeadSHA: otherSHA})
	if bySHA.State != "open" || bySHA.CoveredBy[0] != ci.ID {
		t.Fatalf("wait: %+v", bySHA)
	}
	x.proc(ci, "e1", runSubject, run(t, runID, 1, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	for _, id := range []string{bySHA.ID, byRun.ID, byPR.ID} {
		w := x.get(id)
		if w.State != "matched" || w.Outcome.Result != "success" || len(w.Outcome.Runs) != 1 || w.Outcome.Runs[0].ObjectID != "30433642" ||
			w.Outcome.Runs[0].EventID != "e1" || w.Outcome.Runs[0].InboxItemID != "" || x.deliveries(id) != 1 || w.MessageID != "msg_"+id {
			t.Fatalf("%s: %+v (delivered %d)", id, w, x.deliveries(id))
		}
	}
	if x.state(other.ID) != "open" {
		t.Fatal("a wait on another commit matched")
	}
	// The same event again and a later attempt find the waits resolved: nothing is delivered twice.
	x.proc(ci, "e1", runSubject, run(t, runID, 1, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	x.proc(ci, "e2", runSubject, run(t, runID, 2, headSHA, "failure", ".github/workflows/ci.yml", "CI"))
	if x.deliveries(bySHA.ID) != 1 || x.deliveries(byRun.ID) != 1 {
		t.Fatal("delivered twice")
	}
	// Audit and change feed.
	var n int
	must(t, x.s.ReadDB().QueryRowContext(x.ctx, `SELECT count(*) FROM audit_events WHERE action IN ('event_wait.created', 'event_wait.resolved')`).Scan(&n))
	if n != 7 {
		t.Fatalf("audit rows %d, want 7", n)
	}
}

func TestCheckSuiteWaits(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	cs := x.sub("suites", "github-check-suite", repoVars())
	app := x.wait(eventwaits.Matcher{Kind: "check_suite", Repository: testRepository, HeadSHA: headSHA, App: "github-actions"})
	any := x.wait(eventwaits.Matcher{Kind: "check_suite", Repository: testRepository, HeadSHA: headSHA})
	x.proc(cs, "s1", suiteSubject, suite(t, 1, headSHA, "timed_out", "example-ci"))
	if w := x.get(any.ID); w.State != "matched" || w.Outcome.Result != "failure" || w.Outcome.Runs[0].InboxItemID == "" {
		t.Fatalf("any app: %+v", w)
	}
	if x.state(app.ID) != "open" {
		t.Fatal("another app's suite matched")
	}
	x.proc(cs, "s2", suiteSubject, suite(t, 2, headSHA, "neutral", "github-actions"))
	if w := x.get(app.ID); w.State != "matched" || w.Outcome.Result != "success" {
		t.Fatalf("app: %+v", w)
	}
}

// fresh on a check suite counts only a completion first received after the call: a re-requested suite's new completion,
// not the one completed before (§5.3).
func TestCheckSuiteFresh(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	cs := x.sub("suites", "github-check-suite", repoVars())
	x.proc(cs, "s1", suiteSubject, suite(t, 1, headSHA, "failure", "github-actions"))
	plain := x.wait(eventwaits.Matcher{Kind: "check_suite", Repository: testRepository, HeadSHA: headSHA})
	if plain.State != "matched" || !plain.Outcome.Lookback {
		t.Fatalf("the lookback should answer a plain wait: %+v", plain)
	}
	fresh := x.wait(eventwaits.Matcher{Kind: "check_suite", Repository: testRepository, HeadSHA: headSHA, Fresh: true})
	if fresh.State != "open" {
		t.Fatalf("fresh answered from the past: %+v", fresh)
	}
	x.proc(cs, "s1", suiteSubject, suite(t, 1, headSHA, "failure", "github-actions")) // a late redelivery of the old completion
	if x.state(fresh.ID) != "open" {
		t.Fatal("the old completion counted for fresh")
	}
	// The suite is re-requested and completes again under a new event ID.
	x.proc(cs, "s1-again", suiteSubject, suite(t, 1, headSHA, "success", "github-actions"))
	if w := x.get(fresh.ID); w.State != "matched" || w.Outcome.Result != "success" || w.Outcome.Runs[0].EventID != "s1-again" {
		t.Fatalf("fresh: %+v", w)
	}
}

func TestWorkflowsProgressAndFailFast(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	ci := x.sub("ci", "github-workflow-run", repoVars())
	paths := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, HeadSHA: headSHA,
		Workflows: []string{".github/workflows/ci.yml", ".github/workflows/lint.yml", "E2E"}})
	failFast := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, PullRequest: 7, Workflows: []string{"Build", "Docs"}})
	x.clk.Advance(time.Second)
	x.proc(ci, "e1", runSubject, run(t, 1, 1, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	x.proc(ci, "e1", runSubject, run(t, 1, 1, headSHA, "success", ".github/workflows/ci.yml", "CI")) // redelivered: counted once
	x.proc(ci, "e2", runSubject, run(t, 2, 1, headSHA, "skipped", ".github/workflows/lint.yml", "Lint"))
	w := x.get(paths.ID)
	if w.State != "open" || len(w.Progress.Entries) != 2 || w.Progress.Entries[".github/workflows/ci.yml"].ObjectID != "1" {
		t.Fatalf("progress: %+v", w.Progress)
	}
	// E2E is a name two workflow files share: the first completion of either satisfies it, and both paths are listed.
	x.proc(ci, "e3", runSubject, run(t, 3, 1, otherSHA, "failure", ".github/workflows/e2e.yml", "E2E")) // another commit
	if x.state(paths.ID) != "open" {
		t.Fatal("another commit's run counted")
	}
	x.proc(ci, "e4", runSubject, run(t, 4, 1, headSHA, "success", ".github/workflows/e2e.yml", "E2E"))
	w = x.get(paths.ID)
	if w.State != "matched" || w.Outcome.Result != "success" || w.Outcome.Completed != 3 || w.Outcome.Expected != 3 || len(w.Outcome.Runs) != 3 ||
		len(w.Progress.Paths["E2E"]) != 1 || x.deliveries(w.ID) != 1 {
		t.Fatalf("all green: %+v", w)
	}
	// Fail fast: the first failing conclusion resolves the wait though Docs never ran.
	x.proc(ci, "e5", runSubject, run(t, 5, 1, headSHA, "success", ".github/workflows/build-a.yml", "Build"))
	x.proc(ci, "e6", runSubject, run(t, 6, 1, headSHA, "failure", ".github/workflows/build-b.yml", "Build")) // the name again: only adds its path
	if w := x.get(failFast.ID); w.State != "open" || len(w.Progress.Paths["Build"]) != 2 {
		t.Fatalf("an ambiguous name's second run decided it: %+v", w)
	}
	x.proc(ci, "e7", runSubject, run(t, 7, 1, headSHA, "cancelled", ".github/workflows/docs.yml", "Docs"))
	if w := x.get(failFast.ID); w.State != "matched" || w.Outcome.Result != "failure" || w.Outcome.Completed != 2 {
		t.Fatalf("fail fast: %+v", w)
	}
}

// A CI wait by pull request number is forward only: an earlier push's completed run does not answer it.
func TestPullRequestNumberCIWaitIsForwardOnly(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	ci := x.sub("ci", "github-workflow-run", repoVars())
	x.proc(ci, "old", runSubject, run(t, 1, 1, otherSHA, "success", ".github/workflows/ci.yml", "CI"))
	x.clk.Advance(time.Second)
	w := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, PullRequest: 7})
	if w.State != "open" || w.Lookback {
		t.Fatalf("a pull request CI wait looked back: %+v", w)
	}
	time.Sleep(2 * time.Millisecond) // the next delivery is received after the wait was created
	x.proc(ci, "new", runSubject, run(t, 2, 1, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	if g := x.get(w.ID); g.State != "matched" || g.Outcome.Runs[0].ObjectID != "2" {
		t.Fatalf("pull request wait: %+v", g)
	}
}

// The same event twice, through two subscriptions, as a replay of an old event and as a late redelivery: an unpinned
// wait counts only an event first received after it was created, live or redelivered.
func TestUnpinnedWaitsIgnoreOldEvents(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	ci := x.sub("ci", "github-workflow-run", repoVars())
	ci2 := x.sub("ci-also", "github-workflow-run", map[string]string{"account_key": "example-org", "owner": "example-org"})
	x.proc(ci, "early", runSubject, run(t, 1, 1, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	w := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, PullRequest: 7})
	if len(w.CoveredBy) != 2 {
		t.Fatalf("covered by %v", w.CoveredBy)
	}
	// The early event through the second subscription (its first delivery to the space was before the wait), and again
	// after its fact is gone (a late redelivery of an event SpaceMan no longer has a fact for).
	x.proc(ci2, "early", runSubject, run(t, 1, 1, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	must(t, x.s.W().TxNamed(x.ctx, "forget", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(x.ctx, "DELETE FROM event_facts")
		return err
	}))
	x.proc(ci, "early", runSubject, run(t, 1, 1, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	if x.state(w.ID) != "open" {
		t.Fatal("a late redelivery resolved an unpinned wait")
	}
	// A replay of an event new to the space is not live either.
	time.Sleep(2 * time.Millisecond)
	must(t, x.process(ci, "replayed", runSubject, run(t, 2, 1, headSHA, "success", ".github/workflows/ci.yml", "CI"), Origin{Kind: OriginReplay, ReplayID: "r1"}))
	if x.state(w.ID) != "open" {
		t.Fatal("a replay resolved an unpinned wait")
	}
	// A live event through both subscriptions resolves it once.
	x.proc(ci, "live", runSubject, run(t, 3, 1, headSHA, "failure", ".github/workflows/ci.yml", "CI"))
	x.proc(ci2, "live", runSubject, run(t, 3, 1, headSHA, "failure", ".github/workflows/ci.yml", "CI"))
	if g := x.get(w.ID); g.State != "matched" || g.Outcome.Result != "failure" || x.deliveries(w.ID) != 1 {
		t.Fatalf("live: %+v delivered %d", g, x.deliveries(w.ID))
	}
}

// fresh and min_attempt with a re-run completing before and after the call.
func TestFreshAndMinAttempt(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	ci := x.sub("ci", "github-workflow-run", repoVars())
	x.proc(ci, "a1", runSubject, run(t, runID, 1, headSHA, "failure", ".github/workflows/ci.yml", "CI"))
	// The agent asks for a re-run; attempt 2 completes before it calls: min_attempt finds it, fresh does not.
	x.proc(ci, "a2", runSubject, run(t, runID, 2, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	minA := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID, MinAttempt: 2})
	if minA.State != "matched" || minA.Outcome.Runs[0].Attempt != 2 {
		t.Fatalf("min_attempt before the call: %+v", minA)
	}
	fresh := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID, Fresh: true})
	if fresh.State != "open" || fresh.AfterAttempts["30433642"] != 2 {
		t.Fatalf("fresh before the call: %+v", fresh)
	}
	// min_attempt 3 waits for the next re-run; fresh counts it too, once it completes after the call.
	min3 := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID, MinAttempt: 3})
	plainSHA := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, HeadSHA: headSHA, Fresh: true})
	x.proc(ci, "a2", runSubject, run(t, runID, 2, headSHA, "success", ".github/workflows/ci.yml", "CI")) // redelivered
	if x.state(min3.ID) != "open" || x.state(fresh.ID) != "open" || x.state(plainSHA.ID) != "open" {
		t.Fatal("an attempt known at the call counted")
	}
	x.proc(ci, "a3", runSubject, run(t, runID, 3, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	for _, id := range []string{min3.ID, fresh.ID, plainSHA.ID} {
		if w := x.get(id); w.State != "matched" || w.Outcome.Runs[0].Attempt != 3 {
			t.Fatalf("after the call: %+v", w)
		}
	}
	// Without either, the lookback answers with the newest attempt it knows.
	if w := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID}); w.State != "matched" || w.Outcome.Runs[0].Attempt != 3 {
		t.Fatalf("plain lookback: %+v", w)
	}
	// With in-progress events (the progress template's subject): an attempt requested or underway at the call is not known
	// yet, so fresh does not store it and its completion counts; min_attempt counts the one it names.
	progress := x.custom("progress", template.Definition{Subject: "evt.github.example-org.webhook.workflow_run.*",
		Filters: []template.Filter{{Path: "data.repository.full_name", Op: "eq", Value: testRepository}}}, "")
	for _, c := range []struct {
		n      int
		status string
	}{{4, "requested"}, {5, "in_progress"}} {
		n, status := c.n, c.status
		subject := "evt.github.example-org.webhook.workflow_run." + status
		x.proc(progress, "a-"+status, subject, runWithStatus(t, runID, n, status))
		w := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID, Fresh: true})
		if _, known := w.AfterAttempts["30433642"]; known || w.State != "open" {
			t.Fatalf("%s: fresh stored an attempt that has not completed: %+v", status, w)
		}
		x.proc(progress, "done-"+status, runSubject, run(t, runID, n, headSHA, "success", ".github/workflows/ci.yml", "CI"))
		if w := x.get(w.ID); w.State != "matched" || w.Outcome.Runs[0].Attempt != int64(n) {
			t.Fatalf("%s: the completion of the attempt underway did not count: %+v", status, w)
		}
	}
	min6 := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID, MinAttempt: 6})
	fresh5 := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID, Fresh: true})
	if fresh5.AfterAttempts["30433642"] != 5 {
		t.Fatalf("a completed attempt is known to fresh: %+v", fresh5)
	}
	x.proc(progress, "a5-again", runSubject, run(t, runID, 5, headSHA, "failure", ".github/workflows/ci.yml", "CI"))
	if x.state(fresh5.ID) != "open" || x.state(min6.ID) != "open" {
		t.Fatal("a completed attempt known at the call counted")
	}
	x.proc(progress, "a6", runSubject, run(t, runID, 6, headSHA, "failure", ".github/workflows/ci.yml", "CI"))
	if w := x.get(fresh5.ID); w.State != "matched" || w.Outcome.Runs[0].Attempt != 6 || w.Outcome.Result != "failure" || x.state(min6.ID) != "matched" {
		t.Fatalf("attempt 6: %+v", w)
	}
}

// Terminal pull request states are answered by the lookback; a reopen replaces the fact, so a reopened pull request is
// not reported as closed.
func TestPullRequestWaits(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	prs := x.sub("prs", "github-pull-request", map[string]string{"account_key": "example-org", "repository": testRepository})
	x.proc(prs, "p1", prSubjectBase+"closed", prPayload(t, "closed", true))
	merged := x.wait(eventwaits.Matcher{Kind: "pull_request", Repository: testRepository, PullRequest: 7, Actions: []string{"merged"}})
	if merged.State != "matched" || merged.Outcome.Result != "merged" || !merged.Outcome.Lookback {
		t.Fatalf("merged lookback: %+v", merged)
	}
	time.Sleep(2 * time.Millisecond)
	x.proc(prs, "p2", prSubjectBase+"reopened", prPayload(t, "reopened", false))
	closed := x.wait(eventwaits.Matcher{Kind: "pull_request", Repository: testRepository, PullRequest: 7, Actions: []string{"closed"}})
	sync := x.wait(eventwaits.Matcher{Kind: "pull_request", Repository: testRepository, PullRequest: 7, Actions: []string{"synchronize", "ready_for_review"}})
	if closed.State != "open" || sync.State != "open" {
		t.Fatalf("a reopened pull request answered: %+v %+v", closed, sync)
	}
	time.Sleep(2 * time.Millisecond)
	x.proc(prs, "p3", prSubjectBase+"synchronize", prPayload(t, "synchronize", false))
	if w := x.get(sync.ID); w.State != "matched" || w.Outcome.Result != "synchronize" || w.Outcome.PullRequest.HeadSHA != headSHA {
		t.Fatalf("synchronize: %+v", w)
	}
	x.proc(prs, "p4", prSubjectBase+"closed", prPayload(t, "closed", false))
	if w := x.get(closed.ID); w.State != "matched" || w.Outcome.Result != "closed" {
		t.Fatalf("closed: %+v", w)
	}
}

// Review waits match submitted reviews only (reviews are also recorded when edited or dismissed), forward only.
func TestReviewWaits(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	reviews := x.custom("reviews", template.Definition{Subject: "evt.github.example-org.webhook.pull_request_review.*",
		Filters: []template.Filter{{Path: "data.repository.full_name", Op: "eq", Value: testRepository}}}, "")
	approved := x.wait(eventwaits.Matcher{Kind: "pull_request_review", Repository: testRepository, PullRequest: 7, Actions: []string{"approved"}})
	anyReview := x.wait(eventwaits.Matcher{Kind: "pull_request_review", Repository: testRepository, PullRequest: 7})
	time.Sleep(2 * time.Millisecond)
	x.proc(reviews, "r0", "evt.github.example-org.webhook.pull_request_review.dismissed", review(t, 1, "approved"))
	if x.state(approved.ID) != "open" || x.state(anyReview.ID) != "open" {
		t.Fatal("a dismissed review matched")
	}
	x.proc(reviews, "r1", reviewSubject, review(t, 2, "changes_requested"))
	if w := x.get(anyReview.ID); w.State != "matched" || w.Outcome.Result != "changes_requested" {
		t.Fatalf("any review: %+v", w)
	}
	if x.state(approved.ID) != "open" {
		t.Fatal("changes requested matched an approval wait")
	}
	x.proc(reviews, "r2", reviewSubject, review(t, 3, "APPROVED"))
	if w := x.get(approved.ID); w.State != "matched" || w.Outcome.Result != "approved" {
		t.Fatalf("approved: %+v", w)
	}
}

// The event kind sees only events the subscription accepted (its full filter set), on any subject; its outcome is a
// fixed summary.
func TestEventKindWaits(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	// The default CI subscription accepts failures only: a filtered success does not answer an event wait.
	ci := x.sub("ci", "github-workflow-run", repoVars())
	gh := x.wait(eventwaits.Matcher{Kind: "event", Subject: "evt.github.*.webhook.workflow_run.completed",
		Filters: []template.Filter{{Path: "data.payload.workflow_run.head_sha", Op: "eq", Value: headSHA}}})
	time.Sleep(2 * time.Millisecond)
	x.proc(ci, "ok", runSubject, run(t, 1, 1, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	if x.state(gh.ID) != "open" {
		t.Fatal("a filtered event answered an event wait")
	}
	x.proc(ci, "bad", runSubject, run(t, 2, 1, headSHA, "failure", ".github/workflows/ci.yml", "CI"))
	w := x.get(gh.ID)
	if w.State != "matched" || w.Outcome.Event == nil || w.Outcome.Event.EventID != "bad" || w.Outcome.Event.Subscription != "ci" ||
		w.Outcome.Event.InboxItemID == "" || w.Outcome.Runs != nil {
		t.Fatalf("github event wait: %+v", w)
	}
	// A non-GitHub subject: the subscription's own filters are its scope; the wait's filters narrow accepted events.
	deploys := x.custom("deploys", template.Definition{Subject: "evt.ops.deploy.*", Filters: []template.Filter{{Path: "data.env", Op: "ne", Value: "dev"}}}, "")
	prod := x.wait(eventwaits.Matcher{Kind: "event", Subject: "evt.ops.deploy.api", Filters: []template.Filter{{Path: "data.version", Op: "prefix", Value: "2."}}})
	time.Sleep(2 * time.Millisecond)
	x.proc(deploys, "d1", "evt.ops.deploy.api", []byte(`{"env":"dev","version":"2.0"}`))  // filtered by the subscription
	x.proc(deploys, "d2", "evt.ops.deploy.web", []byte(`{"env":"prod","version":"2.0"}`)) // another subject
	x.proc(deploys, "d3", "evt.ops.deploy.api", []byte(`{"env":"prod","version":"1.9"}`)) // the wait's filter
	if x.state(prod.ID) != "open" {
		t.Fatal("an event outside the wait matched")
	}
	x.proc(deploys, "d4", "evt.ops.deploy.api", []byte(`{"env":"prod","version":"2.1"}`))
	if w := x.get(prod.ID); w.State != "matched" || w.Outcome.Event.Subject != "evt.ops.deploy.api" || w.Outcome.Event.EventID != "d4" {
		t.Fatalf("deploy wait: %+v", w)
	}
	// An event received before the wait (redelivered later) does not count.
	late := x.wait(eventwaits.Matcher{Kind: "event", Subject: "evt.ops.deploy.api"})
	x.proc(deploys, "d4", "evt.ops.deploy.api", []byte(`{"env":"prod","version":"2.1"}`))
	if x.state(late.ID) != "open" {
		t.Fatal("a redelivery of an older event matched")
	}
}

func TestWaitCoverage(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	runOf := func(repo string) eventwaits.Matcher {
		return eventwaits.Matcher{Kind: "workflow_run", Repository: repo, HeadSHA: headSHA}
	}
	refused := func(m eventwaits.Matcher, why string) {
		t.Helper()
		if _, err := x.tryWait("ins_c", m); apperr.CodeOf(err) != apperr.CodePrecondition {
			t.Fatalf("%s: not refused: %v", why, err)
		}
	}
	covered := func(m eventwaits.Matcher, by ...string) {
		t.Helper()
		c, err := x.tryWait("ins_c", m)
		if err != nil {
			t.Fatalf("%v: %v", m, err)
		}
		if strings.Join(c.CoveredBy, ",") != strings.Join(by, ",") {
			t.Fatalf("%v covered by %v, want %v", m, c.CoveredBy, by)
		}
		if c.Wait.Open() {
			_, err = x.ew.Cancel(x.ctx, waiter, "spc_a", c.Wait.ID, eventwaits.CancelOptions{})
			must(t, err)
		}
	}
	refused(runOf(testRepository), "no subscription")
	// A repository variable covers its repository; an owner variable covers its owner's repositories.
	x.sub("repo", "github-workflow-run", repoVars())
	covered(runOf(testRepository), "repo")
	refused(runOf("example-org/other"), "another repository")
	x.sub("owner", "github-workflow-run", map[string]string{"account_key": "example-org", "owner": "example-org"})
	covered(runOf("example-org/other"), "owner")
	refused(runOf("someone/else"), "another owner")
	// An account-wide subscription covers a repository only with evidence of having delivered it.
	wide := x.sub("wide", "github-workflow-run", map[string]string{"account_key": "acme"})
	refused(runOf("acme/tool"), "account-wide without evidence")
	x.proc(wide, "w1", "evt.github.acme.webhook.workflow_run.completed", ghPayload(t, "pulse-github-workflow_run-completed.json", func(m map[string]any) {
		sub(m, "repository")["full_name"] = "acme/tool"
	}))
	covered(runOf("acme/tool"), "wide")
	// Custom definitions: an in filter names its repositories; a ne filter names none and is not account-wide, so it
	// covers nothing (one definition of account-wide, shared with ingestion's evidence).
	x.custom("in", template.Definition{Subject: "evt.github.example-org.webhook.check_suite.completed",
		Filters: []template.Filter{{Path: "data.repository.full_name", Op: "in", Values: []string{"example-org/a", "example-org/b"}}}}, "")
	ne := x.custom("ne", template.Definition{Subject: "evt.github.example-org.webhook.check_suite.completed",
		Filters: []template.Filter{{Path: "data.repository.full_name", Op: "ne", Value: "example-org/a"}}}, "")
	covered(eventwaits.Matcher{Kind: "check_suite", Repository: "example-org/B", HeadSHA: headSHA}, "in")
	refused(eventwaits.Matcher{Kind: "check_suite", Repository: "example-org/c", HeadSHA: headSHA}, "ne filter")
	x.proc(ne, "c1", suiteSubject, suite(t, 9, headSHA, "failure", "x"))
	if n := x.coverageRows(ne); n != 0 {
		t.Fatalf("an ne-scoped subscription left %d coverage rows", n)
	}
	// A core subscription covers; a disabled one does not.
	x.custom("core", template.Definition{Subject: "evt.github.example-org.webhook.pull_request.closed",
		Filters: []template.Filter{{Path: "data.repository.full_name", Op: "eq", Value: testRepository}}}, DeliveryCore)
	covered(eventwaits.Matcher{Kind: "pull_request", Repository: testRepository, PullRequest: 1, Actions: []string{"merged"}}, "core")
	refused(eventwaits.Matcher{Kind: "pull_request", Repository: testRepository, PullRequest: 1, Actions: []string{"merged", "reopened"}}, "one action not delivered")
	off := x.custom("off", template.Definition{Subject: "evt.github.example-org.webhook.pull_request_review.submitted"}, "")
	cur, _ := x.svc.GetSubscription(x.ctx, "spc_a", off.ID)
	_, err := x.svc.UpdateSubscription(x.ctx, admin, "spc_a", off.ID, cur.Version, SubscriptionUpdate{Enabled: false})
	must(t, err)
	refused(eventwaits.Matcher{Kind: "event", Subject: "evt.github.example-org.webhook.pull_request_review.submitted"}, "disabled")
}

// An owner-only subscription is not account-wide: it leaves no coverage row and covers its owner by its filter.
func TestOwnerOnlySubscriptionIsNotAccountWide(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	owner := x.sub("owner", "github-workflow-run", map[string]string{"account_key": "example-org", "owner": "example-org"})
	x.proc(owner, "e1", runSubject, runPayload(t, 1, "failure"))
	if _, ok := x.fact("workflow_run", "30433642"); !ok {
		t.Fatal("no fact")
	}
	if n := x.coverageRows(owner); n != 0 {
		t.Fatalf("an owner-scoped subscription left %d coverage rows", n)
	}
}

// Losing coverage resolves open waits as uncovered (decision B): on disable, delete, a scope change and a template publish
// that narrows a follow-latest subscription, but not while another subscription still covers them.
func TestUncoveredWhenCoverageGoes(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	m := func(c byte) eventwaits.Matcher {
		return eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, HeadSHA: strings.Repeat(string(c), 40)}
	}
	update := func(s *Subscription, u SubscriptionUpdate) {
		t.Helper()
		cur, err := x.svc.GetSubscription(x.ctx, "spc_a", s.ID)
		must(t, err)
		_, err = x.svc.UpdateSubscription(x.ctx, admin, "spc_a", s.ID, cur.Version, u)
		must(t, err)
	}
	// Disable.
	a := x.sub("a", "github-workflow-run", repoVars())
	w1 := x.wait(m('1'))
	update(a, SubscriptionUpdate{Enabled: false, Vars: repoVars()})
	if w := x.get(w1.ID); w.State != "uncovered" || w.EndReason != "subscription_disabled" || w.Outcome.Subscriptions[0] != "a" || x.deliveries(w.ID) != 1 {
		t.Fatalf("disable: %+v", w)
	}
	// Two cover it: deleting one keeps it open with the other as its cover; deleting both resolves it.
	b := x.sub("b", "github-workflow-run", repoVars())
	c := x.sub("c", "github-workflow-run", map[string]string{"account_key": "example-org", "owner": "example-org"})
	w2 := x.wait(m('2'))
	must(t, x.svc.DeleteSubscription(x.ctx, admin, "spc_a", b.ID))
	if w := x.get(w2.ID); w.State != "open" || len(w.CoveredBy) != 1 || w.CoveredBy[0] != c.ID {
		t.Fatalf("still covered: %+v", w)
	}
	must(t, x.svc.DeleteSubscription(x.ctx, admin, "spc_a", c.ID))
	if w := x.get(w2.ID); w.State != "uncovered" || w.EndReason != "subscription_deleted" {
		t.Fatalf("delete: %+v", w)
	}
	// A scope change: the repository variable moves to another repository.
	d := x.sub("d", "github-workflow-run", repoVars())
	w3 := x.wait(m('3'))
	update(d, SubscriptionUpdate{Enabled: true, Vars: map[string]string{"account_key": "example-org", "repository": "example-org/other"}})
	if w := x.get(w3.ID); w.State != "uncovered" || w.EndReason != "subscription_changed" {
		t.Fatalf("scope change: %+v", w)
	}
	// A template publish that narrows a follow-latest subscription.
	def := template.Definition{Subject: "evt.github.example-org.webhook.workflow_run.completed", Title: "t",
		Filters: []template.Filter{{Path: "data.repository.owner.login", Op: "eq", Value: "example-org"}}}
	tm, err := x.svc.CreateTemplate(x.ctx, admin, "org-ci", "Org CI", "", def)
	must(t, err)
	v1, _, err := x.svc.Publish(x.ctx, admin, tm.Versions[0].ID)
	must(t, err)
	_, err = x.svc.CreateSubscription(x.ctx, admin, "spc_a", SubscriptionInput{Name: "follow", ConnectionID: x.conn.ID, TemplateVersionID: v1.ID, Follow: "latest"})
	must(t, err)
	w4 := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: "example-org/web", HeadSHA: headSHA})
	untouched := x.wait(m('5')) // covered by follow too, and by nothing else; stays covered after a publish that keeps it
	def.Filters = append(def.Filters, template.Filter{Path: "data.repository.full_name", Op: "eq", Value: testRepository})
	v2, err := x.svc.SaveDraft(x.ctx, admin, tm.ID, def, "only the tool")
	must(t, err)
	_, held, err := x.svc.Publish(x.ctx, admin, v2.ID)
	if err != nil || len(held) != 0 {
		t.Fatalf("publish: %v %v", held, err)
	}
	if w := x.get(w4.ID); w.State != "uncovered" || w.EndReason != "subscription_changed" {
		t.Fatalf("narrowing publish: %+v", w)
	}
	if w := x.get(untouched.ID); w.State != "open" {
		t.Fatalf("a wait still covered was resolved: %+v", w)
	}
}

// A failed run is accepted by the failures-only CI subscription (an inbox item is made, no filtering), and the accepted
// delivery branch hands it to the wait observer too: the wait resolves with the inbox item recorded.
func TestProcessResolvesWaitOnAcceptedEvent(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	ci := x.sub("ci", "github-workflow-run", repoVars())
	w := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, HeadSHA: headSHA})
	x.proc(ci, "e1", runSubject, run(t, runID, 1, headSHA, "failure", ".github/workflows/ci.yml", "CI"))
	got := x.get(w.ID)
	if got.State != "matched" || got.Outcome.Result != "failure" || len(got.Outcome.Runs) != 1 || got.Outcome.Runs[0].InboxItemID == "" || x.deliveries(w.ID) != 1 {
		t.Fatalf("wait after an accepted event: %+v (delivered %d)", got, x.deliveries(w.ID))
	}
}
