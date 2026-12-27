package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// The live runs of a node are read through their own partial index, not by walking the node's history.
func TestLiveWorkRunsOnNodeUsesItsIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, err := Open(ctx, Options{DataDir: filepath.Join(t.TempDir(), "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	plan := queryPlan(ctx, t, s, strings.ReplaceAll(namedQuery(t, "limits.sql", "ListLiveWorkRunsOnNode"), "?", "'x'"))
	if !strings.Contains(plan, "ix_runs_live_work_node") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("plan:\n%s", plan)
	}
}
