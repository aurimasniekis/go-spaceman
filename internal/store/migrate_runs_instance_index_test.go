package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// 0076 indexes an instance's runs, and ListRecentRunsOfInstance (ADR-0118) reads them through it.
func TestRecentRunsOfInstanceUsesIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, Options{DataDir: filepath.Join(t.TempDir(), "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := "SELECT * FROM runs WHERE space_id = 'spc_a' AND instance_id = 'ins_a' ORDER BY created_at DESC, id DESC LIMIT 25"
	plan := queryPlan(ctx, t, s, q)
	if !strings.Contains(plan, "ix_runs_instance") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("plan does not use the instance index in order:\n%s", plan)
	}
}
