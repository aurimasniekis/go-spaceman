package app_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
)

// SM-LIMIT-007, SM-LIMIT-009, SM-LIMIT-011: only an administrator reserves a node's slots, with If-Match and never above
// the capacity; the node's view needs installation-wide read access, and a space's limits name no other space.
func TestAPINodeSlots(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	rootSecret, _, _ := h.c.Auth.IssueRootToken(ctx)
	root := h.client()
	root.bearer = rootSecret
	tokenFor := func(email, role, domain string) *client {
		expect(t, root.do("POST", "/users", map[string]any{"email": email, "display_name": role,
			"password": "correct horse battery staple", "grants": []map[string]string{{"role": role, "domain": domain}}}), 201)
		c := h.client()
		c.bearer = loginAndIssueToken(t, h, email, []map[string]string{{"role": role, "domain": domain}})
		return c
	}
	adm, op, viewer := tokenFor("ada@example.com", "admin", "*"), tokenFor("oli@example.com", "operator", "*"), tokenFor("bob@example.com", "viewer", "*")

	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	node := func(name string) *fleet.Node {
		t.Helper()
		e, err := h.c.Fleet.CreateNode(ctx, admin, fleet.CreateNodeInput{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return e.Node
	}
	n, other := node("build-1"), node("build-2")
	space := func(slug, nodeID string) string {
		t.Helper()
		sp, err := h.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: slug, Name: slug, NodeID: nodeID})
		if err != nil {
			t.Fatal(err)
		}
		return sp.ID
	}
	a, b, away := space("alpha", n.ID), space("beta", n.ID), space("gamma", other.ID)
	spaceViewer := tokenFor("sam@example.com", "viewer", a)
	four := int64(4)
	n, err := h.c.Fleet.SetNodeCapacity(ctx, admin, n.ID, n.Version, &four)
	if err != nil {
		t.Fatal(err)
	}

	path := "/nodes/" + n.ID + "/slots"
	match := func(v int64) string { return fmt.Sprintf(`"%d"`, v) }
	reserve := func(k int64) map[string]any { return map[string]any{"reserved_slots": k} }
	read := func(r resp) (s limits.NodeSlots) {
		t.Helper()
		expect(t, r, 200)
		r.json(t, &s)
		return s
	}

	s := read(viewer.do("GET", path, nil))
	if s.Capacity != 4 || s.Free != 4 || s.Version != n.Version || len(s.Spaces) != 0 {
		t.Fatalf("empty %+v", s)
	}
	expect(t, spaceViewer.do("GET", path, nil), 403)
	expect(t, viewer.do("PUT", path+"/"+a, reserve(1), "If-Match", match(s.Version)), 403)
	expect(t, op.do("PUT", path+"/"+a, reserve(1), "If-Match", match(s.Version)), 403)
	expect(t, adm.do("PUT", path+"/"+a, reserve(1)), 428)
	expect(t, adm.do("PUT", path+"/"+a, reserve(257), "If-Match", match(s.Version)), 422)
	expect(t, adm.do("PUT", path+"/"+a, reserve(-1), "If-Match", match(s.Version)), 422)
	expect(t, adm.do("PUT", path+"/"+a, reserve(5), "If-Match", match(s.Version)), 422) // above the capacity
	expect(t, adm.do("PUT", path+"/"+away, reserve(1), "If-Match", match(s.Version)), 409)

	s = read(adm.do("PUT", path+"/"+a, reserve(3), "If-Match", match(s.Version)))
	if s.Reserved != 3 || s.Free != 1 || s.ReservedTotal != 3 || len(s.Spaces) != 1 || s.Spaces[0].Slug != "alpha" || !s.Spaces[0].Counts {
		t.Fatalf("reserved %+v", s)
	}
	expect(t, adm.do("PUT", path+"/"+b, reserve(2), "If-Match", match(s.Version)), 422) // 5 of 4
	expect(t, adm.do("PUT", path+"/"+b, reserve(1), "If-Match", match(s.Version-1)), 409)
	s = read(adm.do("PUT", path+"/"+b, reserve(1), "If-Match", match(s.Version)))

	// The capacity drops below the reservations: they stay, and lowering one is still possible.
	two := int64(2)
	if n, err = h.c.Fleet.SetNodeCapacity(ctx, admin, n.ID, s.Version, &two); err != nil {
		t.Fatal(err)
	}
	s = read(adm.do("GET", path, nil))
	if s.ReservedTotal != 4 || s.Reserved != 2 || s.Free != 0 {
		t.Fatalf("below the reservations %+v", s)
	}
	expect(t, adm.do("PUT", path+"/"+b, reserve(2), "If-Match", match(s.Version)), 422)
	s = read(adm.do("PUT", path+"/"+a, reserve(2), "If-Match", match(s.Version)))

	// A space's own limits show its part and name nobody else.
	r := spaceViewer.do("GET", "/spaces/"+a+"/limits", nil)
	expect(t, r, 200)
	var eff limits.Effective
	r.json(t, &eff)
	if eff.NodeSlots == nil || eff.NodeSlots.Reserved != 2 || eff.NodeSlots.InUse != 0 || eff.NodeSlots.WaitingSince != nil {
		t.Fatalf("space view %+v", eff.NodeSlots)
	}
	if body := string(r.body); strings.Contains(body, b) || strings.Contains(body, "beta") {
		t.Fatalf("a space's limits name another space: %s", body)
	}

	s = read(adm.do("PUT", path+"/"+a, reserve(0), "If-Match", match(s.Version)))
	if len(s.Spaces) != 1 || s.ReservedTotal != 1 {
		t.Fatalf("removed %+v", s)
	}
	var audited int
	if err := h.c.Store.ReadDB().QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE action = 'node.slots_reserved' AND target_id = ?`, n.ID).
		Scan(&audited); err != nil {
		t.Fatal(err)
	}
	if audited != 4 {
		t.Fatalf("%d audit entries", audited)
	}
}
