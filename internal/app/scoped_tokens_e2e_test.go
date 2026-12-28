package app_test

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-spaceman/internal/app"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// ADR-0117 over HTTP and the external MCP endpoint: a token narrowed to inbox:write, inbox:read_own and queue:read_own
// in every space files inbox items and reads back only what it filed (list, counts and get; anything else is not
// found), and only the tasks its own items are linked to. A second token of the same user is kept apart. It cannot
// link its item to a task it cannot read, cannot do anything else, and cannot mint a broader token. Whole-role tokens
// keep full access.
func TestScopedTokenOwnReadsOverHTTP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	rootSecret, _, err := h.c.Auth.IssueRootToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	root := h.client()
	root.bearer = rootSecret
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, _ := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: "alpha", Name: "Alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	other, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: "beta", Name: "Beta", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	base := "/spaces/" + sp.ID

	// Olga is an operator everywhere; her whole-role token issues the narrowed ones over HTTP.
	full := h.client()
	full.bearer = userToken(t, h.c.Auth, "olga@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	intake := []map[string]any{{"role": "operator", "domain": "*", "permissions": []string{"inbox:write", "inbox:read_own", "queue:read_own"}}}
	issue := func(name string) (*client, string) {
		t.Helper()
		r := full.do("POST", "/tokens", map[string]any{"name": name, "grants": intake, "expires_in_days": 30})
		expect(t, r, 201)
		var out struct {
			Token  auth.APIToken `json:"token"`
			Secret string        `json:"secret"`
		}
		r.json(t, &out)
		if len(out.Token.Grants) != 1 || !slices.Equal(out.Token.Grants[0].Permissions, []string{"inbox:read_own", "inbox:write", "queue:read_own"}) {
			t.Fatalf("issued grants %+v", out.Token.Grants)
		}
		c := h.client()
		c.bearer = out.Secret
		return c, out.Token.ID
	}
	a, aID := issue("intake-a")
	b, _ := issue("intake-b")

	// Refused requests: unknown or over-broad permissions, and a token minting beyond itself.
	for _, g := range []map[string]any{
		{"role": "operator", "domain": "*", "permissions": []string{"inbox:write", "inbox:purge"}},
		{"role": "viewer", "domain": "*", "permissions": []string{"inbox:write"}},
		{"role": "admin", "domain": "*", "permissions": []string{"terminal:takeover"}},
		{"role": "operator", "domain": "*", "permissions": []string{}},
	} {
		if r := full.do("POST", "/tokens", map[string]any{"name": "bad", "grants": []any{g}, "expires_in_days": 30}); r.status != 422 {
			t.Fatalf("grant %v: status %d %s", g, r.status, r.body)
		}
	}
	// A narrowed token the user issued directly (not a child, which may not issue at all) is refused anything beyond
	// its own grants, although its user holds them.
	fp, err := h.c.Auth.AuthenticateAPIToken(ctx, full.bearer, "")
	if err != nil {
		t.Fatal(err)
	}
	olga := fp.User
	_, topSecret, err := h.c.Auth.CreateScopedAPIToken(ctx, &auth.Principal{User: olga}, "top", []auth.TokenGrantInput{{Role: authz.RoleOperator,
		Domain: authz.Global, Permissions: []string{"inbox:write", "inbox:read_own", "queue:read_own"}}}, 24*time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	top := h.client()
	top.bearer = topSecret
	for _, g := range []map[string]any{
		{"role": "operator", "domain": "*"},
		{"role": "viewer", "domain": sp.ID},
		{"role": "operator", "domain": sp.ID, "permissions": []string{"queue:write"}},
	} {
		if r := top.do("POST", "/tokens", map[string]any{"name": "child", "grants": []any{g}, "expires_in_days": 30}); r.status != 422 {
			t.Fatalf("narrowed token minted %v: status %d %s", g, r.status, r.body)
		}
	}
	expect(t, top.do("POST", "/tokens", map[string]any{"name": "child", "grants": []any{map[string]any{"role": "operator", "domain": sp.ID,
		"permissions": []string{"inbox:write"}}}, "expires_in_days": 1}), 201)
	expect(t, a.do("POST", "/tokens", map[string]any{"name": "grandchild", "grants": intake, "expires_in_days": 1}), 403)

	type item struct {
		ID            string `json:"id"`
		SourceTokenID string `json:"source_token_id"`
		Version       int64  `json:"version"`
	}
	file := func(c *client, body string) item {
		t.Helper()
		r := c.do("POST", base+"/inbox", map[string]any{"body": body})
		expect(t, r, 201)
		var it item
		r.json(t, &it)
		return it
	}
	a1, a2 := file(a, "from a, one"), file(a, "from a, two")
	b1 := file(b, "from b")
	f1 := file(full, "from olga's whole token")
	r1 := file(root, "from root")
	if a1.SourceTokenID != aID {
		t.Fatalf("source_token_id %q, want %q", a1.SourceTokenID, aID)
	}

	type page struct {
		Items  []item           `json:"items"`
		Counts map[string]int64 `json:"counts"`
	}
	ids := func(p page) []string {
		out := []string{}
		for _, it := range p.Items {
			out = append(out, it.ID)
		}
		slices.Sort(out)
		return out
	}
	sorted := func(s ...string) []string { slices.Sort(s); return s }
	list := func(c *client, path string) page {
		t.Helper()
		r := c.do("GET", path, nil)
		expect(t, r, 200)
		var p page
		r.json(t, &p)
		return p
	}
	if p := list(a, base+"/inbox"); !slices.Equal(ids(p), sorted(a1.ID, a2.ID)) || p.Counts["new"] != 2 {
		t.Fatalf("token a lists %v, counts %v", ids(p), p.Counts)
	}
	if p := list(a, base+"/inbox?limit=1"); len(p.Items) != 1 {
		t.Fatalf("paged %v", ids(p))
	}
	if p := list(b, base+"/inbox"); !slices.Equal(ids(p), []string{b1.ID}) || p.Counts["new"] != 1 {
		t.Fatalf("token b lists %v, counts %v", ids(p), p.Counts)
	}
	if p := list(full, base+"/inbox"); len(p.Items) != 5 || p.Counts["new"] != 5 {
		t.Fatalf("whole token lists %v, counts %v", ids(p), p.Counts)
	}
	if p := list(a, "/spaces/"+other.ID+"/inbox"); len(p.Items) != 0 {
		t.Fatalf("other space %v", ids(p))
	}
	expect(t, a.do("GET", base+"/inbox/"+a1.ID, nil), 200)
	for _, foreign := range []string{b1.ID, f1.ID, r1.ID, "ibx_missing"} {
		expect(t, a.do("GET", base+"/inbox/"+foreign, nil), 404)
	}
	expect(t, b.do("GET", base+"/inbox/"+a1.ID, nil), 404)
	expect(t, full.do("GET", base+"/inbox/"+a1.ID, nil), 200)

	// Tasks: one from a's item, one from b's, one unrelated.
	type task struct {
		ID string `json:"id"`
	}
	mkTask := func(title, from string) task {
		t.Helper()
		body := map[string]any{"title": title}
		if from != "" {
			body["from_inbox_item"] = from
		}
		r := root.do("POST", base+"/tasks", body)
		expect(t, r, 201)
		var tk task
		r.json(t, &tk)
		return tk
	}
	tA, tB, tX := mkTask("from a", a1.ID), mkTask("from b", b1.ID), mkTask("unrelated", "")
	taskIDs := func(c *client) []string {
		t.Helper()
		r := c.do("GET", base+"/tasks", nil)
		expect(t, r, 200)
		var q struct {
			Tasks []task `json:"tasks"`
		}
		r.json(t, &q)
		out := []string{}
		for _, tk := range q.Tasks {
			out = append(out, tk.ID)
		}
		slices.Sort(out)
		return out
	}
	if got := taskIDs(a); !slices.Equal(got, []string{tA.ID}) {
		t.Fatalf("token a tasks %v, want %v", got, tA.ID)
	}
	if got := taskIDs(b); !slices.Equal(got, []string{tB.ID}) {
		t.Fatalf("token b tasks %v, want %v", got, tB.ID)
	}
	if got := taskIDs(full); len(got) != 3 {
		t.Fatalf("whole token tasks %v", got)
	}
	expect(t, a.do("GET", base+"/tasks/"+tA.ID, nil), 200)
	expect(t, a.do("GET", base+"/tasks/"+tB.ID, nil), 404)
	expect(t, a.do("GET", base+"/tasks/"+tX.ID, nil), 404)

	// Linking its own item to another task would make that task readable: refused without queue:read.
	var a2now item
	a.do("GET", base+"/inbox/"+a2.ID, nil).json(t, &a2now)
	r := a.do("POST", base+"/inbox/"+a2.ID+"/status", map[string]any{"status": "in_progress", "linked_kind": "task", "linked_id": tX.ID},
		"If-Match", strconv.Quote(strconv.FormatInt(a2now.Version, 10)))
	expect(t, r, 403)
	expect(t, a.do("GET", base+"/tasks/"+tX.ID, nil), 404)

	// Nothing else: not the space, not runs, not task writes, not messages, not the queue's next task.
	expect(t, a.do("GET", base, nil), 404)
	expect(t, a.do("GET", base+"/runs", nil), 404)
	expect(t, a.do("POST", base+"/tasks", map[string]any{"title": "x"}), 404)
	expect(t, a.do("GET", base+"/queue/next", nil), 404)

	// The external MCP endpoint applies the same filter (its calls go through the same rules).
	cs, err := mcpConnect(ctx, h, a.bearer)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	defer cs.Close()
	var names []string
	for tl, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tl.Name)
	}
	for _, want := range []string{"list_inbox", "get_inbox_item", "create_inbox_item", "list_tasks", "get_task"} {
		if !slices.Contains(names, want) {
			t.Fatalf("tools/list misses %s: %v", want, names)
		}
	}
	for _, absent := range []string{"create_task", "launch_run", "get_space", "send_message"} {
		if slices.Contains(names, absent) {
			t.Fatalf("tools/list offers %s to a narrowed token: %v", absent, names)
		}
	}
	call := func(name string, args map[string]any) (int, json.RawMessage) {
		t.Helper()
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		res, err := cs.CallTool(cctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Status int             `json:"status"`
			Body   json.RawMessage `json:"body"`
		}
		if err := json.Unmarshal([]byte(callText(t, res)), &out); err != nil {
			t.Fatal(err)
		}
		return out.Status, out.Body
	}
	st, body := call("list_inbox", map[string]any{"space_id": sp.ID})
	var p page
	if err := json.Unmarshal(body, &p); st != 200 || err != nil || !slices.Equal(ids(p), sorted(a1.ID, a2.ID)) {
		t.Fatalf("MCP list_inbox: %d %s", st, body)
	}
	if st, body := call("get_inbox_item", map[string]any{"space_id": sp.ID, "item_id": b1.ID}); st != 404 {
		t.Fatalf("MCP get_inbox_item of b's item: %d %s", st, body)
	}
	if st, body := call("get_task", map[string]any{"space_id": sp.ID, "task_id": tX.ID}); st != 404 {
		t.Fatalf("MCP get_task of an unrelated task: %d %s", st, body)
	}

	// correlation_id: another token's item with the same value is in neither the list nor the counts, and asking for a
	// value only another token used answers exactly like one nobody used.
	for _, c := range []*client{a, b} {
		expect(t, c.do("POST", base+"/inbox", map[string]any{"body": "shared", "correlation_id": "req-shared"}), 201)
	}
	expect(t, b.do("POST", base+"/inbox", map[string]any{"body": "b only", "correlation_id": "req-b"}), 201)
	if p := list(a, base+"/inbox?correlation_id=req-shared"); len(p.Items) != 1 || p.Items[0].SourceTokenID != aID || p.Counts["new"] != 1 {
		t.Fatalf("token a by correlation %v, counts %v", ids(p), p.Counts)
	}
	if p := list(full, base+"/inbox?correlation_id=req-shared&status=new"); len(p.Items) != 2 || p.Counts["new"] != 2 {
		t.Fatalf("whole token by correlation %v, counts %v", ids(p), p.Counts)
	}
	foreignCorr, unusedCorr := a.do("GET", base+"/inbox?correlation_id=req-b", nil), a.do("GET", base+"/inbox?correlation_id=req-nobody", nil)
	expect(t, foreignCorr, 200)
	if string(foreignCorr.body) != string(unusedCorr.body) {
		t.Fatalf("another token's correlation answers %s, an unused one %s", foreignCorr.body, unusedCorr.body)
	}
	// An empty value is no filter; the length limit is that of create.
	if p := list(a, base+"/inbox?correlation_id="); len(p.Items) != 3 || p.Counts["new"] != 2 || p.Counts["done"] != 1 {
		t.Fatalf("empty correlation_id %v, counts %v", ids(p), p.Counts)
	}
	expect(t, a.do("GET", base+"/inbox?correlation_id="+strings.Repeat("x", 256), nil), 200)
	expect(t, a.do("GET", base+"/inbox?correlation_id="+strings.Repeat("x", 257), nil), 422)
}

// Only the operations whose handlers filter by the read scope carry an own-items permission (ADR-0117): a rule with
// Own on any other operation would let an inbox:read_own or queue:read_own token read everything there.
func TestOwnRulesFilter(t *testing.T) {
	t.Parallel()
	d := app.SpecDeps()
	want := map[string]authz.Permission{"list-inbox": authz.InboxReadOwn, "get-inbox-item": authz.InboxReadOwn,
		"list-tasks": authz.QueueReadOwn, "get-task": authz.QueueReadOwn, "set-inbox-status": authz.InboxReadOwn, "get-inquiry": authz.InquiryReadOwn,
		"get-attachment": authz.AttachmentReadOwn}
	seen := map[string]bool{}
	for _, op := range specOps(t, d) {
		r, _ := d.RuleFor(op.OperationID)
		if r.Own == (authz.Permission{}) {
			continue
		}
		seen[op.OperationID] = true
		if w, ok := want[op.OperationID]; !ok || r.Own != w || !r.Space || r.Session || r.Public {
			t.Errorf("%s: own-items rule %+v; only the reads that filter by the scope may have one", op.OperationID, r)
		}
	}
	for op := range want {
		if !seen[op] {
			t.Errorf("%s has no own-items rule", op)
		}
	}
	// Of the plain routes only the attachment content filters (ADR-0132).
	for _, rt := range d.Raw {
		want := authz.Permission{}
		if strings.HasSuffix(rt.Pattern, "/attachments/{attachment_id}/content") {
			want = authz.AttachmentReadOwn
		}
		if rt.Own != want {
			t.Errorf("%s: own-items permission %v, want %v", rt.Pattern, rt.Own, want)
		}
	}
}
