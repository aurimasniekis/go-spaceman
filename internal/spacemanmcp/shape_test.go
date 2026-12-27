package spacemanmcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/spacemanmcp"
)

// fakeSpace is a space as the API returns it: every setting, most of it noise to an agent looking for an id.
func fakeSpace(i int) map[string]any {
	return map[string]any{
		"id": fmt.Sprintf("spc_%04d", i), "slug": fmt.Sprintf("space-%d", i), "name": fmt.Sprintf("Space %d", i),
		"description": "a space", "created_at": "2026-01-02T03:04:05Z", "updated_at": "2026-02-03T04:05:06Z",
		"archived_at": nil, "desired_node_id": "nod_1", "node_id": "nod_1", "disconnect_policy": "keep", "pause_mode": "none",
		"goals": strings.Repeat("goal text ", 40), "standing_instructions": strings.Repeat("standing instruction ", 80),
		"lease": map[string]any{"holder": "nod_1", "generation": 3, "expires_at": "2026-02-03T04:05:06Z"},
		"state": "active", "version": 4, "workdir": "/srv/work/" + fmt.Sprint(i),
	}
}

func spacesBody(n int) string {
	items := make([]any, n)
	for i := range items {
		items[i] = fakeSpace(i)
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return string(b)
}

func call(t *testing.T, ex *spacemanmcp.Executor, tool string, args string) (spacemanmcp.Result, bool) {
	t.Helper()
	tl, ok := catalog(t).Tool(tool)
	if !ok {
		t.Fatalf("no tool %s", tool)
	}
	r, err := ex.Execute(context.Background(), spacemanmcp.Call{Principal: runPrincipal(), Tool: tl, Args: json.RawMessage(args)})
	if err != nil {
		t.Fatal(err)
	}
	return result(t, r), r.IsError
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// The spaces list is simple by default: exactly the id, slug, name, description and the two dates. Advanced is the API's
// object as it was.
func TestSpacesListSimpleAndAdvanced(t *testing.T) {
	t.Parallel()
	var rec seen
	ex := &spacemanmcp.Executor{Handler: echo(&rec, 200, spacesBody(3))}
	for _, args := range []string{``, `{}`, `{"view":"simple"}`} {
		res, isErr := call(t, ex, "list_spaces", args)
		if isErr {
			t.Fatalf("%q: %+v", args, res)
		}
		var body struct {
			Items []map[string]any `json:"items"`
			View  string           `json:"view"`
			Total int              `json:"total"`
		}
		if err := json.Unmarshal(res.Body, &body); err != nil {
			t.Fatal(err)
		}
		want := []string{"created_at", "description", "id", "name", "slug", "updated_at"}
		if len(body.Items) != 3 || body.View != "simple" || body.Total != 3 || !slices.Equal(keys(body.Items[0]), want) {
			t.Fatalf("%q: simple shape %v view %q total %d", args, keys(body.Items[0]), body.View, body.Total)
		}
	}
	res, _ := call(t, ex, "list_spaces", `{"view":"advanced"}`)
	var adv struct {
		Items []map[string]any `json:"items"`
		View  string           `json:"view"`
	}
	_ = json.Unmarshal(res.Body, &adv)
	if adv.View != "advanced" || len(adv.Items) != 3 || !slices.Equal(keys(adv.Items[0]), keys(fakeSpace(0))) {
		t.Fatalf("advanced shape %v view %q", keys(adv.Items[0]), adv.View)
	}
	res, _ = call(t, ex, "list_spaces", `{"fields":["state","version"]}`)
	adv.Items = nil
	_ = json.Unmarshal(res.Body, &adv)
	if adv.View != "fields" || !slices.Equal(keys(adv.Items[0]), []string{"id", "state", "version"}) {
		t.Fatalf("fields shape %v view %q", keys(adv.Items[0]), adv.View)
	}
	for _, bad := range []string{`{"view":"full"}`, `{"fields":["nope"]}`, `{"limit":-1}`, `{"cursor":"x"}`} {
		if res, isErr := call(t, ex, "list_spaces", bad); !isErr || res.Status != 400 {
			t.Errorf("%s: %+v", bad, res)
		}
	}
	// The view arguments are not sent to the API.
	if strings.Contains(rec.uri, "view") || strings.Contains(rec.uri, "limit") {
		t.Errorf("request %s", rec.uri)
	}
}

// A list the API returns whole pages by keyset: every row once, in order, and a cursor of other arguments is refused.
func TestListPagesByCursor(t *testing.T) {
	t.Parallel()
	var rec seen
	ex := &spacemanmcp.Executor{Handler: echo(&rec, 200, spacesBody(45))}
	var ids []string
	cursor := ""
	for pages := 0; ; pages++ {
		args := map[string]any{"limit": 20}
		if cursor != "" {
			args["cursor"] = cursor
		}
		b, _ := json.Marshal(args)
		res, isErr := call(t, ex, "list_spaces", string(b))
		if isErr {
			t.Fatalf("%+v", res)
		}
		var body struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			Next  string `json:"next_cursor"`
			Total int    `json:"total"`
		}
		if err := json.Unmarshal(res.Body, &body); err != nil {
			t.Fatal(err)
		}
		if body.Total != 45 || pages > 3 {
			t.Fatalf("total %d after %d pages", body.Total, pages)
		}
		for _, it := range body.Items {
			ids = append(ids, it.ID)
		}
		if cursor = body.Next; cursor == "" {
			break
		}
		if res, isErr := call(t, ex, "list_nodes", `{"cursor":"`+cursor+`"}`); !isErr {
			t.Fatalf("a cursor of another tool was accepted: %d bytes", len(res.Body))
		}
	}
	if len(ids) != 45 || !slices.IsSorted(ids) || len(slices.Compact(slices.Clone(ids))) != 45 {
		t.Fatalf("walk returned %d rows: %v", len(ids), ids)
	}
	// The default page is 20; limit is capped at 100.
	res, _ := call(t, ex, "list_spaces", ``)
	if n := strings.Count(string(res.Body), `"slug"`); n != 20 {
		t.Errorf("default page %d", n)
	}
	res, _ = call(t, ex, "list_spaces", `{"limit":500}`)
	if n := strings.Count(string(res.Body), `"slug"`); n != 45 {
		t.Errorf("capped page %d", n)
	}
}

// One object with an id is simple by default too; the other fields of a list's answer (counts) are kept; a list the API
// pages itself keeps its own cursor and has no limit argument of the executor's.
func TestGetListExtrasAndServerPaging(t *testing.T) {
	t.Parallel()
	var rec seen
	ex := &spacemanmcp.Executor{Handler: echo(&rec, 200, mustJSON(fakeSpace(1)))}
	res, _ := call(t, ex, "get_space", `{"space_id":"spc_0001"}`)
	var one map[string]any
	_ = json.Unmarshal(res.Body, &one)
	if !slices.Equal(keys(one), []string{"created_at", "description", "id", "name", "slug", "updated_at", "view"}) || one["view"] != "simple" {
		t.Errorf("simple get %v", keys(one))
	}
	res, _ = call(t, ex, "get_space", `{"space_id":"spc_0001","view":"advanced"}`)
	one = nil
	_ = json.Unmarshal(res.Body, &one)
	if _, ok := one["goals"]; !ok || one["view"] != nil {
		t.Errorf("advanced get %v", keys(one))
	}

	ex = &spacemanmcp.Executor{Handler: echo(&rec, 200, `{"items":[{"id":"inb_1","title":"t","body":"long","status":"open","space_id":"spc_1","payload_ref":"x"}],"counts":{"open":1},"next_cursor":"abc"}`)}
	res, _ = call(t, ex, "list_inbox", `{"space_id":"spc_1","limit":10,"cursor":"zzz"}`)
	var inbox map[string]any
	_ = json.Unmarshal(res.Body, &inbox)
	row := inbox["items"].([]any)[0].(map[string]any)
	if _, long := row["body"]; long || row["title"] != "t" || inbox["next_cursor"] != "abc" || inbox["counts"] == nil {
		t.Errorf("server-paged list %v", inbox)
	}
	if !strings.Contains(rec.uri, "limit=10") || !strings.Contains(rec.uri, "cursor=zzz") {
		t.Errorf("the API's own paging arguments were not sent: %s", rec.uri)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// The tools say how to get more, and which tools take the view arguments follows the response: lists the API returns
// whole are paged by the executor, lists it pages keep their own arguments, writes take none.
func TestCatalogViewArguments(t *testing.T) {
	t.Parallel()
	c := catalog(t)
	props := func(tl *spacemanmcp.Tool) map[string]any {
		var s struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(tl.InputSchema, &s); err != nil {
			t.Fatal(err)
		}
		return s.Properties
	}
	for _, name := range []string{"list_spaces", "list_tasks", "list_nodes"} {
		tl, _ := c.Tool(name)
		p := props(tl)
		for _, k := range []string{"view", "fields", "limit", "cursor"} {
			if _, ok := p[k]; !ok {
				t.Errorf("%s has no %s argument", name, k)
			}
		}
		if !tl.Shape || !tl.Paged || !strings.Contains(tl.Description, "advanced") {
			t.Errorf("%s: shape %v paged %v description %q", name, tl.Shape, tl.Paged, tl.Description)
		}
	}
	// The API pages the run list itself: its cursor reaches every run, and the executor asks for a small first page.
	runs, _ := c.Tool("list_runs")
	if runs.Paged || runs.Capped || !slices.Contains(runs.QueryParams, "cursor") || !slices.Contains(runs.QueryParams, "limit") {
		t.Errorf("list_runs: paged %v capped %v query %v", runs.Paged, runs.Capped, runs.QueryParams)
	}
	var rec seen
	ex := &spacemanmcp.Executor{Handler: echo(&rec, 200, `{"items":[],"next_cursor":"abc"}`)}
	res, _ := call(t, ex, "list_runs", `{"space_id":"spc_1"}`)
	if !strings.Contains(rec.uri, "limit=20") || !strings.Contains(string(res.Body), `"next_cursor":"abc"`) {
		t.Errorf("list_runs default page: %s %s", rec.uri, res.Body)
	}
	call(t, ex, "list_runs", `{"space_id":"spc_1","limit":500,"cursor":"abc"}`)
	if !strings.Contains(rec.uri, "limit=500") || !strings.Contains(rec.uri, "cursor=abc") {
		t.Errorf("list_runs next page: %s", rec.uri)
	}
	audit, _ := c.Tool("list_audit")
	if !audit.Shape || audit.Paged || !slices.Contains(audit.QueryParams, "cursor") || !slices.Contains(audit.QueryParams, "limit") {
		t.Errorf("list_audit: shape %v paged %v query %v", audit.Shape, audit.Paged, audit.QueryParams)
	}
	getSpace, _ := c.Tool("get_space")
	if p := props(getSpace); !getSpace.Shape || p["view"] == nil || p["limit"] != nil {
		t.Errorf("get_space: %v", p)
	}
	for _, tl := range c.Tools() {
		if tl.Shape && (tl.Method != http.MethodGet || !tl.ReadOnly()) {
			t.Errorf("%s takes view arguments but is not a read", tl.Name)
		}
		if len(tl.Description) > 1024+len("[SpaceMan · sensitive-read] ") {
			t.Errorf("%s: description of %d bytes", tl.Name, len(tl.Description))
		}
	}
}

// The size an operator's list costs: the table of the change. Run with -v.
func TestSimpleViewSizes(t *testing.T) {
	t.Parallel()
	var rec seen
	ex := &spacemanmcp.Executor{Handler: echo(&rec, 200, spacesBody(30))}
	adv, _ := call(t, ex, "list_spaces", `{"view":"advanced","limit":100}`)
	simple, _ := call(t, ex, "list_spaces", `{"limit":100}`)
	if len(simple.Body)*3 > len(adv.Body) {
		t.Errorf("simple %d bytes vs advanced %d: not a clear saving", len(simple.Body), len(adv.Body))
	}
	t.Logf("list_spaces, 30 spaces: advanced %d bytes, simple %d bytes", len(adv.Body), len(simple.Body))

	runs := make([]any, 30)
	for i := range runs {
		runs[i] = map[string]any{"id": fmt.Sprintf("run_%04d", i), "space_id": "spc_1", "role": "implementor", "kind": "worker", "harness": "claude",
			"status": "ended", "status_kind": "ended", "node_id": "nod_1", "created_at": "2026-01-02T03:04:05Z", "started_at": "2026-01-02T03:04:06Z",
			"ended_at": "2026-01-02T04:04:06Z", "end_reason": "done", "exit_code": 0, "generation": 2, "version": 9, "pid": 4242, "session_id": "ses_1",
			"instance_id": "ins_1", "terminal_id": "trm_1", "terminal_size": map[string]any{"cols": 200, "rows": 50}, "harness_version": "2.1.0",
			"launch": map[string]any{"prompt": strings.Repeat("launch prompt ", 60), "env": map[string]any{"A": "b"}}, "manifest": map[string]any{"files": strings.Repeat("f ", 200)},
			"observed": map[string]any{"state": "exited", "at": "2026-01-02T04:04:06Z"}, "desired": map[string]any{"state": "stopped"}, "turn": map[string]any{"n": 12}}
	}
	ex = &spacemanmcp.Executor{Handler: echo(&rec, 200, mustJSON(map[string]any{"items": runs}))}
	adv, _ = call(t, ex, "list_runs", `{"space_id":"spc_1","view":"advanced","limit":100}`)
	simple, _ = call(t, ex, "list_runs", `{"space_id":"spc_1","limit":100}`)
	if len(simple.Body)*2 > len(adv.Body) {
		t.Errorf("runs: simple %d bytes vs advanced %d", len(simple.Body), len(adv.Body))
	}
	t.Logf("list_runs, 30 runs: advanced %d bytes, simple %d bytes", len(adv.Body), len(simple.Body))
}
