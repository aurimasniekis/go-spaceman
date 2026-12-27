package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// The correlation filter and the own-item counts read by their own index, not the whole space.
func TestInboxReadsUseTheirIndexes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, err := Open(ctx, Options{DataDir: filepath.Join(t.TempDir(), "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	values := strings.NewReplacer("LIMIT ?", "LIMIT 5", "?", "'x'")
	for name, index := range map[string]string{
		"ListInboxItemsCorrelated":     "ix_inbox_correlation",
		"CountInboxByStatusCorrelated": "ix_inbox_correlation",
		"CountOwnInboxByStatus":        "ix_inbox_source_token",
		"CountInboxByStatus":           "ix_inbox_space_status",
		"ListInboxItems":               "ix_inbox_space ",
	} {
		if plan := queryPlan(ctx, t, s, values.Replace(namedQuery(t, "inbox.sql", name))); !strings.Contains(plan+" ", index) {
			t.Errorf("%s does not use %s:\n%s", name, index, plan)
		}
	}
}
