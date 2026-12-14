package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
)

// Event wait operations over HTTP (ADR-0123 T4): the permission matrix (viewer, operator with run:control, another
// space's viewer, a token narrowed to run:read), the state and run filters, If-Match on cancel, and the three limit keys
// bounding what an agent may create.
func TestEventWaitsOverHTTP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	rootSecret, _, err := h.c.Auth.IssueRootToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	root := h.client()
	root.bearer = rootSecret
	en, _ := h.c.Fleet.CreateNode(ctx, admin, fleet.CreateNodeInput{Name: "node-a"})
	sp, err := h.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "alpha", Name: "Alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	other, err := h.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "beta", Name: "Beta", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	coverWaits(t, h.c, sp.ID)
	create := func(instance string, sha byte, timeout time.Duration) (*eventwaits.Created, error) {
		return h.c.EventWaits.Create(ctx, eventwaits.CreateInput{SpaceID: sp.ID, InstanceID: instance, RunID: "run_" + instance, RunKind: "worker",
			Actor: audit.Actor{Type: audit.ActorAgent, ID: "run_" + instance}, Timeout: timeout,
			Matcher: eventwaits.Matcher{Kind: eventwaits.KindWorkflowRun, Repository: "o/r", HeadSHA: waitSHA(sha)}})
	}
	first, err := create("ins_a", 'a', time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := create("ins_b", 'b', time.Hour); err != nil {
		t.Fatal(err)
	}
	w := first.Wait

	viewer := h.client()
	viewer.bearer = userToken(t, h.c.Auth, "vic@example.com", []auth.GrantInput{{Role: authz.RoleViewer, Domain: sp.ID}})
	operator := h.client()
	operator.bearer = userToken(t, h.c.Auth, "olga@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: sp.ID}})
	elsewhere := h.client()
	elsewhere.bearer = userToken(t, h.c.Auth, "eve@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: other.ID}})
	// A token narrowed to run:read in every space reads waits and cannot cancel them.
	full := h.client()
	full.bearer = userToken(t, h.c.Auth, "ada@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	r := full.do("POST", "/tokens", map[string]any{"name": "read-only", "expires_in_days": 30,
		"grants": []map[string]any{{"role": "operator", "domain": "*", "permissions": []string{"run:read"}}}})
	expect(t, r, 201)
	var issued struct {
		Secret string `json:"secret"`
	}
	r.json(t, &issued)
	scoped := h.client()
	scoped.bearer = issued.Secret

	base := "/spaces/" + sp.ID + "/event-waits"
	type list struct {
		Items []eventwaits.Wait `json:"items"`
	}
	for name, c := range map[string]*client{"viewer": viewer, "operator": operator, "scoped run:read": scoped, "root": root} {
		var l list
		r := c.do("GET", base, nil)
		expect(t, r, 200)
		r.json(t, &l)
		if len(l.Items) != 2 {
			t.Fatalf("%s: %d waits", name, len(l.Items))
		}
		r = c.do("GET", base+"/"+w.ID, nil)
		expect(t, r, 200)
		var got eventwaits.Wait
		r.json(t, &got)
		if got.ID != w.ID || got.State != eventwaits.StateOpen || r.header.Get("ETag") != `"1"` {
			t.Fatalf("%s: %+v etag %s", name, got, r.header.Get("ETag"))
		}
	}
	expect(t, elsewhere.do("GET", base, nil), 404)
	expect(t, elsewhere.do("GET", base+"/"+w.ID, nil), 404)
	expect(t, root.do("GET", "/spaces/"+other.ID+"/event-waits/"+w.ID, nil), 404) // a wait of another space is not found there

	// Filters.
	var l list
	root.do("GET", base+"?state=matched", nil).json(t, &l)
	if len(l.Items) != 0 {
		t.Fatalf("matched: %d", len(l.Items))
	}
	root.do("GET", base+"?state=open&run_id=run_ins_a", nil).json(t, &l)
	if len(l.Items) != 1 || l.Items[0].ID != w.ID {
		t.Fatalf("by run: %+v", l.Items)
	}
	expect(t, root.do("GET", base+"?state=bogus", nil), 422)

	// Cancel: run:control only; a stale If-Match is refused and changes nothing.
	cancel := base + "/" + w.ID + "/cancel"
	expect(t, viewer.do("POST", cancel, nil), 403)
	if st := scoped.do("POST", cancel, nil).status; st != 403 && st != 404 { // refused either way: a token narrowed to run:read cannot cancel
		t.Fatalf("narrowed token cancel: %d", st)
	}
	expect(t, elsewhere.do("POST", cancel, nil), 404)
	if r := operator.do("POST", cancel, nil, "If-Match", `"7"`); r.status != 409 && r.status != 412 {
		t.Fatalf("stale If-Match: %d %s", r.status, r.body)
	}
	if got, _ := h.c.EventWaits.Get(ctx, sp.ID, w.ID); !got.Open() {
		t.Fatalf("a refused cancel changed the wait: %+v", got)
	}
	r = operator.do("POST", cancel, nil, "If-Match", `"1"`)
	expect(t, r, 200)
	var done eventwaits.Wait
	r.json(t, &done)
	if done.State != eventwaits.StateCancelled || done.Version != 2 || r.header.Get("ETag") != `"2"` {
		t.Fatalf("cancelled %+v", done)
	}
	if r := operator.do("POST", cancel, nil); r.status != 409 && r.status != 412 {
		t.Fatalf("second cancel: %d %s", r.status, r.body)
	}
	// Without If-Match a cancel applies to the wait as it is.
	var open list
	root.do("GET", base+"?state=open", nil).json(t, &open)
	if len(open.Items) != 1 {
		t.Fatalf("open: %d", len(open.Items))
	}
	expect(t, operator.do("POST", base+"/"+open.Items[0].ID+"/cancel", nil), 200)
	expect(t, root.do("GET", base+"/ewt_00000000000000000000000000", nil), 404)

	// The limit keys: bounds are validated, and the space values bound new waits.
	limitsPath := "/spaces/" + sp.ID + "/limits"
	put := func(version string, values map[string]int64) resp {
		if version == "" {
			return root.do("PUT", limitsPath, map[string]any{"values": values})
		}
		return root.do("PUT", limitsPath, map[string]any{"values": values}, "If-Match", version)
	}
	for _, bad := range []map[string]int64{{limits.EventWaitMaxMinutes: 0}, {limits.EventWaitMaxMinutes: 10081}, {limits.EventWaitsPerInstance: 101}, {limits.EventWaitsPerSpace: 0}, {limits.EventWaitsPerSpace: 1001}} {
		if r := put("", bad); r.status != 422 {
			t.Fatalf("%v: %d %s", bad, r.status, r.body)
		}
	}
	expect(t, put("", map[string]int64{limits.EventWaitMaxMinutes: 30, limits.EventWaitsPerInstance: 1, limits.EventWaitsPerSpace: 2}), 200)
	if _, err := create("ins_c", 'c', time.Hour); err == nil {
		t.Fatal("a timeout above event_wait_max_minutes was accepted")
	}
	if _, err := create("ins_c", 'c', 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := create("ins_c", 'd', 20*time.Minute); err == nil {
		t.Fatal("a second open wait of the instance passed event_waits_per_instance 1")
	}
	if _, err := create("ins_d", 'd', 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := create("ins_e", 'e', 20*time.Minute); err == nil {
		t.Fatal("a third open wait of the space passed event_waits_per_space 2")
	}
	var defs struct{ Items []limits.Def }
	root.do("GET", "/limits/definitions", nil).json(t, &defs)
	found := 0
	for _, d := range defs.Items {
		if d.Key == limits.EventWaitMaxMinutes || d.Key == limits.EventWaitsPerInstance || d.Key == limits.EventWaitsPerSpace {
			found++
			if !d.Overridable || d.Min < 1 {
				t.Fatalf("definition %+v", d)
			}
		}
	}
	if found != 3 {
		t.Fatalf("%d event wait limit definitions", found)
	}
}
