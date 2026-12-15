package human

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// createFinal creates an action (asked by an operator: agents are limited per run) and cancels it, so it is a final one.
func (f *fx) createFinal(title string) string {
	f.t.Helper()
	a := f.create(CreateInput{Type: TypeTodo, Title: title, Requester: Requester{Kind: "operator", ID: "usr_a"}})
	_, err := f.svc.Cancel(f.ctx, op, "spc_a", a.ID, a.Version, "")
	must(f.t, err)
	return a.ID
}

// Beyond the 200-row default cap the listing keeps the newest final actions (after the pending ones), reports that it is
// capped, and an unlimited listing keeps them all.
func TestListKeepsNewestFinalActionsBeyondTheCap(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	var open []string
	for i := range 3 {
		open = append(open, f.create(CreateInput{Type: TypeTodo, Title: fmt.Sprintf("open%d", i)}).ID)
	}
	var finals []string
	for range 230 {
		f.clk.Advance(time.Second)
		finals = append(finals, f.createFinal("done"))
	}
	l, capped, err := f.svc.ListCapped(f.ctx, "spc_a", ListFilter{})
	must(t, err)
	if !capped || len(l) != 200 {
		t.Fatalf("capped = %v, rows = %d; want capped with 200 rows", capped, len(l))
	}
	for i, id := range open {
		if l[i].ID != id {
			t.Fatalf("row %d = %s, want the pending action %s first", i, l[i].ID, id)
		}
	}
	for i := range 200 - len(open) {
		if want := finals[len(finals)-1-i]; l[len(open)+i].ID != want {
			t.Fatalf("final row %d = %s, want the %d-th newest %s", i, l[len(open)+i].ID, i, want)
		}
	}
	all, capped, err := f.svc.ListCapped(f.ctx, "spc_a", ListFilter{Limit: 500})
	must(t, err)
	if capped || len(all) != len(open)+len(finals) {
		t.Fatalf("unlimited: capped = %v, rows = %d; want all %d uncapped", capped, len(all), len(open)+len(finals))
	}
}

// Final actions created at the same instant are ordered by id, newest id first, so the cut is deterministic.
func TestListBreaksCreationTiesByIDNewestFirst(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	var ids []string
	for range 230 {
		ids = append(ids, f.createFinal("same"))
	}
	l, capped, err := f.svc.ListCapped(f.ctx, "spc_a", ListFilter{})
	must(t, err)
	want := slices.Clone(ids)
	slices.Sort(want)
	slices.Reverse(want)
	if !capped || len(l) != 200 {
		t.Fatalf("capped = %v, rows = %d; want capped with 200 rows", capped, len(l))
	}
	for i := range l {
		if l[i].ID != want[i] {
			t.Fatalf("row %d = %s, want %s (id descending among equal creation times)", i, l[i].ID, want[i])
		}
	}
}
