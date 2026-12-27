package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// The owners of worktree folders are searched through the index of the runs' folders, not by reading the launch data of
// every run of the space. The query's text is read from the query file, so an expression the index no longer matches
// fails here.
func TestWorktreeOwnerRunsUsesItsIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, err := Open(ctx, Options{DataDir: filepath.Join(t.TempDir(), "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := strings.ReplaceAll(namedQuery(t, "nodes.sql", "ListWorktreeOwnerRuns"), "?", `'["a"]'`)
	if plan := queryPlan(ctx, t, s, q); !strings.Contains(plan, "ix_runs_worktree") {
		t.Fatalf("plan:\n%s", plan)
	}
}
