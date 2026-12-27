package events

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

const (
	runSubject     = "evt.github.example-org.webhook.workflow_run.completed"
	suiteSubject   = "evt.github.example-org.webhook.check_suite.completed"
	prSubjectBase  = "evt.github.example-org.webhook.pull_request."
	testRepository = "example-org/tool"
)

// ghPayload reads a go-pulse-github fixture and lets the test change it.
func ghPayload(t *testing.T, file string, edit func(m map[string]any)) []byte {
	t.Helper()
	b, err := os.ReadFile("template/testdata/" + file)
	must(t, err)
	var m map[string]any
	must(t, json.Unmarshal(b, &m))
	if edit != nil {
		edit(m)
	}
	out, err := json.Marshal(m)
	must(t, err)
	return out
}

func sub(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		m = m[k].(map[string]any)
	}
	return m
}

func runPayload(t *testing.T, attempt int, conclusion string) []byte {
	return ghPayload(t, "pulse-github-workflow_run-completed.json", func(m map[string]any) {
		w := sub(m, "payload", "workflow_run")
		w["run_attempt"], w["conclusion"] = attempt, conclusion
	})
}

func suitePayload(t *testing.T, conclusion string) []byte {
	return ghPayload(t, "pulse-github-check_suite-completed.json", func(m map[string]any) { sub(m, "payload", "check_suite")["conclusion"] = conclusion })
}

func prPayload(t *testing.T, action string, merged bool) []byte {
	return ghPayload(t, "pulse-github-pull_request-opened.json", func(m map[string]any) {
		p := sub(m, "payload")
		p["action"] = action
		pr := sub(p, "pull_request")
		pr["merged"] = merged
		pr["state"] = "open"
		if action == "closed" {
			pr["state"] = "closed"
		}
	})
}

// waitFx is a fixture whose ingestion records event-wait facts.
type waitFx struct {
	*fx
	ew *eventwaits.Service
}

func newWaitFx(t *testing.T) *waitFx {
	f := newFx(t)
	w := &waitFx{fx: f, ew: eventwaits.New(f.s, eventwaits.Options{})}
	f.svc.o.Waits = w.ew
	return w
}

func (w *waitFx) process(sub *Subscription, id, subject string, data []byte, o Origin) error {
	return w.svc.Process(w.ctx, sub.ID, template.Event{ID: id, Subject: subject, Type: "github.webhook", Data: data}, 1, o)
}

func (w *waitFx) fact(kind, key string) (db.EventFact, bool) {
	w.t.Helper()
	f, err := w.s.R().GetEventFact(w.ctx, db.GetEventFactParams{SpaceID: "spc_a", Kind: kind, Repository: testRepository, ObjectKey: key, Source: ""})
	if err != nil {
		return f, false
	}
	return f, true
}

func (w *waitFx) factCount() int {
	var n int
	must(w.t, w.s.ReadDB().QueryRowContext(w.ctx, "SELECT count(*) FROM event_facts").Scan(&n))
	return n
}

func (w *waitFx) ci(name string, vars map[string]string) *Subscription {
	if vars == nil {
		vars = map[string]string{"account_key": "example-org", "repository": testRepository}
	}
	return w.subscribeSlug("spc_a", name, "github-workflow-run", vars)
}

// Done when: a fake Pulse event through Process leaves the expected fact, including the successful completion that the CI
// template filters out by default (a filtered event is still schema-valid and in the repository scope).
func TestProcessLeavesFacts(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	s := w.ci("ci", nil)
	must(t, w.process(s, "evt-fail", runSubject, runPayload(t, 1, "failure"), Origin{}))
	got, ok := w.fact("workflow_run", "30433642")
	if !ok || got.Conclusion != "failure" || got.Status != "completed" || got.Attempt != 1 || got.HeadSha != "6dcb09b5b57875f334f61aebed695e2e4193db5e" ||
		got.Path != ".github/workflows/ci.yml" || got.PullRequests != "[7]" || got.EventID != "evt-fail" || got.InboxItemID == "" || got.SubscriptionID != s.ID || got.ReceivedAt == 0 {
		t.Fatalf("fact %+v ok=%v", got, ok)
	}
	// A success is filtered by the template (failures only by default): no item, but the fact says so.
	must(t, w.process(s, "evt-ok", runSubject, runPayload(t, 2, "success"), Origin{}))
	got, _ = w.fact("workflow_run", "30433642")
	if got.Conclusion != "success" || got.Attempt != 2 || got.InboxItemID != "" || w.outcomes("spc_a", s.ID)[OutcomeFiltered] != 1 || len(w.items("spc_a")) != 1 {
		t.Fatalf("filtered fact %+v outcomes %v", got, w.outcomes("spc_a", s.ID))
	}
	// A repository-scoped subscription proves its scope by its filters and leaves no coverage row (§4 (3)).
	if n := w.coverageRows(s); n != 0 {
		t.Fatalf("coverage rows of a repository-scoped subscription = %d, want 0", n)
	}
	wide := w.wide("wide")
	must(t, w.process(wide, "evt-wide", runSubject, runPayload(t, 3, "failure"), Origin{}))
	if n := w.coverageRows(wide); n != 1 {
		t.Fatalf("coverage rows of an account-wide subscription = %d, want 1", n)
	}
}

func (w *waitFx) coverageRows(s *Subscription) int {
	var n int
	must(w.t, w.s.ReadDB().QueryRowContext(w.ctx, "SELECT count(*) FROM event_wait_coverage WHERE space_id = 'spc_a' AND subscription_id = ? AND repository = ?", s.ID, testRepository).Scan(&n))
	return n
}

// wide is an account-wide workflow-run subscription (no repository or owner filter).
func (w *waitFx) wide(name string) *Subscription {
	return w.subscribeSlug("spc_a", name, "github-workflow-run", map[string]string{"account_key": "example-org"})
}

// An event outside the subscription's repository scope leaves nothing, whether or not it is filtered.
func TestFactsStayInRepositoryScope(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	s := w.ci("ci", nil)
	other := ghPayload(t, "pulse-github-workflow_run-completed.json", func(m map[string]any) {
		sub(m, "repository")["full_name"] = "example-org/other"
	})
	must(t, w.process(s, "evt-other", runSubject, other, Origin{}))
	if w.factCount() != 0 || w.outcomes("spc_a", s.ID)[OutcomeFiltered] != 1 {
		t.Fatalf("facts %d outcomes %v", w.factCount(), w.outcomes("spc_a", s.ID))
	}
	// An account-wide subscription (no repository variable) is in scope for every repository of the account.
	wide := w.subscribeSlug("spc_a", "wide", "github-workflow-run", map[string]string{"account_key": "example-org"})
	must(t, w.process(wide, "evt-other2", runSubject, other, Origin{}))
	if w.factCount() != 1 {
		t.Fatalf("account-wide facts = %d, want 1", w.factCount())
	}
}

// Fact order: a higher attempt replaces; an older attempt never does; a redelivery is a no-op; a check-suite re-request with
// a new event ID replaces the fact, and a redelivered older completion does not.
func TestFactOrder(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	s := w.ci("ci", map[string]string{"account_key": "example-org", "repository": testRepository, "include_successes": "true"})
	gap := func() { time.Sleep(3 * time.Millisecond) }
	must(t, w.process(s, "r-a1", runSubject, runPayload(t, 1, "failure"), Origin{}))
	gap()
	must(t, w.process(s, "r-a2", runSubject, runPayload(t, 2, "success"), Origin{}))
	gap()
	must(t, w.process(s, "r-a1", runSubject, runPayload(t, 1, "failure"), Origin{})) // redelivery of the older attempt
	if f, _ := w.fact("workflow_run", "30433642"); f.Attempt != 2 || f.Conclusion != "success" || f.EventID != "r-a2" {
		t.Fatalf("after redelivery of attempt 1: %+v", f)
	}
	must(t, w.process(s, "r-late", runSubject, runPayload(t, 1, "cancelled"), Origin{})) // first seen late, but an older attempt
	if f, _ := w.fact("workflow_run", "30433642"); f.Attempt != 2 {
		t.Fatalf("an older attempt replaced the fact: %+v", f)
	}
	// The same attempt and status from the same event ID again: nothing changes, not even the receive time.
	before, _ := w.fact("workflow_run", "30433642")
	must(t, w.process(s, "r-a2", runSubject, runPayload(t, 2, "success"), Origin{}))
	if after, _ := w.fact("workflow_run", "30433642"); after != before {
		t.Fatalf("a redelivery changed the fact: %+v -> %+v", before, after)
	}

	cs := w.subscribeSlug("spc_a", "suite", "github-check-suite", map[string]string{"account_key": "example-org", "repository": testRepository, "include_successes": "true"})
	must(t, w.process(cs, "s-1", suiteSubject, suitePayload(t, "failure"), Origin{}))
	gap()
	must(t, w.process(cs, "s-2", suiteSubject, suitePayload(t, "success"), Origin{})) // the re-requested suite completes again
	if f, _ := w.fact("check_suite", "118578147"); f.EventID != "s-2" || f.Conclusion != "success" || f.Attempt != 0 || f.Name != "example-ci" {
		t.Fatalf("re-request did not replace the suite fact: %+v", f)
	}
	gap()
	must(t, w.process(cs, "s-1", suiteSubject, suitePayload(t, "failure"), Origin{})) // the older completion, redelivered
	if f, _ := w.fact("check_suite", "118578147"); f.EventID != "s-2" || f.Conclusion != "success" {
		t.Fatalf("a redelivered older completion replaced the suite fact: %+v", f)
	}
}

func TestPullRequestFacts(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	s := w.subscribeSlug("spc_a", "prs", "github-pull-request", map[string]string{"account_key": "example-org", "repository": testRepository})
	steps := []struct {
		id, action string
		merged     bool
		want       string
	}{{"p1", "opened", false, "open"}, {"p2", "closed", false, "closed"}, {"p3", "reopened", false, "open"}, {"p4", "closed", true, "merged"}}
	for _, st := range steps {
		time.Sleep(3 * time.Millisecond)
		must(t, w.process(s, st.id, prSubjectBase+st.action, prPayload(t, st.action, st.merged), Origin{}))
		f, ok := w.fact("pull_request", "7")
		if !ok || f.PrState != st.want || f.EventID != st.id || f.HeadSha == "" {
			t.Fatalf("after %s: %+v ok=%v, want state %s", st.action, f, ok, st.want)
		}
	}
	// An older event redelivered later never replaces the newer state.
	time.Sleep(3 * time.Millisecond)
	must(t, w.process(s, "p3", prSubjectBase+"reopened", prPayload(t, "reopened", false), Origin{}))
	if f, _ := w.fact("pull_request", "7"); f.PrState != "merged" {
		t.Fatalf("a redelivered reopened event replaced the merged state: %+v", f)
	}
}

// Quarantined events (invalid payload, too deep, a subscription that no longer binds) never write facts; a filtered event
// that is too deep writes nothing either and its delivery outcome stays filtered.
func TestQuarantinedAndTooDeepEventsWriteNoFacts(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	s := w.ci("ci", nil)
	process := func(id string, data []byte, depth string) error {
		return w.svc.Process(w.ctx, s.ID, template.Event{ID: id, Subject: runSubject, Type: "t", Data: data, Depth: depth}, 1, Origin{})
	}
	// A custom definition with an input schema: a payload that breaks it is quarantined before its filters run.
	def := template.Definition{Subject: "evt.github.example-org.webhook.workflow_run.completed", Title: "t", Body: "b",
		InputSchema: json.RawMessage(`{"type":"object","required":["payload"]}`)}
	strict, err := w.svc.CreateSubscription(w.ctx, admin, "spc_a", SubscriptionInput{Name: "strict", ConnectionID: w.conn.ID, Custom: &def})
	must(t, err)
	if err := w.svc.Process(w.ctx, strict.ID, template.Event{ID: "bad", Subject: runSubject, Type: "t", Data: []byte(`{"repository":{"full_name":"example-org/tool"}}`)}, 1, Origin{}); err == nil {
		t.Fatal("an invalid payload was not quarantined")
	}
	if err := process("deep", runPayload(t, 1, "failure"), "50"); err == nil {
		t.Fatal("a too-deep accepted event was not quarantined")
	}
	if n := w.factCount(); n != 0 {
		t.Fatalf("quarantined events wrote %d facts", n)
	}
	must(t, process("deep-filtered", runPayload(t, 1, "success"), "50"))
	if n := w.factCount(); n != 0 || w.outcomes("spc_a", s.ID)[OutcomeFiltered] != 1 {
		t.Fatalf("a too-deep filtered event: %d facts, outcomes %v", n, w.outcomes("spc_a", s.ID))
	}
	// The same filtered event within the depth limit does write.
	must(t, process("shallow-filtered", runPayload(t, 1, "success"), "1"))
	if n := w.factCount(); n != 1 {
		t.Fatalf("facts = %d, want 1", n)
	}
	// A subscription whose variables no longer bind quarantines every event.
	must(t, w.s.W().TxNamed(w.ctx, "break", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(w.ctx, `UPDATE event_subscriptions SET vars_json = '{"repository":"not a repository"}' WHERE id = ?`, s.ID)
		return err
	}))
	if err := process("unbound", runPayload(t, 3, "failure"), ""); err == nil {
		t.Fatal("an event on a subscription that does not bind was not quarantined")
	}
	if f, _ := w.fact("workflow_run", "30433642"); f.Attempt != 1 {
		t.Fatalf("a bind failure wrote a fact: %+v", f)
	}
}

type failingWaits struct{ calls int }

func (f *failingWaits) Observe(context.Context, eventwaits.Observation) error {
	f.calls++
	return errors.New("storage unavailable")
}

// An Observe failure naks (Process returns the error) up to the bound and then acknowledges, counting the failure; a core
// subscription cannot be redelivered, so it never returns the error.
func TestObserveFailureBound(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	fw := &failingWaits{}
	w.svc.o.Waits = fw
	s := w.ci("ci", nil)
	data := runPayload(t, 1, "failure")
	for attempt := 1; attempt <= 4; attempt++ {
		if err := w.process(s, "e1", runSubject, data, Origin{}); err == nil {
			t.Fatalf("attempt %d: want a nak", attempt)
		}
	}
	if err := w.process(s, "e1", runSubject, data, Origin{}); err != nil {
		t.Fatalf("attempt 5: %v, want an acknowledgement", err)
	}
	if fw.calls != 5 || len(w.items("spc_a")) != 1 || w.outcomes("spc_a", s.ID)[OutcomeAccepted] != 1 || w.outcomes("spc_a", s.ID)[OutcomeDuplicate] != 4 {
		t.Fatalf("calls %d items %d outcomes %v", fw.calls, len(w.items("spc_a")), w.outcomes("spc_a", s.ID))
	}
	// Another event starts its own count.
	if err := w.process(s, "e2", runSubject, data, Origin{}); err == nil {
		t.Fatal("a new event's first failure must nak")
	}
	core := w.coreSubscribe("spc_a", "core-ci")
	if err := w.process(core, "e3", runSubject, data, Origin{}); err != nil {
		t.Fatalf("core subscription: %v, want nil (it cannot be redelivered)", err)
	}
}

// A crash between deliver and Observe: the delivery and item are committed, no fact exists; the redelivery records a
// duplicate and recovers the fact.
func TestCrashBetweenDeliverAndObserveRecovers(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	s := w.ci("ci", nil)
	data := runPayload(t, 1, "failure")
	w.svc.hookAfterDeliver = errors.New("crash")
	if err := w.process(s, "crash-1", runSubject, data, Origin{}); err == nil {
		t.Fatal("want the crash returned (nak)")
	}
	if w.factCount() != 0 || w.outcomes("spc_a", s.ID)[OutcomeAccepted] != 1 || len(w.items("spc_a")) != 1 {
		t.Fatalf("after the crash: %d facts, outcomes %v", w.factCount(), w.outcomes("spc_a", s.ID))
	}
	w.svc.hookAfterDeliver = nil
	must(t, w.process(s, "crash-1", runSubject, data, Origin{}))
	f, ok := w.fact("workflow_run", "30433642")
	if !ok || f.EventID != "crash-1" || w.outcomes("spc_a", s.ID)[OutcomeDuplicate] != 1 || len(w.items("spc_a")) != 1 {
		t.Fatalf("after the redelivery: %+v ok=%v outcomes %v", f, ok, w.outcomes("spc_a", s.ID))
	}
}

// Coverage is touched at most once an hour per (subscription, repository).
func TestCoverageIsThrottled(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	s := w.wide("ci")
	seen := func() int64 {
		var at int64
		must(t, w.s.ReadDB().QueryRowContext(w.ctx, "SELECT seen_at FROM event_wait_coverage WHERE subscription_id = ?", s.ID).Scan(&at))
		return at
	}
	must(t, w.process(s, "c1", runSubject, runPayload(t, 1, "failure"), Origin{}))
	first := seen()
	time.Sleep(3 * time.Millisecond)
	must(t, w.process(s, "c2", runSubject, runPayload(t, 2, "failure"), Origin{}))
	if got := seen(); got != first {
		t.Fatalf("coverage refreshed within the hour: %d -> %d", first, got)
	}
}

// A cancelled handler context (a halt's drain timeout, shutdown) returns the Observe error on a durable subscription, so
// the event is nak'd and redelivered instead of acknowledged without its fact; a core subscription returns nil. Neither
// counts as an Observe failure.
func TestCancelledObserveNaksDurableEvent(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	var cancel context.CancelFunc
	w.svc.o.Waits = waitsFunc(func(ctx context.Context, _ eventwaits.Observation) error { cancel(); return ctx.Err() })
	s := w.ci("ci", nil)
	data := runPayload(t, 1, "failure")
	run := func(sub *Subscription, id string, attempt int64) error {
		var ctx context.Context
		ctx, cancel = context.WithCancel(w.ctx)
		defer cancel()
		return w.svc.Process(ctx, sub.ID, template.Event{ID: id, Subject: runSubject, Type: "github.webhook", Data: data}, 1, Origin{attempt: attempt})
	}
	if err := run(s, "c1", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("first attempt: %v, want the cancellation (nak)", err)
	}
	if err := run(s, "c1", maxObserveAttempts); !errors.Is(err, context.Canceled) {
		t.Fatalf("last attempt: %v, want the cancellation (nak) even at the bound", err)
	}
	if err := run(w.coreSubscribe("spc_a", "core-ci"), "c2", 1); err != nil {
		t.Fatalf("core subscription: %v, want nil", err)
	}
}

type waitsFunc func(context.Context, eventwaits.Observation) error

func (f waitsFunc) Observe(ctx context.Context, o eventwaits.Observation) error { return f(ctx, o) }

func (waitsFunc) RecheckCoverage(context.Context, *store.Tx, eventwaits.CoverageChange) error {
	return nil
}

func (*failingWaits) RecheckCoverage(context.Context, *store.Tx, eventwaits.CoverageChange) error {
	return nil
}

// The owner variable scopes facts like the repository does: an event of another owner leaves nothing.
func TestFactsStayInOwnerScope(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	s := w.subscribeSlug("spc_a", "owner", "github-workflow-run", map[string]string{"account_key": "example-org", "owner": "example-org"})
	other := ghPayload(t, "pulse-github-workflow_run-completed.json", func(m map[string]any) {
		sub(m, "repository", "owner")["login"] = "other-org"
	})
	must(t, w.process(s, "o-other", runSubject, other, Origin{}))
	if w.factCount() != 0 {
		t.Fatalf("a fact of another owner was recorded")
	}
	must(t, w.process(s, "o-own", runSubject, runPayload(t, 1, "failure"), Origin{}))
	if w.factCount() != 1 {
		t.Fatalf("facts = %d for the subscription's own owner, want 1", w.factCount())
	}
}

// A submitted review leaves a review fact keyed by the review ID with the lowercased state.
func TestReviewFacts(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	s := w.subscribeSlug("spc_a", "reviews", "github-pr-review", map[string]string{"account_key": "example-org", "repository": testRepository})
	data := ghPayload(t, "pulse-github-pull_request_review-submitted.json", func(m map[string]any) { sub(m, "payload", "review")["state"] = "CHANGES_REQUESTED" })
	must(t, w.process(s, "rv-1", "evt.github.example-org.webhook.pull_request_review.submitted", data, Origin{}))
	f, ok := w.fact("pull_request_review", "6001")
	if !ok || f.Status != "completed" || f.Conclusion != "changes_requested" || f.PullRequests != "[7]" || f.HeadSha != "6dcb09b5b57875f334f61aebed695e2e4193db5e" || f.EventID != "rv-1" {
		t.Fatalf("review fact %+v ok=%v", f, ok)
	}
}

// A replayed event goes through the same ordering: it writes a fact that is newer and leaves a newer one alone.
func TestReplayedEventsObeyOrdering(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	s := w.ci("ci", nil)
	replay := Origin{Kind: OriginReplay}
	must(t, w.process(s, "rp-1", runSubject, runPayload(t, 1, "failure"), replay))
	if f, ok := w.fact("workflow_run", "30433642"); !ok || f.EventID != "rp-1" || w.outcomes("spc_a", s.ID)[OutcomeReplayed] != 1 {
		t.Fatalf("replayed fact %+v ok=%v outcomes %v", f, ok, w.outcomes("spc_a", s.ID))
	}
	must(t, w.process(s, "rp-2", runSubject, runPayload(t, 2, "failure"), replay))
	must(t, w.process(s, "rp-3", runSubject, runPayload(t, 1, "cancelled"), replay))
	if f, _ := w.fact("workflow_run", "30433642"); f.Attempt != 2 || f.EventID != "rp-2" {
		t.Fatalf("a replayed older attempt replaced the fact: %+v", f)
	}
}

// An event that does not change the fact (a redelivery, an older attempt) still proves the repository is seen through
// the subscription that carried it (§4 (3)).
func TestNoOpEventStillTouchesCoverage(t *testing.T) {
	t.Parallel()
	w := newWaitFx(t)
	first, second := w.wide("first"), w.wide("second")
	must(t, w.process(first, "n-1", runSubject, runPayload(t, 1, "failure"), Origin{}))
	must(t, w.process(second, "n-1", runSubject, runPayload(t, 1, "failure"), Origin{})) // the same event through another subscription
	if w.coverageRows(second) != 1 {
		t.Fatalf("a no-op event left no coverage row for the subscription that carried it")
	}
}
