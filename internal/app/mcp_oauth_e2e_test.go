package app_test

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aurimasniekis/go-x/netpolicy"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/app"
	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/mcpoauth"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	webui "github.com/aurimasniekis/go-spaceman/web"
)

const (
	oauthRedirect = "https://app.example/callback"
	oauthVerifier = "a-verifier-that-is-at-least-forty-three-characters-long"
)

// oauthEnv is a central with OAuth for MCP clients on, a client with a metadata document, one entered by hand, the spaces
// alpha and beta, and Olga, who administers alpha, signed in.
type oauthEnv struct {
	*harness
	t           *testing.T
	logs        *syncBuffer
	clientID    string
	alpha, beta string
	olga        *auth.User
	ui          *client
	totp        []byte
	// commitFault, when set, runs before each commit of central's store (store.Options.CommitFault).
	commitFault atomic.Pointer[func() error]
}

// metadataServer serves one client's metadata document over TLS, and the network policy that reaches it.
func metadataServer(t *testing.T) (clientID string, policy netpolicy.Policy) {
	t.Helper()
	var id string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": id, "client_name": "Test App", "redirect_uris": []string{oauthRedirect},
			"grant_types": []string{"authorization_code", "refresh_token"}, "token_endpoint_auth_method": "none"})
	}))
	t.Cleanup(srv.Close)
	id = srv.URL + "/client.json"
	return id, netpolicy.Policy{AllowPrivate: true, ExtraRoots: []*x509.Certificate{srv.Certificate()}}
}

func newOAuthEnv(t *testing.T) *oauthEnv {
	t.Helper()
	e := &oauthEnv{t: t, logs: &syncBuffer{}}
	id, policy := metadataServer(t)
	e.clientID = id
	e.harness = newHarnessOpts(t, slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})), func(c *config.Config) {
		c.HTTP.TrustedProxies = []string{"127.0.0.1/32"}
		c.MCP.OAuth = config.MCPOAuthConfig{Enabled: true, ClientMetadataURLs: []string{id},
			Clients: []config.MCPOAuthClient{{ID: "by-hand", Name: "By Hand", RedirectURIs: []string{"http://localhost:8787/callback"}}}}
	}, func(o *app.Options) {
		o.MCPOAuthFetch = policy
		o.StoreCommitFault = func() error {
			if f := e.commitFault.Load(); f != nil {
				return (*f)()
			}
			return nil
		}
	}, func(c *app.Central) {
		c.UI = webui.Handler(fstest.MapFS{"index.html": {Data: []byte("<html>the web UI</html>")}})
	})
	ctx := context.Background()
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, err := e.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	for slug, id := range map[string]*string{"alpha": &e.alpha, "beta": &e.beta} {
		sp, err := e.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: slug, Name: slug, NodeID: en.Node.ID})
		if err != nil {
			t.Fatal(err)
		}
		*id = sp.ID
	}
	if _, err := e.c.Auth.Create(ctx, actor, auth.CreateInput{Email: "ada@example.com", DisplayName: "Ada", Password: "correct horse battery staple",
		Grants: []auth.GrantInput{{Role: authz.RoleAdmin, Domain: authz.Global}}}); err != nil {
		t.Fatal(err)
	}
	if e.olga, err = e.c.Auth.Create(ctx, actor, auth.CreateInput{Email: "olga@example.com", DisplayName: "Olga", Password: "correct horse battery staple",
		Grants: []auth.GrantInput{{Role: authz.RoleAdmin, Domain: e.alpha}}}); err != nil {
		t.Fatal(err)
	}
	e.ui, _, e.totp = signIn(t, e.harness, "olga@example.com", nil)
	return e
}

func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// query is a correct authorization request, changed by set ("" removes a parameter).
func (e *oauthEnv) query(set map[string]string) string {
	q := url.Values{"response_type": {"code"}, "client_id": {e.clientID}, "redirect_uri": {oauthRedirect}, "state": {"the-state"},
		"code_challenge": {challengeOf(oauthVerifier)}, "code_challenge_method": {"S256"}, "scope": {"spaceman:read spaceman:write offline_access"},
		"resource": {e.srv.URL + api.MCPPath}}
	for k, v := range set {
		if q.Set(k, v); v == "" {
			q.Del(k)
		}
	}
	return q.Encode()
}

func (e *oauthEnv) open(set map[string]string) api.MCPAuthorizationOpened {
	e.t.Helper()
	r := e.ui.do("POST", "/mcp-authorizations", map[string]any{"query": e.query(set)})
	expect(e.t, r, 200)
	var out api.MCPAuthorizationOpened
	r.json(e.t, &out)
	return out
}

func grant(role, domain string) map[string]any { return map[string]any{"role": role, "domain": domain} }

// approve opens and approves a request and returns the code.
func (e *oauthEnv) approve(set map[string]string, grants ...map[string]any) string {
	e.t.Helper()
	o := e.open(set)
	if o.Request == nil {
		e.t.Fatalf("no request: %+v", o)
	}
	r := e.ui.do("POST", "/mcp-authorizations/approve", map[string]any{"handle": o.Request.Handle, "grants": grants})
	expect(e.t, r, 200)
	var a api.MCPAuthorizationAnswered
	r.json(e.t, &a)
	u, err := url.Parse(a.RedirectURL)
	if err != nil || !strings.HasPrefix(a.RedirectURL, o.Request.RedirectURI+"?") || u.Query().Get("iss") != e.srv.URL || u.Query().Get("state") != "the-state" ||
		u.Query().Get("code") == "" {
		e.t.Fatalf("redirect %q", a.RedirectURL)
	}
	return u.Query().Get("code")
}

type oauthTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Scope   string `json:"scope"`
	Expires int    `json:"expires_in"`
	Type    string `json:"token_type"`
	Error   string `json:"error"`
}

// form posts to an OAuth endpoint as a client does: no Origin, no session, no bearer.
func (e *oauthEnv) form(path string, v url.Values) (int, oauthTokens) {
	e.t.Helper()
	res, err := http.PostForm(e.srv.URL+path, v)
	if err != nil {
		e.t.Error(err)
		return 0, oauthTokens{}
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	var out oauthTokens
	if len(b) > 0 {
		if err := json.Unmarshal(b, &out); err != nil {
			e.t.Errorf("%s: %d %s", path, res.StatusCode, b)
		}
	}
	return res.StatusCode, out
}

func (e *oauthEnv) codeForm(code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {oauthRedirect}, "client_id": {e.clientID},
		"code_verifier": {oauthVerifier}, "resource": {e.srv.URL + api.MCPPath}}
}

func (e *oauthEnv) refreshForm(refresh string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {e.clientID}}
}

func (e *oauthEnv) refresh(refresh string) oauthTokens {
	e.t.Helper()
	s, tok := e.form("/oauth/token", e.refreshForm(refresh))
	if s != 200 || tok.Access == "" || tok.Refresh == "" {
		e.t.Fatalf("refresh: %d %s", s, tok.Error)
	}
	return tok
}

// connect completes a connection with these grants.
func (e *oauthEnv) connect(grants ...map[string]any) oauthTokens {
	e.t.Helper()
	s, tok := e.form("/oauth/token", e.codeForm(e.approve(nil, grants...)))
	if s != 200 || tok.Access == "" || tok.Refresh == "" {
		e.t.Fatalf("token: %d %s", s, tok.Error)
	}
	return tok
}

func (e *oauthEnv) connections() []api.MCPConnection {
	e.t.Helper()
	r := e.ui.do("GET", "/mcp-connections", nil)
	expect(e.t, r, 200)
	var l struct {
		Items []api.MCPConnection `json:"items"`
	}
	r.json(e.t, &l)
	return l.Items
}

// mcpPost sends tools/list to the MCP endpoint and returns the status and the challenge.
func (e *oauthEnv) mcpPost(bearer string, hdr map[string]string) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, e.srv.URL+api.MCPPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := (&http.Client{Transport: bearerTransport{bearer: bearer, extra: hdr}}).Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode, res.Header.Get("WWW-Authenticate")
}

func (e *oauthEnv) count(q string, args ...any) (n int) {
	e.t.Helper()
	if err := e.c.Store.ReadDB().QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *oauthEnv) document(path string) map[string]any {
	e.t.Helper()
	res, err := http.Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	var d map[string]any
	if err := json.NewDecoder(res.Body).Decode(&d); err != nil || res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/json" {
		e.t.Fatalf("%s: %d %v", path, res.StatusCode, err)
	}
	return d
}

// A client connects over HTTP as ChatGPT or Claude would (ADR-0135, SM-MCP-011): 401, both documents, consent, code, token,
// tool call, refresh, tool call, revocation. Its secrets appear in no log, audit entry or database.
func TestMCPOAuthFlow(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	ctx := context.Background()

	// Without a token: where to sign in. The cross-site check used to answer 403 here.
	s, ch := e.mcpPost("", nil)
	wantCh := `Bearer realm="spaceman", resource_metadata="` + e.srv.URL + `/.well-known/oauth-protected-resource/api/v1/mcp", scope="spaceman:read spaceman:write"`
	if s != 401 || ch != wantCh {
		t.Fatalf("no token: %d %q", s, ch)
	}
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/api/v1/mcp"} {
		if d := e.document(p); d["resource"] != e.srv.URL+api.MCPPath || fmt.Sprint(d["authorization_servers"]) != "["+e.srv.URL+"]" ||
			fmt.Sprint(d["scopes_supported"]) != "[spaceman:read spaceman:write]" {
			t.Fatalf("%s: %v", p, d)
		}
	}
	d := e.document("/.well-known/oauth-authorization-server")
	if d["issuer"] != e.srv.URL || d["authorization_endpoint"] != e.srv.URL+"/oauth/authorize" || d["token_endpoint"] != e.srv.URL+"/oauth/token" ||
		fmt.Sprint(d["code_challenge_methods_supported"]) != "[S256]" || fmt.Sprint(d["token_endpoint_auth_methods_supported"]) != "[none]" ||
		d["client_id_metadata_document_supported"] != true || d["authorization_response_iss_parameter_supported"] != true ||
		fmt.Sprint(d["scopes_supported"]) != "[spaceman:read spaceman:write offline_access]" || d["registration_endpoint"] != nil {
		t.Fatalf("authorization server metadata: %v", d)
	}

	req := e.open(nil).Request
	if req == nil || req.ClientName != "Test App" || req.ByHand || "https://"+req.ClientHost+"/client.json" != e.clientID || req.RedirectHost != "app.example" ||
		req.LocalRedirect || req.MaxRole != "operator" || req.DefaultExpires != 90 {
		t.Fatalf("request %+v", req)
	}
	code := e.approve(nil, grant("operator", e.alpha))
	s, tok := e.form("/oauth/token", e.codeForm(code))
	if s != 200 || tok.Type != "Bearer" || tok.Expires != 3600 || tok.Scope != "spaceman:read spaceman:write" ||
		!strings.HasPrefix(tok.Access, "spacemanmcp_at_") || !strings.HasPrefix(tok.Refresh, "spacemanmcp_rt_") {
		t.Fatalf("token: %d %s %s %d", s, tok.Error, tok.Scope, tok.Expires)
	}
	conns := e.connections()
	if len(conns) != 1 || conns[0].ClientID != e.clientID || conns[0].ClientName != "Test App" || len(conns[0].Grants) != 1 ||
		conns[0].ExpiresAt.Sub(conns[0].CreatedAt) != 90*24*time.Hour {
		t.Fatalf("connections %+v", conns)
	}
	// It is no API token of the person's own list, but an administrator's list names it.
	var toks struct {
		Items []auth.APIToken `json:"items"`
	}
	e.ui.do("GET", "/tokens", nil).json(t, &toks)
	if len(toks.Items) != 0 {
		t.Fatalf("own API tokens: %+v", toks.Items)
	}
	if all, err := e.c.Auth.ListAPITokens(ctx); err != nil || len(all) != 1 || all[0].MCPClientID != e.clientID {
		t.Fatalf("all tokens: %v %+v", err, all)
	}

	call := func(access string) {
		t.Helper()
		cs, err := mcpConnect(ctx, e.harness, access)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		for tl, err := range cs.Tools(ctx, nil) {
			if err != nil {
				t.Fatal(err)
			}
			if tl.Name == "create_attachment_upload" || strings.Contains(tl.Name, "mcp_authorization") || strings.Contains(tl.Name, "mcp_connection") {
				t.Fatalf("offered %s", tl.Name)
			}
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "list_schedules", Arguments: map[string]any{}})
		if err != nil || res.IsError {
			t.Fatalf("list_schedules: %v %+v", err, res)
		}
	}
	call(tok.Access)
	next := e.refresh(tok.Refresh)
	call(next.Access)
	if now := e.connections(); len(now) != 1 || now[0].ID != conns[0].ID || now[0].LastUsedAt == nil {
		t.Fatalf("connections after a refresh %+v", now)
	}

	if s, _ := e.form("/oauth/revoke", url.Values{"token": {next.Refresh}, "client_id": {e.clientID}}); s != 200 {
		t.Fatalf("revoke: %d", s)
	}
	if s, ch := e.mcpPost(next.Access, nil); s != 401 || ch != wantCh+`, error="invalid_token"` {
		t.Fatalf("after the revocation: %d %q", s, ch)
	}
	if s, tok := e.form("/oauth/token", e.refreshForm(next.Refresh)); s != 400 || tok.Error != "invalid_grant" {
		t.Fatalf("refresh after the revocation: %d %s", s, tok.Error)
	}
	if n := len(e.connections()); n != 0 {
		t.Fatalf("%d connections after the revocation", n)
	}
	if n := e.count("SELECT count(*) FROM role_grants WHERE subject = ?", "token:"+conns[0].ID); n != 0 {
		t.Fatalf("%d grants of an ended connection", n)
	}

	// The audit tells the story, and nothing that works as a credential is kept anywhere.
	for _, a := range []string{"mcp_connection.created", "mcp_connection.connected", "mcp_connection.ended_by_client", "api_token.revoked"} {
		if n := e.count("SELECT count(*) FROM audit_events WHERE action = ? AND target_id = ?", a, conns[0].ID); n != 1 {
			t.Fatalf("%d audit events %s", n, a)
		}
	}
	dump := e.logs.String()
	for _, tbl := range []string{"audit_events", "api_tokens", "mcp_oauth_grants", "mcp_oauth_codes", "mcp_oauth_tokens", "mcp_oauth_requests", "idempotency_keys"} {
		dump += dumpTable(t, e.harness, tbl)
	}
	for what, secret := range map[string]string{"code": code, "access token": tok.Access, "refresh token": tok.Refresh, "new access token": next.Access,
		"verifier": oauthVerifier, "request handle": req.Handle} {
		if strings.Contains(dump, secret) {
			t.Errorf("the %s is in a log or the database", what)
		}
	}
}

// dumpTable is a table's rows as text.
func dumpTable(t *testing.T, h *harness, table string) string {
	t.Helper()
	rows, err := h.c.Store.ReadDB().QueryContext(context.Background(), "SELECT * FROM "+table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var b strings.Builder
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for _, v := range vals {
			if raw, ok := v.([]byte); ok {
				v = string(raw)
			}
			fmt.Fprintf(&b, "%v|", v)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// What the consent page's operations refuse (ADR-0135).
func TestMCPOAuthAuthorizeRefusals(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)

	// A mistake of a known client at a known address goes back to it, with iss.
	for name, c := range map[string]struct {
		set  map[string]string
		code string
	}{
		"no PKCE":        {map[string]string{"code_challenge": "", "code_challenge_method": ""}, "invalid_request"},
		"plain PKCE":     {map[string]string{"code_challenge": oauthVerifier, "code_challenge_method": "plain"}, "invalid_request"},
		"wrong resource": {map[string]string{"resource": "https://other.example/mcp"}, "invalid_target"},
		"response type":  {map[string]string{"response_type": "token"}, "unsupported_response_type"},
	} {
		o := e.open(c.set)
		u, _ := url.Parse(o.RedirectURL)
		if o.Request != nil || !strings.HasPrefix(o.RedirectURL, oauthRedirect+"?") || u.Query().Get("error") != c.code || u.Query().Get("iss") != e.srv.URL ||
			u.Query().Get("state") != "the-state" {
			t.Errorf("%s: %+v", name, o)
		}
	}
	// An unknown client or address is shown to the person; the browser never goes there.
	for name, c := range map[string]struct {
		set    map[string]string
		status int
	}{
		"unlisted client":         {map[string]string{"client_id": "https://evil.example/client.json"}, 403},
		"unknown client":          {map[string]string{"client_id": "someone"}, 403},
		"wrong redirect URI":      {map[string]string{"redirect_uri": "https://evil.example/callback"}, 422},
		"longer redirect URI":     {map[string]string{"redirect_uri": oauthRedirect + "/more"}, 422},
		"redirect of the other":   {map[string]string{"client_id": "by-hand"}, 422},
		"no redirect URI":         {map[string]string{"redirect_uri": ""}, 422},
		"javascript redirect URI": {map[string]string{"redirect_uri": "javascript:alert(1)"}, 422},
	} {
		if r := e.ui.do("POST", "/mcp-authorizations", map[string]any{"query": e.query(c.set)}); r.status != c.status || strings.Contains(string(r.body), "redirect_url") {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if r := e.ui.do("POST", "/mcp-authorizations", map[string]any{"query": e.query(nil) + "&client_id=by-hand"}); r.status != 422 {
		t.Errorf("repeated client_id: %d %s", r.status, r.body)
	}

	// The client entered by hand, on any port of the person's own computer.
	hand := e.open(map[string]string{"client_id": "by-hand", "redirect_uri": "http://localhost:51234/callback", "scope": "spaceman:read"}).Request
	if hand == nil || !hand.ByHand || hand.ClientHost != "" || !hand.LocalRedirect || hand.MaxRole != "viewer" {
		t.Fatalf("by hand: %+v", hand)
	}
	// Never more than the client asked for, than the person has, or than a connection may ever have.
	full := e.open(nil).Request
	for name, c := range map[string]struct {
		handle string
		grant  map[string]any
	}{
		"operator for a client that asked to read": {hand.Handle, grant("operator", e.alpha)},
		"admin":                       {full.Handle, grant("admin", e.alpha)},
		"every space":                 {full.Handle, grant("viewer", "*")},
		"a space without access":      {full.Handle, grant("viewer", e.beta)},
		"a permission the role lacks": {full.Handle, map[string]any{"role": "viewer", "domain": e.alpha, "permissions": []string{"queue:write"}}},
	} {
		if r := e.ui.do("POST", "/mcp-authorizations/approve", map[string]any{"handle": c.handle, "grants": []any{c.grant}}); r.status != 422 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if r := e.ui.do("POST", "/mcp-authorizations/approve", map[string]any{"handle": full.Handle, "grants": []any{grant("viewer", e.alpha)}, "expires_in_days": 365}); r.status != 422 {
		t.Errorf("365 days: %d %s", r.status, r.body)
	}
	if n := e.count("SELECT count(*) FROM api_tokens") + e.count("SELECT count(*) FROM mcp_oauth_grants"); n != 0 {
		t.Fatalf("%d rows after refused approvals", n)
	}
	// The refused approvals left the request open. Denying it answers the client, once.
	r := e.ui.do("POST", "/mcp-authorizations/deny", map[string]any{"handle": full.Handle})
	expect(t, r, 200)
	var a api.MCPAuthorizationAnswered
	r.json(t, &a)
	if u, _ := url.Parse(a.RedirectURL); u.Query().Get("error") != "access_denied" || u.Query().Get("iss") != e.srv.URL || u.Query().Get("state") != "the-state" {
		t.Fatalf("denied: %s", a.RedirectURL)
	}
	for _, op := range []string{"deny", "approve"} {
		if r := e.ui.do("POST", "/mcp-authorizations/"+op, map[string]any{"handle": full.Handle, "grants": []any{grant("viewer", e.alpha)}}); r.status == 200 {
			t.Errorf("%s an answered request: %s", op, r.body)
		}
	}
	if r := e.ui.do("POST", "/mcp-authorizations/deny", map[string]any{"handle": full.Handle}); r.status != 404 {
		t.Errorf("deny again: %d", r.status)
	}

	// Only a person's own browser session: no anonymous caller, no API token, not without CSRF token or a recent sign-in.
	body := map[string]any{"query": e.query(nil)}
	anon := e.client()
	expect(t, anon.do("POST", "/mcp-authorizations", body), 401)
	bearer := e.client()
	bearer.bearer = userToken(t, e.c.Auth, "otto@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	expect(t, bearer.do("POST", "/mcp-authorizations", body), 403)
	expect(t, bearer.do("POST", "/mcp-authorizations/approve", map[string]any{"handle": hand.Handle, "grants": []any{grant("viewer", e.alpha)}}), 403)
	expect(t, bearer.do("POST", "/mcp-authorizations/deny", map[string]any{"handle": hand.Handle}), 403)
	csrf := e.ui.csrf
	e.ui.csrf = ""
	expect(t, e.ui.do("POST", "/mcp-authorizations/deny", map[string]any{"handle": hand.Handle}), 403)
	e.ui.csrf = csrf
	e.clk.Advance(6 * time.Minute)
	if p := e.ui.do("POST", "/mcp-authorizations/approve", map[string]any{"handle": hand.Handle, "grants": []any{grant("viewer", e.alpha)}}).problem(t); p.Code != "reauth_required" {
		t.Errorf("approve without a recent sign-in: %+v", p)
	}
	e.clk.Advance(5 * time.Minute)
	expect(t, e.ui.do("POST", "/mcp-authorizations/deny", map[string]any{"handle": hand.Handle}), 404) // expired
}

// What the token endpoint refuses (ADR-0135).
func TestMCPOAuthTokenRefusals(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	code := e.approve(nil, grant("viewer", e.alpha))
	for name, c := range map[string]struct {
		key, val, code string
	}{
		"wrong verifier":        {"code_verifier", "another-verifier-that-is-at-least-43-characters-long", "invalid_grant"},
		"no verifier":           {"code_verifier", "", "invalid_request"},
		"wrong redirect URI":    {"redirect_uri", "https://app.example/other", "invalid_grant"},
		"another client's code": {"client_id", "by-hand", "invalid_grant"},
		"wrong resource":        {"resource", "https://other.example/mcp", "invalid_target"},
		"unknown code":          {"code", "spacemanmcp_ac_" + strings.Repeat("A", 43), "invalid_grant"},
	} {
		f := e.codeForm(code)
		f.Set(c.key, c.val)
		if s, tok := e.form("/oauth/token", f); s != 400 || tok.Error != c.code {
			t.Errorf("%s: %d %s, want %s", name, s, tok.Error, c.code)
		}
	}
	s, tok := e.form("/oauth/token", e.codeForm(code))
	if s != 200 {
		t.Fatalf("the code after refused attempts: %d %s", s, tok.Error)
	}
	// Another client can neither refresh nor end the connection.
	f := e.refreshForm(tok.Refresh)
	f.Set("client_id", "by-hand")
	if s, out := e.form("/oauth/token", f); s != 400 || out.Error != "invalid_grant" {
		t.Errorf("another client's refresh token: %d %s", s, out.Error)
	}
	if s, _ := e.form("/oauth/revoke", url.Values{"token": {tok.Refresh}, "client_id": {"by-hand"}}); s != 200 {
		t.Errorf("another client's revocation: %d", s)
	}
	if s, _ := e.mcpPost(tok.Access, nil); s != 200 {
		t.Fatalf("the connection after another client's attempts: %d", s)
	}
	// A refresh token is no access token.
	if s, _ := e.mcpPost(tok.Refresh, nil); s != 401 {
		t.Errorf("a refresh token as a bearer: %d", s)
	}
	// A code used twice was stolen: the connection ends.
	if s, out := e.form("/oauth/token", e.codeForm(code)); s != 400 || out.Error != "invalid_grant" {
		t.Errorf("used code: %d %s", s, out.Error)
	}
	if s, _ := e.mcpPost(tok.Access, nil); s != 401 {
		t.Errorf("after a code was used twice: %d", s)
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'mcp_connection.reuse_detected'"); n != 1 {
		t.Errorf("%d reuse events", n)
	}
	late := e.approve(nil, grant("viewer", e.alpha))
	e.clk.Advance(61 * time.Second)
	if s, out := e.form("/oauth/token", e.codeForm(late)); s != 400 || out.Error != "invalid_grant" {
		t.Errorf("expired code: %d %s", s, out.Error)
	}
}

// An access token works on the MCP endpoint and nowhere else, and a connection's row is no API token (ADR-0135).
func TestMCPOAuthTokenOnlyOnTheMCPEndpoint(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	tok := e.connect(grant("operator", e.alpha))
	id := e.connections()[0].ID
	tried := 0
	try := func(method, path string, want int) {
		t.Helper()
		req, _ := http.NewRequestWithContext(context.Background(), method, e.srv.URL+path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok.Access)
		tried++ // from an address of its own: the limit on failed bearers would hide the answer
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", tried/10))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s %s: %d", method, path, res.StatusCode)
		}
	}
	for path, item := range api.Register(http.NewServeMux(), app.SpecDeps()).OpenAPI().Paths {
		path = strings.NewReplacer("{space_id}", e.alpha).Replace(path)
		for i := strings.Index(path, "{"); i >= 0; i = strings.Index(path, "{") {
			path = path[:i] + "x" + path[strings.Index(path, "}")+1:]
		}
		for method, op := range map[string]bool{"GET": item.Get != nil, "POST": item.Post != nil, "PUT": item.Put != nil, "PATCH": item.Patch != nil, "DELETE": item.Delete != nil} {
			if op {
				try(method, api.Prefix+path, 401)
			}
		}
	}
	if tried < 100 {
		t.Fatalf("only %d operations tried", tried)
	}
	try("GET", api.Prefix+"/watch", 401)
	try("PUT", api.UploadURLPath+"upl_x", 404) // an upload's ID is its only key: a token changes nothing
	try("POST", api.MCPPath+"/", 401)
	if s, _ := e.mcpPost(tok.Access, nil); s != 200 {
		t.Fatalf("the MCP endpoint after that: %d", s)
	}

	ctx := context.Background()
	if _, err := e.c.Auth.TokenPrincipal(ctx, id); !errors.Is(err, auth.ErrUnauthorized) {
		t.Errorf("the connection's row as an API token: %v", err)
	}
	// An API token still works on the endpoint, and is no connection.
	apiTok := userToken(t, e.c.Auth, "otto@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	if s, _ := e.mcpPost(apiTok, nil); s != 200 {
		t.Errorf("an API token on the MCP endpoint: %d", s)
	}
	p, err := e.c.Auth.AuthenticateAPIToken(ctx, apiTok, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.Auth.MCPConnectionPrincipal(ctx, p.TokenID, ""); !errors.Is(err, auth.ErrUnauthorized) {
		t.Errorf("an API token's row as a connection: %v", err)
	}
	if r := e.ui.do("DELETE", "/mcp-connections/"+p.TokenID, nil); r.status != 404 {
		t.Errorf("ending an API token as a connection: %d", r.status)
	}
	// Listing and ending connections are the browser's: not even their user's API token may.
	bot := e.client()
	bot.bearer = userToken(t, e.c.Auth, "uma@example.com", []auth.GrantInput{{Role: authz.RoleAdmin, Domain: authz.Global}})
	expect(t, bot.do("GET", "/mcp-connections", nil), 403)
	expect(t, bot.do("DELETE", "/mcp-connections/"+id, nil), 403)
	if len(e.connections()) != 1 {
		t.Error("an API token ended a connection")
	}
	// A browser and a cookie session stay out.
	if s, _ := e.mcpPost(tok.Access, map[string]string{"Origin": e.srv.URL}); s != 403 {
		t.Errorf("a browser with an access token: %d", s)
	}
	if s, _ := e.mcpPost("", map[string]string{"Origin": "https://evil.example"}); s != 403 {
		t.Errorf("a browser without a token: %d", s)
	}
	if s, _ := e.mcpPost("", map[string]string{"Cookie": api.SessionCookieName(false) + "=x"}); s != 403 {
		t.Errorf("a cookie without an origin: %d", s)
	}
}

// A connection never has more than its user has now, and ends when its user says so or its last space goes (ADR-0135).
func TestMCPOAuthFollowsItsUser(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	ctx := context.Background()
	sys := audit.Actor{Type: audit.ActorSystem, ID: "test"}
	tok := e.connect(grant("viewer", e.alpha))
	list := func() *mcp.CallToolResult {
		t.Helper()
		cs, err := mcpConnect(ctx, e.harness, tok.Access)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "list_schedules", Arguments: map[string]any{"space_id": e.alpha}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := list(); res.IsError {
		t.Fatalf("list_schedules: %s", callText(t, res))
	}
	// The role is lost: the next call fails.
	if _, err := e.c.Auth.SetGrants(ctx, sys, e.olga.ID, nil); err != nil {
		t.Fatal(err)
	}
	if res := list(); !res.IsError {
		t.Fatalf("list_schedules without the role: %s", callText(t, res))
	}
	if _, err := e.c.Auth.SetGrants(ctx, sys, e.olga.ID, []auth.GrantInput{{Role: authz.RoleAdmin, Domain: e.alpha}}); err != nil {
		t.Fatal(err)
	}
	if res := list(); res.IsError {
		t.Fatalf("list_schedules with the role again: %s", callText(t, res))
	}
	if _, err := e.c.Auth.SetEnabled(ctx, sys, e.olga.ID, false); err != nil {
		t.Fatal(err)
	}
	if s, ch := e.mcpPost(tok.Access, nil); s != 401 || ch == "" {
		t.Fatalf("a disabled user's connection: %d", s)
	}
}

// A grant can be narrowed to some permissions, as for an API token: the client gets no tool beyond them (ADR-0135).
func TestMCPOAuthNarrowedGrant(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	tok := e.connect(map[string]any{"role": "viewer", "domain": e.alpha, "permissions": []string{"queue:read"}})
	if g := e.connections()[0].Grants; len(g) != 1 || len(g[0].Permissions) != 1 || g[0].Permissions[0] != "queue:read" {
		t.Fatalf("grants %+v", g)
	}
	cs, err := mcpConnect(context.Background(), e.harness, tok.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	names := map[string]bool{}
	for tl, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names[tl.Name] = true
	}
	if !names["list_tasks"] || names["create_task"] || names["list_messages"] {
		t.Fatalf("tools %v", names)
	}
}

func TestMCPOAuthConnectionsEnd(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	ctx := context.Background()
	sys := audit.Actor{Type: audit.ActorSystem, ID: "test"}
	ended := func(what string, tok oauthTokens) {
		t.Helper()
		if s, _ := e.mcpPost(tok.Access, nil); s != 401 {
			t.Errorf("%s: the access token: %d", what, s)
		}
		if s, out := e.form("/oauth/token", e.refreshForm(tok.Refresh)); s != 400 || out.Error != "invalid_grant" {
			t.Errorf("%s: the refresh token: %d %s", what, s, out.Error)
		}
	}
	tok := e.connect(grant("viewer", e.alpha))
	expect(t, e.ui.do("DELETE", "/mcp-connections/"+e.connections()[0].ID, nil), 204)
	ended("ended by its user", tok)

	tok = e.connect(grant("viewer", e.alpha))
	if _, err := e.c.Auth.RevokeAPIToken(ctx, sys, e.connections()[0].ID); err != nil { // revoke-any-token
		t.Fatal(err)
	}
	ended("ended by an administrator", tok)

	// Two spaces: purging one leaves the connection, purging the other ends it.
	if _, err := e.c.Auth.SetGrants(ctx, sys, e.olga.ID, []auth.GrantInput{{Role: authz.RoleAdmin, Domain: e.alpha}, {Role: authz.RoleViewer, Domain: e.beta}}); err != nil {
		t.Fatal(err)
	}
	e.ui, _, _ = signIn(t, e.harness, "olga@example.com", e.totp) // new roles end the sessions
	tok = e.connect(grant("viewer", e.alpha), grant("viewer", e.beta))
	remove := func(space string) {
		t.Helper()
		if err := e.c.Store.W().TxNamed(ctx, "test.purge", func(tx *store.Tx) error { return e.c.Auth.RemoveDomainGrants(ctx, tx, space) }); err != nil {
			t.Fatal(err)
		}
	}
	remove(e.beta)
	if s, _ := e.mcpPost(tok.Access, nil); s != 200 {
		t.Errorf("after one of two spaces: %d", s)
	}
	remove(e.alpha)
	ended("its last space purged", tok)
}

// Refresh tokens rotate, an old one ends the connection, and an expired access token gets 401 whatever its address did
// before (ADR-0135).
func TestMCPOAuthRefresh(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	tok := e.connect(grant("viewer", e.alpha))

	// The address is over the limit of failed bearers.
	limited := false
	for range 30 {
		s, ch := e.mcpPost("spaceman_at_"+strings.Repeat("x", 43), nil)
		if limited = limited || s == 429; s == 401 && ch == "" {
			t.Fatal("401 without a challenge for an unknown API token")
		}
	}
	if !limited {
		t.Fatal("no limit on failed bearers")
	}
	if s, _ := e.mcpPost(tok.Access, nil); s != 200 {
		t.Fatalf("a good access token from that address: %d", s)
	}
	e.clk.Advance(time.Hour)
	for range 30 {
		if s, ch := e.mcpPost(tok.Access, nil); s != 401 || !strings.Contains(ch, "invalid_token") {
			t.Fatalf("an expired access token from that address: %d %q", s, ch)
		}
	}
	next := e.refresh(tok.Refresh)
	if s, _ := e.mcpPost(next.Access, nil); s != 200 {
		t.Fatalf("after the refresh: %d", s)
	}
	if s, out := e.form("/oauth/token", e.refreshForm(tok.Refresh)); s != 400 || out.Error != "invalid_grant" {
		t.Fatalf("the old refresh token: %d %s", s, out.Error)
	}
	if s, _ := e.mcpPost(next.Access, nil); s != 401 {
		t.Fatalf("after the old refresh token was used: %d", s)
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'mcp_connection.reuse_detected'"); n != 1 {
		t.Errorf("%d reuse events", n)
	}
	if n := e.count("SELECT count(*) FROM api_tokens WHERE mcp_client_id <> '' AND revoked_at IS NULL"); n != 0 {
		t.Errorf("%d connections left", n)
	}
}

// Of parallel refreshes with one token exactly one succeeds, and the others end the connection: there is no grace.
func TestMCPOAuthParallelRefresh(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	tok := e.connect(grant("viewer", e.alpha))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var won []oauthTokens
	for range 6 {
		wg.Go(func() {
			if s, out := e.form("/oauth/token", e.refreshForm(tok.Refresh)); s == 200 {
				mu.Lock()
				won = append(won, out)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(won) != 1 {
		t.Fatalf("%d of 6 refreshes succeeded", len(won))
	}
	if s, _ := e.mcpPost(won[0].Access, nil); s != 401 {
		t.Fatalf("after parallel refreshes: %d", s)
	}
}

// An approval belongs to the connection, not to its access token: given before a refresh, it works after it, and the
// connection's own user can't give it (ADR-0063, ADR-0135).
func TestMCPOAuthApprovalAcrossRefresh(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	ctx := context.Background()
	bob, err := e.c.Auth.Create(ctx, audit.Actor{Type: audit.ActorSystem, ID: "test"}, auth.CreateInput{Email: "bob@example.com", DisplayName: "Bob",
		Grants: []auth.GrantInput{{Role: authz.RoleAdmin, Domain: authz.Global}}})
	if err != nil {
		t.Fatal(err)
	}
	tok := e.connect(grant("operator", e.alpha))
	call := func(access, name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		cs, err := mcpConnect(ctx, e.harness, access)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := call(tok.Access, "create_schedule", map[string]any{"space_id": e.alpha, "body": map[string]any{"name": "weekly", "kind": "cron", "cron": "0 9 * * 1",
		"timezone": "UTC", "missed": "run_once", "target": "inbox", "title": "Weekly", "body": "x"}})
	var created struct {
		Body struct {
			ID string `json:"id"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(callText(t, res)), &created); err != nil || created.Body.ID == "" {
		t.Fatalf("create_schedule: %v %s", err, callText(t, res))
	}
	del := map[string]any{"space_id": e.alpha, "schedule_id": created.Body.ID}
	if res := call(tok.Access, "delete_schedule", del); !res.IsError || !strings.Contains(callText(t, res), "needs a person's approval") {
		t.Fatalf("delete_schedule: %s", callText(t, res))
	}
	l, err := e.c.Approvals.List(ctx, e.alpha, 10)
	if err != nil || len(l) != 1 {
		t.Fatalf("approvals %v %+v", err, l)
	}
	act, err := e.c.Human.Get(ctx, e.alpha, l[0].HumanActionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.Human.Respond(ctx, audit.Actor{Type: audit.ActorUser, ID: e.olga.ID}, e.alpha, act.ID, act.Version, human.RespondInput{Outcome: "approved"}); !errors.Is(err, apperr.ErrForbidden) {
		t.Fatalf("the connection's own user approved: %v", err)
	}
	if _, err := e.c.Human.Respond(ctx, audit.Actor{Type: audit.ActorUser, ID: bob.ID}, e.alpha, act.ID, act.Version, human.RespondInput{Outcome: "approved"}); err != nil {
		t.Fatal(err)
	}
	if res := call(e.refresh(tok.Refresh).Access, "delete_schedule", del); res.IsError {
		t.Fatalf("the approved call after a refresh: %s", callText(t, res))
	}
}

// Expired codes, tokens, requests and grants are deleted a day after they end; what still counts stays (ADR-0135).
func TestMCPOAuthPurge(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	ctx := context.Background()
	e.connect(grant("viewer", e.alpha))
	e.open(nil)
	rows := func() string {
		return fmt.Sprint(e.count("SELECT count(*) FROM mcp_oauth_requests"), e.count("SELECT count(*) FROM mcp_oauth_codes"),
			e.count("SELECT count(*) FROM mcp_oauth_tokens"), e.count("SELECT count(*) FROM mcp_oauth_grants"))
	}
	for _, step := range []struct {
		after time.Duration
		want  string // requests, codes, tokens, grants
	}{{0, "1 1 2 1"}, {11 * time.Minute, "0 1 2 1"}, {26 * time.Hour, "0 0 1 1"}, {31 * 24 * time.Hour, "0 0 0 1"}, {60 * 24 * time.Hour, "0 0 0 0"}} {
		e.clk.Advance(step.after)
		// Alternately with OAuth on and off.
		svc := e.c.MCPOAuth
		if step.after%(2*time.Hour) != 0 {
			svc = nil
		}
		if err := mcpoauth.Purge(ctx, e.c.Store, svc); err != nil {
			t.Fatal(err)
		}
		if got := rows(); got != step.want {
			t.Fatalf("after another %s: %s, want %s", step.after, got, step.want)
		}
	}
}

// A client taken off the list is refused as long as it is off it: its access tokens, its refreshes, its code and the
// approval of a request it opened before. Nothing is used up, so listing it again brings all of them back (ADR-0135).
func TestMCPOAuthUnlistedClient(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	ctx := context.Background()
	tok := e.connect(grant("viewer", e.alpha))
	code := e.approve(nil, grant("viewer", e.alpha))
	waiting := e.open(nil).Request

	// The same central, restarted without the client in its configuration.
	without, err := mcpoauth.New(e.c.Store, e.c.Keyring, e.c.Auth, e.c.Audit,
		mcpoauth.Options{PublicURL: e.srv.URL, ResourcePath: api.MCPPath, Clock: e.clk, Log: slog.New(slog.NewTextHandler(e.logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := without.Authenticate(ctx, tok.Access, ""); !errors.Is(err, auth.ErrUnauthorized) {
		t.Errorf("the access token: %v", err)
	}
	for what, form := range map[string]url.Values{"the refresh token": e.refreshForm(tok.Refresh), "the code": e.codeForm(code)} {
		if s, body := oauthPost(ctx, without, form); s != 400 || !strings.Contains(body, "invalid_grant") {
			t.Errorf("%s: %d %s", what, s, body)
		}
	}
	viewer := []auth.TokenGrantInput{{Role: authz.RoleViewer, Domain: e.alpha}}
	if _, err := without.Approve(ctx, &auth.Principal{User: e.olga, SessionID: "ses_test"}, waiting.Handle, viewer, 0); !errors.Is(err, apperr.ErrForbidden) {
		t.Errorf("approving: %v", err)
	}

	if s, _ := e.mcpPost(e.refresh(tok.Refresh).Access, nil); s != 200 {
		t.Errorf("listed again: %d", s)
	}
	if s, out := e.form("/oauth/token", e.codeForm(code)); s != 200 {
		t.Errorf("the code, listed again: %d %s", s, out.Error)
	}
	expect(t, e.ui.do("POST", "/mcp-authorizations/approve", map[string]any{"handle": waiting.Handle, "grants": []any{grant("viewer", e.alpha)}}), 200)
}

// oauthPost posts a token request straight to a service.
func oauthPost(ctx context.Context, svc *mcpoauth.Service, form url.Values) (int, string) {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, r)
	return rec.Code, rec.Body.String()
}

// A disabled user's client gets no new tokens, and keeps the refresh token it has (ADR-0135).
func TestMCPOAuthDisabledUserRefresh(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	ctx := context.Background()
	sys := audit.Actor{Type: audit.ActorSystem, ID: "test"}
	tok := e.connect(grant("viewer", e.alpha))
	if _, err := e.c.Auth.SetEnabled(ctx, sys, e.olga.ID, false); err != nil {
		t.Fatal(err)
	}
	rows := e.count("SELECT count(*) FROM mcp_oauth_tokens")
	if s, out := e.form("/oauth/token", e.refreshForm(tok.Refresh)); s != 400 || out.Error != "invalid_grant" {
		t.Fatalf("refresh of a disabled user: %d %s", s, out.Error)
	}
	if n := e.count("SELECT count(*) FROM mcp_oauth_tokens"); n != rows {
		t.Fatalf("%d token rows, was %d", n, rows)
	}
	if _, err := e.c.Auth.SetEnabled(ctx, sys, e.olga.ID, true); err != nil {
		t.Fatal(err)
	}
	e.refresh(tok.Refresh)
}

// A reuse is in the audit log also when the transaction that found it fails, here because the client hung up (ADR-0135).
func TestMCPOAuthReuseRecordedWhenTheClientHangsUp(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	tok := e.connect(grant("viewer", e.alpha))
	e.refresh(tok.Refresh)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	fault := func() (err error) {
		once.Do(func() { cancel(); err = context.Canceled })
		return err
	}
	e.commitFault.Store(&fault)
	oauthPost(ctx, e.c.MCPOAuth, e.refreshForm(tok.Refresh))
	e.commitFault.Store(nil)
	if ctx.Err() == nil {
		t.Fatal("no commit was failed")
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'mcp_connection.reuse_detected'"); n != 1 {
		t.Errorf("%d reuse events", n)
	}
	if n := len(e.connections()); n != 0 {
		t.Errorf("%d connections left", n)
	}
}

// One user's unanswered requests don't take the room of others (ADR-0135).
func TestMCPOAuthPendingRequestsPerUser(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	for range 20 {
		e.open(nil)
	}
	expect(t, e.ui.do("POST", "/mcp-authorizations", map[string]any{"query": e.query(nil)}), 429)
	other, _, _ := signIn(t, e.harness, "ada@example.com", nil)
	expect(t, other.do("POST", "/mcp-authorizations", map[string]any{"query": e.query(nil)}), 200)
	// Answered or expired requests no longer count.
	e.clk.Advance(11 * time.Minute)
	e.open(nil)
}

// With the setting off (the default) nothing is added: every new path is a plain 404, never the web UI's page, and the
// endpoint refuses what it refused before (ADR-0135).
func TestMCPOAuthOff(t *testing.T) {
	t.Parallel()
	h := newHarnessFull(t, discard(), nil, func(c *app.Central) {
		c.UI = webui.Handler(fstest.MapFS{"index.html": {Data: []byte("<html>the web UI</html>")}})
	})
	e := &oauthEnv{harness: h, t: t}
	for _, m := range []string{"GET", "POST"} {
		for _, p := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/api/v1/mcp",
			"/.well-known/openid-configuration", "/oauth/token", "/oauth/revoke", "/oauth/authorize"} {
			req, _ := http.NewRequestWithContext(context.Background(), m, h.srv.URL+p, http.NoBody)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if res.StatusCode != http.StatusNotFound || strings.Contains(string(b), "<html") {
				t.Errorf("%s %s: %d %s", m, p, res.StatusCode, b)
			}
		}
	}
	if s, _ := e.mcpPost("", nil); s != 403 {
		t.Errorf("no token: %d", s)
	}
	// Refused before the endpoint's own guard ran, this answer had lost its challenge.
	for _, tok := range []string{"spaceman_at_" + strings.Repeat("x", 43), "spacemanmcp_at_" + strings.Repeat("x", 43)} {
		if s, ch := e.mcpPost(tok, nil); s != 401 || ch != `Bearer realm="spaceman"` {
			t.Errorf("an invalid token: %d %q", s, ch)
		}
	}
	apiTok := userToken(t, h.c.Auth, "otto@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	if s, _ := e.mcpPost(apiTok, nil); s != 200 {
		t.Errorf("an API token: %d", s)
	}
	if _, err := h.c.Auth.Create(context.Background(), audit.Actor{Type: audit.ActorSystem, ID: "test"}, auth.CreateInput{Email: "olga@example.com", DisplayName: "Olga",
		Password: "correct horse battery staple", Grants: []auth.GrantInput{{Role: authz.RoleViewer, Domain: authz.Global}}}); err != nil {
		t.Fatal(err)
	}
	ui, _, _ := signIn(t, h, "olga@example.com", nil)
	expect(t, ui.do("POST", "/mcp-authorizations", map[string]any{"query": "client_id=x"}), 404)
	expect(t, ui.do("GET", "/mcp-connections", nil), 404)
}
