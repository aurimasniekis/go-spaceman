package events

import (
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
)

// A wait with an entry that matches nothing names the finished runs of the commit it saw, known before or arriving after.
func TestWorkflowsNameUnlistedRuns(t *testing.T) {
	t.Parallel()
	x := newWaitsFx(t)
	ci := x.sub("ci", "github-workflow-run", repoVars())
	x.proc(ci, "e1", runSubject, run(t, 1, 1, headSHA, "success", ".github/workflows/ci.yml", "CI"))
	x.clk.Advance(time.Second)
	w := x.wait(eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, HeadSHA: headSHA,
		Workflows: []string{".github/workflows/ci.yaml", "Lint"}})
	x.proc(ci, "e2", runSubject, run(t, 2, 1, headSHA, "success", ".github/workflows/lint.yml", "Lint"))
	x.proc(ci, "e3", runSubject, run(t, 3, 1, headSHA, "success", ".github/workflows/docs.yml", "Docs"))
	x.proc(ci, "e4", runSubject, run(t, 4, 1, otherSHA, "success", ".github/workflows/other.yml", "Other"))
	want := []string{"CI (.github/workflows/ci.yml)", "Docs (.github/workflows/docs.yml)"}
	if got := x.get(w.ID); got.State != "open" || !slices.Equal(got.Progress.Unlisted, want) {
		t.Fatalf("seen: %+v", got.Progress)
	}
	x.clk.Advance(48 * time.Hour)
	if _, err := x.ew.Due(x.ctx); err != nil {
		t.Fatal(err)
	}
	if got := x.get(w.ID); got.State != "timed_out" || !slices.Equal(got.Outcome.Unlisted, want) {
		t.Fatalf("timed out: %s %+v", got.State, got.Outcome)
	}
	for _, name := range []string{"ci.yml", "lint.YAML"} {
		_, err := x.tryWait("ins_bad", eventwaits.Matcher{Kind: "workflow_run", Repository: testRepository, HeadSHA: headSHA, Workflows: []string{name}})
		if apperr.CodeOf(err) != apperr.CodeInvalid {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
