package app_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/events"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

// SM-EVT-027: installation administrators are told once per source and cause that a webhook source keeps failing, is
// silent or loses events; each notice goes away with its cause, and nobody else sees it.
func TestWebhookSourceAttention(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	rootSecret, _, _ := h.c.Auth.IssueRootToken(ctx)
	root := h.client()
	root.bearer = rootSecret
	en, err := h.c.Fleet.CreateNode(ctx, admin, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := h.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "alpha", Name: "Alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	newSource := func(name string) *events.WebhookSource {
		t.Helper()
		src, _, err := h.c.Events.CreateWebhookSource(ctx, audit.System, events.WebhookSourceInput{Name: name, SpaceID: sp.ID,
			GitLabURL: "https://gitlab.example.com", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return src
	}
	src := newSource("busy")
	newSource("never-sent")
	if _, err := h.c.Events.CreateSubscription(ctx, admin, sp.ID, events.SubscriptionInput{Name: "all", ConnectionID: src.ID,
		Custom: &template.Definition{Subject: "evt.gitlab." + src.SourceKey + ".webhook.>", Title: "GitLab", Body: "{{data | json}}"}}); err != nil {
		t.Fatal(err)
	}
	notices := func() string {
		t.Helper()
		var at api.Attention
		r := root.do("GET", "/attention", nil)
		expect(t, r, 200)
		r.json(t, &at)
		var got []string
		for _, w := range at.Webhooks {
			if w.Since.IsZero() || w.SourceID == "" {
				t.Fatalf("incomplete notice %+v", w)
			}
			got = append(got, w.Name+":"+w.Cause)
		}
		slices.Sort(got)
		if int(at.Total) < len(got) {
			t.Fatalf("total %d does not count the notices %v", at.Total, got)
		}
		return strings.Join(got, " ")
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if err := h.c.Store.W().TxNamed(ctx, "test", func(tx *store.Tx) error {
			_, err := tx.SQL.ExecContext(ctx, query, args...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := notices(); got != "" {
		t.Fatalf("new sources: %q", got)
	}

	refused := func() {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL+webhooks.Path+src.HookID, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	for range 4 {
		refused()
	}
	if got := notices(); got != "" {
		t.Fatalf("a few refused requests: %q", got)
	}
	refused()
	refused()
	if got := notices(); got != "busy:failing" {
		t.Fatalf("after refused requests: %q", got)
	}

	// Events given up over a budget, several of them: one notice.
	for _, id := range []string{"m1", "m2"} {
		ev, err := gitlab.Normalise([]byte(`{"object_kind":"push","ref":"refs/heads/main","project":{"id":1,"path_with_namespace":"team/app"}}`),
			gitlab.Options{SourceKey: src.SourceKey, Address: src.GitLabURL})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.c.Events.AcceptWebhook(ctx, src.ID, events.WebhookMessageID{Kind: events.WebhookIDHeader, Value: id}, ev); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE webhook_delivery_targets SET state = 'expired', finished_at = ?, detail = 'space_budget' WHERE connection_id = ?",
		h.c.Clock.Now().UnixMicro(), src.ID)
	exec("UPDATE webhook_sources SET last_event_at = ? WHERE connection_id = ?", h.c.Clock.Now().Add(-8*24*time.Hour).UnixMicro(), src.ID)
	if got := notices(); got != "busy:failing busy:losing busy:silent" {
		t.Fatalf("every cause: %q", got)
	}

	// Only installation administrators: not a space's administrator, who owns the source.
	expect(t, root.do("POST", "/users", map[string]any{"email": "olga@example.com", "display_name": "Olga", "password": "correct horse battery staple",
		"grants": []map[string]string{{"role": "admin", "domain": sp.ID}}}), 201)
	olga := h.client()
	olga.bearer = loginAndIssueToken(t, h, "olga@example.com", []map[string]string{{"role": "admin", "domain": sp.ID}})
	r := olga.do("GET", "/attention", nil)
	expect(t, r, 200)
	if strings.Contains(string(r.body), src.ID) {
		t.Fatalf("a space's administrator sees the notices: %s", r.body)
	}

	// Each goes away with its cause.
	exec("UPDATE webhook_sources SET last_event_at = ? WHERE connection_id = ?", h.c.Clock.Now().UnixMicro(), src.ID)
	if got := notices(); got != "busy:failing busy:losing" {
		t.Fatalf("after an event: %q", got)
	}
	exec("UPDATE webhook_delivery_targets SET finished_at = ? WHERE connection_id = ?", h.c.Clock.Now().Add(-25*time.Hour).UnixMicro(), src.ID)
	if got := notices(); got != "busy:failing" {
		t.Fatalf("a day after the losses: %q", got)
	}
	exec("UPDATE event_connections SET enabled = 0 WHERE id = ?", src.ID)
	if got := notices(); got != "" {
		t.Fatalf("a disabled source: %q", got)
	}
}
