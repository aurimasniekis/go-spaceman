package events

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
)

const progressSubjectBase = "evt.github.example-org.webhook.workflow_run."

// The facts-only progress template (ADR-0123 T8): a re-run's requested, in_progress and completed events are recorded
// as facts and as filtered deliveries, never as inbox items, and a workflow_run wait is covered by it alone.
func TestWorkflowRunProgressTemplate(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	progress := x.sub("progress", "github-workflow-run-progress", repoVars())
	// The first attempt completed before the re-run (no CI subscription at all: the progress template alone covers).
	x.proc(progress, "c1", progressSubjectBase+"completed", run(t, runID, 1, headSHA, "failure", ".github/workflows/ci.yml", "CI"))
	if f, ok := x.fact("workflow_run", "30433642"); !ok || f.Status != "completed" || f.Attempt != 1 || f.InboxItemID != "" {
		t.Fatalf("first completion: %+v ok=%v", f, ok)
	}
	// Coverage of a workflow_run wait through the progress template alone; the lookback finds the old failure.
	old := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID})
	if old.State != "matched" || old.Outcome.Runs[0].Attempt != 1 {
		t.Fatalf("wait through the progress template: %+v", old)
	}
	for i, st := range []string{"requested", "in_progress"} {
		x.proc(progress, "r-"+st, progressSubjectBase+st, runWithStatus(t, runID, 2, st))
		f, ok := x.fact("workflow_run", "30433642")
		if !ok || f.Status != st || f.Attempt != 2 || f.Conclusion != "" {
			t.Fatalf("%d %s: %+v", i, st, f)
		}
		// A re-run in progress is waited for: the lookback no longer finds the previous attempt's conclusion.
		if w := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID}); w.State != "open" {
			t.Fatalf("%s: the wait matched the previous attempt: %+v", st, w)
		}
	}
	open := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID})
	x.proc(progress, "c2", progressSubjectBase+"completed", run(t, runID, 2, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	if w := x.get(open.ID); w.State != "matched" || w.Outcome.Runs[0].Attempt != 2 || w.Outcome.Result != "success" {
		t.Fatalf("completion of the re-run: %+v", w)
	}
	// Never an inbox item, whatever the conclusion; every delivery is recorded as filtered with the reason.
	if n := len(x.items("spc_a")); n != 0 {
		t.Fatalf("%d inbox items from a facts-only template", n)
	}
	if got := x.outcomes("spc_a", progress.ID); got[OutcomeFiltered] != 4 || len(got) != 1 {
		t.Fatalf("outcomes %v", got)
	}
	var reason string
	must(t, x.s.ReadDB().QueryRowContext(x.ctx, "SELECT detail FROM event_deliveries WHERE event_id = 'r-requested'").Scan(&reason))
	if reason != "facts only (event waits)" {
		t.Fatalf("reason %q", reason)
	}
}

// The progress template's repository and owner scope applies to its facts and to its coverage: an event of another
// repository or owner writes no fact through it, and a wait on that repository is not covered by it.
func TestWorkflowRunProgressScope(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	byRepo := x.sub("by-repo", "github-workflow-run-progress", map[string]string{"account_key": "example-org", "repository": "example-org/other"})
	byOwner := x.sub("by-owner", "github-workflow-run-progress", map[string]string{"account_key": "example-org", "owner": "other-org"})
	payload := run(t, runID, 1, headSHA, "failure", ".github/workflows/ci.yml", "CI") // example-org/tool
	x.proc(byRepo, "e1", progressSubjectBase+"completed", payload)
	x.proc(byOwner, "e2", progressSubjectBase+"completed", payload)
	if n := x.factCount(); n != 0 {
		t.Fatalf("%d facts written through a subscription scoped to another repository or owner", n)
	}
	if _, err := x.tryWait("ins_w", eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, RunID: runID}); err == nil {
		t.Fatal("a workflow_run wait on a repository outside both scopes was accepted")
	}
	// A subscription scoped to the repository does write the fact and covers.
	in := x.sub("in-scope", "github-workflow-run-progress", repoVars())
	x.proc(in, "e3", progressSubjectBase+"completed", payload)
	if _, ok := x.fact("workflow_run", "30433642"); !ok {
		t.Fatal("no fact through the in-scope subscription")
	}
}
