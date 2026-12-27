package events

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/events/pulsetest"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

const (
	waitSHA     = "0123456789abcdef0123456789abcdef01234567"
	waitProject = "Team/Sub/App"
)

// glWaitFx is a webhook source whose events a running manager delivers to event waits.
type glWaitFx struct {
	*fx
	ew   *eventwaits.Service
	src  *WebhookSource
	subs []*Subscription
	n    int
}

func newGLWaitFx(t *testing.T) *glWaitFx {
	f := newWebhookFx(t)
	g := &glWaitFx{fx: f, ew: eventwaits.New(f.s, eventwaits.Options{GitLabSource: WebhookProjectSource, SourceDisabled: WebhookSourceDisabled})}
	f.svc.o.Waits = g.ew
	g.src = f.source("shared", "")
	must(t, f.svc.SeedBuiltins(f.ctx))
	return g
}

// sub subscribes spc_a from a built-in template.
func (g *glWaitFx) sub(slug string, vars map[string]string) *Subscription {
	g.t.Helper()
	ts, err := g.svc.ListTemplates(g.ctx)
	must(g.t, err)
	all := map[string]string{"source_key": g.src.SourceKey}
	for k, v := range vars {
		all[k] = v
	}
	for _, tm := range ts {
		if tm.Slug == slug {
			s, err := g.svc.CreateSubscription(g.ctx, admin, "spc_a", SubscriptionInput{Name: slug + "-" + g.src.SourceKey, ConnectionID: g.src.ID,
				TemplateVersionID: tm.Versions[0].ID, Vars: all})
			must(g.t, err)
			g.subs = append(g.subs, s)
			return s
		}
	}
	g.t.Fatalf("no template %s", slug)
	return nil
}

// send takes one event in and waits until it has been delivered.
func (g *glWaitFx) send(body map[string]any) {
	g.t.Helper()
	g.n++
	body["project"] = map[string]any{"id": 1, "path_with_namespace": waitProject}
	g.accept(g.src, headerID(fmt.Sprintf("m%d", g.n)), normalised(g.t, g.src, body))
	for _, s := range g.subs {
		g.settled(s)
	}
}

type glPipeline struct {
	id       int
	status   string
	jobs     []int
	finished string
	source   string
	mr       int
}

func (g *glWaitFx) pipeline(p glPipeline) {
	g.t.Helper()
	if p.id == 0 {
		p.id = 31
	}
	builds := []any{}
	for _, id := range p.jobs {
		builds = append(builds, map[string]any{"id": id})
	}
	attrs := map[string]any{"id": p.id, "status": p.status, "sha": waitSHA, "ref": "main", "source": p.source}
	if p.finished != "" {
		attrs["finished_at"] = "2026-01-02 " + p.finished + " UTC"
	}
	body := map[string]any{"object_kind": "pipeline", "object_attributes": attrs, "builds": builds}
	if p.mr != 0 {
		body["merge_request"] = map[string]any{"iid": p.mr, "target_project_id": 1}
	}
	g.send(body)
}

func (g *glWaitFx) mergeRequest(action, state, updated string) {
	g.t.Helper()
	g.send(map[string]any{"object_kind": "merge_request", "object_attributes": map[string]any{"iid": 7, "action": action, "state": state,
		"updated_at": "2026-01-02 " + updated + " UTC"}})
}

func (g *glWaitFx) wait(m eventwaits.Matcher) *eventwaits.Wait {
	g.t.Helper()
	m.Repository = waitProject
	g.n++
	c, err := g.ew.Create(g.ctx, eventwaits.CreateInput{SpaceID: "spc_a", InstanceID: fmt.Sprintf("ins_%d", g.n), RunID: "run_w", RunKind: "worker",
		Actor: waiter, Matcher: m, Timeout: time.Hour})
	must(g.t, err)
	return c.Wait
}

func (g *glWaitFx) wantState(w *eventwaits.Wait, state, result string) *eventwaits.Wait {
	g.t.Helper()
	got, err := g.ew.Get(g.ctx, w.SpaceID, w.ID)
	must(g.t, err)
	if got.State != state || got.Outcome.Result != result {
		g.t.Fatalf("%s: state %s result %q, want %s %q", got.Label, got.State, got.Outcome.Result, state, result)
	}
	return got
}

func byCommit() eventwaits.Matcher {
	return eventwaits.Matcher{Kind: eventwaits.KindGitLabPipeline, HeadSHA: waitSHA}
}

// A pipeline wait resolves on success although the template drops successes, and on failure, by commit, merge request
// or pipeline ID; a child pipeline counts only for its own ID.
func TestGitLabPipelineWaits(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	s := g.sub("gitlab-pipeline", map[string]string{"group": "Team/Sub"})
	g.deliver()
	g.running(s)
	// The space has seen nothing of the project yet: the subscription's group names it.
	commit, byID, byMR := g.wait(byCommit()), g.wait(eventwaits.Matcher{Kind: eventwaits.KindGitLabPipeline, PipelineID: 32}),
		g.wait(eventwaits.Matcher{Kind: eventwaits.KindGitLabPipeline, MergeRequest: 7})
	g.pipeline(glPipeline{id: 30, status: "success", jobs: []int{1}, source: "parent_pipeline"})
	g.pipeline(glPipeline{status: "running", jobs: []int{2}})
	g.wantState(commit, eventwaits.StateOpen, "")
	g.pipeline(glPipeline{status: "success", jobs: []int{2}, finished: "10:00:00"})
	got := g.wantState(commit, eventwaits.StateMatched, "success")
	if len(g.items("spc_a")) != 0 {
		t.Fatal("the template accepted a success: the test shows nothing")
	}
	_, body := eventwaits.RenderResult(got)
	if !strings.Contains(body, "pipeline 31: success") || !strings.Contains(body, "gitlab_pipeline on team/sub/app, source `"+g.src.SourceKey+"`, commit "+waitSHA) {
		t.Fatalf("result %s", body)
	}
	g.wantState(byID, eventwaits.StateOpen, "")
	g.wantState(byMR, eventwaits.StateOpen, "")
	g.pipeline(glPipeline{id: 32, status: "failed", jobs: []int{3}, finished: "10:01:00", source: "merge_request_event", mr: 7})
	g.wantState(byID, eventwaits.StateMatched, "failure")
	g.wantState(byMR, eventwaits.StateMatched, "failure")
}

// A retried pipeline keeps its ID: the old result does not answer, a late older event moves nothing back.
func TestGitLabPipelineRetryAndOrder(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	s := g.sub("gitlab-pipeline", map[string]string{"repository": waitProject})
	g.deliver()
	g.running(s)
	g.pipeline(glPipeline{status: "failed", jobs: []int{1}, finished: "10:00:00"})
	g.wantState(g.wait(byCommit()), eventwaits.StateMatched, "failure")
	fresh := byCommit()
	fresh.Fresh = true
	afterRetry := g.wait(fresh) // asked before GitLab told of the retry
	g.pipeline(glPipeline{status: "failed", jobs: []int{1}, finished: "10:00:00"})
	g.wantState(afterRetry, eventwaits.StateOpen, "")
	g.pipeline(glPipeline{status: "running", jobs: []int{1, 2}})
	w := g.wait(byCommit())
	g.wantState(w, eventwaits.StateOpen, "")
	g.pipeline(glPipeline{status: "failed", jobs: []int{1}, finished: "10:00:00"}) // late
	g.wantState(w, eventwaits.StateOpen, "")
	g.wantState(g.wait(eventwaits.Matcher{Kind: eventwaits.KindGitLabPipeline, PipelineID: 31}), eventwaits.StateOpen, "")
	g.pipeline(glPipeline{status: "success", jobs: []int{1, 2}, finished: "10:05:00"})
	g.wantState(w, eventwaits.StateMatched, "success")
	g.wantState(afterRetry, eventwaits.StateMatched, "success")
	// Events of the same jobs out of order: neither an earlier state nor an earlier finish replaces the stored one.
	g.pipeline(glPipeline{status: "running", jobs: []int{1, 2}})
	g.pipeline(glPipeline{status: "failed", jobs: []int{1, 2}, finished: "10:04:00"})
	g.wantState(g.wait(byCommit()), eventwaits.StateMatched, "success")
}

func mrWait(actions ...string) eventwaits.Matcher {
	return eventwaits.Matcher{Kind: eventwaits.KindGitLabMergeRequest, MergeRequest: 7, Actions: actions}
}

func TestGitLabMergeRequestWaits(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	s := g.sub("gitlab-merge-request", map[string]string{"owner": "Team", "repository": waitProject})
	g.deliver()
	g.running(s)
	approved, merged, closed, commits := g.wait(mrWait("approved")), g.wait(mrWait("merged")), g.wait(mrWait("closed")), g.wait(mrWait("new_commits"))
	g.mergeRequest("new_commits", "opened", "10:00:00") // dropped by the template by default
	g.wantState(commits, eventwaits.StateMatched, "new_commits")
	g.mergeRequest("update", "opened", "10:02:00")
	g.mergeRequest("approved", "opened", "10:01:00") // late: it happened all the same
	g.wantState(approved, eventwaits.StateMatched, "approved")
	g.wantState(merged, eventwaits.StateOpen, "")
	g.mergeRequest("merge", "merged", "10:03:00")
	got := g.wantState(merged, eventwaits.StateMatched, "merged")
	g.wantState(closed, eventwaits.StateMatched, "closed")
	if _, body := eventwaits.RenderResult(got); !strings.Contains(body, "merge request !7: merged") {
		t.Fatalf("result %s", body)
	}
	// The terminal states are answered at once, and a late older event does not undo them.
	g.mergeRequest("reopen", "opened", "09:00:00")
	g.wantState(g.wait(mrWait("merged")), eventwaits.StateMatched, "merged")
	g.wantState(g.wait(mrWait("approved")), eventwaits.StateOpen, "")
}

// What waited for delivery before a wait was made does not count for a forward-only one.
func TestGitLabWaitIgnoresEventsAlreadyReceived(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	s := g.sub("gitlab-merge-request", map[string]string{"repository": waitProject})
	g.accept(g.src, headerID("before"), normalised(t, g.src, map[string]any{"object_kind": "merge_request",
		"project": map[string]any{"id": 1, "path_with_namespace": waitProject}, "object_attributes": map[string]any{"iid": 7, "action": "approved", "state": "opened"}}))
	time.Sleep(2 * time.Millisecond)
	w := g.wait(mrWait("approved"))
	g.deliver()
	g.settled(s)
	g.wantState(w, eventwaits.StateOpen, "")
}

// An agent that merges and waits at once: the merge event was received and not yet delivered when the wait was made.
func TestGitLabMergeRequestWaitOnAQueuedMerge(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	s := g.sub("gitlab-merge-request", map[string]string{"repository": waitProject})
	g.accept(g.src, headerID("queued"), normalised(t, g.src, map[string]any{"object_kind": "merge_request",
		"project":           map[string]any{"id": 1, "path_with_namespace": waitProject},
		"object_attributes": map[string]any{"iid": 7, "action": "merge", "state": "merged", "updated_at": "2026-01-02 10:00:00 UTC"}}))
	time.Sleep(2 * time.Millisecond)
	merged, closed, approved := g.wait(mrWait("merged")), g.wait(mrWait("closed")), g.wait(mrWait("approved"))
	g.wantState(merged, eventwaits.StateOpen, "")
	g.deliver()
	g.settled(s)
	g.wantState(merged, eventwaits.StateMatched, "merged")
	g.wantState(closed, eventwaits.StateMatched, "closed")
	g.wantState(approved, eventwaits.StateOpen, "")
}

// A close and a reopen that both waited for delivery when the wait was made: the close answers nothing, neither when it is
// delivered nor from the stored state.
func TestGitLabMergeRequestWaitOnAnUndoneClose(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	s := g.sub("gitlab-merge-request", map[string]string{"repository": waitProject})
	queue := func(id, action, state, at string) {
		g.accept(g.src, headerID(id), normalised(t, g.src, map[string]any{"object_kind": "merge_request",
			"project":           map[string]any{"id": 1, "path_with_namespace": waitProject},
			"object_attributes": map[string]any{"iid": 7, "action": action, "state": state, "updated_at": "2026-01-02 " + at + " UTC"}}))
		time.Sleep(2 * time.Millisecond)
	}
	queue("close", "close", "closed", "10:00:00")
	queue("reopen", "reopen", "opened", "10:01:00")
	w := g.wait(mrWait("closed"))
	g.deliver()
	g.settled(s)
	g.wantState(w, eventwaits.StateOpen, "")
	g.mergeRequest("close", "closed", "10:02:00")
	g.wantState(w, eventwaits.StateMatched, "closed")
}

// A new wait looks only its own merge request up in the queue: a lookup per closed one of the project held the write
// lock for seconds. A fact of another one with an unreadable number would fail the lookup, and so the creation.
func TestGitLabMergeRequestWaitSkipsOtherMergeRequests(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	s := g.sub("gitlab-merge-request", map[string]string{"repository": waitProject})
	g.deliver()
	g.running(s)
	g.mergeRequest("close", "closed", "10:00:00")
	must(t, g.s.W().TxNamed(g.ctx, "test.fact", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(g.ctx, "UPDATE event_facts SET object_key = 'other'")
		return err
	}))
	g.wantState(g.wait(mrWait("closed")), eventwaits.StateOpen, "")
}

// An update that names the state answers, when it comes before the merge or close event or instead of it.
func TestGitLabMergeRequestWaitOnTheStateOfAnUpdate(t *testing.T) {
	for state, result := range map[string]string{"merged": "merged", "closed": "closed"} {
		t.Run(state, func(t *testing.T) {
			g := newGLWaitFx(t)
			g.grant(g.src, "spc_a", "team/")
			s := g.sub("gitlab-merge-request", map[string]string{"repository": waitProject})
			g.deliver()
			g.running(s)
			g.mergeRequest("update", "opened", "09:00:00")
			w := g.wait(mrWait(result))
			g.mergeRequest("update", state, "10:05:00")
			g.wantState(w, eventwaits.StateMatched, result)
			// The older state of a late event answers nothing.
			g.mergeRequest("reopen", "opened", "10:06:00")
			again := g.wait(mrWait(result))
			g.mergeRequest("approved", state, "10:00:00")
			g.wantState(again, eventwaits.StateOpen, "")
		})
	}
}

// A Pulse message can carry any subject: it states nothing about a webhook source's project.
func TestGitLabWaitIgnoresPulse(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	s := g.sub("gitlab-pipeline", map[string]string{"repository": waitProject})
	subject := "evt.gitlab." + g.src.SourceKey + ".webhook.pipeline.success"
	nats := pulsetest.Start(t)
	conn, err := g.svc.CreateConnection(g.ctx, admin, ConnectionInput{Name: "pulse-test", URL: nats.URL, Creds: string(nats.Creds("spaceman")), Enabled: true})
	must(t, err)
	pulse, err := g.svc.CreateSubscription(g.ctx, admin, "spc_a", SubscriptionInput{Name: "pulse", ConnectionID: conn.ID,
		Custom: &template.Definition{Subject: subject, Title: "x"}})
	must(t, err)
	g.deliver()
	g.running(s)
	w := g.wait(byCommit())
	data := fmt.Sprintf(`{"repository":{"id":1,"full_name":%q},"resource":{"number":31,"sha":%q,"status":"success"}}`, waitProject, waitSHA)
	must(t, g.svc.Process(g.ctx, pulse.ID, template.Event{ID: "forged", Subject: subject, Data: []byte(data), Time: time.Now()}, 1, Origin{}))
	if got := g.outcomes("spc_a", pulse.ID); got[OutcomeAccepted] != 1 {
		t.Fatalf("the Pulse event was not delivered, the test shows nothing: %v", got)
	}
	g.wantState(w, eventwaits.StateOpen, "")
	if n := g.count("SELECT count(*) FROM event_facts"); n != 0 {
		t.Fatalf("%d facts from a Pulse event", n)
	}
}

// Two sources that deliver the same project and IDs stay apart: a wait names one, and only its events count.
func TestGitLabWaitSources(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	first := g.sub("gitlab-pipeline", map[string]string{"repository": waitProject})
	one := g.src
	two := g.source("second", "spc_a")
	g.src = two
	second := g.sub("gitlab-pipeline", map[string]string{"repository": waitProject})
	g.deliver()
	g.running(first, second)
	create := func(source string) (*eventwaits.Created, error) {
		m := byCommit()
		m.Repository, m.Source = waitProject, source
		g.n++
		return g.ew.Create(g.ctx, eventwaits.CreateInput{SpaceID: "spc_a", InstanceID: fmt.Sprintf("ins_%d", g.n), RunID: "run_w",
			RunKind: "worker", Actor: waiter, Matcher: m, Timeout: time.Hour})
	}
	if _, err := create(""); err == nil || !strings.Contains(err.Error(), "name one with source") {
		t.Fatalf("a project of two sources without a source: %v", err)
	}
	a, err := create(one.SourceKey)
	must(t, err)
	// The other source's pipeline of the same ID and commit, then a later-looking state of it.
	g.src = two
	g.pipeline(glPipeline{status: "failed", jobs: []int{9}, finished: "11:00:00"})
	g.wantState(a.Wait, eventwaits.StateOpen, "")
	g.src = one
	g.pipeline(glPipeline{status: "success", jobs: []int{1}, finished: "10:00:00"})
	g.wantState(a.Wait, eventwaits.StateMatched, "success")
	b, err := create(two.SourceKey)
	must(t, err)
	g.wantState(b.Wait, eventwaits.StateMatched, "failure")
}

// Disabling a source, or taking a project off its list, ends the open waits nothing can answer any more, and a new wait
// on a disabled source is refused.
func TestGitLabWaitSourceDisabledOrNarrowed(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	s := g.sub("gitlab-pipeline", map[string]string{"repository": waitProject})
	g.deliver()
	g.running(s)
	set := func(enabled bool, projects ...string) {
		t.Helper()
		src, err := g.svc.GetWebhookSource(g.ctx, g.src.ID)
		must(t, err)
		_, err = g.svc.UpdateWebhookSource(g.ctx, admin, src.ID, src.Version, WebhookSourceUpdate{Name: src.Name, GitLabURL: src.GitLabURL,
			Enabled: enabled, AllowedProjects: projects, AllowedAddresses: src.AllowedAddresses})
		must(t, err)
	}
	w := g.wait(byCommit())
	set(true, "team/") // still allowed
	g.wantState(w, eventwaits.StateOpen, "")
	set(true, "other/")
	got := g.wantState(w, eventwaits.StateUncovered, "")
	if !strings.Contains(got.Outcome.Reason, "no longer shows this project") {
		t.Fatal(got.Outcome.Reason)
	}
	set(true)
	w = g.wait(byCommit())
	c, err := g.ew.Create(g.ctx, eventwaits.CreateInput{SpaceID: "spc_a", InstanceID: "ins_event", RunID: "run_w", RunKind: "worker", Actor: waiter,
		Matcher: eventwaits.Matcher{Kind: eventwaits.KindEvent, Subject: "evt.gitlab." + g.src.SourceKey + ".webhook.pipeline.failed"}, Timeout: time.Hour})
	must(t, err)
	event := c.Wait
	set(false)
	g.wantState(w, eventwaits.StateUncovered, "")
	g.wantState(event, eventwaits.StateUncovered, "")
	m := byCommit()
	m.Repository = waitProject
	_, err = g.ew.Create(g.ctx, eventwaits.CreateInput{SpaceID: "spc_a", InstanceID: "ins_new", RunID: "run_w", RunKind: "worker",
		Actor: waiter, Matcher: m, Timeout: time.Hour})
	if err == nil || !strings.Contains(err.Error(), "is disabled") {
		t.Fatalf("a wait on a disabled source: %v", err)
	}
}

// A manual job started after a pipeline finished adds no job: the pipeline finishes again, later, and that answers fresh.
func TestGitLabPipelineFreshAfterManualJob(t *testing.T) {
	g := newGLWaitFx(t)
	g.grant(g.src, "spc_a", "team/")
	s := g.sub("gitlab-pipeline", map[string]string{"repository": waitProject})
	g.deliver()
	g.running(s)
	g.pipeline(glPipeline{status: "success", jobs: []int{1, 2}, finished: "10:00:00"})
	m := byCommit()
	m.Fresh = true
	w := g.wait(m)
	g.pipeline(glPipeline{status: "success", jobs: []int{1, 2}, finished: "10:00:00"}) // the same finish, told again
	g.wantState(w, eventwaits.StateOpen, "")
	g.pipeline(glPipeline{status: "success", jobs: []int{1, 2}, finished: "10:05:00"})
	g.wantState(w, eventwaits.StateMatched, "success")
}

// Only a subscription whose source shows the space the project covers a wait, and a revoked grant ends the wait.
func TestGitLabWaitCoverage(t *testing.T) {
	g := newGLWaitFx(t)
	grant := g.grant(g.src, "spc_a", "team/")
	wide := g.sub("gitlab-pipeline", nil)
	g.deliver()
	g.running(wide)
	try := func(repo string) error {
		m := byCommit()
		m.Repository = repo
		g.n++
		_, err := g.ew.Create(g.ctx, eventwaits.CreateInput{SpaceID: "spc_a", InstanceID: fmt.Sprintf("ins_%d", g.n), RunID: "run_w",
			RunKind: "worker", Actor: waiter, Matcher: m, Timeout: time.Hour})
		return err
	}
	if err := try(waitProject); err == nil || !strings.Contains(err.Error(), "gitlab-pipeline subscription") {
		t.Fatalf("an account-wide subscription that has delivered nothing of the project: %v", err)
	}
	g.pipeline(glPipeline{status: "running", jobs: []int{1}})
	w := g.wait(byCommit())
	must(t, g.svc.RemoveWebhookGrant(g.ctx, admin, g.src.ID, grant.ID))
	g.wantState(w, eventwaits.StateUncovered, "")
	if err := try(waitProject); err == nil {
		t.Fatal("covered without a grant, from what was delivered before")
	}
}
