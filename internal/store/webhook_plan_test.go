package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A space's list of a webhook source's messages leaves confidential ones out without reading past them.
func TestListVisibleWebhookDeliveriesPlan(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, Options{DataDir: filepath.Join(t.TempDir(), "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := namedQuery(t, "webhooks.sql", "ListVisibleWebhookDeliveries")
	plan := queryPlan(ctx, t, s, strings.NewReplacer("= ?", "= 'x'", "LIMIT ?", "LIMIT 5").Replace(q))
	if !strings.Contains(plan, "ix_webhook_deliveries_visible") || strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("plan:\n%s", plan)
	}
}
