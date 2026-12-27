package app_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// The run list is walked to its oldest run with next_cursor (GET /spaces/{id}/runs). The first page is the newest runs
// with every older live one on top; no later page returns those again, also when one ends during the walk, and a run
// launched during the walk is not part of it. Runs of one microsecond are split by their IDs.
func TestListRunsWalk(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	secret, _, _ := h.c.Auth.IssueRootToken(ctx)
	root := h.client()
	root.bearer = secret
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, err := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: "alpha", Name: "Alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if err := h.c.Store.W().TxNamed(ctx, "test.seed", func(tx *store.Tx) error {
			_, err := tx.SQL.ExecContext(ctx, q, args...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed := func(id, observed string, at int) {
		t.Helper()
		exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at,
			created_by, updated_at) VALUES (?, ?, ?, 1, 'worker', 'dev', 'claude-code', ?, 'running', ?, '{}', ?, 't', 0)`,
			id, sp.ID, en.Node.ID, "ins_"+id, observed, at)
	}
	// run_00 is the oldest. 00 and 03 are live, older than the first page; 05 and 06 share their creation time.
	for i := range 12 {
		observed, at := "exited", 1000+i
		if i == 0 || i == 3 {
			observed = "running"
		}
		if i == 6 {
			at = 1005
		}
		seed(fmt.Sprintf("run_%02d", i), observed, at)
	}
	page := func(limit int, cursor string) (ids []string, next string) {
		t.Helper()
		var body struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			NextCursor string `json:"next_cursor"`
		}
		r := root.do("GET", fmt.Sprintf("/spaces/%s/runs?limit=%d&cursor=%s", sp.ID, limit, cursor), nil)
		expect(t, r, 200)
		r.json(t, &body)
		for _, it := range body.Items {
			ids = append(ids, it.ID)
		}
		return ids, body.NextCursor
	}
	first, cursor := page(4, "")
	if want := []string{"run_11", "run_10", "run_09", "run_08", "run_03", "run_00"}; !slices.Equal(first, want) || cursor == "" {
		t.Fatalf("first page %v, want %v", first, want)
	}
	// Between the pages: a live run already listed ends, and a run is launched.
	exec(`UPDATE runs SET observed = 'exited' WHERE id = 'run_03'`)
	seed("run_99", "running", 2000)
	var later [][]string
	for cursor != "" {
		var ids []string
		ids, cursor = page(3, cursor)
		later = append(later, ids)
		if len(later) > 5 {
			t.Fatalf("the walk does not end: %v", later)
		}
	}
	want := [][]string{{"run_07", "run_06", "run_05"}, {"run_04", "run_02", "run_01"}}
	if fmt.Sprint(later) != fmt.Sprint(want) {
		t.Fatalf("later pages %v, want %v", later, want)
	}
	// A page boundary between two runs of one creation time.
	_, c := page(6, "") // run_99, run_11 .. run_07
	ids, c := page(1, c)
	rest, _ := page(1, c)
	if !slices.Equal(ids, []string{"run_06"}) || !slices.Equal(rest, []string{"run_05"}) {
		t.Fatalf("runs of one creation time: %v then %v", ids, rest)
	}
	// Without more runs there is no cursor; a made-up one is refused.
	if all, next := page(500, ""); len(all) != 13 || next != "" {
		t.Fatalf("all runs %v, next %q", all, next)
	}
	expect(t, root.do("GET", "/spaces/"+sp.ID+"/runs?cursor=nonsense", nil), 422)
}
