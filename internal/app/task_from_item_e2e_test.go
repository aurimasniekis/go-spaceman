package app_test

import (
	"context"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// Creating a task from an inbox item needs read access to the item: a token with queue:write and no inbox:read takes
// only an item it filed (inbox:read_own). Any other is answered like an unknown one and nothing is created.
func TestCreateTaskFromInboxItemNeedsItemRead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, err := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: "alpha", Name: "Alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	base := "/spaces/" + sp.ID

	full := h.client()
	full.bearer = userToken(t, h.c.Auth, "olga@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	issue := func(name string, perms ...string) *client {
		t.Helper()
		r := full.do("POST", "/tokens", map[string]any{"name": name, "expires_in_days": 30,
			"grants": []map[string]any{{"role": "operator", "domain": "*", "permissions": perms}}})
		expect(t, r, 201)
		var out struct {
			Secret string `json:"secret"`
		}
		r.json(t, &out)
		c := h.client()
		c.bearer = out.Secret
		return c
	}
	own := issue("own", "queue:write", "inbox:write", "inbox:read_own")
	blind := issue("blind", "queue:write", "inbox:write")

	type doc struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	file := func(c *client, body string) string {
		t.Helper()
		r := c.do("POST", base+"/inbox", map[string]any{"body": body})
		expect(t, r, 201)
		var d doc
		r.json(t, &d)
		return d.ID
	}
	mine, foreign, blindItem := file(own, "mine"), file(full, "foreign"), file(blind, "no read at all")
	tasks := func() int {
		t.Helper()
		r := full.do("GET", base+"/tasks", nil)
		expect(t, r, 200)
		var q struct {
			Tasks []doc `json:"tasks"`
		}
		r.json(t, &q)
		return len(q.Tasks)
	}
	create := func(c *client, item string) resp {
		return c.do("POST", base+"/tasks", map[string]any{"title": "from an item", "from_inbox_item": item})
	}

	unknown := create(own, "ibx_missing")
	expect(t, unknown, 404)
	for _, r := range []resp{create(own, foreign), create(blind, blindItem), create(blind, foreign)} {
		expect(t, r, 404)
		if problemDetail(t, r) != problemDetail(t, unknown) {
			t.Fatalf("refusal %s differs from unknown %s", r.body, unknown.body)
		}
	}
	if n := tasks(); n != 0 {
		t.Fatalf("%d tasks after refused requests", n)
	}
	for _, id := range []string{foreign, blindItem} {
		var d doc
		full.do("GET", base+"/inbox/"+id, nil).json(t, &d)
		if d.Status != "new" {
			t.Fatalf("item %s is %s after a refused request", id, d.Status)
		}
	}
	expect(t, create(own, mine), 201)
	expect(t, create(full, foreign), 201)
	if n := tasks(); n != 2 {
		t.Fatalf("%d tasks, want 2", n)
	}
}

func problemDetail(t *testing.T, r resp) string {
	t.Helper()
	var p struct {
		Title  string `json:"title"`
		Detail string `json:"detail"`
		Code   string `json:"code"`
	}
	r.json(t, &p)
	return p.Title + "|" + p.Detail + "|" + p.Code
}
