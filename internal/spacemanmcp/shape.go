package spacemanmcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
)

// Simple and advanced results. The admin MCP returns what the API returns, which is built for screens: a list of spaces
// carries every setting of every space, most of it noise to an agent that wants an id. A read tool whose answer is a
// list of objects, or one object with an id, takes the compact-result arguments of the agent tools (internal/agenttools
// compact.go), under the names an operator knows:
//
//   - view is "simple" (the default: identifying and summary fields, the parent ids needed to act, the dates) or
//     "advanced" (the API's whole object, as before). fields is an allow-list of top-level field names that overrides it.
//   - limit and cursor page a list the API returns whole (20 rows by default, at most 100), by the same keyset walk
//     as the agent tools: a row that stays in the list for the whole walk is returned exactly once. A list the API
//     already pages (the audit log, the inbox, usage series) keeps its own limit, cursor and next_cursor, and only its
//     rows are shaped.
//
// Everything else in the response (counts, policy, next_cursor) is kept.

// The view arguments of a read tool.
const (
	ArgView   = "view"
	ArgFields = "fields"
	ArgLimit  = "limit"
	ArgCursor = "cursor"

	ViewSimple   = "simple"
	ViewAdvanced = "advanced"
)

// shapeHint ends the description of a tool that takes the view arguments.
const shapeHint = " Returns simple rows by default (ids, names, status and dates): pass view \"advanced\" for every field, or fields to pick some."

// simpleFields are the explicit simple shapes, by operation. An operation not listed uses genericSimple.
var simpleFields = map[string][]string{
	"list-spaces": spaceSimple, "get-space": spaceSimple,
	"list-runs": runSimple, "get-run": runSimple,
	"list-tasks": taskSimple, "get-task": taskSimple,
	"list-human-actions": actionSimple, "list-pending-human-actions": actionSimple, "get-human-action": actionSimple,
	"list-inbox": inboxSimple, "get-inbox-item": inboxSimple,
	"list-messages": messageSimple, "get-message": messageSimple,
	"list-nodes": nodeSimple, "get-node": nodeSimple,
	"list-accounts": accountSimple, "get-account": accountSimple,
}

var (
	spaceSimple   = []string{"id", "slug", "name", "description", "created_at", "updated_at"}
	runSimple     = []string{"id", "space_id", "role", "kind", "harness", "status", "status_kind", "node_id", "created_at", "started_at", "ended_at", "end_reason", "exit_code"}
	taskSimple    = []string{"id", "space_id", "title", "status", "kind", "priority", "assignee_role", "assignee_run", "parent_id", "position", "created_at", "updated_at", "started_at", "finished_at"}
	actionSimple  = []string{"id", "space_id", "type_slug", "title", "status", "priority", "assignee", "requester_role", "task_id", "created_at", "updated_at", "due_at"}
	inboxSimple   = []string{"id", "space_id", "title", "status", "source_kind", "urgency", "received_at", "updated_at"}
	messageSimple = []string{"id", "space_id", "kind", "subject", "state", "from_kind", "from_label", "to_kind", "to_id", "created_at"}
	nodeSimple    = []string{"id", "name", "state", "connected", "agent_version", "last_seen_at", "created_at", "updated_at"}
	accountSimple = []string{"id", "name", "kind", "harness", "enabled", "created_at", "updated_at"}
)

// newestFirst are the lists whose API order is newest first: they page newest first too.
var newestFirst = map[string]bool{
	"list-runs": true, "list-human-actions": true, "list-pending-human-actions": true, "list-messages": true,
	"list-run-dialogs": true, "list-subscription-delivery": true, "list-relocations": true,
}

// genericSimple are the field names a simple row of an operation without an explicit shape keeps, with every scalar
// field ending in _id.
var genericSimple = map[string]bool{
	"id": true, "slug": true, "name": true, "title": true, "display_name": true, "description": true, "kind": true,
	"type": true, "type_slug": true, "status": true, "state": true, "role": true, "harness": true, "enabled": true,
	"version": true, "created_at": true, "updated_at": true, "priority": true,
}

// shapeArgs are a call's view arguments.
type shapeArgs struct {
	view   string
	fields []string
	limit  int
	cursor string
}

// splitShape takes the view arguments out of a tool's arguments and returns the rest for the request.
func splitShape(t *Tool, args json.RawMessage) (json.RawMessage, shapeArgs, error) {
	var sa shapeArgs
	if !t.Shape || len(bytes.TrimSpace(args)) == 0 {
		return args, sa, nil
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(args, &m); err != nil {
		return nil, sa, errors.New("arguments must be a JSON object")
	}
	take := func(name string, into any) error {
		raw, ok := m[name]
		if !ok {
			return nil
		}
		delete(m, name)
		if isNull(raw) {
			return nil
		}
		if err := json.Unmarshal(raw, into); err != nil {
			return fmt.Errorf("argument %q: %w", name, err)
		}
		return nil
	}
	for name, into := range map[string]any{ArgView: &sa.view, ArgFields: &sa.fields} {
		if err := take(name, into); err != nil {
			return nil, sa, err
		}
	}
	if t.Paged {
		if err := take(ArgLimit, &sa.limit); err != nil {
			return nil, sa, err
		}
		if err := take(ArgCursor, &sa.cursor); err != nil {
			return nil, sa, err
		}
	}
	switch sa.view {
	case "", ViewSimple, ViewAdvanced:
	default:
		return nil, sa, fmt.Errorf("argument %q: %q is not simple or advanced", ArgView, sa.view)
	}
	rest, err := json.Marshal(m)
	return rest, sa, err
}

func (sa shapeArgs) selection() agenttools.Select {
	s := agenttools.Select{Fields: sa.fields}
	if sa.view == ViewAdvanced {
		s.View = agenttools.ViewFull
	}
	return s
}

// shapeBody shapes the API's 200 body for a tool with view arguments. args are the arguments without the view ones.
func shapeBody(t *Tool, sa shapeArgs, args json.RawMessage, scopeExtra string, body []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return body, nil // not an object: nothing to shape
	}
	sel := sa.selection()
	var out map[string]any
	if t.ListKey == "" {
		names := simpleNames(t, []map[string]any{obj})
		v, err := agenttools.Ack(sel, names, obj)
		if err != nil {
			return nil, err
		}
		m, _ := v.(map[string]any)
		if m == nil {
			return body, nil
		}
		out = m
		if _, has := out["view"]; !has {
			out["view"] = viewName(sa)
		}
		return json.Marshal(out)
	}
	items, _ := obj[t.ListKey].([]any)
	list := make([]map[string]any, 0, len(items))
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			list = append(list, m)
		}
	}
	names := simpleNames(t, list)
	var shaped map[string]any
	var err error
	if t.Paged {
		scope := t.Name + "|" + scopeExtra + "|" + canonical(args)
		spec := agenttools.ListSpec{Key: t.ListKey, Summary: names, Scope: scope, Sort: rowKey, Desc: newestFirst[t.OperationID], Capped: t.Capped}
		shaped, err = agenttools.List(spec, agenttools.Paging{Limit: sa.limit, Cursor: sa.cursor}, sel, list)
	} else {
		var rows []any
		var view string
		rows, view, err = agenttools.Rows(sel, names, list)
		shaped = map[string]any{t.ListKey: rows, "view": view}
	}
	if err != nil {
		return nil, err
	}
	shaped["view"] = strings.NewReplacer("summary", ViewSimple, "full", ViewAdvanced).Replace(fmt.Sprint(shaped["view"]))
	out = shaped
	for k, v := range obj { // counts, policy, the API's own next_cursor
		if _, has := out[k]; !has || k == "total" {
			if k != t.ListKey && k != "view" {
				out[k] = v
			}
		}
	}
	return json.Marshal(out)
}

func viewName(sa shapeArgs) string {
	switch {
	case len(sa.fields) > 0:
		return "fields"
	case sa.view == ViewAdvanced:
		return ViewAdvanced
	}
	return ViewSimple
}

// simpleNames are the fields of a simple row: the operation's explicit shape, else the generic one found in the rows.
func simpleNames(t *Tool, rows []map[string]any) []string {
	if names, ok := simpleFields[t.OperationID]; ok {
		return names
	}
	seen := map[string]bool{}
	for _, m := range rows {
		for k, v := range m {
			switch v.(type) {
			case map[string]any, []any:
				continue
			}
			if genericSimple[k] || strings.HasSuffix(k, "_id") {
				seen[k] = true
			}
		}
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// rowKey is a row's paging key: its id, else the first of its other identifying fields, else its JSON.
func rowKey(m map[string]any) string {
	for _, k := range []string{"id", "slug", "name", "role", "path", "key"} {
		if s := agenttools.Str(m, k); s != "" {
			return s
		}
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func canonical(args json.RawMessage) string {
	if len(bytes.TrimSpace(args)) == 0 {
		return ""
	}
	var v any
	if json.Unmarshal(args, &v) != nil {
		return string(args)
	}
	b, _ := json.Marshal(v) // keys sorted
	return string(b)
}

// responseShape reports the array key of a list response (items or tasks) and whether a response is an object with an id.
func responseShape(op operation, components map[string]any) (listKey string, hasID bool) {
	ok := op.Responses["200"]
	media, found := ok.Content["application/json"]
	if !found {
		return "", false
	}
	s, err := inline(media["schema"], components, 0)
	if err != nil {
		return "", false
	}
	m, _ := s.(map[string]any)
	props, _ := m["properties"].(map[string]any)
	if m["type"] != "object" || props == nil {
		return "", false
	}
	for _, k := range []string{"items", "tasks"} {
		if p, ok := props[k].(map[string]any); ok && p["type"] == "array" {
			if items, _ := p["items"].(map[string]any); items != nil && items["type"] == "object" {
				return k, false
			}
		}
	}
	_, hasID = props["id"]
	return "", hasID
}
