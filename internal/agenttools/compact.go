package agenttools

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
)

// Compact results. The tools a run calls are used by models whose context is the scarce resource, so a list tool
// returns one page of compact rows, and a tool that changes something acknowledges it with the id, the new state and
// the key fields, not the whole object. The arguments are the same everywhere (embed them in a tool's input):
//
//   - limit and cursor page a list: next_cursor is set when more rows remain, and is passed back as cursor with the
//     same other arguments. A cursor is opaque; a malformed one, or one from a call with other filters, is refused.
//   - view is "summary" (the default: compact rows without the long text fields) or "full" (every field).
//   - fields is an allow-list of top-level field names that overrides view; the row's id is always kept. A name no row
//     of the result carries is refused, with the names that are available.
//
// Get tools return the whole object unless fields narrows it.

// The views a tool accepts.
const (
	ViewSummary = "summary"
	ViewFull    = "full"
)

// Page sizes: a list returns DefaultPageSize rows unless limit says otherwise, never more than MaxPageSize.
const (
	DefaultPageSize = 20
	MaxPageSize     = 100
)

// Paging is the page of a list: embed it in a list tool's input.
type Paging struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"rows per page: default 20, at most 100"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor from the previous page; use it with the same other arguments"`
}

// Select is the choice of fields for rows and acknowledgements: embed it in a tool's input.
type Select struct {
	View   string   `json:"view,omitempty" jsonschema:"summary (default: compact rows without long text such as bodies and results) or full (every field)"`
	Fields []string `json:"fields,omitempty" jsonschema:"an allow-list of top-level field names to return instead of the view's fields (the id is always kept); unknown names are refused"`
}

// Narrowing is the field choice of a get tool, which returns the whole object by default: embed it in the input.
type Narrowing struct {
	Fields []string `json:"fields,omitempty" jsonschema:"an allow-list of top-level field names to return instead of the whole object (the id is always kept); unknown names are refused"`
}

// ListArgs is Paging and Select together, for the input of a list tool.
type ListArgs struct {
	Paging
	Select
}

// ListSpec says how one list tool shapes its result.
type ListSpec struct {
	// Key is the result's array key (default "items").
	Key string
	// Summary are the fields a summary row carries (the long text fields are left out).
	Summary []string
	// Scope names the filters of this call: a cursor is only valid with the scope that issued it.
	Scope string
	// Default and Max override DefaultPageSize and MaxPageSize.
	Default, Max int
	// Extra is added to the result next to the rows (a count, a note).
	Extra map[string]any
}

func (s Select) validate() error {
	switch s.View {
	case "", ViewSummary, ViewFull:
		return nil
	}
	return apperr.New(apperr.CodeInvalid, "view: %q is not summary or full", s.View)
}

type cursorToken struct {
	O int    `json:"o"`
	S string `json:"s"`
}

func scopeTag(scope string) string {
	h := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(h[:4])
}

func encodePageCursor(offset int, scope string) string {
	b, _ := json.Marshal(cursorToken{O: offset, S: scopeTag(scope)})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodePageCursor(s, scope string) (int, error) {
	if s == "" {
		return 0, nil
	}
	bad := apperr.New(apperr.CodeInvalid, "cursor: not a cursor of this list; pass next_cursor from a previous call with the same arguments")
	b, err := base64.RawURLEncoding.DecodeString(s)
	var c cursorToken
	if err != nil || json.Unmarshal(b, &c) != nil || c.O < 0 || c.S != scopeTag(scope) || encodePageCursor(c.O, scope) != s {
		return 0, bad
	}
	return c.O, nil
}

// rows turns a slice (or nil) into JSON objects, keeping numbers exact.
func rows(items any) ([]map[string]any, error) {
	b, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	if len(bytes.TrimSpace(b)) == 0 || string(bytes.TrimSpace(b)) == "null" {
		return out, nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("a list's rows must be objects: %w", err)
	}
	return out, nil
}

func object(v any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil || out == nil {
		return nil, fmt.Errorf("a result must be an object")
	}
	return out, nil
}

// pick keeps the named fields of every map, plus the id. known are the names a field may take.
func pick(m map[string]any, names []string) map[string]any {
	out := make(map[string]any, len(names)+1)
	if id, ok := m["id"]; ok {
		out["id"] = id
	}
	for _, n := range names {
		if v, ok := m[n]; ok {
			out[n] = v
		}
	}
	return out
}

// checkFields refuses a requested field that no row carries and the summary does not know.
func checkFields(fields, summary []string, all []map[string]any) error {
	known := map[string]bool{"id": true}
	for _, n := range summary {
		known[n] = true
	}
	for _, m := range all {
		for k := range m {
			known[k] = true
		}
	}
	var unknown []string
	for _, f := range fields {
		if !known[f] {
			unknown = append(unknown, f)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	avail := make([]string, 0, len(known))
	for k := range known {
		avail = append(avail, k)
	}
	sort.Strings(avail)
	return apperr.New(apperr.CodeInvalid, "fields: unknown %s; available: %s", strings.Join(unknown, ", "), strings.Join(avail, ", "))
}

// shape applies the view or fields to rows; it returns them and the name of the view applied.
func shape(sel Select, summary []string, all []map[string]any) ([]any, string) {
	view, names := ViewSummary, summary
	switch {
	case len(sel.Fields) > 0:
		view, names = "fields", sel.Fields
	case sel.View == ViewFull:
		view, names = ViewFull, nil
	}
	page := make([]any, 0, len(all))
	for _, m := range all {
		if len(names) > 0 {
			page = append(page, pick(m, names))
		} else {
			page = append(page, m)
		}
	}
	return page, view
}

// Rows shapes a whole slice of items with no paging, for a result the tool pages itself (a service's own cursor) or
// that is bounded already. It returns the rows and the view applied.
func Rows(sel Select, summary []string, items any) ([]any, string, error) {
	if err := sel.validate(); err != nil {
		return nil, "", err
	}
	all, err := rows(items)
	if err != nil {
		return nil, "", err
	}
	if len(sel.Fields) > 0 {
		if err := checkFields(sel.Fields, summary, all); err != nil {
			return nil, "", err
		}
	}
	page, view := shape(sel, summary, all)
	return page, view, nil
}

// List returns one page of items (a slice of structs or maps, in the order the tool lists them) as
// {items, total, next_cursor?, view, ...}: the rows are shaped by the view and fields of sel.
func List(spec ListSpec, pg Paging, sel Select, items any) (map[string]any, error) {
	if err := sel.validate(); err != nil {
		return nil, err
	}
	if pg.Limit < 0 {
		return nil, apperr.New(apperr.CodeInvalid, "limit: must not be negative")
	}
	all, err := rows(items)
	if err != nil {
		return nil, err
	}
	if len(sel.Fields) > 0 {
		if err := checkFields(sel.Fields, spec.Summary, all); err != nil {
			return nil, err
		}
	}
	def, maxN := spec.Default, spec.Max
	if def <= 0 {
		def = DefaultPageSize
	}
	if maxN <= 0 {
		maxN = MaxPageSize
	}
	limit := def
	if pg.Limit > 0 {
		limit = min(pg.Limit, maxN)
	}
	start, err := decodePageCursor(pg.Cursor, spec.Scope)
	if err != nil {
		return nil, err
	}
	start = min(start, len(all))
	end := min(start+limit, len(all))
	page, view := shape(sel, spec.Summary, all[start:end])
	key := spec.Key
	if key == "" {
		key = "items"
	}
	out := map[string]any{key: page, "total": len(all), "view": view}
	if end < len(all) {
		out["next_cursor"] = encodePageCursor(end, spec.Scope)
	}
	for k, v := range spec.Extra {
		out[k] = v
	}
	return out, nil
}

// Ack is a change's compact acknowledgement: the id and the summary fields of v, or the whole of v for view full, or
// the fields asked for.
func Ack(sel Select, summary []string, v any) (any, error) {
	if err := sel.validate(); err != nil {
		return nil, err
	}
	if sel.View == ViewFull && len(sel.Fields) == 0 {
		return v, nil
	}
	m, err := object(v)
	if err != nil {
		return nil, err
	}
	names := summary
	if len(sel.Fields) > 0 {
		if err := checkFields(sel.Fields, summary, []map[string]any{m}); err != nil {
			return nil, err
		}
		names = sel.Fields
	}
	return pick(m, names), nil
}

// Narrow is a get tool's answer: the whole object, or only the fields asked for.
func Narrow(fields []string, v any) (any, error) {
	if len(fields) == 0 {
		return v, nil
	}
	return Ack(Select{Fields: fields}, nil, v)
}
