package agenttools

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// The paging guarantee, checked as a property: whatever happens between two pages (rows moved in the order, inserted
// with ids below or above the cursor, deleted, moved in and out of a filter), a row that is in the list at every point
// of the walk is returned exactly once, no row is returned twice, and every row returned was in the list when its page
// was read.

// walkChecker records what a walk saw: the rows of each observation of the list, and the rows returned.
type walkChecker struct {
	t        *testing.T
	stayed   map[string]bool // in the list at every observation so far (nil before the first)
	returned map[string]int
}

func newWalkChecker(t *testing.T) *walkChecker {
	return &walkChecker{t: t, returned: map[string]int{}}
}

// observe records the list's membership at one point of the walk.
func (w *walkChecker) observe(members []string) {
	in := map[string]bool{}
	for _, id := range members {
		in[id] = true
	}
	if w.stayed == nil {
		w.stayed = in
		return
	}
	for id := range w.stayed {
		if !in[id] {
			delete(w.stayed, id)
		}
	}
}

// page records one page, read while members were the list.
func (w *walkChecker) page(members, got []string) {
	w.t.Helper()
	for _, id := range got {
		if !slices.Contains(members, id) {
			w.t.Fatalf("%s returned but not in the list", id)
		}
		w.returned[id]++
		if w.returned[id] == 2 {
			w.t.Errorf("%s returned twice", id)
		}
	}
}

func (w *walkChecker) done() {
	w.t.Helper()
	for id := range w.stayed {
		if w.returned[id] == 0 {
			w.t.Errorf("%s stayed in the list for the whole walk but was skipped", id)
		}
	}
}

// pagingRow is a row of the model list: an immutable id and creation stamp, and a place in the order (a dense
// position, as tasks have) and a status that change.
type pagingRow struct {
	ID       string `json:"id"`
	Created  int64  `json:"created"`
	Position int64  `json:"position"`
	Status   string `json:"status"`
}

type pagingModel struct {
	rnd   *rand.Rand
	order []*pagingRow // the list's own order; Position is the 1-based place in it
	stamp int64
}

func (m *pagingModel) renumber() {
	for i, r := range m.order {
		r.Position = int64(i + 1)
	}
}

func (m *pagingModel) newID() string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	b := make([]byte, 6)
	for i := range b {
		b[i] = letters[m.rnd.IntN(len(letters))]
	}
	return string(b)
}

func (m *pagingModel) insert() {
	m.stamp++
	r := &pagingRow{ID: m.newID(), Created: m.stamp, Status: []string{"ready", "backlog"}[m.rnd.IntN(2)]}
	at := m.rnd.IntN(len(m.order) + 1)
	m.order = slices.Insert(m.order, at, r)
	m.renumber()
}

// mutate applies one random change: a move, an insert (its id falls anywhere relative to the cursor), a delete or a
// status change.
func (m *pagingModel) mutate() {
	if len(m.order) == 0 {
		m.insert()
		return
	}
	i := m.rnd.IntN(len(m.order))
	switch m.rnd.IntN(4) {
	case 0: // move one row to another place: every row between the two places changes position
		r := m.order[i]
		m.order = slices.Delete(m.order, i, i+1)
		m.order = slices.Insert(m.order, m.rnd.IntN(len(m.order)+1), r)
	case 1:
		m.insert()
	case 2:
		m.order = slices.Delete(m.order, i, i+1)
	case 3:
		if m.order[i].Status == "ready" {
			m.order[i].Status = "backlog"
		} else {
			m.order[i].Status = "ready"
		}
	}
	m.renumber()
}

// rows is the list as a tool would load it: the rows that pass the filter (status "" is every row).
func (m *pagingModel) rows(status string) ([]pagingRow, []string) {
	var out []pagingRow
	var ids []string
	for _, r := range m.order {
		if status == "" || r.Status == status {
			out = append(out, *r)
			ids = append(ids, r.ID)
		}
	}
	return out, ids
}

func TestListPagingGuaranteeUnderRandomChanges(t *testing.T) {
	t.Parallel()
	specs := map[string]ListSpec{
		"by id":             {Scope: "s"},
		"newest first":      {Scope: "s", Desc: true, Sort: func(m map[string]any) string { return NumKey(Int(m, "created")) }},
		"by creation, asc":  {Scope: "s", Sort: func(m map[string]any) string { return NumKey(Int(m, "created")) }},
		"by id, descending": {Scope: "s", Desc: true},
	}
	for name, spec := range specs {
		for _, status := range []string{"", "ready"} {
			for seed := range uint64(200) {
				t.Run(fmt.Sprintf("%s/%q/%d", name, status, seed), func(t *testing.T) {
					m := &pagingModel{rnd: rand.New(rand.NewPCG(seed, 7))}
					for range 5 + m.rnd.IntN(30) {
						m.insert()
					}
					w := newWalkChecker(t)
					pg := Paging{Limit: 1 + m.rnd.IntN(6)}
					for pages := 0; ; pages++ {
						if pages > 200 {
							t.Fatal("paging does not end")
						}
						items, members := m.rows(status)
						w.observe(members)
						res, err := List(spec, pg, Select{View: ViewFull}, items)
						must(t, err)
						w.page(members, ids(t, res))
						next, more := res["next_cursor"].(string)
						if !more {
							break
						}
						pg.Cursor = next
						for range m.rnd.IntN(4) { // changes between two pages, each observed
							m.mutate()
							_, members := m.rows(status)
							w.observe(members)
						}
					}
					w.done()
				})
			}
		}
	}
}

// A cursor never depends on the row it was cut after: with that row gone, moved or re-filtered, the next page is the
// same.
func TestListCursorIsPureKeyset(t *testing.T) {
	t.Parallel()
	spec := ListSpec{Scope: "s"}
	items := testRows(6)
	res, err := List(spec, Paging{Limit: 2}, Select{}, items)
	must(t, err)
	cur := res["next_cursor"].(string) // after r01
	for name, l := range map[string][]testRow{"unchanged": items, "cursor row gone": remove(items, "r01"), "rows before gone": remove(items, "r00", "r01")} {
		res, err := List(spec, Paging{Limit: 2, Cursor: cur}, Select{}, l)
		must(t, err)
		if got := fmt.Sprint(ids(t, res)); got != "[r02 r03]" {
			t.Fatalf("%s: %s", name, got)
		}
	}
}

// tasksMembers is what spaceman_tasks_list lists with this status filter (every unfinished task when status is "").
func tasksMembers(t *testing.T, f *fx, status string) []string {
	t.Helper()
	l, _, err := f.d.Queue.List(f.ctx, "spc_a")
	must(t, err)
	var out []string
	for _, x := range l {
		finished := x.Status == queue.Done || x.Status == "failed" || x.Status == "cancelled"
		if (status == "" && !finished) || (status != "" && x.Status == status) {
			out = append(out, x.ID)
		}
	}
	return out
}

// spaceman_tasks_list against the real queue: tasks moved up and down (including ones with lower ids than the last
// row of the page, which shifts every position in between), tasks created, cancelled and moved between backlog and
// ready between two pages. No task that stays listed is skipped or repeated.
func TestTasksListPagingGuaranteeUnderQueueChanges(t *testing.T) {
	// Serial: each case has its own store, and parallel stores trip the write-lock timing check (HP-DB-004) under load.
	for seed := range uint64(4) {
		for _, status := range []string{"", "ready"} {
			t.Run(fmt.Sprintf("%d/%q", seed, status), func(t *testing.T) {
				f := newFx(t)
				rnd := rand.New(rand.NewPCG(seed, 11))
				create := func() {
					args := map[string]any{"title": fmt.Sprintf("T%d", rnd.Int()), "ready": rnd.IntN(3) > 0}
					if all := tasksMembers(t, f, ""); len(all) > 0 && rnd.IntN(4) == 0 {
						args["parent_id"] = all[rnd.IntN(len(all))]
					}
					must(t, f.call(f.ctrl, "spaceman_task_create", args, nil))
				}
				for range 14 {
					create()
				}
				mutate := func() {
					all := tasksMembers(t, f, "")
					if len(all) == 0 {
						create()
						return
					}
					id := all[rnd.IntN(len(all))]
					switch rnd.IntN(5) {
					case 0, 1: // move: to the top, the bottom, or before or after another task
						in := queue.MoveInput{To: []string{"top", "bottom"}[rnd.IntN(2)]}
						if other := all[rnd.IntN(len(all))]; rnd.IntN(2) == 0 && other != id {
							in = queue.MoveInput{BeforeID: other}
						}
						_, _ = f.d.Queue.Move(f.ctx, audit.System, "spc_a", id, 0, in) // not a sibling: refused, nothing changes
					case 2:
						create()
					case 3: // leaves the list
						_ = f.call(f.ctrl, "spaceman_task_set_status", map[string]any{"task_id": id, "status": "cancelled", "reason": "test"}, nil)
					case 4: // in and out of the ready filter
						_ = f.call(f.ctrl, "spaceman_task_set_status", map[string]any{"task_id": id, "status": []string{"ready", "backlog"}[rnd.IntN(2)], "reason": "test"}, nil)
					}
				}
				w := newWalkChecker(t)
				args := map[string]any{"limit": 1 + rnd.IntN(4)}
				if status != "" {
					args["status"] = status
				}
				for pages := 0; ; pages++ {
					if pages > 100 {
						t.Fatal("paging does not end")
					}
					members := tasksMembers(t, f, status)
					w.observe(members)
					var p struct {
						Tasks      []map[string]any `json:"tasks"`
						NextCursor string           `json:"next_cursor"`
					}
					must(t, f.call(f.ctrl, "spaceman_tasks_list", args, &p))
					var got []string
					for _, x := range p.Tasks {
						got = append(got, x["id"].(string))
					}
					w.page(members, got)
					if p.NextCursor == "" {
						break
					}
					args["cursor"] = p.NextCursor
					for range rnd.IntN(4) {
						mutate()
						w.observe(tasksMembers(t, f, status))
					}
				}
				w.done()
			})
		}
	}
}

// spaceman_human_list: actions answered, withdrawn and asked between two pages, with and without pending.
func TestHumanListPagingGuaranteeUnderAnswers(t *testing.T) {
	for seed := range uint64(4) {
		for _, pending := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%t", seed, pending), func(t *testing.T) {
				f := newFx(t)
				rnd := rand.New(rand.NewPCG(seed, 13))
				ask := func() {
					must(t, f.call(f.wrk, "spaceman_human_ask", map[string]any{"type": "question", "title": fmt.Sprintf("Q%d", rnd.Int())}, nil))
				}
				members := func() []string {
					l, err := f.d.Human.List(context.Background(), "spc_a", human.ListFilter{Pending: pending})
					must(t, err)
					var out []string
					for _, a := range l {
						if a.RequesterRun == f.wrk.RunID {
							out = append(out, a.ID)
						}
					}
					return out
				}
				for range 10 {
					ask()
				}
				w := newWalkChecker(t)
				args := map[string]any{"limit": 1 + rnd.IntN(3), "pending": pending}
				for pages := 0; ; pages++ {
					if pages > 100 {
						t.Fatal("paging does not end")
					}
					m := members()
					w.observe(m)
					var p struct {
						Actions    []map[string]any `json:"actions"`
						NextCursor string           `json:"next_cursor"`
					}
					must(t, f.call(f.wrk, "spaceman_human_list", args, &p))
					var got []string
					for _, x := range p.Actions {
						got = append(got, x["id"].(string))
					}
					w.page(m, got)
					if p.NextCursor == "" {
						break
					}
					args["cursor"] = p.NextCursor
					for range rnd.IntN(3) {
						all := members()
						switch {
						case len(all) == 0 || rnd.IntN(3) == 0:
							ask()
						case rnd.IntN(2) == 0:
							_, _ = f.d.Human.Respond(f.ctx, audit.System, "spc_a", all[rnd.IntN(len(all))], 0, human.RespondInput{Outcome: "answered", Response: human.Response{Answer: "yes"}})
						default:
							_ = f.call(f.wrk, "spaceman_human_cancel", map[string]any{"action_id": all[rnd.IntN(len(all))]}, nil)
						}
						w.observe(members())
					}
				}
				w.done()
			})
		}
	}
}
