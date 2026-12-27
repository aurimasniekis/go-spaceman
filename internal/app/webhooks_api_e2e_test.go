package app_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/events"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks"
)

// sendSigned posts an event as GitLab signs it and returns the status.
func sendSigned(t *testing.T, h *harness, hookID, secret, messageID, project string) int {
	t.Helper()
	body := `{"object_kind":"push","ref":"refs/heads/main","project":{"id":1,"path_with_namespace":"` + project + `"}}`
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		t.Fatal(err)
	}
	ts := strconv.FormatInt(h.c.Clock.Now().Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(messageID + "." + ts + "." + body))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL+webhooks.Path+hookID, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", messageID)
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// signedIn is a browser session that has just verified its second factor.
func signedIn(t *testing.T, h *harness, email string) *client {
	t.Helper()
	ui := h.client()
	var me api.Me
	r := ui.do("POST", "/auth/login", map[string]string{"email": email, "password": "correct horse battery staple"})
	expect(t, r, 200)
	r.json(t, &me)
	ui.csrf = me.CSRFToken
	var enr api.TOTPEnrollment
	ui.do("POST", "/auth/mfa/enroll", nil).json(t, &enr)
	secret, _ := auth.DecodeTOTPSecret(enr.Secret)
	expect(t, ui.do("POST", "/auth/mfa/enroll/confirm", map[string]string{"code": auth.TOTPCode(secret, auth.TOTPStep(h.clk.Now()))}), 200)
	h.clk.Advance(30 * time.Second)
	r = ui.do("POST", "/auth/mfa/verify", map[string]string{"code": auth.TOTPCode(secret, auth.TOTPStep(h.clk.Now()))})
	expect(t, r, 200)
	r.json(t, &me)
	ui.csrf = me.CSRFToken
	return ui
}

// SM-EVT-027: every write of a webhook source or grant is installation administration with step-up.
func TestWebhookRules(t *testing.T) {
	t.Parallel()
	for op, rl := range api.WebhookRules {
		if strings.Contains(op, "space-webhook") {
			if rl.Perm != authz.SubscriptionRead || !rl.Space {
				t.Errorf("%s: %+v, want subscription:read in the space", op, rl)
			}
			continue
		}
		write := !strings.HasPrefix(op, "list-") && !strings.HasPrefix(op, "get-")
		if rl.Perm != authz.ConnectionWrite || !rl.Perm.GlobalOnly || rl.Space || rl.Reauth != write || rl.MFA != write {
			t.Errorf("%s: %+v", op, rl)
		}
	}
}

// The public address set for webhooks reaches the service: administrators get each source's URL under it.
func TestWebhookPublicAddressOverHTTP(t *testing.T) {
	t.Parallel()
	h := newHarnessWith(t, func(c *config.Config) { c.Webhooks.PublicBaseURL = "https://hooks.example.com" })
	admin := h.client()
	admin.bearer = userToken(t, h.c.Auth, "installation@example.com", []auth.GrantInput{{Role: authz.RoleAdmin, Domain: authz.Global}})
	r := admin.do("POST", "/webhook-sources", map[string]any{"name": "shared", "gitlab_url": "https://gitlab.example.com"}, "Idempotency-Key", "create-shared-0001")
	expect(t, r, 201)
	var out api.WebhookSecretOut
	r.json(t, &out)
	if out.Warning != "" || out.Source.URL == nil || *out.Source.URL != "https://hooks.example.com"+webhooks.Path+out.Source.HookID {
		t.Fatalf("create: %s", r.body)
	}
}

// ADR-0129 over HTTP: who may do what with sources, grants and confidential events, what a space sees, that a secret is
// shown once, and that every change is audited without it.
func TestWebhookSourcesOverHTTP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, err := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	space := func(slug string) string {
		sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: slug, Name: slug, NodeID: en.Node.ID})
		if err != nil {
			t.Fatal(err)
		}
		return sp.ID
	}
	a, b := space("alpha"), space("beta")
	as := func(name string, role authz.Role, domain string) *client {
		c := h.client()
		c.bearer = userToken(t, h.c.Auth, name+"@example.com", []auth.GrantInput{{Role: role, Domain: domain}})
		return c
	}
	admin := as("installation", authz.RoleAdmin, authz.Global)
	viewer, operator := as("viewer", authz.RoleViewer, a), as("operator", authz.RoleOperator, a)
	spaceAdmin, otherAdmin := as("admin-a", authz.RoleAdmin, a), as("admin-b", authz.RoleAdmin, b)
	others := []*client{viewer, operator, spaceAdmin, otherAdmin, as("global-operator", authz.RoleOperator, authz.Global)}

	create := func(name, spaceID string) (events.WebhookSource, string) {
		body := map[string]any{"name": name, "gitlab_url": "https://gitlab.example.com"}
		if spaceID != "" {
			body["space_id"] = spaceID
		}
		for _, c := range others {
			expect(t, c.do("POST", "/webhook-sources", body), 403)
		}
		r := admin.do("POST", "/webhook-sources", body, "Idempotency-Key", "create-"+name+"-0001")
		expect(t, r, 201)
		var out api.WebhookSecretOut
		r.json(t, &out)
		if !strings.HasPrefix(out.Secret, "whsec_") || r.header.Get("Cache-Control") != "no-store" {
			t.Fatalf("create: %s", r.body)
		}
		// This installation has no https public address.
		if !strings.Contains(out.Warning, "webhooks.public_base_url") || out.Source.URL != nil {
			t.Fatalf("create without a public address: %s", r.body)
		}
		return *out.Source, out.Secret
	}
	own, ownSecret := create("own-a", a)
	shared, sharedSecret := create("shared", "")
	secrets := []string{ownSecret, sharedSecret}
	ownPath, sharedPath := "/webhook-sources/"+own.ID, "/webhook-sources/"+shared.ID

	// Nobody but an installation administrator reads or changes a source, a space's own included.
	for _, c := range others {
		for _, req := range [][2]string{{"GET", "/webhook-sources"}, {"GET", ownPath}, {"DELETE", ownPath}, {"GET", ownPath + "/deliveries"},
			{"GET", ownPath + "/requests"}, {"GET", sharedPath + "/grants"}, {"DELETE", ownPath + "/previous-secret"}} {
			expect(t, c.do(req[0], req[1], nil, "If-Match", `"1"`), 403)
		}
		expect(t, c.do("PUT", ownPath, map[string]any{"name": "own-a", "gitlab_url": own.GitLabURL, "enabled": false, "allowed_projects": []string{},
			"allowed_addresses": []string{}}, "If-Match", `"1"`), 403)
		expect(t, c.do("POST", ownPath+"/rotate-secret", map[string]any{}, "If-Match", `"1"`), 403)
		expect(t, c.do("POST", ownPath+"/auth-mode", map[string]any{"auth_mode": "secret_token"}, "If-Match", `"1"`), 403)
		expect(t, c.do("POST", sharedPath+"/grants", map[string]any{"space_id": a, "path": "team/"}), 403)
	}
	for _, path := range []string{"/webhook-sources", ownPath} {
		r := admin.do("GET", path, nil)
		expect(t, r, 200)
		for _, s := range secrets {
			if strings.Contains(string(r.body), s) {
				t.Fatalf("%s shows a secret", path)
			}
		}
	}
	// /event-connections stays about Pulse.
	if r := admin.do("GET", "/event-connections", nil); strings.Contains(string(r.body), own.ID) || strings.Contains(string(r.body), shared.ID) {
		t.Fatalf("event connections %s", r.body)
	}

	// Without a grant a space sees its own source only; another's, an ungranted and a missing one answer alike.
	list := func(c *client, spaceID string) string {
		r := c.do("GET", "/spaces/"+spaceID+"/webhook-sources", nil)
		expect(t, r, 200)
		return string(r.body)
	}
	if body := list(viewer, a); !strings.Contains(body, own.ID) || strings.Contains(body, shared.ID) || strings.Contains(body, own.HookID) {
		t.Fatalf("space a: %s", body)
	}
	if body := list(otherAdmin, b); strings.Contains(body, own.ID) || strings.Contains(body, shared.ID) {
		t.Fatalf("space b: %s", body)
	}
	expect(t, viewer.do("GET", "/spaces/"+b+"/webhook-sources", nil), 404)
	var details []string
	for _, id := range []string{own.ID, shared.ID, "ecn_00000000000000000000000000"} {
		for _, suffix := range []string{"", "/deliveries"} {
			p := otherAdmin.do("GET", "/spaces/"+b+"/webhook-sources/"+id+suffix, nil).problem(t)
			if p.Status != 404 {
				t.Fatalf("%s%s: %+v", id, suffix, p)
			}
			details = append(details, p.Detail)
		}
	}
	for _, d := range details {
		if d != details[0] {
			t.Fatalf("details differ: %q", details)
		}
	}

	r := admin.do("POST", sharedPath+"/grants", map[string]any{"space_id": a, "path": "team/"})
	expect(t, r, 201)
	var grant events.WebhookGrant
	r.json(t, &grant)
	if body := list(viewer, a); !strings.Contains(body, shared.ID) || !strings.Contains(body, `"path":"team/"`) || strings.Contains(body, shared.HookID) {
		t.Fatalf("granted: %s", body)
	}

	// An event of the granted project and one that no grant covers.
	if code := sendSigned(t, h, shared.HookID, sharedSecret, "m1", "team/app"); code != 200 {
		t.Fatalf("m1: %d", code)
	}
	if code := sendSigned(t, h, shared.HookID, sharedSecret, "m2", "hidden/app"); code != 200 {
		t.Fatalf("m2: %d", code)
	}
	if r = admin.do("GET", sharedPath+"/deliveries?unmatched=true", nil); !strings.Contains(string(r.body), "hidden/app") || strings.Contains(string(r.body), "team/app") {
		t.Fatalf("unmatched %s", r.body)
	}
	if r = admin.do("GET", sharedPath+"/deliveries", nil); !strings.Contains(string(r.body), "hidden/app") || !strings.Contains(string(r.body), "team/app") {
		t.Fatalf("deliveries %s", r.body)
	}
	// Of its own source a space reads the events, but nothing of the shared one, its last event included.
	if code := sendSigned(t, h, own.HookID, ownSecret, "m3", "solo/app"); code != 200 {
		t.Fatalf("m3: %d", code)
	}
	if r = viewer.do("GET", "/spaces/"+a+"/webhook-sources/"+own.ID+"/deliveries", nil); !strings.Contains(string(r.body), "solo/app") {
		t.Fatalf("own deliveries %s", r.body)
	}
	expect(t, viewer.do("GET", "/spaces/"+a+"/webhook-sources/"+shared.ID+"/deliveries", nil), 404)
	if r = viewer.do("GET", "/spaces/"+a+"/webhook-sources/"+shared.ID, nil); strings.Contains(string(r.body), "last_event_at") {
		t.Fatalf("shared source %s", r.body)
	}

	// Refusals are counted with their reason.
	if code := sendSigned(t, h, own.HookID, sharedSecret, "m4", "solo/app"); code != 404 {
		t.Fatalf("a wrong key: %d", code)
	}
	if r = admin.do("GET", ownPath+"/requests", nil); !strings.Contains(string(r.body), "bad_credentials") {
		t.Fatalf("requests %s", r.body)
	}

	// Confidential events: only an installation administrator turns them on, and a change of what arrives while they are
	// on is the same.
	subPath := "/spaces/" + a + "/subscriptions"
	custom := func(title string) map[string]any {
		return map[string]any{"subject": "evt.gitlab.shared.webhook.>", "title": title, "body": "b", "variables": []any{}, "filters": []any{}}
	}
	sub := map[string]any{"name": "s", "connection_id": shared.ID, "custom": custom("GitLab"), "include_confidential": true}
	for _, c := range []*client{operator, spaceAdmin, as("global-operator-2", authz.RoleOperator, authz.Global)} {
		expect(t, c.do("POST", subPath, sub), 403)
	}
	r = admin.do("POST", subPath, sub)
	expect(t, r, 201)
	var got events.Subscription
	r.json(t, &got)
	if !got.IncludeConfidential || got.Webhook == nil || !got.Webhook.Access {
		t.Fatalf("subscription %s", r.body)
	}
	one := subPath + "/" + got.ID
	put := func(c *client, body map[string]any, status int) {
		t.Helper()
		r := c.do("PUT", one, body, "If-Match", api.ETag(got.Version))
		expect(t, r, status)
		if status == 200 {
			got = events.Subscription{}
			r.json(t, &got)
		}
	}
	// Other settings are a space operator's, and keep it on.
	put(operator, map[string]any{"name": "renamed", "enabled": true}, 200)
	if !got.IncludeConfidential {
		t.Fatal("an edit dropped include_confidential")
	}
	put(operator, map[string]any{"enabled": true, "include_confidential": true}, 200)
	put(operator, map[string]any{"enabled": true, "custom": custom("Other")}, 403)
	put(operator, map[string]any{"enabled": true, "custom": custom("Other"), "include_confidential": false}, 200)
	if got.IncludeConfidential {
		t.Fatal("not turned off")
	}
	put(operator, map[string]any{"enabled": true, "include_confidential": true}, 403)
	put(spaceAdmin, map[string]any{"enabled": true, "include_confidential": true}, 403)
	put(admin, map[string]any{"enabled": true, "include_confidential": true}, 200)

	// A browser session needs its step-up to be recent; the bearer tokens above have none to lose.
	email := "stepup@example.com"
	if _, err := h.c.Auth.Create(ctx, audit.System, auth.CreateInput{Email: email, DisplayName: "Step Up", Password: "correct horse battery staple",
		Grants: []auth.GrantInput{{Role: authz.RoleAdmin, Domain: authz.Global}}}); err != nil {
		t.Fatal(err)
	}
	put(admin, map[string]any{"enabled": true, "include_confidential": false}, 200)
	ui := signedIn(t, h, email)
	h.clk.Advance(h.c.Cfg.Auth.ReauthWindow.D() + time.Second)
	if p := ui.do("PUT", one, map[string]any{"enabled": true, "include_confidential": true}, "If-Match", api.ETag(got.Version)).problem(t); p.Status != 401 ||
		p.Code != "reauth_required" {
		t.Fatalf("stale session: %+v", p)
	}

	// A subscription whose grant went is shown, and tells of no event.
	expect(t, admin.do("DELETE", sharedPath+"/grants/"+grant.ID, nil), 204)
	r = viewer.do("GET", one, nil)
	expect(t, r, 200)
	if !strings.Contains(string(r.body), `"webhook":{"access":false,"waiting":0,"expired":0}`) {
		t.Fatalf("after the revoke: %s", r.body)
	}

	// Delete is refused while a subscription uses the source; rotation, mode and enabling need the version.
	expect(t, admin.do("DELETE", sharedPath, nil, "If-Match", api.ETag(shared.Version)), 409)
	r = admin.do("POST", ownPath+"/rotate-secret", map[string]any{"overlap_seconds": int((time.Hour).Seconds())}, "If-Match", api.ETag(own.Version))
	expect(t, r, 200)
	var rotated api.WebhookSecretOut
	r.json(t, &rotated)
	if rotated.Secret == "" || rotated.Secret == ownSecret || rotated.Source.PreviousSecretUntil == nil {
		t.Fatalf("rotate %s", r.body)
	}
	secrets = append(secrets, rotated.Secret)
	r = admin.do("DELETE", ownPath+"/previous-secret", nil, "If-Match", r.header.Get("ETag"))
	expect(t, r, 200)
	r = admin.do("POST", ownPath+"/auth-mode", map[string]any{"auth_mode": "signing"}, "If-Match", r.header.Get("ETag"))
	expect(t, r, 422)
	// As left behind by an installation whose public address was https before.
	if err := h.c.Store.W().Tx(ctx, func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(ctx, "UPDATE webhook_sources SET auth_mode = 'secret_token' WHERE connection_id = ?", own.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	r = admin.do("GET", ownPath, nil)
	r = admin.do("POST", ownPath+"/auth-mode", map[string]any{"auth_mode": "signing"}, "If-Match", r.header.Get("ETag"))
	expect(t, r, 200)
	var moved api.WebhookSecretOut
	r.json(t, &moved)
	if !strings.Contains(moved.Warning, "webhooks.public_base_url") {
		t.Fatalf("mode change without a public address: %s", r.body)
	}
	secrets = append(secrets, moved.Secret)
	r = admin.do("GET", ownPath, nil)
	r = admin.do("PUT", ownPath, map[string]any{"name": "own-a", "gitlab_url": own.GitLabURL, "enabled": false, "allowed_projects": []string{},
		"allowed_addresses": []string{"203.0.113.0/24"}}, "If-Match", r.header.Get("ETag"))
	expect(t, r, 200)
	// An omitted list is refused rather than lifting the restriction.
	expect(t, admin.do("PUT", ownPath, map[string]any{"name": "own-a", "gitlab_url": own.GitLabURL, "enabled": true}, "If-Match", r.header.Get("ETag")), 422)
	// A refused token is not repeated.
	bad := "whsec_" + strings.Repeat("Z", 120)
	if p := admin.do("POST", ownPath+"/rotate-secret", map[string]any{"signing_token": bad}, "If-Match", r.header.Get("ETag")).problem(t); p.Status != 422 ||
		strings.Contains(p.Detail, "ZZZ") || (len(p.Errors) > 0 && strings.Contains(p.Errors[0].Message, "ZZZ")) {
		t.Fatalf("%+v", p)
	}
	expect(t, admin.do("DELETE", ownPath, nil, "If-Match", r.header.Get("ETag")), 204)

	// Every change is audited, and no secret is in the audit log or an idempotency record.
	count := func(query string, args ...any) (n int) {
		t.Helper()
		if err := h.c.Store.ReadDB().QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, action := range []string{"webhook_source.created", "webhook_source.secret_rotated", "webhook_source.previous_secret_dropped",
		"webhook_source.updated", "webhook_source.deleted", "webhook_grant.created", "webhook_grant.revoked", "event_subscription.updated"} {
		if count("SELECT count(*) FROM audit_events WHERE action = ?", action) == 0 {
			t.Errorf("no %s in the audit log", action)
		}
	}
	r = admin.do("GET", "/audit?limit=200", nil)
	expect(t, r, 200)
	for _, s := range secrets {
		if strings.Contains(string(r.body), s) {
			t.Errorf("a secret is in the audit log")
		}
	}
	if n := count("SELECT count(*) FROM idempotency_keys"); n != 0 {
		t.Errorf("%d idempotency records", n)
	}
}

// A token narrowed to subscription:read reads what a space may use and nothing of the installation's.
func TestWebhookSourcesScopedToken(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, err := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: "alpha", Name: "alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	u, err := h.c.Auth.Create(ctx, audit.System, auth.CreateInput{Email: "scoped@example.com", DisplayName: "scoped",
		Grants: []auth.GrantInput{{Role: authz.RoleAdmin, Domain: authz.Global}}})
	if err != nil {
		t.Fatal(err)
	}
	u, _ = h.c.Auth.Get(ctx, u.ID)
	_, secret, err := h.c.Auth.CreateScopedAPIToken(ctx, &auth.Principal{User: u}, "reader",
		[]auth.TokenGrantInput{{Role: authz.RoleViewer, Domain: sp.ID, Permissions: []string{"subscription:read"}}}, 24*time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	c := h.client()
	c.bearer = secret
	expect(t, c.do("GET", "/spaces/"+sp.ID+"/webhook-sources", nil), 200)
	expect(t, c.do("GET", "/webhook-sources", nil), 403)
	expect(t, c.do("POST", "/webhook-sources", map[string]any{"name": "nope", "gitlab_url": "https://gitlab.example.com"}), 403)
}
