package spacemanmcp_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/spacemanmcp"
)

type page struct {
	Items []struct {
		ID string `json:"id"`
	} `json:"items"`
	Tasks []struct {
		ID string `json:"id"`
	} `json:"tasks"`
	Next         string `json:"next_cursor"`
	Total        int    `json:"total"`
	TotalAtLeast int    `json:"total_at_least"`
}

func (p page) ids() []string {
	var out []string
	for _, it := range p.Items {
		out = append(out, it.ID)
	}
	for _, it := range p.Tasks {
		out = append(out, it.ID)
	}
	return out
}

func callPage(t *testing.T, ex *spacemanmcp.Executor, tool string, args map[string]any) page {
	t.Helper()
	b, _ := json.Marshal(args)
	res, isErr := call(t, ex, tool, string(b))
	if isErr {
		t.Fatalf("%s %s: %+v", tool, b, res)
	}
	var p page
	if err := json.Unmarshal(res.Body, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// handler answers from a function of the request, so a test can change the list between pages.
func handler(f func(r *http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, f(r)) })
}

func taskRows(ids ...string) string {
	rows := make([]any, len(ids))
	for i, id := range ids {
		rows[i] = map[string]any{"id": id, "title": "t " + id, "status": "queued", "position": i, "space_id": "spc_1", "objective": "long"}
	}
	return mustJSON(map[string]any{"tasks": rows})
}

// The queue is returned in the API's order, not the id's, and a walk of it holds every row once while the queue stays.
// When the queue is reordered between pages, the walk resumes after the last row it returned (and may repeat one).
func TestListTasksKeepsQueueOrder(t *testing.T) {
	t.Parallel()
	queue := []string{"tsk_c", "tsk_a", "tsk_e", "tsk_b", "tsk_d"}
	ex := &spacemanmcp.Executor{Handler: handler(func(*http.Request) string { return taskRows(queue...) })}
	var got []string
	cursor := ""
	for {
		args := map[string]any{"space_id": "spc_1", "limit": 2}
		if cursor != "" {
			args["cursor"] = cursor
		}
		p := callPage(t, ex, "list_tasks", args)
		got = append(got, p.ids()...)
		if cursor = p.Next; cursor == "" {
			break
		}
	}
	if !slices.Equal(got, queue) {
		t.Fatalf("walk %v, want the queue %v", got, queue)
	}

	// A row ahead moves to the back between pages: the walk goes on after the last row it returned.
	p1 := callPage(t, ex, "list_tasks", map[string]any{"space_id": "spc_1", "limit": 2})
	queue = []string{"tsk_a", "tsk_e", "tsk_b", "tsk_d", "tsk_c"} // tsk_c, the first row, went to the back
	p2 := callPage(t, ex, "list_tasks", map[string]any{"space_id": "spc_1", "limit": 2, "cursor": p1.Next})
	if !slices.Equal(p2.ids(), []string{"tsk_e", "tsk_b"}) {
		t.Errorf("after a reorder page 2 is %v", p2.ids())
	}
	// The row of the cursor is gone: the walk resumes at its offset.
	queue = []string{"tsk_e", "tsk_b", "tsk_d", "tsk_c"}
	p3 := callPage(t, ex, "list_tasks", map[string]any{"space_id": "spc_1", "limit": 2, "cursor": p2.Next})
	if !slices.Equal(p3.ids(), []string{"tsk_d", "tsk_c"}) {
		t.Errorf("after a removal page 3 is %v", p3.ids())
	}
	tl, _ := catalog(t).Tool("list_tasks")
	if !strings.Contains(tl.Description, "skipped or repeated") {
		t.Errorf("the description says nothing of reordering: %s", tl.Description)
	}
}

// list_human_actions keeps the order its sort argument gives, and sends the sort on.
func TestListHumanActionsKeepsSortOrder(t *testing.T) {
	t.Parallel()
	var rec seen
	body := mustJSON(map[string]any{"items": []any{
		map[string]any{"id": "hac_2", "title": "b", "status": "open"}, map[string]any{"id": "hac_9", "title": "a", "status": "open"},
		map[string]any{"id": "hac_1", "title": "c", "status": "open"},
	}})
	ex := &spacemanmcp.Executor{Handler: echo(&rec, 200, body)}
	p := callPage(t, ex, "list_human_actions", map[string]any{"space_id": "spc_1", "sort": "priority", "limit": 5})
	if !slices.Equal(p.ids(), []string{"hac_2", "hac_9", "hac_1"}) || !strings.Contains(rec.uri, "sort=priority") {
		t.Errorf("order %v uri %s", p.ids(), rec.uri)
	}
}

// Cross-space requests are newest first, as the API returns them, and page by keyset on the creation time.
func TestXspaceRequestsNewestFirst(t *testing.T) {
	t.Parallel()
	var rows []any
	for i := 0; i < 5; i++ { // ids do not follow the creation order
		rows = append(rows, map[string]any{"id": fmt.Sprintf("xrq_%d", (i*3)%5), "title": "q", "state": "pending",
			"created_at": fmt.Sprintf("2026-03-0%dT10:00:00Z", 5-i)})
	}
	var rec seen
	ex := &spacemanmcp.Executor{Handler: echo(&rec, 200, mustJSON(map[string]any{"items": rows}))}
	var got []string
	cursor := ""
	for {
		args := map[string]any{"limit": 2}
		if cursor != "" {
			args["cursor"] = cursor
		}
		p := callPage(t, ex, "list_all_xspace_requests", args)
		got = append(got, p.ids()...)
		if cursor = p.Next; cursor == "" {
			break
		}
	}
	if !slices.Equal(got, []string{"xrq_0", "xrq_3", "xrq_1", "xrq_4", "xrq_2"}) {
		t.Errorf("walk %v", got)
	}
}

// Runs, relocations and messages are newest first by creation time, as the API orders them. An id is minted before the
// write transaction, so two overlapping launches can be created in the opposite order to their ids: the walk follows
// the creation time, not the id.
func TestNewestFirstListsPageByCreationTime(t *testing.T) {
	t.Parallel()
	for tool, prefix := range map[string]string{"list_runs": "run_", "list_relocations": "rel_", "list_messages": "msg_"} {
		// The API's order (created_at desc): the _a row was created after the _z row, though its id sorts first.
		body := mustJSON(map[string]any{"items": []any{
			map[string]any{"id": prefix + "a", "created_at": "2026-03-05T10:00:00Z"},
			map[string]any{"id": prefix + "z", "created_at": "2026-03-04T10:00:00Z"},
		}})
		ex := &spacemanmcp.Executor{Handler: handler(func(*http.Request) string { return body })}
		var got []string
		cursor := ""
		for {
			args := map[string]any{"space_id": "spc_1", "limit": 1}
			if cursor != "" {
				args["cursor"] = cursor
			}
			p := callPage(t, ex, tool, args)
			got = append(got, p.ids()...)
			if cursor = p.Next; cursor == "" {
				break
			}
		}
		if !slices.Equal(got, []string{prefix + "a", prefix + "z"}) {
			t.Errorf("%s walk %v, want the creation order %v", tool, got, []string{prefix + "a", prefix + "z"})
		}
	}
}

// A paged list asks the API for all it gives, and says its count is a lower bound where the API caps the rows.
func TestCappedListsSendTheAPIMaximum(t *testing.T) {
	t.Parallel()
	for tool, want := range map[string]string{
		"list_runs": "limit=500", "list_run_dialogs": "limit=200", "list_relocations": "limit=200",
		"list_subscription_delivery": "limit=500", "list_human_actions": "limit=500", "list_pending_human_actions": "limit=500",
		"list_messages": "limit=500", "list_xspace_requests": "limit=500", "list_all_xspace_requests": "limit=500",
	} {
		var rec seen
		ex := &spacemanmcp.Executor{Handler: echo(&rec, 200, `{"items":[{"id":"x_1","created_at":"2026-01-01T00:00:00Z"}]}`)}
		args := map[string]any{"limit": 10, "space_id": "spc_1", "run_id": "run_1", "id": "sub_1", "subscription_id": "sub_1"}
		tl, ok := catalog(t).Tool(tool)
		if !ok || !tl.Capped {
			t.Errorf("%s: capped %v", tool, ok && tl.Capped)
			continue
		}
		for k := range args { // drop the arguments the tool does not take
			if !strings.Contains(string(tl.InputSchema), `"`+k+`"`) {
				delete(args, k)
			}
		}
		b, _ := json.Marshal(args)
		res, isErr := call(t, ex, tool, string(b))
		if isErr {
			t.Errorf("%s %s: %s", tool, b, res.Body)
			continue
		}
		if !strings.Contains(rec.uri, want) || strings.Contains(rec.uri, "limit=10") {
			t.Errorf("%s asked the API %s, want %s", tool, rec.uri, want)
		}
		var p page
		_ = json.Unmarshal(res.Body, &p)
		if p.TotalAtLeast != 1 || p.Total != 0 {
			t.Errorf("%s: total %d total_at_least %d", tool, p.Total, p.TotalAtLeast)
		}
		if !strings.Contains(tl.Description, "total_at_least") {
			t.Errorf("%s: the description says nothing of the cap", tool)
		}
	}
}

// fields on an empty list is checked against the API's schema, not refused for want of a row.
func TestFieldsOnAnEmptyList(t *testing.T) {
	t.Parallel()
	var rec seen
	ex := &spacemanmcp.Executor{Handler: echo(&rec, 200, `{"items":[]}`)}
	if res, isErr := call(t, ex, "list_spaces", `{"fields":["goals"]}`); isErr {
		t.Errorf("a schema field was refused on an empty list: %s", res.Body)
	}
	if res, isErr := call(t, ex, "list_spaces", `{"fields":["nonsense"]}`); !isErr {
		t.Errorf("an unknown field was accepted: %s", res.Body)
	}
}

// Rows without an id page by a stable key: an account's id, not its name or its changing fields.
func TestRowKeyIsStable(t *testing.T) {
	t.Parallel()
	rows := func(total int) string {
		return mustJSON(map[string]any{"items": []any{
			map[string]any{"account_id": "acc_1", "name": "a", "priority": 1, "enabled": true},
			map[string]any{"account_id": "acc_2", "name": "b", "priority": total, "enabled": true},
			map[string]any{"account_id": "acc_3", "name": "c", "priority": 3, "enabled": true},
		}})
	}
	n := 2
	ex := &spacemanmcp.Executor{Handler: handler(func(*http.Request) string { return rows(n) })}
	p1 := callPage(t, ex, "list_space_accounts", map[string]any{"space_id": "spc_1", "limit": 2})
	n = 9 // the second row changes between pages
	res, isErr := call(t, ex, "list_space_accounts", `{"space_id":"spc_1","limit":2,"cursor":"`+p1.Next+`"}`)
	if isErr || strings.Count(string(res.Body), "acc_3") != 1 || strings.Contains(string(res.Body), "acc_2") {
		t.Errorf("page 2 after a change: %s", res.Body)
	}
}

// No simple row is ids only: whatever the API's row holds, the simple view carries something to read besides ids. The
// rows here are made from the API's own schema, so a new operation is checked too.
func TestNoSimpleRowIsIDsOnly(t *testing.T) {
	t.Parallel()
	spec, _ := buildSpec(t)
	b, _ := json.Marshal(spec)
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	schemas, _ := doc["components"].(map[string]any)["schemas"].(map[string]any)
	resolve := func(v any) map[string]any {
		m, _ := v.(map[string]any)
		if r, ok := m["$ref"].(string); ok {
			m, _ = schemas[r[strings.LastIndex(r, "/")+1:]].(map[string]any)
		}
		return m
	}
	ops := map[string]map[string]any{}
	for _, pi := range doc["paths"].(map[string]any) {
		if g, _ := pi.(map[string]any)["get"].(map[string]any); g != nil {
			ops[fmt.Sprint(g["operationId"])] = g
		}
	}
	checked := 0
	for _, tl := range catalog(t).Tools() {
		if !tl.Shape {
			continue
		}
		op := ops[tl.OperationID]
		media, _ := op["responses"].(map[string]any)["200"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)
		row := resolve(media["schema"])
		if tl.ListKey != "" {
			row = resolve(resolve(row["properties"].(map[string]any)[tl.ListKey])["items"])
		}
		props, _ := row["properties"].(map[string]any)
		made := map[string]any{}
		for k, v := range props {
			switch fmt.Sprint(resolve(v)["type"]) {
			case "string":
				made[k] = "x"
			case "integer", "number":
				made[k] = 1
			case "boolean":
				made[k] = true
			case "array":
				made[k] = []any{}
			default:
				made[k] = map[string]any{}
			}
		}
		names := spacemanmcp.SimpleNames(tl, []map[string]any{made})
		var useful []string
		for _, n := range names {
			if n != "id" && !strings.HasSuffix(n, "_id") {
				useful = append(useful, n)
			}
		}
		if len(useful) == 0 && len(made) > 1 && (len(names) > 0 || tl.ListKey == "") { // a list's row with no simple field is returned whole
			t.Errorf("%s: a simple row is ids only: %v of %v", tl.Name, names, keys(made))
		}
		checked++
	}
	if checked < 50 {
		t.Errorf("only %d tools checked", checked)
	}
}

// Every list the executor pages keeps the API's order: rows fed in an order that is neither by id nor by time come back
// in it, on every paged tool of the catalog (a new operation is covered when it appears). A keyset list is fed rows in
// its own key order, newest first.
func TestEveryPagedListKeepsTheAPIOrder(t *testing.T) {
	t.Parallel()
	checked, keyset := 0, 0
	for _, tl := range catalog(t).Tools() {
		if !tl.Shape || !tl.Paged || tl.ListKey == "" {
			continue
		}
		order := []string{"id_c", "id_a", "id_e", "id_b", "id_d"}
		if !tl.Ordered {
			order = []string{"id_e", "id_d", "id_c", "id_b", "id_a"}
			keyset++
		}
		rows := make([]any, len(order))
		for i, id := range order {
			// created_at falls with the position, so a keyset list is in its key order, and an Ordered list in none.
			rows[i] = map[string]any{"id": id, "name": id, "slug": id, "created_at": fmt.Sprintf("2026-01-0%dT00:00:00Z", 9-i), "at": id}
		}
		body := mustJSON(map[string]any{tl.ListKey: rows})
		args := map[string]any{"limit": 2}
		var schema struct {
			Required   []string                  `json:"required"`
			Properties map[string]map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(tl.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		for _, name := range schema.Required {
			switch schema.Properties[name]["type"] {
			case "integer", "number":
				args[name] = 1
			case "boolean":
				args[name] = true
			default:
				args[name] = "x"
			}
		}
		ex := &spacemanmcp.Executor{Handler: handler(func(*http.Request) string { return body })}
		var got []string
		for pages := 0; pages < 10; pages++ {
			p := callPage(t, ex, tl.Name, args)
			got = append(got, p.ids()...)
			if p.Next == "" {
				break
			}
			args["cursor"] = p.Next
		}
		if !slices.Equal(got, order) {
			t.Errorf("%s (ordered=%v): walk %v, want the API's order %v", tl.Name, tl.Ordered, got, order)
		}
		checked++
	}
	if checked < 30 || keyset != 7 {
		t.Errorf("%d paged tools checked, %d by keyset (want at least 30 and 7)", checked, keyset)
	}
}
