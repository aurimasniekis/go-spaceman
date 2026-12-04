package app_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// ADR-0117: a token without inbox:read changes the status only of the items it filed. A foreign item is not found,
// before the version check (so the right and the wrong If-Match answer the same, no 404/409 oracle), nothing about it
// changes, and the chain get-task -> origin_id -> set status finds nothing. Whole-role tokens still change any item;
// idempotency keys are kept apart per token; the queue policy is not part of an own-scope task list.
func TestScopedTokenSetStatusOwnItemsOnly(t *testing.T) {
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
	base := "/spaces/" + sp.ID

	full := h.client()
	full.bearer = userToken(t, h.c.Auth, "olga@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	intake := []map[string]any{{"role": "operator", "domain": "*", "permissions": []string{"inbox:write", "inbox:read_own", "queue:read_own"}}}
	issue := func(name string) *client {
		t.Helper()
		r := full.do("POST", "/tokens", map[string]any{"name": name, "grants": intake, "expires_in_days": 30})
		expect(t, r, 201)
		var out struct {
			Secret string `json:"secret"`
		}
		r.json(t, &out)
		c := h.client()
		c.bearer = out.Secret
		return c
	}
	a, b := issue("intake-a"), issue("intake-b")

	type item struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		Version    int64  `json:"version"`
		LinkedKind string `json:"linked_kind"`
		LinkedID   string `json:"linked_id"`
		SourceTok  string `json:"source_token_id"`
	}
	post := func(c *client, path string, body map[string]any, hdr ...string) item {
		t.Helper()
		r := c.do("POST", path, body, hdr...)
		expect(t, r, 201)
		var it item
		r.json(t, &it)
		return it
	}
	get := func(c *client, id string) item {
		t.Helper()
		r := c.do("GET", base+"/inbox/"+id, nil)
		expect(t, r, 200)
		var it item
		r.json(t, &it)
		return it
	}
	a1 := post(a, base+"/inbox", map[string]any{"body": "from a"})
	b1 := post(b, base+"/inbox", map[string]any{"body": "from b"})
	f1 := post(full, base+"/inbox", map[string]any{"body": "from olga"})
	ifm := func(v int64) []string { return []string{"If-Match", strconv.Quote(strconv.FormatInt(v, 10))} }
	status := func(c *client, id, st string, hdr []string) resp {
		return c.do("POST", base+"/inbox/"+id+"/status", map[string]any{"status": st}, hdr...)
	}

	// A foreign item: 404 with the right and with a wrong version, and it stays untouched.
	for _, foreign := range []item{b1, f1} {
		before := get(root, foreign.ID)
		for _, v := range []int64{before.Version, before.Version + 7} {
			r := status(a, foreign.ID, "rejected", ifm(v))
			expect(t, r, 404)
			if string(r.body) == "" || contains(r.body, before.Status+"\"") && contains(r.body, "linked") {
				t.Fatalf("foreign set-status leaked: %s", r.body)
			}
		}
		if after := get(root, foreign.ID); after != before {
			t.Fatalf("foreign item changed: %+v -> %+v", before, after)
		}
	}
	// A missing item looks the same.
	expect(t, status(a, "ibx_missing", "rejected", ifm(1)), 404)

	// The probe chain: control links a's item to a task of b's item; get-task shows origin_id; set status on it fails.
	tB := func() string {
		r := root.do("POST", base+"/tasks", map[string]any{"title": "from b", "from_inbox_item": b1.ID})
		expect(t, r, 201)
		var tk struct {
			ID string `json:"id"`
		}
		r.json(t, &tk)
		return tk.ID
	}()
	cur := get(root, a1.ID)
	r := root.do("POST", base+"/inbox/"+a1.ID+"/status", map[string]any{"status": "done", "linked_kind": "task", "linked_id": tB}, ifm(cur.Version)...)
	expect(t, r, 200)
	r = a.do("GET", base+"/tasks/"+tB, nil)
	expect(t, r, 200)
	var tk struct {
		OriginID string `json:"origin_id"`
	}
	r.json(t, &tk)
	if tk.OriginID != b1.ID {
		t.Fatalf("origin_id %q, want %q", tk.OriginID, b1.ID)
	}
	before := get(root, b1.ID)
	for _, v := range []int64{before.Version, before.Version + 1} {
		expect(t, status(a, tk.OriginID, "rejected", ifm(v)), 404)
	}
	if after := get(root, b1.ID); after != before {
		t.Fatalf("probe chain changed b's item: %+v -> %+v", before, after)
	}

	// Its own item works, and the response is that item; a wrong version is still a conflict for its own item.
	own := get(a, a1.ID)
	expect(t, status(a, a1.ID, "in_progress", ifm(own.Version+5)), 409)
	r = status(a, a1.ID, "rejected", ifm(own.Version))
	expect(t, r, 200)
	var done item
	r.json(t, &done)
	if done.ID != a1.ID || done.Status != "rejected" {
		t.Fatalf("own set-status returned %+v", done)
	}
	// A whole-role token still changes any item.
	cur = get(root, b1.ID)
	expect(t, status(full, b1.ID, "in_progress", ifm(cur.Version)), 200)

	// Idempotency keys are per token: token B does not replay A's result.
	key := "Idempotency-Key"
	ra := a.do("POST", base+"/inbox", map[string]any{"body": "same"}, key, "shared-key-0001")
	expect(t, ra, 201)
	rb := b.do("POST", base+"/inbox", map[string]any{"body": "same"}, key, "shared-key-0001")
	expect(t, rb, 201)
	var ia, ib item
	ra.json(t, &ia)
	rb.json(t, &ib)
	if ia.ID == ib.ID || ib.SourceTok == ia.SourceTok {
		t.Fatalf("token b got token a's idempotent result: %+v vs %+v", ia, ib)
	}
	// A's own retry still replays.
	ra2 := a.do("POST", base+"/inbox", map[string]any{"body": "same"}, key, "shared-key-0001")
	var ia2 item
	ra2.json(t, &ia2)
	if ia2.ID != ia.ID {
		t.Fatalf("own retry created %s, want %s", ia2.ID, ia.ID)
	}
	// A different body under a key only A used gives B a fresh item, not a conflict that reveals A's key.
	expect(t, a.do("POST", base+"/inbox", map[string]any{"body": "a only"}, key, "a-only-key-0001"), 201)
	expect(t, b.do("POST", base+"/inbox", map[string]any{"body": "b other"}, key, "a-only-key-0001"), 201)

	// The queue policy is blanked for an own scope and present for the full one.
	var qa, qf struct {
		Policy struct {
			MaxActive int `json:"max_active"`
		} `json:"policy"`
	}
	r = a.do("GET", base+"/tasks", nil)
	expect(t, r, 200)
	r.json(t, &qa)
	r = full.do("GET", base+"/tasks", nil)
	expect(t, r, 200)
	r.json(t, &qf)
	if qa.Policy.MaxActive != 0 || qf.Policy.MaxActive < 1 {
		t.Fatalf("policy own %+v full %+v", qa.Policy, qf.Policy)
	}
}

// ADR-0117: a token holding inbox:write and inbox:read_own (not inbox:read) changes the status of the items it filed only
// while its user also holds inbox:write. Downgrading the user to viewer, who keeps inbox:read_own, refuses set-status on
// the token's own item, and the item does not change. The token still reads that item.
func TestScopedTokenSetStatusNeedsUserWrite(t *testing.T) {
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
	base := "/spaces/" + sp.ID

	// An enabled global administrator keeps SetGrants allowed on the operator below.
	userToken(t, h.c.Auth, "ada@example.com", []auth.GrantInput{{Role: authz.RoleAdmin, Domain: authz.Global}})
	full := h.client()
	full.bearer = userToken(t, h.c.Auth, "olga@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	fp, err := h.c.Auth.AuthenticateAPIToken(ctx, full.bearer, "")
	if err != nil {
		t.Fatal(err)
	}
	r := full.do("POST", "/tokens", map[string]any{"name": "intake", "expires_in_days": 30,
		"grants": []map[string]any{{"role": "operator", "domain": "*", "permissions": []string{"inbox:write", "inbox:read_own"}}}})
	expect(t, r, 201)
	var out struct {
		Secret string `json:"secret"`
	}
	r.json(t, &out)
	a := h.client()
	a.bearer = out.Secret

	type item struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		Version int64  `json:"version"`
	}
	r = a.do("POST", base+"/inbox", map[string]any{"body": "filed by the intake token"})
	expect(t, r, 201)
	var it item
	r.json(t, &it)
	ifm := func(v int64) []string { return []string{"If-Match", strconv.Quote(strconv.FormatInt(v, 10))} }
	setStatus := func(st string, v int64) resp {
		return a.do("POST", base+"/inbox/"+it.ID+"/status", map[string]any{"status": st}, ifm(v)...)
	}

	// While the user holds inbox:write, the token changes its own item.
	r = setStatus("in_progress", it.Version)
	expect(t, r, 200)
	var moved item
	r.json(t, &moved)

	// The user is downgraded to viewer, who keeps inbox:read_own.
	if _, err := h.c.Auth.SetGrants(ctx, audit.System, fp.User.ID, []auth.GrantInput{{Role: authz.RoleViewer, Domain: authz.Global}}); err != nil {
		t.Fatal(err)
	}
	expect(t, a.do("GET", base+"/inbox/"+it.ID, nil), 200)

	// Refused: the token's own item is not enough without inbox:write on the user. The token cannot read the space, so the
	// refusal is the same 404 a missing space gives (SM-HUI-003).
	expect(t, setStatus("rejected", moved.Version), 404)
	after := item{}
	r = root.do("GET", base+"/inbox/"+it.ID, nil)
	expect(t, r, 200)
	r.json(t, &after)
	if after != moved {
		t.Fatalf("refused set-status changed the item: %+v -> %+v", moved, after)
	}
}

func contains(b []byte, s string) bool { return len(s) > 0 && indexOf(string(b), s) >= 0 }

func indexOf(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}
	return -1
}
