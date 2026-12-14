package agenttools

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

type testRow struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"`
	N     int64  `json:"n"`
	Note  string `json:"note,omitempty"`
}

func testRows(n int) []testRow {
	out := make([]testRow, n)
	for i := range out {
		out[i] = testRow{ID: fmt.Sprintf("r%02d", i), Title: fmt.Sprintf("title %d", i), Body: strings.Repeat("long text ", 50), N: 9007199254740993 + int64(i)}
	}
	return out
}

func ids(t *testing.T, res map[string]any) []string {
	t.Helper()
	var out []string
	for _, x := range res["items"].([]any) {
		out = append(out, x.(map[string]any)["id"].(string))
	}
	return out
}

func TestListPagesInStableOrderAndEndsWithoutCursor(t *testing.T) {
	t.Parallel()
	spec := ListSpec{Summary: []string{"id", "title"}, Scope: "s"}
	items := testRows(7)
	var all []string
	pg := Paging{Limit: 3}
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("paging does not end")
		}
		res, err := List(spec, pg, Select{}, items)
		must(t, err)
		if res["total"] != 7 || res["view"] != ViewSummary {
			t.Fatalf("page %d: %v", pages, res)
		}
		all = append(all, ids(t, res)...)
		next, more := res["next_cursor"].(string)
		if !more {
			if pages != 2 {
				t.Fatalf("last page at %d, want 2", pages)
			}
			break
		}
		pg.Cursor = next
	}
	if strings.Join(all, ",") != "r00,r01,r02,r03,r04,r05,r06" {
		t.Fatalf("order %v", all)
	}
	// A page that ends exactly at the end has no cursor; an empty list is an empty array, not null.
	res, err := List(spec, Paging{Limit: 7}, Select{}, items)
	must(t, err)
	if _, ok := res["next_cursor"]; ok {
		t.Fatalf("cursor on the last page: %v", res)
	}
	res, err = List(spec, Paging{}, Select{}, []testRow(nil))
	must(t, err)
	if b, _ := json.Marshal(res); !strings.Contains(string(b), `"items":[]`) {
		t.Fatalf("empty list %s", b)
	}
}

func TestListLimitDefaultsAndBounds(t *testing.T) {
	t.Parallel()
	spec := ListSpec{Summary: []string{"id"}}
	res, err := List(spec, Paging{}, Select{}, testRows(150))
	must(t, err)
	if n := len(ids(t, res)); n != DefaultPageSize {
		t.Fatalf("default page %d", n)
	}
	res, err = List(spec, Paging{Limit: 1000}, Select{}, testRows(150))
	must(t, err)
	if n := len(ids(t, res)); n != MaxPageSize {
		t.Fatalf("capped page %d", n)
	}
	_, err = List(spec, Paging{Limit: -1}, Select{}, testRows(1))
	code(t, err, apperr.CodeInvalid)
}

func TestListRefusesBadAndForeignCursors(t *testing.T) {
	t.Parallel()
	items := testRows(10)
	res, err := List(ListSpec{Scope: "a"}, Paging{Limit: 2}, Select{}, items)
	must(t, err)
	cur := res["next_cursor"].(string)
	for _, bad := range []string{"not-a-cursor", "e30", cur + "x", encodePageCursor("r01", "r01", "other")} {
		_, err := List(ListSpec{Scope: "a"}, Paging{Cursor: bad}, Select{}, items)
		code(t, err, apperr.CodeInvalid)
	}
	// The same cursor with other filters (or in another space or tool: both are part of the scope) is refused too.
	_, err = List(ListSpec{Scope: "b"}, Paging{Cursor: cur}, Select{}, items)
	code(t, err, apperr.CodeInvalid)
	// A cursor whose row sorts after every row is an empty last page.
	res, err = List(ListSpec{Scope: "a"}, Paging{Cursor: encodePageCursor("zzz", "zzz", "a")}, Select{}, items)
	must(t, err)
	if len(ids(t, res)) != 0 {
		t.Fatalf("past the end: %v", res)
	}
}

// walk pages through a list with limit 3, calling between(pageIndex) after each page so a test can change the list.
func walk(t *testing.T, spec ListSpec, items *[]testRow, between func(page int, got []string)) []string {
	t.Helper()
	var all []string
	pg := Paging{Limit: 3}
	for page := 0; page < 20; page++ {
		res, err := List(spec, pg, Select{}, *items)
		must(t, err)
		got := ids(t, res)
		all = append(all, got...)
		if between != nil {
			between(page, got)
		}
		next, more := res["next_cursor"].(string)
		if !more {
			return all
		}
		pg.Cursor = next
	}
	t.Fatal("paging does not end")
	return nil
}

func remove(items []testRow, drop ...string) []testRow {
	var out []testRow
	for _, x := range items {
		if !slices.Contains(drop, x.ID) {
			out = append(out, x)
		}
	}
	return out
}

// Rows that leave the list between two pages (acknowledged, deleted, moved out of a filter) are not skipped over.
func TestListCursorSurvivesRowsLeaving(t *testing.T) {
	t.Parallel()
	spec := ListSpec{Scope: "s"}
	items := testRows(10)
	got := walk(t, spec, &items, func(page int, got []string) {
		if page == 0 { // the whole first page leaves, as when its messages are acknowledged
			items = remove(items, got...)
		}
	})
	if strings.Join(got, ",") != "r00,r01,r02,r03,r04,r05,r06,r07,r08,r09" {
		t.Fatalf("saw %v", got)
	}
	// The anchor row itself, and the next row, leave: the walk goes on at the first row after the anchor's place.
	items = testRows(10)
	got = walk(t, spec, &items, func(page int, got []string) {
		if page == 0 {
			items = remove(items, "r02", "r03")
		}
	})
	if strings.Join(got, ",") != "r00,r01,r02,r04,r05,r06,r07,r08,r09" {
		t.Fatalf("saw %v", got)
	}
	// Rows added after the anchor show up; rows added before it are not repeated.
	items = testRows(10)
	got = walk(t, spec, &items, func(page int, got []string) {
		if page == 0 {
			items = append([]testRow{{ID: "a00"}, {ID: "a01"}}, items...)
			items = append(items, testRow{ID: "z99"})
		}
	})
	if strings.Join(got, ",") != "r00,r01,r02,r03,r04,r05,r06,r07,r08,r09,z99" {
		t.Fatalf("saw %v", got)
	}
}

// A newest-first list keeps its place when rows are inserted at the head.
func TestListCursorSurvivesInsertAtHead(t *testing.T) {
	t.Parallel()
	spec := ListSpec{Scope: "s", Desc: true}
	items := testRows(9)
	got := walk(t, spec, &items, func(page int, got []string) {
		if page == 0 {
			items = append(items, testRow{ID: "r10"}, testRow{ID: "r11"})
		}
	})
	if strings.Join(got, ",") != "r08,r07,r06,r05,r04,r03,r02,r01,r00" {
		t.Fatalf("saw %v", got)
	}
}

// A custom sort key orders the rows and survives the anchor leaving (a task moved out of the filtered status).
func TestListCursorUsesTheSortKey(t *testing.T) {
	t.Parallel()
	spec := ListSpec{Scope: "s", Sort: func(m map[string]any) string { return NumKey(Int(m, "n")) }}
	items := []testRow{{ID: "a", N: 5}, {ID: "b", N: 1}, {ID: "c", N: 4}, {ID: "d", N: 2}, {ID: "e", N: 3}}
	got := walk(t, spec, &items, func(page int, got []string) {
		if page == 0 {
			items = remove(items, "e") // the anchor (the third by n) leaves
		}
	})
	if strings.Join(got, ",") != "b,d,e,c,a" {
		t.Fatalf("saw %v", got)
	}
}

func TestListFieldSelection(t *testing.T) {
	t.Parallel()
	spec := ListSpec{Summary: []string{"id", "title"}}
	row := func(sel Select) map[string]any {
		t.Helper()
		res, err := List(spec, Paging{Limit: 1}, sel, testRows(2))
		must(t, err)
		return res["items"].([]any)[0].(map[string]any)
	}
	if r := row(Select{}); len(r) != 2 || r["body"] != nil {
		t.Fatalf("summary row %v", r)
	}
	if r := row(Select{View: ViewFull}); len(r) != 4 || r["body"] == nil {
		t.Fatalf("full row %v", r)
	}
	// fields overrides the view, the id is always kept, and numbers stay exact.
	r := row(Select{View: ViewFull, Fields: []string{"n"}})
	if len(r) != 2 || r["id"] != "r00" || fmt.Sprint(r["n"]) != "9007199254740993" {
		t.Fatalf("fields row %v", r)
	}
	// A field the rows never carry is refused with the names that are available; so is a bad view.
	_, err := List(spec, Paging{}, Select{Fields: []string{"title", "nope"}}, testRows(2))
	code(t, err, apperr.CodeInvalid)
	if !strings.Contains(err.Error(), "nope") || !strings.Contains(err.Error(), "body") {
		t.Fatalf("message %v", err)
	}
	_, err = List(spec, Paging{}, Select{View: "wide"}, testRows(2))
	code(t, err, apperr.CodeInvalid)
	// A field of the type is accepted when no row carries it (an omitempty field, or an empty list), and comes back absent.
	for _, items := range [][]testRow{{}, {{ID: "x"}}} {
		res, err := List(spec, Paging{}, Select{Fields: []string{"title", "note", "body"}}, items)
		must(t, err)
		for _, r := range res["items"].([]any) {
			if _, has := r.(map[string]any)["note"]; has {
				t.Fatalf("an empty field is present: %v", r)
			}
		}
	}
	if _, err := Narrow([]string{"note"}, testRow{ID: "x"}); err != nil {
		t.Fatalf("a known empty field on a get: %v", err)
	}
	// Names come from the json tags, including embedded structs; "-" fields and unexported ones are not fields.
	names := fieldNames(reflect.TypeOf([]*wrapped{}))
	for _, n := range []string{"id", "note", "extra", "Plain"} {
		if !names[n] {
			t.Fatalf("missing %s in %v", n, names)
		}
	}
	for _, n := range []string{"hidden", "_", "-"} {
		if names[n] {
			t.Fatalf("%s is not a field: %v", n, names)
		}
	}
}

type wrapped struct {
	testRow
	Extra  string `json:"extra,omitempty"`
	Hidden string `json:"-"`
	Plain  string
	_      string
}

func TestAckAndNarrow(t *testing.T) {
	t.Parallel()
	v := testRows(1)[0]
	got, err := Ack(Select{}, []string{"title"}, v)
	must(t, err)
	if m := got.(map[string]any); len(m) != 2 || m["id"] != "r00" || m["title"] != "title 0" {
		t.Fatalf("ack %v", m)
	}
	if got, err := Ack(Select{View: ViewFull}, []string{"title"}, v); err != nil || got.(testRow).Body == "" {
		t.Fatalf("full ack %v %v", got, err)
	}
	got, err = Ack(Select{Fields: []string{"body"}}, []string{"title"}, v)
	must(t, err)
	if m := got.(map[string]any); len(m) != 2 || m["body"] == nil {
		t.Fatalf("fields ack %v", m)
	}
	_, err = Ack(Select{Fields: []string{"nope"}}, []string{"title"}, v)
	code(t, err, apperr.CodeInvalid)
	if got, err := Narrow(nil, v); err != nil || got.(testRow).ID != "r00" {
		t.Fatalf("whole object %v %v", got, err)
	}
	got, err = Narrow([]string{"title"}, v)
	must(t, err)
	if m := got.(map[string]any); len(m) != 2 {
		t.Fatalf("narrow %v", m)
	}
}

// seedLong adds n tasks and n inbox items with long text, the way a busy space has them.
func seedLong(t *testing.T, f *fx, n int) {
	t.Helper()
	long := strings.Repeat("Markdown text that goes on and on. ", 40)
	for i := range n {
		must(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"title": fmt.Sprintf("Task %02d", i), "objective": long, "acceptance": long, "ready": i%2 == 0}, nil))
		must(t, f.call(f.wrk, "spaceman_inbox_add", map[string]any{"title": fmt.Sprintf("Item %02d", i), "body": long}, nil))
	}
}

func rawCall(t *testing.T, f *fx, tool string, args map[string]any) []byte {
	t.Helper()
	b, _ := json.Marshal(args)
	raw, err := f.r.Dispatch(f.ctx, f.ctrl, tool, b)
	must(t, err)
	return raw
}

// A list tool returns one compact page by default, pages with next_cursor and refuses what it cannot honour.
func TestTasksListPagesFiltersAndShrinks(t *testing.T) {
	f := newFx(t)
	seedLong(t, f, 30)
	type page struct {
		Tasks      []map[string]any `json:"tasks"`
		Total      int              `json:"total"`
		NextCursor string           `json:"next_cursor"`
	}
	var first, second page
	must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"limit": 20}, &first))
	if len(first.Tasks) != 20 || first.Total != 30 || first.NextCursor == "" || first.Tasks[0]["title"] != "Task 00" {
		t.Fatalf("first page %d of %d, cursor %q", len(first.Tasks), first.Total, first.NextCursor)
	}
	if _, has := first.Tasks[0]["objective"]; has {
		t.Fatalf("a summary row carries the objective: %v", first.Tasks[0])
	}
	must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"limit": 20, "cursor": first.NextCursor}, &second))
	if len(second.Tasks) != 10 || second.NextCursor != "" || second.Tasks[0]["title"] != "Task 20" {
		t.Fatalf("last page %d, cursor %q", len(second.Tasks), second.NextCursor)
	}
	// The same cursor with another filter, and a made-up cursor, are refused.
	code(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"cursor": first.NextCursor, "status": "ready"}, nil), apperr.CodeInvalid)
	code(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"cursor": "junk"}, nil), apperr.CodeInvalid)
	code(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"fields": []string{"nope"}}, nil), apperr.CodeInvalid)
	code(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"view": "everything"}, nil), apperr.CodeInvalid)
	var ready page
	must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"status": "ready", "limit": 100}, &ready))
	if ready.Total != 15 || ready.NextCursor != "" {
		t.Fatalf("ready tasks %d", ready.Total)
	}
	code(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"status": "in_review"}, nil), apperr.CodeInvalid)
	// A field of the task that no listed task has set is not an error: it comes back absent.
	var noResult page
	must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"fields": []string{"result"}, "limit": 2}, &noResult))
	if len(noResult.Tasks) != 2 || noResult.Tasks[0]["result"] != nil {
		t.Fatalf("result field %v", noResult.Tasks)
	}
	must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"fields": []string{"objective"}, "status": "failed"}, nil)) // empty list
	must(t, f.call(f.ctrl, "spaceman_task_get", map[string]any{"task_id": first.Tasks[0]["id"], "fields": []string{"result", "title"}}, nil))
	// Tasks that leave the filtered status between two pages do not hide the rest of the walk.
	var r1, r2, r3 page
	must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"status": "ready", "limit": 5}, &r1))
	for _, x := range r1.Tasks {
		must(t, f.call(f.ctrl, "spaceman_task_set_status", map[string]any{"task_id": x["id"], "status": "backlog"}, nil))
	}
	must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"status": "ready", "limit": 5, "cursor": r1.NextCursor}, &r2))
	must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"status": "ready", "limit": 5, "cursor": r2.NextCursor}, &r3))
	if len(r1.Tasks)+len(r2.Tasks)+len(r3.Tasks) != 15 || len(r3.Tasks) != 5 || r3.NextCursor != "" {
		t.Fatalf("walk saw %d, %d, %d", len(r1.Tasks), len(r2.Tasks), len(r3.Tasks))
	}
	var withObjective page
	must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"fields": []string{"objective"}, "limit": 1}, &withObjective))
	if len(withObjective.Tasks) != 1 || withObjective.Tasks[0]["objective"] == nil || len(withObjective.Tasks[0]) != 2 {
		t.Fatalf("fields row %v", withObjective.Tasks)
	}

	// The default result is a fraction of the full one.
	compact := rawCall(t, f, "spaceman_tasks_list", map[string]any{"limit": 100})
	full := rawCall(t, f, "spaceman_tasks_list", map[string]any{"limit": 100, "view": "full"})
	t.Logf("tasks_list, 30 tasks with long text: summary %d bytes, full %d bytes", len(compact), len(full))
	if len(compact)*8 > len(full) {
		t.Fatalf("summary %d bytes is not much smaller than full %d", len(compact), len(full))
	}
}

func TestInboxListAndMutationsAreCompact(t *testing.T) {
	f := newFx(t)
	seedLong(t, f, 25)
	compact := rawCall(t, f, "spaceman_inbox_list", map[string]any{"limit": 50})
	full := rawCall(t, f, "spaceman_inbox_list", map[string]any{"limit": 50, "view": "full"})
	t.Logf("inbox_list, 25 items with 1.4 KB bodies: summary %d bytes, full %d bytes", len(compact), len(full))
	if len(compact)*8 > len(full) || strings.Contains(string(compact), "Markdown text") {
		t.Fatalf("summary %d bytes vs full %d", len(compact), len(full))
	}
	var pg struct {
		Items      []map[string]any `json:"items"`
		NextCursor string           `json:"next_cursor"`
	}
	must(t, f.call(f.ctrl, "spaceman_inbox_list", map[string]any{"limit": 10}, &pg))
	if len(pg.Items) != 10 || pg.NextCursor == "" || pg.Items[0]["title"] == nil {
		t.Fatalf("inbox page %+v", pg)
	}

	long := strings.Repeat("Markdown text that goes on and on. ", 40)
	args := map[string]any{"title": "Big", "objective": long, "acceptance": long, "ready": true}
	ack := rawCall(t, f, "spaceman_task_create", args)
	args["view"], args["title"] = "full", "Big 2"
	fullAck := rawCall(t, f, "spaceman_task_create", args)
	t.Logf("task_create: acknowledgement %d bytes, full %d bytes", len(ack), len(fullAck))
	var a map[string]any
	must(t, json.Unmarshal(ack, &a))
	if a["id"] == nil || a["status"] != "ready" || a["objective"] != nil || len(ack)*5 > len(fullAck) {
		t.Fatalf("task_create ack %s", ack)
	}
	id := a["id"].(string)
	st := rawCall(t, f, "spaceman_task_set_status", map[string]any{"task_id": id, "status": "running", "reason": "go"})
	var s map[string]any
	must(t, json.Unmarshal(st, &s))
	if s["id"] != id || s["status"] != "running" || s["version"] == nil || s["objective"] != nil || s["acceptance"] != nil {
		t.Fatalf("task_set_status ack %s", st)
	}
	fullSt := rawCall(t, f, "spaceman_task_set_status", map[string]any{"task_id": id, "status": "review", "result": long, "view": "full"})
	t.Logf("task_set_status: acknowledgement %d bytes, full %d bytes", len(st), len(fullSt))
}

func TestListTotalIsHonestWhenCapped(t *testing.T) {
	t.Parallel()
	res, err := List(ListSpec{Capped: true}, Paging{Limit: 2}, Select{}, testRows(5))
	must(t, err)
	if _, has := res["total"]; has || res["total_at_least"] != 5 {
		t.Fatalf("capped total: %v", res)
	}
}

// An anchor whose sort key changed between two pages has left its place: the next page continues from the key the
// cursor recorded, so the rows after that place are not skipped (the anchor moved to the end of the list).
func TestListCursorAnchorThatMovedDoesNotSkipRows(t *testing.T) {
	t.Parallel()
	spec := ListSpec{Scope: "s", Sort: func(m map[string]any) string { return NumKey(Int(m, "n")) }}
	items := []testRow{{ID: "a", N: 1}, {ID: "b", N: 2}, {ID: "c", N: 3}, {ID: "d", N: 4}, {ID: "e", N: 5}}
	pg := Paging{Limit: 2}
	res, err := List(spec, pg, Select{}, items)
	must(t, err)
	pg.Cursor = res["next_cursor"].(string) // anchored on b
	items[1].N = 99                         // b moves to the end
	res, err = List(spec, pg, Select{}, items)
	must(t, err)
	if got := strings.Join(ids(t, res), ","); got != "c,d" {
		t.Fatalf("after the move: %s", got)
	}
}

// The last row of the list as the anchor ends the list instead of repeating or restarting it.
func TestListCursorAnchoredOnLastRowEnds(t *testing.T) {
	t.Parallel()
	spec := ListSpec{Scope: "s"}
	items := testRows(4)
	res, err := List(spec, Paging{Limit: 3}, Select{}, items)
	must(t, err)
	cur := res["next_cursor"].(string)
	items = items[:3] // the fourth leaves; the anchor (r02) is now the last row
	res, err = List(spec, Paging{Limit: 3, Cursor: cur}, Select{}, items)
	must(t, err)
	if len(ids(t, res)) != 0 || res["next_cursor"] != nil {
		t.Fatalf("past the end: %v", res)
	}
}

// spaceman_human_list, unfiltered: answering the anchor between pages (it leaves the open ones) skips no open action.
func TestHumanListSurvivesAnsweringTheAnchor(t *testing.T) {
	f := newFx(t)
	for i := range 6 {
		must(t, f.call(f.wrk, "spaceman_human_ask", map[string]any{"type": "question", "title": fmt.Sprintf("Q%d", i)}, nil))
	}
	type page struct {
		Actions    []map[string]any `json:"actions"`
		NextCursor string           `json:"next_cursor"`
	}
	var first page
	must(t, f.call(f.wrk, "spaceman_human_list", map[string]any{"limit": 2}, &first))
	seen := map[string]bool{}
	for _, a := range first.Actions {
		seen[a["id"].(string)] = true
	}
	anchor := first.Actions[len(first.Actions)-1]["id"].(string)
	_, err := f.d.Human.Respond(f.ctx, audit.System, "spc_a", anchor, 0, human.RespondInput{Outcome: "answered", Response: human.Response{Answer: "yes"}})
	must(t, err)
	cursor := first.NextCursor
	for range 10 {
		if cursor == "" {
			break
		}
		var p page
		must(t, f.call(f.wrk, "spaceman_human_list", map[string]any{"limit": 2, "cursor": cursor}, &p))
		for _, a := range p.Actions {
			id := a["id"].(string)
			if seen[id] && id != anchor { // the answered anchor may come again, after the open ones
				t.Fatalf("%s returned twice", id)
			}
			seen[id] = true
		}
		cursor = p.NextCursor
	}
	if len(seen) != 6 {
		t.Fatalf("saw %d of 6 actions", len(seen))
	}
}

// spaceman_tasks_list: moving the anchor task down between pages skips no task.
func TestTasksListSurvivesMovingTheAnchor(t *testing.T) {
	f := newFx(t)
	for i := range 6 {
		must(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"title": fmt.Sprintf("T%d", i), "ready": true}, nil))
	}
	type page struct {
		Tasks      []map[string]any `json:"tasks"`
		NextCursor string           `json:"next_cursor"`
	}
	var first page
	must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"limit": 2}, &first))
	seen := map[string]bool{}
	for _, a := range first.Tasks {
		seen[a["id"].(string)] = true
	}
	anchor := first.Tasks[len(first.Tasks)-1]["id"].(string)
	_, err := f.d.Queue.Move(f.ctx, audit.System, "spc_a", anchor, 0, queue.MoveInput{To: "bottom"})
	must(t, err)
	cursor := first.NextCursor
	for range 10 {
		if cursor == "" {
			break
		}
		var p page
		must(t, f.call(f.ctrl, "spaceman_tasks_list", map[string]any{"limit": 2, "cursor": cursor}, &p))
		for _, a := range p.Tasks {
			seen[a["id"].(string)] = true
		}
		cursor = p.NextCursor
	}
	if len(seen) != 6 {
		t.Fatalf("saw %d of 6 tasks", len(seen))
	}
}
