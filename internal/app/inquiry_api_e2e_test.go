package app_test

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/app"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/inquiries"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/telegram"
)

// inquiryAPI is a space over HTTP whose node could run inquiries, but isn't connected.
type inquiryAPI struct {
	*harness
	space, other string
	node         string
	account      string
	admin        *client
}

func newInquiryAPI(t *testing.T) *inquiryAPI {
	t.Helper()
	h := &inquiryAPI{harness: newHarness(t)}
	ctx := context.Background()
	en, err := h.c.Fleet.CreateNode(ctx, admin, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	h.node = en.Node.ID
	for slug, id := range map[string]*string{"alpha": &h.space, "beta": &h.other} {
		sp, err := h.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: slug, Name: slug, NodeID: h.node})
		if err != nil {
			t.Fatal(err)
		}
		*id = sp.ID
	}
	h.exec("UPDATE nodes SET protocol_minor = 22, capabilities_json = '{\"harnesses\":[{\"kind\":\"claude-code\",\"version\":\"2.1.358\",\"available\":true}]}'")
	acc, err := h.c.Accounts.Create(ctx, admin, accounts.Input{Name: "for-inquiries", Kind: "claude_oauth_token", Secret: "stub-inquiry-token", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	h.account = acc.ID
	h.admin = h.token("installation", authz.RoleAdmin, authz.Global)
	return h
}

func (h *inquiryAPI) exec(q string, args ...any) {
	h.t.Helper()
	if err := h.c.Store.W().TxNamed(context.Background(), "test.seed", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(context.Background(), q, args...)
		return err
	}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *inquiryAPI) token(name string, role authz.Role, domain string, permissions ...string) *client {
	c := h.client()
	c.bearer = userToken(h.t, h.c.Auth, name+"@example.com", []auth.GrantInput{{Role: role, Domain: domain}})
	if len(permissions) > 0 {
		c.bearer = h.narrow(c, name, role, domain, permissions...)
	}
	return c
}

// narrow issues a further token of the client's user.
func (h *inquiryAPI) narrow(c *client, name string, role authz.Role, domain string, permissions ...string) string {
	h.t.Helper()
	r := c.do("POST", "/tokens", map[string]any{"name": name, "grants": []any{map[string]any{"role": role, "domain": domain, "permissions": permissions}}, "expires_in_days": 30})
	expect(h.t, r, 201)
	var out struct {
		Secret string `json:"secret"`
	}
	r.json(h.t, &out)
	return out.Secret
}

// turnOn confirms the account and turns inquiries on over HTTP.
func (h *inquiryAPI) turnOn() {
	h.t.Helper()
	base := "/spaces/" + h.space
	expect(h.t, h.admin.do("PUT", base+"/inquiry-account", map[string]any{"account_id": h.account, "node_id": h.node, "harness_version": "2.1.358", "shared": false, "checked": true}), 200)
	expect(h.t, h.admin.do("PUT", base+"/inquiry-settings", h.settings(func(s map[string]any) { s["enabled"] = true }), "If-Match", h.version()), 200)
}

func (h *inquiryAPI) version() string {
	return h.admin.do("GET", "/spaces/"+h.space+"/inquiry-settings", nil).header.Get("ETag")
}

func (h *inquiryAPI) settings(change func(map[string]any)) map[string]any {
	h.t.Helper()
	r := h.admin.do("GET", "/spaces/"+h.space+"/inquiry-settings", nil)
	expect(h.t, r, 200)
	var s map[string]any
	r.json(h.t, &s)
	delete(s, "space_id")
	delete(s, "version")
	delete(s, "$schema")
	s["model"], s["max_level"] = "claude-sonnet-5-6", "documentation"
	s["limits"].(map[string]any)["daily_tokens"] = 1000
	change(s)
	return s
}

// held makes an inquiry one whose answer waits for a person.
func (h *inquiryAPI) held(id string) {
	h.t.Helper()
	ctx := context.Background()
	if err := h.c.Store.W().TxNamed(ctx, "test.hold", func(tx *store.Tx) error {
		exp := tx.Now.Add(time.Hour)
		action, err := inquiries.OpenReview(h.c.Human)(ctx, tx, h.space, id, exp)
		if err != nil {
			return err
		}
		_, err = tx.SQL.ExecContext(ctx, `UPDATE inquiries SET state = 'awaiting_review', answer = 'the held answer', scan_result = 'an IP address', result_kind = 'answer',
			evidence_json = '[{"kind":"file","reference":"app:README.md#L1-L2","revision":"held-revision"}]', run_id = 'run_held', review_action_id = ?, expires_at = ? WHERE id = ?`, action, exp.UnixMicro(), id)
		return err
	}); err != nil {
		h.t.Fatal(err)
	}
}

func ask(c *client, space, key string, change ...func(map[string]any)) resp {
	body := map[string]any{"question": "What is it?", "level": "technical_read_only", "correlation_id": "mine"}
	for _, f := range change {
		f(body)
	}
	return c.do("POST", "/spaces/"+space+"/inquiries", body, "Idempotency-Key", key)
}

// SM-INQ-001, SM-INQ-021: only an installation administrator sees and changes the settings and the account, inquiries are off until
// one has confirmed the account, and an omitted field lifts nothing.
func TestInquirySetupOverHTTP(t *testing.T) {
	t.Parallel()
	h := newInquiryAPI(t)
	base := "/spaces/" + h.space
	asker := h.token("asker", authz.RoleOperator, h.space, "inquiry:ask", "inquiry:read_own")
	p := ask(asker, h.space, "k1")
	expect(t, p, 409)
	if p.problem(t).Code != "inquiries_disabled" {
		t.Errorf("turned off: %s", p.body)
	}
	confirm := map[string]any{"account_id": h.account, "node_id": h.node, "harness_version": "2.1.358", "shared": false, "checked": true}
	for name, c := range map[string]*client{"operator": h.token("operator", authz.RoleOperator, authz.Global), "space admin": h.token("space-admin", authz.RoleAdmin, h.space), "asker": asker} {
		for _, r := range []resp{c.do("GET", base+"/inquiry-settings", nil), c.do("GET", base+"/inquiry-account", nil), c.do("PUT", base+"/inquiry-account", confirm),
			c.do("PUT", base+"/inquiry-settings", h.settings(func(map[string]any) {}), "If-Match", `"0"`), c.do("DELETE", "/accounts/"+h.account+"/inquiry-block", nil)} {
			if r.status != 403 {
				t.Errorf("%s: %d %s", name, r.status, r.body)
			}
		}
	}
	on := func(s map[string]any) { s["enabled"] = true }
	expect(t, h.admin.do("PUT", base+"/inquiry-settings", h.settings(on), "If-Match", h.version()), 409) // no account is confirmed
	unchecked := map[string]any{"account_id": h.account, "node_id": h.node, "harness_version": "2.1.358", "shared": false, "checked": false}
	expect(t, h.admin.do("PUT", base+"/inquiry-account", unchecked), 422)
	r := h.admin.do("GET", base+"/inquiry-account", nil)
	expect(t, r, 200)
	var acc inquiries.AccountStatus
	r.json(t, &acc)
	if acc.Confirmed != nil || acc.Problem == "" || acc.NodeID != h.node || acc.HarnessVersion != "2.1.358" {
		t.Errorf("unconfirmed: %+v", acc)
	}
	h.turnOn()
	r = h.admin.do("GET", base+"/inquiry-account", nil)
	acc = inquiries.AccountStatus{}
	r.json(t, &acc)
	if acc.Confirmed == nil || acc.Problem != "" || acc.ConfirmedBy == "" || strings.Contains(string(r.body), "stub-inquiry-token") {
		t.Errorf("confirmed: %s", r.body)
	}
	expect(t, h.admin.do("PUT", base+"/inquiry-settings", h.settings(on)), 428)
	expect(t, h.admin.do("PUT", base+"/inquiry-settings", h.settings(on), "If-Match", `"0"`), 409)
	expect(t, h.admin.do("PUT", base+"/inquiry-settings", h.settings(func(s map[string]any) { delete(s, "denied_paths") }), "If-Match", h.version()), 422)
	expect(t, ask(asker, h.space, "k1"), 201)
	expect(t, h.admin.do("PUT", base+"/inquiry-settings", h.settings(func(s map[string]any) { s["enabled"] = false }), "If-Match", h.version()), 200)
	expect(t, ask(asker, h.space, "k2"), 409)

	h.exec("INSERT INTO inquiry_account_blocks (account_id, reason, blocked_at) VALUES (?, 'settings_applied', 1)", h.account)
	expect(t, h.admin.do("PUT", base+"/inquiry-settings", h.settings(on), "If-Match", h.version()), 409)
	expect(t, h.admin.do("DELETE", "/accounts/"+h.account+"/inquiry-block", nil), 204)
	expect(t, h.admin.do("PUT", base+"/inquiry-settings", h.settings(on), "If-Match", h.version()), 200)
}

// SM-INQ-002, SM-INQ-023, T-84, T-87: who may ask, what a token gets back, and that it gets nothing of anyone else's.
func TestInquiriesOverHTTP(t *testing.T) {
	t.Parallel()
	h := newInquiryAPI(t)
	h.turnOn()
	base := "/spaces/" + h.space
	narrow := []string{"inquiry:ask", "inquiry:read_own"}
	a := h.token("asker", authz.RoleOperator, h.space)
	whole := *a
	a.bearer = h.narrow(&whole, "first", authz.RoleOperator, h.space, narrow...)
	b := h.client()
	b.bearer = h.narrow(&whole, "second", authz.RoleOperator, h.space, narrow...)

	// Without inquiry:ask nobody asks, whatever else they may do. Who can't read the space isn't told that there is one, as
	// everywhere.
	expect(t, ask(h.token("viewer", authz.RoleViewer, h.space), h.space, "k"), 403)
	expect(t, ask(h.token("filer", authz.RoleOperator, h.space, "space:read", "inbox:write"), h.space, "k"), 403)
	expect(t, ask(h.token("blind-filer", authz.RoleOperator, h.space, "inbox:write"), h.space, "k"), 404)
	expect(t, ask(a, h.other, "k"), 404)
	root, _, err := h.c.Auth.IssueRootToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rc := h.client()
	rc.bearer = root
	expect(t, ask(rc, h.space, "k"), 403) // an inquiry has an asker

	expect(t, a.do("POST", base+"/inquiries", map[string]any{"question": "What is it?", "level": "documentation"}), 422)
	expect(t, ask(a, h.space, "k", func(m map[string]any) { m["level"] = "everything" }), 422)
	expect(t, ask(a, h.space, "k", func(m map[string]any) { m["question"] = strings.Repeat("x", 4001) }), 422)
	expect(t, ask(a, h.space, "k", func(m map[string]any) { m["context"] = strings.Repeat("x", 16<<10+1) }), 422)

	r := ask(a, h.space, "k")
	expect(t, r, 201)
	var in inquiries.Inquiry
	r.json(t, &in)
	if in.State != inquiries.Queued || in.AskedLevel != inquiries.TechnicalReadOnly || in.Level != inquiries.Documentation || in.CorrelationID != "mine" || in.SpaceID != h.space {
		t.Errorf("created %+v", in)
	}
	var again inquiries.Inquiry
	r = ask(a, h.space, "k")
	expect(t, r, 200)
	if r.json(t, &again); again.ID != in.ID {
		t.Errorf("the same key gave %s and %s", in.ID, again.ID)
	}
	expect(t, ask(a, h.space, "k", func(m map[string]any) { m["question"] = "Another?" }), 409)
	r = ask(b, h.space, "k")
	expect(t, r, 201) // the key is the token's own
	var bs inquiries.Inquiry
	r.json(t, &bs)

	path := base + "/inquiries/" + in.ID
	expect(t, a.do("GET", path, nil), 200)
	for name, r := range map[string]resp{"get": b.do("GET", path, nil), "cancel": b.do("POST", path+"/cancel", nil), "whole token's cancel": whole.do("POST", path+"/cancel", nil),
		"other space": h.token("other", authz.RoleOperator, h.other).do("GET", "/spaces/"+h.other+"/inquiries/"+in.ID, nil), "unknown": a.do("GET", base+"/inquiries/inq_none", nil)} {
		if r.status != 404 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	expect(t, whole.do("GET", path, nil), 200) // inquiry:read
	expect(t, whole.do("GET", base+"/inquiries", nil), 200)
	expect(t, a.do("GET", base+"/inquiries", nil), 404)

	// Held, the asker is told that it waits, and no more.
	h.held(in.ID)
	for name, c := range map[string]*client{"asker": a, "reader": &whole} {
		r = c.do("GET", path, nil)
		expect(t, r, 200)
		for _, secret := range []string{"held answer", "IP address", "README", "run_held", "hum_", "held-revision"} {
			if strings.Contains(string(r.body), secret) {
				t.Errorf("%s: a held inquiry shows %q: %s", name, secret, r.body)
			}
		}
		var m map[string]any
		r.json(t, &m)
		for k := range m {
			if !strings.Contains(" $schema id space_id state asked_level effective_level correlation_id created_at expires_at ", " "+k+" ") {
				t.Errorf("%s: a held inquiry has the field %s", name, k)
			}
		}
	}
	r = a.do("POST", path+"/cancel", nil)
	expect(t, r, 200)
	if r.json(t, &in); in.State != inquiries.Cancelled {
		t.Errorf("cancelled: %+v", in)
	}

	// The hourly limit of a token doesn't touch another's.
	h.exec("UPDATE inquiry_settings SET hourly_token_max = 1")
	r = ask(a, h.space, "k3")
	expect(t, r, 429)
	// The fake clock stands, so what was counted leaves a window from now; the time is rounded up to a full mark.
	until := func(window, mark time.Duration) string {
		now := h.c.Clock.Now()
		return strconv.Itoa(int(math.Ceil(now.Add(window).Truncate(mark).Add(mark).Sub(now).Seconds())))
	}
	if got, want := r.header.Get("Retry-After"), until(time.Hour, 10*time.Minute); got != want {
		t.Errorf("hourly limit: Retry-After %q, want %s", got, want)
	}
	h.exec("UPDATE inquiry_settings SET hourly_token_max = 100, daily_max = 1")
	r = ask(a, h.space, "k3")
	expect(t, r, 429)
	if got, want := r.header.Get("Retry-After"), until(24*time.Hour, time.Hour); got != want {
		t.Errorf("daily limit: Retry-After %q, want %s", got, want)
	}
	h.exec("UPDATE inquiry_settings SET daily_max = 100, hourly_token_max = 100, unfinished_max = 1") // another is unfinished
	r = ask(a, h.space, "k3")
	expect(t, r, 429)
	if got := r.header.Get("Retry-After"); got != "60" {
		t.Errorf("no time known: Retry-After %q", got)
	}
}

// SM-INQ-002, T-87: with its two permissions a token can do nothing else: of every operation only three let it in.
func TestInquiryTokenCanDoNothingElse(t *testing.T) {
	t.Parallel()
	d := app.SpecDeps()
	var open []string
	for _, op := range specOps(t, d) {
		r, _ := d.RuleFor(op.OperationID)
		if r.Public || r.Session {
			continue // open to everyone who is signed in, and filtered by what they may read
		}
		held := func(p authz.Permission) bool { return p == authz.InquiryAsk || p == authz.InquiryReadOwn }
		if held(r.Perm) || held(r.Own) {
			open = append(open, op.OperationID)
		}
	}
	if len(open) != 3 || !strings.Contains(strings.Join(open, " "), "create-inquiry") || !strings.Contains(strings.Join(open, " "), "get-inquiry") || !strings.Contains(strings.Join(open, " "), "cancel-inquiry") {
		t.Errorf("open to an asking token: %v", open)
	}
	for id := range api.InquiryRules {
		if telegram.Ops[id] != api.TelegramExcluded {
			t.Errorf("%s is open to Telegram", id)
		}
	}
	h := newInquiryAPI(t)
	h.turnOn()
	c := h.token("asker", authz.RoleOperator, h.space, "inquiry:ask", "inquiry:read_own")
	base := "/spaces/" + h.space
	for _, r := range []resp{c.do("GET", base, nil), c.do("GET", base+"/runs", nil), c.do("GET", base+"/tasks", nil), c.do("GET", base+"/human-actions", nil), c.do("GET", base+"/repositories", nil),
		c.do("POST", base+"/inbox", map[string]any{"body": "x"}), c.do("POST", base+"/tasks", map[string]any{"title": "x"})} {
		if r.status != 404 && r.status != 403 {
			t.Errorf("%d %s", r.status, r.body)
		}
	}
}

// SM-INQ-015: an answer that was not released is shown and decided only for a person signed in to the web UI: no token gets
// it, the asking one, the root token and an administrator's included, and the human action itself can't be answered.
func TestInquiryReviewOverHTTP(t *testing.T) {
	t.Parallel()
	h := newInquiryAPI(t)
	h.turnOn()
	base := "/spaces/" + h.space
	operator := []auth.GrantInput{{Role: authz.RoleOperator, Domain: h.space}}
	for email, grants := range map[string][]auth.GrantInput{"olga@example.com": operator, "vera@example.com": {{Role: authz.RoleViewer, Domain: h.space}}} {
		if _, err := h.c.Auth.Create(context.Background(), admin, auth.CreateInput{Email: email, DisplayName: email, Password: "correct horse battery staple", Grants: grants}); err != nil {
			t.Fatal(err)
		}
	}
	olga, vera := signedIn(t, h.harness, "olga@example.com"), signedIn(t, h.harness, "vera@example.com")
	// The asking token is the reviewer's own.
	r := olga.do("POST", "/tokens", map[string]any{"name": "asks", "grants": []any{map[string]any{"role": "operator", "domain": h.space}}, "expires_in_days": 30})
	expect(t, r, 201)
	var tok struct {
		Secret string `json:"secret"`
	}
	r.json(t, &tok)
	asker := h.client()
	asker.bearer = tok.Secret
	root, _, err := h.c.Auth.IssueRootToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rc := h.client()
	rc.bearer = root
	newHeld := func(key string) string {
		t.Helper()
		r := ask(asker, h.space, key)
		expect(t, r, 201)
		var in inquiries.Inquiry
		r.json(t, &in)
		h.held(in.ID)
		return base + "/inquiries/" + in.ID
	}
	one, two := newHeld("1"), newHeld("2")
	release, deny := map[string]string{"decision": "release"}, map[string]string{"decision": "deny"}
	for name, c := range map[string]*client{"asking token": asker, "administrator's token": h.admin, "root token": rc, "viewer": vera} {
		for _, r := range []resp{c.do("GET", one+"/review", nil), c.do("POST", one+"/review", release)} {
			if r.status != 403 || strings.Contains(string(r.body), "held answer") {
				t.Errorf("%s: %d %s", name, r.status, r.body)
			}
		}
	}
	r = olga.do("GET", base+"/human-actions", nil)
	expect(t, r, 200)
	if strings.Contains(string(r.body), "held answer") || strings.Contains(string(r.body), "What is it?") || strings.Contains(string(r.body), "IP address") {
		t.Errorf("the human actions show it: %s", r.body)
	}
	var actions struct {
		Items []struct {
			ID, Status string
			Version    int64
		} `json:"items"`
	}
	var raw map[string]json.RawMessage
	r.json(t, &raw)
	for _, v := range raw {
		_ = json.Unmarshal(v, &actions.Items)
		if len(actions.Items) > 0 {
			break
		}
	}
	if len(actions.Items) != 2 {
		t.Fatalf("human actions %s", r.body)
	}
	for _, c := range []*client{olga, asker, rc} {
		r := c.do("POST", base+"/human-actions/"+actions.Items[0].ID+"/respond", map[string]any{"outcome": "approved"}, "If-Match", api.ETag(actions.Items[0].Version))
		expect(t, r, 403)
	}

	// Who asked shows in the list to a signed-in person only, never to a token.
	for name, c := range map[string]*client{"reviewer": olga, "administrator's token": h.admin} {
		r = c.do("GET", base+"/inquiries", nil)
		expect(t, r, 200)
		if got := strings.Contains(string(r.body), `"user_id"`); got != (name == "reviewer") {
			t.Errorf("%s: %s", name, r.body)
		}
	}

	r = olga.do("GET", one+"/review", nil)
	expect(t, r, 200)
	var rv inquiries.Review
	r.json(t, &rv)
	if rv.Answer != "the held answer" || rv.Question != "What is it?" || rv.Findings == "" || rv.TokenID == "" || r.header.Get("Cache-Control") != "no-store" {
		t.Errorf("the review: %s", r.body)
	}
	noCSRF := *olga
	noCSRF.csrf = ""
	expect(t, noCSRF.do("POST", one+"/review", release), 403)
	expect(t, olga.do("POST", one+"/review", map[string]string{"decision": "maybe"}), 422)
	expect(t, olga.do("POST", one+"/review", release), 200)
	expect(t, olga.do("POST", one+"/review", deny), 409)
	expect(t, olga.do("POST", two+"/review", deny), 200)
	var in inquiries.Inquiry
	asker.do("GET", one, nil).json(t, &in)
	if in.State != inquiries.Answered || in.Answer != "the held answer" || len(in.Evidence) != 1 {
		t.Errorf("released: %+v", in)
	}
	in = inquiries.Inquiry{}
	asker.do("GET", two, nil).json(t, &in)
	if in.State != inquiries.Declined || in.DeclineReason != inquiries.NotReleased || in.Answer != "" {
		t.Errorf("denied: %+v", in)
	}
}
