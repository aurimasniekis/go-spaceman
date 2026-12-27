package app_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/events"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

// SM-EVT-023: central's public handler serves the webhook sources' endpoint outside the API, without a session, CSRF token
// or Origin. Without a source every request is the bare 404, never a redirect, which GitLab counts as success. A source
// made by the service takes a signed event.
func TestWebhookSourceRoute(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	const body = `{"object_kind":"push","ref":"refs/heads/main","project":{"id":1,"path_with_namespace":"team/app"}}`
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(path string, hdr ...string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.URL.Path = path
		req.Header.Set("Content-Type", "application/json")
		for i := 0; i < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	unknown := strings.Repeat("A", 22)
	for _, p := range []string{webhooks.Path + unknown, webhooks.Path, "/webhooks/gitlab", "/webhooks//gitlab/" + unknown, webhooks.Path + unknown + "/", webhooks.Path + "x/../" + unknown} {
		if code := post(p); code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, code)
		}
	}

	src, secret, err := h.c.Events.CreateWebhookSource(t.Context(), audit.System, events.WebhookSourceInput{Name: "gitlab", GitLabURL: "https://gitlab.example.com", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		t.Fatal(err)
	}
	ts := strconv.FormatInt(h.c.Clock.Now().Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("m1." + ts + "." + body))
	signature := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if code := post(webhooks.Path+src.HookID, "webhook-id", "m1", "webhook-timestamp", ts, "webhook-signature", signature); code != http.StatusOK {
		t.Fatalf("a signed event: %d", code)
	}
	if code := post(webhooks.Path+src.HookID, "webhook-id", "m2", "webhook-timestamp", ts, "webhook-signature", signature); code != http.StatusNotFound {
		t.Fatalf("another message with the same signature: %d", code)
	}
	var n int
	if err := h.c.Store.ReadDB().QueryRowContext(t.Context(), "SELECT count(*) FROM webhook_deliveries WHERE message_id = 'm1'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d deliveries (%v)", n, err)
	}
}

// SM-EVT-022: what a space reads of a GitLab event over HTTP and MCP is filtered by its grants at that moment.
func TestWebhookEventReaders(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { events.NewManager(h.c.Events, nil).Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, err := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: "alpha", Name: "Alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.c.Auth.Create(ctx, audit.System, auth.CreateInput{Email: "olga@example.com", DisplayName: "Olga", Password: "correct horse battery staple",
		Grants: []auth.GrantInput{{Role: authz.RoleAdmin, Domain: sp.ID}}}); err != nil {
		t.Fatal(err)
	}
	olga := h.client()
	olga.bearer = loginAndIssueToken(t, h, "olga@example.com", []map[string]string{{"role": "admin", "domain": sp.ID}})

	src, _, err := h.c.Events.CreateWebhookSource(ctx, audit.System, events.WebhookSourceInput{Name: "gitlab", GitLabURL: "https://gitlab.example.com", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	grants := map[string]string{}
	for _, path := range []string{"team/", "hidden/"} {
		g, err := h.c.Events.AddWebhookGrant(ctx, actor, src.ID, events.WebhookGrantInput{SpaceID: sp.ID, Path: path})
		if err != nil {
			t.Fatal(err)
		}
		grants[path] = g.ID
	}
	// One subscription takes the event, the other quarantines it.
	subject := "evt.gitlab." + src.SourceKey + ".webhook.>"
	sub := map[string]string{}
	for name, schema := range map[string]string{"takes": "", "refuses": `{"type":"object","required":["nothing"]}`} {
		s, err := h.c.Events.CreateSubscription(ctx, actor, sp.ID, events.SubscriptionInput{Name: name, ConnectionID: src.ID,
			Custom: &template.Definition{Subject: subject, Title: "GitLab", Body: "{{data | json}}", InputSchema: json.RawMessage(schema)}})
		if err != nil {
			t.Fatal(err)
		}
		sub[name] = s.ID
	}
	send := func(id string) {
		t.Helper()
		ev, err := gitlab.Normalise([]byte(`{"object_kind":"pipeline","project":{"id":1,"path_with_namespace":"team/app"},
			"object_attributes":{"id":31,"status":"failed","ref":"main"},
			"source_pipeline":{"pipeline_id":30,"project":{"id":2,"path_with_namespace":"hidden/upstream"}}}`),
			gitlab.Options{SourceKey: src.SourceKey, Address: src.GitLabURL})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.c.Events.AcceptWebhook(ctx, src.ID, events.WebhookMessageID{Kind: events.WebhookIDHeader, Value: id}, ev); err != nil {
			t.Fatal(err)
		}
	}
	base := "/spaces/" + sp.ID
	quarantine := base + "/subscriptions/" + sub["refuses"] + "/quarantine"
	get := func(path string) string {
		t.Helper()
		r := olga.do("GET", path, nil)
		expect(t, r, 200)
		return string(r.body)
	}
	cs, err := mcpConnect(ctx, h, olga.bearer)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	overMCP := func() string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "list_quarantine", Arguments: map[string]any{"space_id": sp.ID, "subscription_id": sub["refuses"], "view": "advanced"}})
		if err != nil || res.IsError {
			t.Fatalf("list_quarantine: %v %+v", err, res)
		}
		return callText(t, res)
	}

	send("m1")
	eventually(t, "quarantined", func() bool { return strings.Contains(get(quarantine), "team/app") })
	for where, body := range map[string]string{"api": get(quarantine), "mcp": overMCP()} {
		if !strings.Contains(body, "hidden/upstream") || strings.Contains(body, "refs") {
			t.Fatalf("%s within the grants: %s", where, body)
		}
	}
	if err := h.c.Events.RemoveWebhookGrant(ctx, actor, src.ID, grants["hidden/"]); err != nil {
		t.Fatal(err)
	}
	send("m2")
	eventually(t, "both items", func() bool { return strings.Count(get(base+"/inbox"), `"title":"GitLab"`) == 2 })
	eventually(t, "both quarantined", func() bool { return strings.Count(get(quarantine), `"event_id"`) == 2 })
	for where, body := range map[string]string{"api": get(quarantine), "mcp": overMCP(),
		"history": get(base + "/subscriptions/" + sub["refuses"] + "/deliveries")} {
		if strings.Contains(body, "hidden") || (where != "history" && !strings.Contains(body, "team/app")) {
			t.Fatalf("%s after the revoke: %s", where, body)
		}
	}
	if err := h.c.Events.RemoveWebhookGrant(ctx, actor, src.ID, grants["team/"]); err != nil {
		t.Fatal(err)
	}
	for where, body := range map[string]string{"api": get(quarantine), "mcp": overMCP()} {
		if strings.Contains(body, "team/app") || !strings.Contains(body, "withheld") {
			t.Fatalf("%s without a grant: %s", where, body)
		}
	}
}
