package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// syncBuffer is a log destination several goroutines write to.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

const uploadMiniHost = "tg.example.com"

// uploadEnv is a central with the spaces alpha and beta and an operator's API token.
type uploadEnv struct {
	*harness
	t           *testing.T
	logs        *syncBuffer
	alpha, beta string
	owner       *client
	tokenID     string
	userID      string
}

func newUploadEnv(t *testing.T) *uploadEnv {
	t.Helper()
	logs := &syncBuffer{}
	e := &uploadEnv{t: t, logs: logs}
	e.harness = newHarnessLogged(t, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		func(c *config.Config) { c.Telegram.MiniAppHost = uploadMiniHost })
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
	e.owner = e.client()
	e.owner.bearer = userToken(t, e.c.Auth, "olga@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	p, err := e.c.Auth.AuthenticateAPIToken(ctx, e.owner.bearer, "")
	if err != nil {
		t.Fatal(err)
	}
	e.tokenID, e.userID = p.TokenID, p.User.ID
	return e
}

func (e *uploadEnv) exec(q string, args ...any) {
	e.t.Helper()
	if err := e.c.Store.W().TxNamed(context.Background(), "test.exec", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(context.Background(), q, args...)
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *uploadEnv) count(q string, args ...any) (n int) {
	e.t.Helper()
	if err := e.c.Store.ReadDB().QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// narrowed issues a token of the owner's with these permissions only.
func (e *uploadEnv) narrowed(perms ...string) *client {
	e.t.Helper()
	r := e.owner.do("POST", "/tokens", map[string]any{"name": "narrowed", "expires_in_days": 30,
		"grants": []map[string]any{{"role": "operator", "domain": "*", "permissions": perms}}})
	expect(e.t, r, 201)
	var out struct {
		Secret string `json:"secret"`
	}
	r.json(e.t, &out)
	c := e.client()
	c.bearer = out.Secret
	return c
}

func (e *uploadEnv) open(c *client, space, name string, size int) api.AttachmentUploadOut {
	e.t.Helper()
	r := c.do("POST", "/spaces/"+space+"/attachment-uploads", map[string]any{"name": name, "size": size})
	expect(e.t, r, 201)
	var out api.AttachmentUploadOut
	r.json(e.t, &out)
	return out
}

// put sends body to an upload URL as a client without any other credential. size -1 sends it without a length.
func (e *uploadEnv) put(u api.AttachmentUploadOut, body io.Reader, size int64, hdr ...string) resp {
	e.t.Helper()
	r, err := e.tryPut(u, body, size, hdr...)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *uploadEnv) tryPut(u api.AttachmentUploadOut, body io.Reader, size int64, hdr ...string) (resp, error) {
	req, err := http.NewRequest(http.MethodPut, u.URL, body)
	if err != nil {
		return resp{}, err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", u.Authorization)
	for i := 0; i+1 < len(hdr); i += 2 {
		if req.Header.Set(hdr[i], hdr[i+1]); hdr[i] == "Host" {
			req.Host = hdr[i+1]
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return resp{}, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, header: res.Header, body: b}, nil
}

// ADR-0134 the whole way: an operator's MCP client asks for an upload URL, the returned curl command uploads the file
// without the token, and create_inbox_item takes the returned ID. The file is the token's own, and the secret is in no log,
// audit event or stored answer.
func TestUploadURLFromMCPToInboxItem(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	ctx := context.Background()
	// No attachment:read: the item may refer only to the token's own uploads.
	c := e.narrowed("attachment:write", "inbox:write", "inbox:read_own", "space:read")
	cs, err := mcpConnect(ctx, e.harness, c.bearer)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(tool string, args map[string]any, body any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Body json.RawMessage `json:"body"`
		}
		if err := json.Unmarshal([]byte(callText(t, res)), &out); err != nil {
			t.Fatalf("%s: %s", tool, callText(t, res))
		}
		if !res.IsError {
			if err := json.Unmarshal(out.Body, body); err != nil {
				t.Fatal(err)
			}
		}
		return res
	}

	// Every tool that takes attachment_ids says how to get one, and a body that is too long points there too: over the
	// schema's limit in characters, and over the inbox's in bytes only.
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if schema, _ := json.Marshal(tool.InputSchema); bytes.Contains(schema, []byte(`"attachment_ids"`)) &&
			!strings.Contains(tool.Description, "create_attachment_upload and send the file there") {
			t.Errorf("%s: %s", tool.Name, tool.Description)
		}
	}
	for _, long := range []string{strings.Repeat("a", inbox.MaxBody+1), strings.Repeat("ą", inbox.MaxBody/2+1)} {
		res := call("create_inbox_item", map[string]any{"space_id": e.alpha, "body": map[string]any{"body": long}}, nil)
		if !res.IsError || !strings.Contains(callText(t, res), inbox.LongBodyHint) {
			t.Fatalf("a body of %d bytes: error %v, no hint", len(long), res.IsError)
		}
	}

	content := bytes.Repeat([]byte("line of a report\n"), 30000) // about 500 KB
	name := "it's $(touch pwned); `id`.txt"
	var up api.AttachmentUploadOut
	if r := call("create_attachment_upload", map[string]any{"space_id": e.alpha, "body": map[string]any{"name": name, "size": len(content)}}, &up); r.IsError {
		t.Fatalf("create_attachment_upload: %s", callText(t, r))
	}
	if !strings.HasPrefix(up.URL, e.srv.URL+api.UploadURLPath+"upl_") || up.MaxBytes != e.c.Cfg.HTTP.MaxUploadBytes ||
		!up.ExpiresAt.Equal(e.clk.Now().Add(attachments.UploadURLTTL)) {
		t.Fatalf("upload URL %+v", up)
	}
	secret := strings.TrimPrefix(up.Authorization, "Bearer ")
	if strings.Contains(up.URL, secret) || strings.Contains(up.Curl, "pwned") {
		t.Fatalf("the URL holds the secret or the command the file's name: %s", up.Curl)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "report [1].txt")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	var answer []byte
	if _, err := exec.LookPath("curl"); err == nil {
		cmd := exec.CommandContext(ctx, "sh", "-c", strings.Replace(up.Curl, "PATH_TO_FILE", path, 1)) //nolint:gosec // the command under test
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "NO_PROXY=*", "no_proxy=*")
		if answer, err = cmd.Output(); err != nil {
			t.Fatalf("%s: %v", up.Curl, err)
		}
	} else {
		r := e.put(up, bytes.NewReader(content), int64(len(content)))
		expect(t, r, 201)
		answer = r.body
	}
	var att api.AttachmentOut
	if err := json.Unmarshal(answer, &att); err != nil || att.Attachment == nil || att.ID == "" {
		t.Fatalf("upload answered %s", answer)
	}
	if att.URI != attachments.URIScheme+att.ID || att.SpaceID != e.alpha || att.Size != int64(len(content)) || att.Name != attachments.CleanName(name) ||
		att.UploadedBy != e.userID || att.MIME != "text/plain; charset=utf-8" {
		t.Fatalf("uploaded %s", answer)
	}

	var item struct {
		ID string `json:"id"`
	}
	body := map[string]any{"body": "please read", "attachment_ids": []string{att.ID}}
	if r := call("create_inbox_item", map[string]any{"space_id": e.alpha, "body": body}, &item); r.IsError {
		t.Fatalf("create_inbox_item: %s", callText(t, r))
	}
	if e.count("SELECT count(*) FROM attachment_refs WHERE attachment_id = ? AND owner_id = ?", att.ID, item.ID) != 1 {
		t.Fatal("the item does not refer to the file")
	}
	// Another token of the same person doesn't own it.
	sibling := e.narrowed("attachment:write", "inbox:write", "space:read")
	expect(t, sibling.do("POST", "/spaces/"+e.alpha+"/inbox", body), 422)

	// Both steps are audited as the token's, through the MCP endpoint, and no record holds the secret.
	for _, action := range []string{"attachment.upload_url_created", "attachment.uploaded"} {
		if n := e.count("SELECT count(*) FROM audit_events WHERE action = ? AND actor_id = ?", action, e.userID); n != 1 {
			t.Fatalf("%d audit events %s", n, action)
		}
	}
	var dump strings.Builder
	rows, err := e.c.Store.ReadDB().QueryContext(ctx, "SELECT details_json FROM audit_events")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatal(err)
		}
		dump.WriteString(d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	expect(t, e.put(up, bytes.NewReader(content), int64(len(content))), 404)
	if secret = strings.TrimPrefix(secret, attachments.UploadSecretPrefix); strings.Contains(dump.String(), secret) || strings.Contains(e.logs.String(), secret) {
		t.Fatal("the secret is in the audit or the logs")
	}
	if !strings.Contains(e.logs.String(), "create_attachment_upload") {
		t.Fatal("the logs were not captured")
	}
}

// Only an API token opens upload URLs: not a session, the root token, an agent's SpaceMan MCP server or nobody; and only
// with attachment:write in the space. A repeated Idempotency-Key never shows the secret again. The address is the configured
// one, whatever the request says.
func TestUploadURLWhoMayOpen(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	ctx := context.Background()
	body := map[string]any{"name": "x", "size": 4}
	path := "/spaces/" + e.alpha + "/attachment-uploads"

	rootSecret, _, err := e.c.Auth.IssueRootToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	root := e.client()
	root.bearer = rootSecret
	expect(t, root.do("POST", path, body), 403)
	expect(t, e.client().do("POST", path, body), 401)
	expect(t, e.narrowed("inbox:write", "space:read").do("POST", path, body), 403)

	expect(t, root.do("POST", "/users", map[string]any{"email": "sam@example.com", "display_name": "Sam", "password": "correct horse battery staple",
		"grants": []map[string]string{{"role": "operator", "domain": e.alpha}}}), 201)
	session := enrolledSession(t, e.harness, "sam@example.com")
	r := session.do("POST", path, body)
	if r.status != 403 || !strings.Contains(string(r.body), "API token") {
		t.Fatalf("session: %d %s", r.status, r.body)
	}
	expect(t, session.upload("/spaces/"+e.alpha+"/attachments", "x", []byte("abcd"), api.CSRFHeader, session.csrf, "Origin", e.srv.URL), 201)

	owner, err := e.c.Auth.Get(ctx, e.userID)
	if err != nil {
		t.Fatal(err)
	}
	internal, err := e.c.Auth.CreateInternalToken(ctx, &auth.Principal{User: owner}, auth.InternalTokenInput{Purpose: auth.TokenPurposeSpacemanMCP, Name: "sm",
		Grants: []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}}, NeverExpires: true})
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.c.Auth.InternalPrincipal(ctx, internal.ID, "run_1")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, api.Prefix+path, strings.NewReader(`{"name":"x","size":4}`)).WithContext(api.WithInProcessPrincipal(ctx, p))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.c.APIDeps().InProcessHandler().ServeHTTP(w, req)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "spaceman_attachment_upload") {
		t.Fatalf("an agent's server: %d %s", w.Code, w.Body)
	}
	if n := e.count("SELECT count(*) FROM attachment_uploads"); n != 0 {
		t.Fatalf("%d upload URLs", n)
	}

	r = e.owner.do("POST", path, body, "Idempotency-Key", "upload-url-1", "X-Forwarded-Host", "evil.example.com", "X-Forwarded-Proto", "https", "Forwarded", "host=evil.example.com")
	expect(t, r, 201)
	var out api.AttachmentUploadOut
	r.json(t, &out)
	if !strings.HasPrefix(out.URL, e.srv.URL+api.UploadURLPath) || !strings.HasSuffix(out.Curl, " '"+out.URL+"'") || strings.Contains(out.Curl, "evil") ||
		r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("answered %s", r.body)
	}
	expect(t, e.owner.do("POST", path, body, "Idempotency-Key", "upload-url-1"), 409)
	expect(t, e.owner.do("POST", path, map[string]any{"name": "x", "size": e.c.Cfg.HTTP.MaxUploadBytes + 1}), 422)
	expect(t, e.owner.do("POST", path, map[string]any{"name": "x"}), 422)
	for range attachments.MaxOpenUploadURLs - 1 {
		e.open(e.owner, e.alpha, "x", 4)
	}
	r = e.owner.do("POST", path, body)
	expect(t, r, 429)
}

// Every upload URL that can't be used gets the same answer, whatever the cause: unknown, used, expired, its token revoked
// or expired, its user disabled, or without attachment:write in the space.
func TestUploadURLRefusals(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	ctx := context.Background()
	sys := audit.Actor{Type: audit.ActorSystem, ID: "test"}
	userToken(t, e.c.Auth, "admin@example.com", []auth.GrantInput{{Role: authz.RoleAdmin, Domain: authz.Global}}) // one must stay
	four := func() io.Reader { return strings.NewReader("abcd") }
	token := func(email string) (*client, *auth.Principal) {
		c := e.client()
		c.bearer = userToken(t, e.c.Auth, email, []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
		p, err := e.c.Auth.AuthenticateAPIToken(ctx, c.bearer, "")
		if err != nil {
			t.Fatal(err)
		}
		return c, p
	}
	prepared := map[string]api.AttachmentUploadOut{}

	used := e.open(e.owner, e.alpha, "x", 4)
	expect(t, e.put(used, four(), 4), 201)
	prepared["used"] = used
	unknown := used
	unknown.Authorization = "Bearer " + attachments.UploadSecretPrefix + strings.Repeat("A", 43)
	prepared["unknown"] = unknown
	swapped := e.open(e.owner, e.alpha, "x", 4)
	swapped.URL = e.open(e.owner, e.alpha, "x", 4).URL
	prepared["another URL's secret"] = swapped
	apiToken := e.open(e.owner, e.alpha, "x", 4)
	apiToken.Authorization = "Bearer " + e.owner.bearer
	prepared["the API token instead of the secret"] = apiToken
	none := e.open(e.owner, e.alpha, "x", 4)
	none.Authorization = ""
	prepared["no secret"] = none

	c, p := token("revoked@example.com")
	prepared["revoked token"] = e.open(c, e.alpha, "x", 4)
	if _, err := e.c.Auth.RevokeAPIToken(ctx, sys, p.TokenID); err != nil {
		t.Fatal(err)
	}
	c, p = token("disabled@example.com")
	prepared["disabled user"] = e.open(c, e.alpha, "x", 4)
	if _, err := e.c.Auth.SetEnabled(ctx, sys, p.User.ID, false); err != nil {
		t.Fatal(err)
	}
	c, p = token("demoted@example.com")
	prepared["no attachment:write any more"] = e.open(c, e.alpha, "x", 4)
	if _, err := e.c.Auth.SetGrants(ctx, sys, p.User.ID, []auth.GrantInput{{Role: authz.RoleViewer, Domain: authz.Global}}); err != nil {
		t.Fatal(err)
	}
	c, p = token("expired@example.com")
	prepared["expired token"] = e.open(c, e.alpha, "x", 4)
	e.exec("UPDATE api_tokens SET expires_at = ? WHERE id = ?", e.clk.Now().UnixMicro(), p.TokenID)
	prepared["purged space"] = e.open(e.owner, e.beta, "x", 4)
	e.exec("DELETE FROM spaces WHERE id = ?", e.beta)

	before := e.count("SELECT count(*) FROM attachments")
	want := ""
	same := func(why string, u api.AttachmentUploadOut) {
		t.Helper()
		r := e.put(u, four(), 4)
		if r.status != 404 || r.problem(t).Code != "not_found" {
			t.Fatalf("%s: %d %s", why, r.status, r.body)
		}
		if want == "" {
			want = string(r.body)
		} else if string(r.body) != want {
			t.Fatalf("%s answers differently: %s\n%s", why, r.body, want)
		}
	}
	for why, u := range prepared {
		same(why, u)
	}
	expired := e.open(e.owner, e.alpha, "x", 4)
	e.clk.Advance(attachments.UploadURLTTL)
	same("expired", expired)
	if n := e.count("SELECT count(*) FROM attachments"); n != before {
		t.Fatalf("%d attachments, had %d", n, before)
	}

	// The secret is no API token.
	live := e.open(e.owner, e.alpha, "x", 4)
	thief := e.client()
	thief.bearer = strings.TrimPrefix(live.Authorization, "Bearer ")
	expect(t, thief.do("GET", "/spaces", nil), 401)
	// Past the failed requests an address may send, a wrong secret gets 429 and the right one still works.
	limited := false
	for range 25 {
		r := e.put(unknown, four(), 4)
		limited = limited || r.status == 429
	}
	if !limited {
		t.Fatal("failed requests are not limited")
	}
	expect(t, e.put(live, four(), 4), 201)
}

// What a request with the right secret is refused for before the upload starts leaves the URL usable; once the body is
// read, a failure uses it up. Browsers, other methods and the Mini App host get nothing.
func TestUploadURLUploads(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	four := func() io.Reader { return strings.NewReader("abcd") }
	u := e.open(e.owner, e.alpha, "x", 4)

	expect(t, e.put(u, strings.NewReader("abcde"), 5), 422)
	expect(t, e.put(u, strings.NewReader("abc"), 3), 422)
	for _, h := range [][]string{{"Origin", e.srv.URL}, {"Origin", "https://evil.example.com"}, {"Sec-Fetch-Site", "same-origin"}, {"Sec-Fetch-Mode", "cors"}} {
		r := e.put(u, four(), 4, h...)
		if r.status != 403 || r.header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%v: %d %v", h, r.status, r.header)
		}
	}
	for _, m := range []string{"GET", "POST", "DELETE", "OPTIONS"} {
		r := e.client().raw(m, strings.TrimPrefix(u.URL, e.srv.URL+api.Prefix), nil, "Authorization", u.Authorization)
		if r.status != 405 || r.header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%s: %d %v", m, r.status, r.header)
		}
	}
	if r := e.put(u, four(), 4, "Host", uploadMiniHost); r.status < 400 || e.count("SELECT count(*) FROM attachments") != 0 {
		t.Fatalf("on the Mini App host: %d %s", r.status, r.body)
	}
	e.exec("UPDATE spaces SET state = 'archived' WHERE id = ?", e.alpha)
	expect(t, e.put(u, four(), 4), 409)
	e.exec("UPDATE spaces SET state = 'paused' WHERE id = ?", e.alpha)
	expect(t, e.put(u, four(), 4), 201) // as upload-attachment does

	for why, c := range map[string]struct {
		body io.Reader
		size int64
	}{
		"longer, without a length":  {strings.NewReader(strings.Repeat("a", 100000)), -1},
		"shorter, without a length": {strings.NewReader("abc"), -1},
	} {
		u := e.open(e.owner, e.alpha, "x", 4)
		if r := e.put(u, c.body, c.size); r.status != 422 {
			t.Fatalf("%s: %d %s", why, r.status, r.body)
		}
		expect(t, e.put(u, four(), 4), 404)
	}
	// A connection that breaks off in the middle.
	u = e.open(e.owner, e.alpha, "x", 1<<20)
	if r, err := e.tryPut(u, io.MultiReader(bytes.NewReader(make([]byte, 1<<19)), iotest.ErrReader(errors.New("cut"))), 1<<20); err == nil {
		t.Fatalf("a broken upload was answered: %d %s", r.status, r.body)
	}
	for deadline := time.Now().Add(10 * time.Second); e.count("SELECT count(*) FROM attachment_uploads") != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the broken upload left its URL usable")
		}
	}
	expect(t, e.put(u, bytes.NewReader(make([]byte, 1<<20)), 1<<20), 404)

	// A token revoked while the file arrives gets nothing recorded.
	before := e.count("SELECT count(*) FROM attachments")
	u = e.open(e.owner, e.alpha, "x", 4)
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("ab"))
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			var n int
			if err := e.c.Store.ReadDB().QueryRowContext(context.Background(), "SELECT count(*) FROM attachment_uploads").Scan(&n); err != nil || n == 0 {
				break
			}
		}
		_, err := e.c.Auth.RevokeAPIToken(context.Background(), audit.System, e.tokenID)
		if err == nil {
			_, err = pw.Write([]byte("cd"))
		}
		_ = pw.CloseWithError(err)
	}()
	expect(t, e.put(u, pr, 4), 404)
	if n := e.count("SELECT count(*) FROM attachments"); n != before {
		t.Fatalf("%d attachments, had %d", n, before)
	}
}
