package eventwaits

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

const (
	tRepo    = "o/r"
	tSubject = "evt.github.acct.webhook.workflow_run.completed"
)

var agent = audit.Actor{Type: audit.ActorAgent, ID: "run_1"}

// wfx is a store with one space and one repository-scoped workflow-run subscription (a custom definition), a fake
// clock and a recording delivery hook. Events are offered to Observe directly.
type wfx struct {
	t         *testing.T
	ctx       context.Context
	s         *store.Store
	clk       *clock.Fake
	svc       *Service
	mu        sync.Mutex
	delivered map[string]int
}

func newWFX(t *testing.T, o Options) *wfx {
	t.Helper()
	x := &wfx{t: t, ctx: context.Background(), clk: clock.NewFake(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)), delivered: map[string]int{}}
	x.s = storetest.Open(t, storetest.WithClock(x.clk))
	o.Clock, o.Changes = x.clk, changefeed.New(nil)
	o.Deliver = func(_ context.Context, _ *store.Tx, w *Wait) (string, error) {
		x.mu.Lock()
		defer x.mu.Unlock()
		x.delivered[w.ID]++
		return "msg_" + w.ID, nil
	}
	x.svc = New(x.s, o)
	def := `{"subject":"` + tSubject + `","variables":[],"filters":[{"path":"data.repository.full_name","op":"eq","value":"o/r"}],"title":"t","body":""}`
	x.exec(
		`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`,
		`INSERT INTO event_connections (id, name, kind, url, creds_enc, client_id, created_at, created_by, updated_at) VALUES ('ecn_1', 'p', 'pulse', 'nats://x', x'00', 'c', 0, 't', 0)`,
		`INSERT INTO event_subscriptions (id, space_id, name, connection_id, custom_json, effective_subject, durable, created_at, created_by, updated_at)
		 VALUES ('sub_ci', 'spc_a', 'ci', 'ecn_1', '`+def+`', '`+tSubject+`', 'd1', 0, 't', 0)`)
	return x
}

func (x *wfx) exec(qs ...string) {
	x.t.Helper()
	if err := x.s.W().TxNamed(x.ctx, "test", func(tx *store.Tx) error {
		for _, q := range qs {
			if _, err := tx.SQL.ExecContext(x.ctx, q); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		return nil
	}); err != nil {
		x.t.Fatal(err)
	}
}

func (x *wfx) deliveries(id string) int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.delivered[id]
}

func sha(c byte) string { return strings.Repeat(string(c), 40) }

func runJSON(id, attempt int, headSHA, conclusion string) string {
	return fmt.Sprintf(`{"repository":{"full_name":"o/r"},"payload":{"workflow_run":{"id":%d,"run_attempt":%d,"head_sha":%q,"conclusion":%q,"path":".github/workflows/ci.yml","name":"CI","html_url":"https://github.com/o/r/actions/runs/%d","pull_requests":[{"number":7}]}}}`,
		id, attempt, headSHA, conclusion, id)
}

func (x *wfx) observe(id, data string) error {
	return x.svc.Observe(x.ctx, Observation{SpaceID: "spc_a", SubscriptionID: "sub_ci", Event: template.Event{ID: id, Subject: tSubject, Data: []byte(data)},
		Outcome: outcomeFiltered, InScope: true, Origin: originLive})
}

func (x *wfx) input(instance string, m Matcher) CreateInput {
	return CreateInput{SpaceID: "spc_a", InstanceID: instance, RunID: "run_1", RunKind: "worker", Actor: agent, Matcher: m, Timeout: 30 * time.Minute}
}

func (x *wfx) create(instance string, m Matcher) *Created {
	x.t.Helper()
	c, err := x.svc.Create(x.ctx, x.input(instance, m))
	if err != nil {
		x.t.Fatal(err)
	}
	return c
}

func (x *wfx) get(id string) *Wait {
	x.t.Helper()
	w, err := x.svc.Get(x.ctx, "spc_a", id)
	if err != nil {
		x.t.Fatal(err)
	}
	return w
}

func bySHA(c byte) Matcher { return Matcher{Kind: KindWorkflowRun, Repository: tRepo, HeadSHA: sha(c)} }

func TestMatcherValidation(t *testing.T) {
	t.Parallel()
	ok := map[string]Matcher{
		"run by sha":       {Kind: KindWorkflowRun, Repository: "O/R", HeadSHA: strings.ToUpper(sha('a'))},
		"run by id":        {Kind: KindWorkflowRun, Repository: tRepo, RunID: 5, MinAttempt: 2},
		"run by pr":        {Kind: KindWorkflowRun, Repository: tRepo, PullRequest: 7, Workflows: []string{".github/workflows/ci.yml", "Lint", "Lint"}, Fresh: true},
		"suite":            {Kind: KindCheckSuite, Repository: tRepo, HeadSHA: sha('b'), App: "github-actions"},
		"pr":               {Kind: KindPullRequest, Repository: tRepo, PullRequest: 3, Actions: []string{"merged", "closed"}},
		"review any state": {Kind: KindPullRequestReview, Repository: tRepo, PullRequest: 3},
		"event":            {Kind: KindEvent, Subject: "evt.ops.deploy.*", Filters: []template.Filter{{Path: "data.env", Op: "eq", Value: "prod"}}},
	}
	for name, m := range ok {
		if err := m.normalize(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	m := ok["run by sha"]
	_ = m.normalize()
	if m.Repository != tRepo || m.HeadSHA != sha('a') {
		t.Errorf("not normalized: %+v", m)
	}
	m = ok["run by pr"]
	_ = m.normalize()
	if len(m.Workflows) != 2 {
		t.Errorf("duplicate workflows kept: %v", m.Workflows)
	}
	bad := map[string]Matcher{
		"no kind":             {Repository: tRepo},
		"no repository":       {Kind: KindWorkflowRun, HeadSHA: sha('a')},
		"two keys":            {Kind: KindWorkflowRun, Repository: tRepo, HeadSHA: sha('a'), PullRequest: 7},
		"no key":              {Kind: KindWorkflowRun, Repository: tRepo},
		"short sha":           {Kind: KindWorkflowRun, Repository: tRepo, HeadSHA: "abc"},
		"suite run id":        {Kind: KindCheckSuite, Repository: tRepo, RunID: 3},
		"workflows on suite":  {Kind: KindCheckSuite, Repository: tRepo, HeadSHA: sha('a'), Workflows: []string{"x"}},
		"too many workflows":  {Kind: KindWorkflowRun, Repository: tRepo, HeadSHA: sha('a'), Workflows: strings.Split("a b c d e f g h i j k", " ")},
		"min attempt no run":  {Kind: KindWorkflowRun, Repository: tRepo, HeadSHA: sha('a'), MinAttempt: 2},
		"fresh and attempt":   {Kind: KindWorkflowRun, Repository: tRepo, RunID: 5, MinAttempt: 2, Fresh: true},
		"app on run":          {Kind: KindWorkflowRun, Repository: tRepo, HeadSHA: sha('a'), App: "x"},
		"pr without actions":  {Kind: KindPullRequest, Repository: tRepo, PullRequest: 3},
		"pr unknown action":   {Kind: KindPullRequest, Repository: tRepo, PullRequest: 3, Actions: []string{"opened"}},
		"review bad state":    {Kind: KindPullRequestReview, Repository: tRepo, PullRequest: 3, Actions: []string{"dismissed"}},
		"pr with sha":         {Kind: KindPullRequest, Repository: tRepo, PullRequest: 3, Actions: []string{"closed"}, HeadSHA: sha('a')},
		"event own subject":   {Kind: KindEvent, Subject: "evt.spaceman.run.ended"},
		"event wide subject":  {Kind: KindEvent, Subject: "evt.>"},
		"event not evt":       {Kind: KindEvent, Subject: "ops.deploy"},
		"event repository":    {Kind: KindEvent, Subject: "evt.ops.x", Repository: tRepo},
		"event placeholder":   {Kind: KindEvent, Subject: "evt.ops.x", Filters: []template.Filter{{Path: "data.x", Op: "eq", Value: "{{vars.a}}"}}},
		"event bad path":      {Kind: KindEvent, Subject: "evt.ops.x", Filters: []template.Filter{{Path: "event.subject", Op: "eq", Value: "x"}}},
		"event in no values":  {Kind: KindEvent, Subject: "evt.ops.x", Filters: []template.Filter{{Path: "data.x", Op: "in"}}},
		"subject on run kind": {Kind: KindWorkflowRun, Repository: tRepo, HeadSHA: sha('a'), Subject: "evt.x"},
	}
	for name, m := range bad {
		if err := m.normalize(); apperr.CodeOf(err) != apperr.CodeInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestIntersect(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"evt.github.acme.webhook.workflow_run.completed", "evt.github.*.webhook.workflow_run.completed", true},
		{"evt.github.acme.webhook.workflow_run.*", "evt.github.*.webhook.workflow_run.completed", true},
		{"evt.github.acme.webhook.pull_request.opened", "evt.github.*.webhook.pull_request.closed", false},
		{"evt.github.>", "evt.github.*.webhook.check_suite.completed", true},
		{"evt.github.acme.webhook.workflow_run", "evt.github.*.webhook.workflow_run.completed", false},
		{"evt.ops.>", "evt.ops", false},
	} {
		if got := intersect(tc.a, tc.b); got != tc.want {
			t.Errorf("intersect(%s, %s) = %v", tc.a, tc.b, got)
		}
	}
	if subjectMatches("evt.ops.*", "evt.ops.*") || !subjectMatches("evt.ops.*", "evt.ops.deploy") {
		t.Error("subjectMatches")
	}
}

// The lookback and the insert are one transaction, and Observe writes the fact and matches in one: an event committed
// while Create is between its lookback read and its insert waits for the writer and is then matched against the wait.
func TestLookbackRace(t *testing.T) { //nolint:paralleltest // it holds a write transaction open on purpose; run alone
	x := newWFX(t, Options{})
	done := make(chan error, 1)
	x.svc.hookBeforeInsert = func() {
		x.svc.hookBeforeInsert = nil
		go func() { done <- x.observe("e1", runJSON(1, 1, sha('a'), "success")) }()
		time.Sleep(50 * time.Millisecond) // the event reaches the writer while the creating transaction holds it
	}
	c := x.create("ins_1", bySHA('a'))
	if c.Wait.State != StateOpen {
		t.Fatalf("the lookback cannot have seen the event yet: %+v", c.Wait)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if w := x.get(c.Wait.ID); w.State != StateMatched || w.Outcome.Result != "success" || x.deliveries(w.ID) != 1 || w.MessageID != "msg_"+w.ID {
		t.Fatalf("the event was not matched after the insert: %+v", w)
	}
	// The other order: the event first, then the wait, which the lookback answers at once with no message.
	if err := x.observe("e2", runJSON(2, 1, sha('b'), "failure")); err != nil {
		t.Fatal(err)
	}
	c = x.create("ins_1", bySHA('b'))
	if c.Wait.State != StateMatched || !c.Wait.Outcome.Lookback || c.Wait.Outcome.Result != "failure" || len(c.Wait.Outcome.Runs) != 1 ||
		c.Wait.Outcome.Runs[0].HTMLURL != "https://github.com/o/r/actions/runs/2" || x.deliveries(c.Wait.ID) != 0 {
		t.Fatalf("lookback: %+v", c.Wait)
	}
}

// A timeout racing a match resolves the wait once: whichever commits first wins and the other finds it no longer open.
func TestTimeoutRacingAMatch(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{LimitsFor: func(context.Context, string) Limits { return Limits{PerInstance: 100, PerSpace: 100} }})
	const n = 16
	ws := make([]*Wait, n)
	for i := range n {
		ws[i] = x.create("ins_1", bySHA("0123456789abcdef"[i])).Wait
	}
	x.clk.Advance(31 * time.Minute)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := x.svc.Due(x.ctx); err != nil {
			t.Error(err)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range n {
			if err := x.observe(fmt.Sprintf("e%d", i), runJSON(100+i, 1, sha("0123456789abcdef"[i]), "success")); err != nil {
				t.Error(err)
			}
		}
	}()
	wg.Wait()
	for _, w := range ws {
		g := x.get(w.ID)
		if (g.State != StateMatched && g.State != StateTimedOut) || x.deliveries(g.ID) != 1 || g.Version != 2 {
			t.Fatalf("wait %s resolved %s, delivered %d times, version %d", g.ID, g.State, x.deliveries(g.ID), g.Version)
		}
	}
	// A resolve with a stale version does nothing.
	w := x.get(ws[0].ID)
	w.Version = 1
	var ok bool
	if err := x.s.W().TxNamed(x.ctx, "t", func(tx *store.Tx) (err error) {
		ok, err = x.svc.resolve(x.ctx, tx, w, StateMatched, "", systemActor)
		return err
	}); err != nil || ok {
		t.Fatalf("stale resolve: %v %v", ok, err)
	}
}

func TestTimeoutAndDeadlines(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{})
	if next, err := x.svc.Next(x.ctx); err != nil || !next.IsZero() {
		t.Fatalf("next with no waits: %v %v", next, err)
	}
	a := x.create("ins_1", Matcher{Kind: KindWorkflowRun, Repository: tRepo, HeadSHA: sha('a'), Workflows: []string{"CI", "Lint"}})
	in := x.input("ins_1", bySHA('b'))
	in.Timeout = 10 * time.Minute
	b, err := x.svc.Create(x.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if next, _ := x.svc.Next(x.ctx); !next.Equal(b.Wait.Deadline) {
		t.Fatalf("next %v, want %v", next, b.Wait.Deadline)
	}
	if err := x.observe("e1", runJSON(1, 1, sha('a'), "success")); err != nil { // CI done, Lint not yet
		t.Fatal(err)
	}
	if n, err := x.svc.Due(x.ctx); n != 0 || err != nil {
		t.Fatalf("due before any deadline: %d %v", n, err)
	}
	x.clk.Advance(31 * time.Minute)
	if n, err := x.svc.Due(x.ctx); n != 2 || err != nil {
		t.Fatalf("due: %d %v", n, err)
	}
	w := x.get(a.Wait.ID)
	if w.State != StateTimedOut || w.EndReason != "timeout" || w.Outcome.Completed != 1 || w.Outcome.Expected != 2 ||
		len(w.Outcome.Subscriptions) != 1 || w.Outcome.Subscriptions[0] != "ci" || x.deliveries(w.ID) != 1 {
		t.Fatalf("timed out: %+v", w)
	}
	if next, _ := x.svc.Next(x.ctx); !next.IsZero() {
		t.Fatalf("next after all resolved: %v", next)
	}
}

// A wait that times out while its subscription's source is in error names the subscription, its connection and a fixed
// category of the last error, in the outcome and in the message; no host, address or port of the raw error reaches either.
// A running source (even with a warning) and a healthy one add nothing.
func TestTimedOutNamesFailingConnection(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ raw, cause string }{
		{"connection: dial tcp 10.0.0.1:4222: i/o timeout", "timeout"},
		{"connection: dial tcp: lookup broker.example on 10.0.0.53:53: no such host", "DNS failure"},
		{"connection: dial tcp 10.0.0.1:4222: connect: connection refused", "connection refused"},
		{"connection: nats: authorization violation", "authentication"},
		{"nats: permissions violation for subscription to \"pulse.github.>\"", "permission denied"},
		{"connection: tls: failed to verify certificate: x509: certificate signed by unknown authority", "TLS"},
		{"nats: maximum account active connections exceeded", "throttled"},
		{"nats: no servers available for connection", "connection refused"},
		{"nats: maximum payload exceeded", "other"},
		{"something with broker.example:4222 went wrong", "other"},
	} {
		state, last := "error", c.raw
		x := newWFX(t, Options{SourceState: func(id string) (string, string) { return state, last }})
		a := x.create("ins_1", bySHA('a')).Wait
		x.clk.Advance(31 * time.Minute)
		if n, err := x.svc.Due(x.ctx); n != 1 || err != nil {
			t.Fatalf("due: %d %v", n, err)
		}
		w := x.get(a.ID)
		if len(w.Outcome.Failing) != 1 {
			t.Fatalf("%s: failing: %+v", c.raw, w.Outcome)
		}
		f := w.Outcome.Failing[0]
		if f.Subscription != "ci" || f.Connection != "p" || f.State != "error" || f.Cause != c.cause {
			t.Fatalf("%s: issue: %+v", c.raw, f)
		}
		subject, body := RenderResult(w)
		js, _ := json.Marshal(w.Outcome)
		all := subject + body + string(js)
		// Match the leaked text itself, not bare digits: wait IDs are random and can contain any "53".
		for _, leak := range []string{"broker.example", "10.0.0.1", "10.0.0.53", ":4222", ":53", "dial tcp", "pulse.github", "x509:", "nats://"} {
			if strings.Contains(all, leak) {
				t.Fatalf("%s: %q leaked:\n%s", c.raw, leak, all)
			}
		}
		if !strings.Contains(body, "Not delivering: subscription `ci`, connection `p`, state `error`, last error `"+c.cause+"`") {
			t.Fatalf("body:\n%s", body)
		}

		// A subscription of unknown state (central just started) is not listed either.
		state, last = "unknown", ""
		u := x.create("ins_1", bySHA('c')).Wait
		x.clk.Advance(31 * time.Minute)
		if _, err := x.svc.Due(x.ctx); err != nil {
			t.Fatal(err)
		}
		if g := x.get(u.ID); len(g.Outcome.Failing) != 0 {
			t.Fatalf("unknown source reported: %+v", g.Outcome.Failing)
		}

		// A running source with a warning is not listed, and neither is a healthy one.
		state, last = "running", "slow consumer: messages were dropped"
		b := x.create("ins_1", bySHA('b')).Wait
		x.clk.Advance(31 * time.Minute)
		if _, err := x.svc.Due(x.ctx); err != nil {
			t.Fatal(err)
		}
		if g := x.get(b.ID); len(g.Outcome.Failing) != 0 {
			t.Fatalf("running source reported: %+v", g.Outcome.Failing)
		}
	}
}

// With two covering subscriptions, only the one whose source is failing is named.
func TestTimedOutNamesOnlyFailingOfTwoSubscriptions(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{SourceState: func(id string) (string, string) {
		if id == "sub_ci2" {
			return "error", "connection: dial tcp 10.0.0.2:4222: connect: connection refused"
		}
		return "running", ""
	}})
	def := `{"subject":"` + tSubject + `","variables":[],"filters":[{"path":"data.repository.full_name","op":"eq","value":"o/r"}],"title":"t","body":""}`
	x.exec(`INSERT INTO event_connections (id, name, kind, url, creds_enc, client_id, created_at, created_by, updated_at) VALUES ('ecn_2', 'q', 'pulse', 'nats://y', x'00', 'c', 0, 't', 0)`,
		`INSERT INTO event_subscriptions (id, space_id, name, connection_id, custom_json, effective_subject, durable, created_at, created_by, updated_at)
		 VALUES ('sub_ci2', 'spc_a', 'ci2', 'ecn_2', '`+def+`', '`+tSubject+`', 'd2', 0, 't', 0)`)
	a := x.create("ins_1", bySHA('a')).Wait
	x.clk.Advance(31 * time.Minute)
	if _, err := x.svc.Due(x.ctx); err != nil {
		t.Fatal(err)
	}
	w := x.get(a.ID)
	if len(w.Outcome.Subscriptions) != 2 || len(w.Outcome.Failing) != 1 || w.Outcome.Failing[0].Subscription != "ci2" || w.Outcome.Failing[0].Connection != "q" ||
		w.Outcome.Failing[0].Cause != "connection refused" {
		t.Fatalf("outcome: %+v", w.Outcome)
	}
	_, body := RenderResult(w)
	if strings.Count(body, "Not delivering") != 1 || strings.Contains(body, "10.0.0.2") {
		t.Fatalf("body:\n%s", body)
	}
}

// A later run of a path entry's file that fails fails the wait, and the outcome names that run beside the entry's first.
func TestPathEntryLaterFailureIsInRuns(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{})
	w := x.create("ins_1", Matcher{Kind: KindWorkflowRun, Repository: tRepo, HeadSHA: sha('a'), Workflows: []string{".github/workflows/ci.yml", ".github/workflows/lint.yml"}})
	if w.Wait.State != StateOpen {
		t.Fatalf("state %s", w.Wait.State)
	}
	for n, c := range []string{"success", "failure"} {
		if err := x.observe(fmt.Sprintf("e%d", n+1), runJSON(n+1, 1, sha('a'), c)); err != nil {
			t.Fatal(err)
		}
	}
	got := x.get(w.Wait.ID)
	if got.State != StateMatched || got.Outcome.Result != "failure" || len(got.Outcome.Runs) != 2 ||
		got.Outcome.Runs[0].ObjectID != "1" || got.Outcome.Runs[1].ObjectID != "2" || got.Outcome.Runs[1].Conclusion != "failure" {
		t.Fatalf("outcome: %+v", got.Outcome)
	}
}

// A wait whose stored matcher cannot be read is resolved as error; the event still succeeds and other waits match.
func TestBadMatcherRowResolvesError(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{})
	bad := x.create("ins_1", Matcher{Kind: KindWorkflowRun, Repository: tRepo, PullRequest: 7})
	good := x.create("ins_2", Matcher{Kind: KindWorkflowRun, Repository: tRepo, PullRequest: 7})
	x.exec(`UPDATE event_waits SET matcher_json = '{"kind":' WHERE id = '` + bad.Wait.ID + `'`)
	x.clk.Advance(time.Second)
	if err := x.observe("e1", runJSON(1, 1, sha('a'), "success")); err != nil {
		t.Fatalf("a bad wait failed the event: %v", err)
	}
	if w := x.get(bad.Wait.ID); w.State != StateError || w.EndReason != "error" || x.deliveries(w.ID) != 1 {
		t.Fatalf("bad wait: %+v", w)
	}
	if w := x.get(good.Wait.ID); w.State != StateMatched {
		t.Fatalf("good wait: %+v", w)
	}
}

func TestCreateLimitsAndIdempotence(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{LimitsFor: func(context.Context, string) Limits { return Limits{MaxMinutes: 60, PerInstance: 2, PerSpace: 3} }})
	first := x.create("ins_1", bySHA('a'))
	in := x.input("ins_1", Matcher{Kind: KindWorkflowRun, Repository: "O/R", HeadSHA: strings.ToUpper(sha('a'))})
	in.Note, in.Timeout = "different note", 5*time.Minute
	again, err := x.svc.Create(x.ctx, in)
	if err != nil || !again.Existing || again.Wait.ID != first.Wait.ID || len(again.CoveredBy) != 1 || again.CoveredBy[0] != "ci" {
		t.Fatalf("same matcher: %+v %v", again, err)
	}
	x.create("ins_1", bySHA('b'))
	if _, err := x.svc.Create(x.ctx, x.input("ins_1", bySHA('c'))); apperr.CodeOf(err) != apperr.CodeRateLimited {
		t.Fatalf("per instance: %v", err)
	}
	// The same matcher from another instance is another wait.
	other := x.create("ins_2", bySHA('a'))
	if other.Existing || other.Wait.ID == first.Wait.ID {
		t.Fatalf("another instance got the first wait: %+v", other)
	}
	if _, err := x.svc.Create(x.ctx, x.input("ins_3", bySHA('d'))); apperr.CodeOf(err) != apperr.CodeRateLimited {
		t.Fatalf("per space: %v", err)
	}
	for _, d := range []time.Duration{30 * time.Second, 61 * time.Minute} {
		in := x.input("ins_4", bySHA('e'))
		in.Timeout = d
		if _, err := x.svc.Create(x.ctx, in); apperr.CodeOf(err) != apperr.CodePrecondition {
			t.Fatalf("timeout %v: %v", d, err)
		}
	}
	for name, in := range map[string]CreateInput{
		"no instance": {SpaceID: "spc_a", RunID: "r", RunKind: "worker", Matcher: bySHA('f'), Timeout: time.Hour},
		"bad kind":    {SpaceID: "spc_a", InstanceID: "i", RunID: "r", RunKind: "human", Matcher: bySHA('f'), Timeout: time.Hour},
		"long note":   {SpaceID: "spc_a", InstanceID: "i", RunID: "r", RunKind: "worker", Matcher: bySHA('f'), Timeout: time.Hour, Note: strings.Repeat("é", 501)},
	} {
		if _, err := x.svc.Create(x.ctx, in); apperr.CodeOf(err) != apperr.CodeInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCreationRate(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{LimitsFor: func(context.Context, string) Limits { return Limits{PerInstance: 100, PerSpace: 1000} }})
	// Every Create is a write transaction held under the store's lock-hold guard (HP-DB-004, 100 ms in tests). Sixty
	// creations in a row would give a loaded node sixty chances to hold the lock too long, and the budget is in memory
	// anyway, so it is filled directly. One real creation fills the sixtieth slot and gives the repeat check an open wait.
	now := x.clk.Now()
	for range CreatesPerHour - 1 {
		x.svc.rates.note("ins_1", now)
	}
	open := x.create("ins_1", Matcher{Kind: KindWorkflowRun, Repository: tRepo, RunID: 1})
	m := Matcher{Kind: KindWorkflowRun, Repository: tRepo, RunID: 1000}
	if _, err := x.svc.Create(x.ctx, x.input("ins_1", m)); apperr.CodeOf(err) != apperr.CodeRateLimited {
		t.Fatalf("61st creation: %v", err)
	}
	// A repeat of an open wait is not a creation.
	if c := x.create("ins_1", Matcher{Kind: KindWorkflowRun, Repository: tRepo, RunID: 1}); !c.Existing || c.Wait.ID != open.Wait.ID {
		t.Fatal("repeat refused")
	}
	x.clk.Advance(time.Hour)
	x.create("ins_1", m)
}

func TestCoverageRefusal(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{})
	_, err := x.svc.Create(x.ctx, x.input("ins_1", Matcher{Kind: KindWorkflowRun, Repository: "o/other", HeadSHA: sha('a')}))
	if apperr.CodeOf(err) != apperr.CodePrecondition || !strings.Contains(err.Error(), "receives no workflow_run events for o/other") ||
		!strings.Contains(err.Error(), "Subscriptions that could: ci (") || !strings.Contains(err.Error(), "github-workflow-run") {
		t.Fatalf("refusal: %v", err)
	}
	_, err = x.svc.Create(x.ctx, x.input("ins_1", Matcher{Kind: KindCheckSuite, Repository: tRepo, HeadSHA: sha('a')}))
	if apperr.CodeOf(err) != apperr.CodePrecondition || !strings.Contains(err.Error(), "Subscriptions that could: none") {
		t.Fatalf("refusal: %v", err)
	}
	if n, _ := x.s.R().CountOpenEventWaitsOfSpace(x.ctx, "spc_a"); n != 0 {
		t.Fatalf("%d waits stored after refusals", n)
	}
}

// The event kind takes accepted deliveries only, so a facts-only subscription on the subject does not cover it.
func TestEventKindIgnoresFactsOnly(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{})
	const subj = "evt.ops.deploy.done"
	x.exec(`INSERT INTO event_subscriptions (id, space_id, name, connection_id, custom_json, effective_subject, durable, created_at, created_by, updated_at)
		 VALUES ('sub_f', 'spc_a', 'facts', 'ecn_1', '{"subject":"` + subj + `","variables":[],"title":"t","body":"","facts_only":true}', '` + subj + `', 'd2', 0, 't', 0)`)
	m := Matcher{Kind: KindEvent, Subject: subj}
	if _, err := x.svc.Create(x.ctx, x.input("ins_1", m)); apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Fatalf("a facts-only subscription covered an event wait: %v", err)
	}
	x.exec(`INSERT INTO event_subscriptions (id, space_id, name, connection_id, custom_json, effective_subject, durable, created_at, created_by, updated_at)
		 VALUES ('sub_e', 'spc_a', 'plain', 'ecn_1', '{"subject":"` + subj + `","variables":[],"title":"t","body":""}', '` + subj + `', 'd3', 0, 't', 0)`)
	w := x.create("ins_1", m)
	if len(w.Wait.CoveredBy) != 1 || w.Wait.CoveredBy[0] != "sub_e" {
		t.Fatalf("covered by %v, want only the accepting subscription", w.Wait.CoveredBy)
	}
}

func TestCancelListGet(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{})
	a := x.create("ins_1", bySHA('a')).Wait
	b := x.create("ins_2", bySHA('b')).Wait
	if _, err := x.svc.Cancel(x.ctx, agent, "spc_a", a.ID, CancelOptions{InstanceID: "ins_2"}); apperr.CodeOf(err) != apperr.CodeNotFound {
		t.Fatalf("another instance's wait: %v", err)
	}
	if _, err := x.svc.Cancel(x.ctx, agent, "spc_b", a.ID, CancelOptions{}); apperr.CodeOf(err) != apperr.CodeNotFound {
		t.Fatalf("another space: %v", err)
	}
	if _, err := x.svc.Cancel(x.ctx, agent, "spc_a", a.ID, CancelOptions{Version: 7}); apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Fatalf("stale version: %v", err)
	}
	w, err := x.svc.Cancel(x.ctx, agent, "spc_a", a.ID, CancelOptions{InstanceID: "ins_1", Version: 1, Reason: "agent"})
	if err != nil || w.State != StateCancelled || w.EndReason != "agent" || x.deliveries(a.ID) != 0 {
		t.Fatalf("cancel: %+v %v", w, err)
	}
	if _, err := x.svc.Cancel(x.ctx, agent, "spc_a", a.ID, CancelOptions{}); apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Fatalf("cancel twice: %v", err)
	}
	open, _ := x.svc.List(x.ctx, "spc_a", ListOptions{OpenOnly: true})
	all, _ := x.svc.List(x.ctx, "spc_a", ListOptions{})
	mine, _ := x.svc.List(x.ctx, "spc_a", ListOptions{InstanceID: "ins_1"})
	if len(open) != 1 || open[0].ID != b.ID || len(all) != 2 || len(mine) != 1 || mine[0].ID != a.ID || mine[0].Label != "workflow_run o/r@aaaaaaa" {
		t.Fatalf("lists: open %d all %d mine %+v", len(open), len(all), mine)
	}
	if _, err := x.svc.Get(x.ctx, "spc_b", b.ID); apperr.CodeOf(err) != apperr.CodeNotFound {
		t.Fatalf("get from another space: %v", err)
	}
	// Change feed and audit.
	var changes int
	if err := x.s.ReadDB().QueryRowContext(x.ctx, `SELECT count(*) FROM changes WHERE resource_type = 'event_wait'`).Scan(&changes); err != nil || changes != 3 {
		t.Fatalf("change feed rows %d %v", changes, err)
	}
}

// Retention deletes waits resolved more than 30 days ago, and a space purge takes its waits with it.
func TestPruneWaitsAndPurge(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{})
	old := x.create("ins_1", bySHA('a')).Wait
	if _, err := x.svc.Cancel(x.ctx, agent, "spc_a", old.ID, CancelOptions{}); err != nil {
		t.Fatal(err)
	}
	x.clk.Advance(WaitRetention + time.Minute)
	recent := x.create("ins_1", bySHA('b')).Wait
	if _, err := x.svc.Cancel(x.ctx, agent, "spc_a", recent.ID, CancelOptions{}); err != nil {
		t.Fatal(err)
	}
	open := x.create("ins_1", bySHA('c')).Wait
	n, err := x.svc.PruneWaits(x.ctx)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d: %v", n, err)
	}
	if _, err := x.svc.Get(x.ctx, "spc_a", old.ID); apperr.CodeOf(err) != apperr.CodeNotFound {
		t.Fatalf("old wait kept: %v", err)
	}
	x.exec(`DELETE FROM spaces WHERE id = 'spc_a'`)
	if _, err := x.s.R().GetEventWait(x.ctx, open.ID); err == nil {
		t.Fatal("a wait survived its space")
	}
}

// Prune loops past its first batch of 1000 rows.
func TestPruneLoopsPastOneBatch(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{})
	const rows = 2*pruneBatch + 17
	old := x.clk.Now().Add(-FactRetention - time.Hour).UnixMicro()
	// One statement per batch: the store bounds how long a transaction holds the lock, also under -race.
	for from := 0; from < rows; from += 500 {
		x.exec(fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT %d UNION ALL SELECT i + 1 FROM n WHERE i + 1 < %d)
			INSERT INTO event_facts (space_id, repository, kind, object_key, subscription_id, event_id, received_at)
			SELECT 'spc_a', 'o/r', 'workflow_run', CAST(i AS TEXT), 'sub_ci', CAST(i AS TEXT), %d FROM n`, from, min(from+500, rows), old))
	}
	facts, _, err := x.svc.Prune(x.ctx)
	if err != nil || facts != rows {
		t.Fatalf("pruned %d facts, want %d: %v", facts, rows, err)
	}
}

// The state filter applies before the row cap: older waits in the asked state are listed behind more than listMax newer ones.
func TestListStateBeforeCap(t *testing.T) {
	t.Parallel()
	x := newWFX(t, Options{})
	x.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 510)
		INSERT INTO event_waits (id, space_id, instance_id, created_run_id, run_kind, kind, matcher_json, matcher_hash, lookback, deadline, state, created_by, created_at)
		SELECT 'ewt_' || i, 'spc_a', 'ins_1', 'run_1', 'worker', 'event', '{}', 'h' || i, 0, 0,
		  CASE WHEN i <= 10 THEN 'cancelled' ELSE 'open' END, 't', i FROM n`)
	got, err := x.svc.List(x.ctx, "spc_a", ListOptions{State: StateCancelled})
	if err != nil || len(got) != 10 {
		t.Fatalf("cancelled: %d %v", len(got), err)
	}
	all, _ := x.svc.List(x.ctx, "spc_a", ListOptions{})
	open, _ := x.svc.List(x.ctx, "spc_a", ListOptions{OpenOnly: true})
	if len(all) != listMax || len(open) != listMax {
		t.Fatalf("capped: all %d open %d", len(all), len(open))
	}
}
