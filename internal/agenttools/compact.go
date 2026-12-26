package agenttools

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
)

// Compact results. The tools a run calls are used by models whose context is the scarce resource, so a list tool
// returns one page of compact rows, and a tool that changes something acknowledges it with the id, the new state and
// the key fields, not the whole object. The arguments are the same everywhere (embed them in a tool's input):
//
//   - limit and cursor page a list: next_cursor is set when more rows remain, and is passed back as cursor with the
//     same other arguments. A malformed cursor, or one from another space, tool or filter, is refused. Paging is a pure
//     keyset walk: every list is ordered by a key a row keeps for its whole life (its id, its creation time, an
//     immutable slug or name) and then by its id, the cursor carries the (key, id) of the last row returned, and the
//     next page holds the rows that sort strictly after it. The guarantee: a row that matches the
//     list from the first page to the last is returned exactly once. A row that joins the list during the walk is
//     returned if it sorts after the cursor; one that leaves it is not returned after it left. Nothing depends on a
//     row's place in the list (a queue position), so moving, inserting or removing other rows never skips or repeats one.
//   - view is "summary" (the default: compact rows without the long text fields) or "full" (every field).
//   - fields is an allow-list of top-level field names that overrides view; the row's id is always kept. A name no row
//     of the result carries and the type does not have is refused, with the names that are available; a field of the
//     type that is empty in every row comes back absent.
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
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor from the previous page; use it with the same other arguments. Paging is stable: a row that stays in the list for the whole walk is returned exactly once, whatever changes between pages"`
}

// Select is the choice of fields for rows and acknowledgements: embed it in a tool's input.
type Select struct {
	View   string   `json:"view,omitempty" jsonschema:"summary (default: compact rows without long text such as bodies and results) or full (every field)"`
	Fields []string `json:"fields,omitempty" jsonschema:"an allow-list of top-level field names to return instead of the view's fields (the id is always kept); unknown names are refused"`
	// Known are field names accepted besides the item type's and the rows' own: for rows that are untyped maps, the
	// names the API's schema declares (a field no row carries, as of an empty list, is then not refused). Not an input.
	Known []string `json:"-"`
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
	// Scope names the space, the tool and the filters of this call: a cursor is only valid with the scope that issued it.
	Scope string
	// Ordered keeps the rows in the order given (a service's own order: a queue, a caller-chosen sort) instead of sorting
	// them, and pages by the last row's id plus its offset: when the list is reordered between pages, a row may be
	// skipped or repeated. Sort and Desc are ignored. Use it only where the order is not on keys that never change.
	Ordered bool
	// Sort is the row's paging key (strings compare bytewise: use NumKey and TimeKey); rows sort by it, then by id. It
	// must never change while the row exists (an id, a creation time, an immutable slug): a key that changes, or one
	// derived from the row's place among others (a queue position), breaks the paging guarantee. A row without an id is
	// identified by its key, which must then be unique. Desc reverses the order. The default is the id, ascending.
	Sort func(row map[string]any) string
	Desc bool
	// Capped says the tool loaded only a capped number of rows, so the count is a lower bound (total_at_least).
	Capped bool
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

// cursorToken is the keyset position of a page's end: the paging key (K) and identity (A) of the last row returned. The
// next page holds the rows whose (key, id) sorts strictly after (K, A). The row itself is never looked up, so it does
// not matter whether it is still there.
type cursorToken struct {
	A string `json:"a"`
	K string `json:"k"`
	S string `json:"s"`
}

func scopeTag(scope string) string {
	h := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(h[:4])
}

func encodePageCursor(id, key, scope string) string {
	b, _ := json.Marshal(cursorToken{A: id, K: key, S: scopeTag(scope)})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodePageCursor(s, scope string) (*cursorToken, error) {
	if s == "" {
		return nil, nil
	}
	bad := apperr.New(apperr.CodeInvalid, "cursor: not a cursor of this list; pass next_cursor from a previous call with the same arguments")
	b, err := base64.RawURLEncoding.DecodeString(s)
	var c cursorToken
	if err != nil || json.Unmarshal(b, &c) != nil || c.S != scopeTag(scope) || encodePageCursor(c.A, c.K, scope) != s {
		return nil, bad
	}
	return &c, nil
}

// NumKey and TimeKey make sort keys that compare right as strings: a number or an RFC 3339 time, zero padded.
func NumKey(n int64) string { return fmt.Sprintf("%020d", n) }

// TimeKey is the sort key of a JSON time value (an RFC 3339 string); a missing or unparsable one sorts first.
func TimeKey(v any) string {
	s, _ := v.(string)
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return NumKey(0)
	}
	return NumKey(t.UnixNano())
}

// Str is a row field as a string ("" when absent or not a string).
func Str(m map[string]any, name string) string {
	s, _ := m[name].(string)
	return s
}

// Int is a row field as a number (0 when absent).
func Int(m map[string]any, name string) int64 {
	n, _ := m[name].(json.Number)
	i, _ := n.Int64()
	return i
}

func identity(m map[string]any, key string) string {
	if id := Str(m, "id"); id != "" {
		return id
	}
	return key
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

// fieldNames are the JSON names of the fields a value of type typ marshals with (omitempty ones included), or nil when
// they cannot be told from the type (a map, an interface, a type with its own marshaler).
func fieldNames(typ reflect.Type) map[string]bool {
	for typ != nil && (typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array) {
		typ = typ.Elem()
	}
	if typ == nil || typ.Kind() != reflect.Struct {
		return nil
	}
	if typ.Implements(marshalerType) || reflect.PointerTo(typ).Implements(marshalerType) {
		return nil
	}
	names := map[string]bool{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			tag, hasTag := f.Tag.Lookup("json")
			name, _, _ := strings.Cut(tag, ",")
			switch {
			case name == "-" && tag == "-":
				continue
			case f.Anonymous && name == "":
				ft := f.Type
				if ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft.Kind() == reflect.Struct {
					walk(ft)
					continue
				}
			case !f.IsExported():
				continue
			}
			if !hasTag || name == "" {
				name = f.Name
			}
			names[name] = true
		}
	}
	walk(typ)
	return names
}

var marshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()

// checkFields refuses a requested field that is not a field of the type (typ: the item or object type), the summary or
// a row. A field of the type is accepted even when no row carries it: it comes back absent.
func checkFields(fields, summary, extra []string, typ reflect.Type, all []map[string]any) error {
	known := map[string]bool{"id": true}
	for _, n := range extra {
		known[n] = true
	}
	for _, n := range summary {
		known[n] = true
	}
	for n := range fieldNames(typ) {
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
		if err := checkFields(sel.Fields, summary, sel.Known, reflect.TypeOf(items), all); err != nil {
			return nil, "", err
		}
	}
	page, view := shape(sel, summary, all)
	return page, view, nil
}

// List returns one page of items (a slice of structs or maps) as {items, total, next_cursor?, view, ...}: the rows are
// sorted by spec.Sort (and the id), shaped by the view and fields of sel, and paged by keyset: the page holds the rows
// that sort strictly after the cursor's (key, id).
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
		if err := checkFields(sel.Fields, spec.Summary, sel.Known, reflect.TypeOf(items), all); err != nil {
			return nil, err
		}
	}
	cur, err := decodePageCursor(pg.Cursor, spec.Scope)
	if err != nil {
		return nil, err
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
	sortKey := spec.Sort
	if sortKey == nil {
		sortKey = func(m map[string]any) string { return Str(m, "id") }
	}
	type keyed struct {
		key, id string
		row     map[string]any
	}
	ks := make([]keyed, len(all))
	for i, m := range all {
		k := sortKey(m)
		ks[i] = keyed{k, identity(m, k), m}
	}
	after := func(k, id, ck, cid string) bool { // does (k, id) come after (ck, cid) in the list's order?
		c := strings.Compare(k, ck)
		if c == 0 {
			c = strings.Compare(id, cid)
		}
		if spec.Desc {
			return c < 0
		}
		return c > 0
	}
	start := 0
	if spec.Ordered {
		start = orderedStart(cur, len(ks), func(i int) string { return ks[i].id })
	} else {
		sort.SliceStable(ks, func(i, j int) bool { return after(ks[j].key, ks[j].id, ks[i].key, ks[i].id) })
		if cur != nil { // the first row that sorts strictly after the cursor's (key, id)
			start = sort.Search(len(ks), func(i int) bool { return after(ks[i].key, ks[i].id, cur.K, cur.A) })
		}
	}
	end := min(start+limit, len(ks))
	page := make([]map[string]any, 0, end-start)
	for _, x := range ks[start:end] {
		page = append(page, x.row)
	}
	shaped, view := shape(sel, spec.Summary, page)
	key := spec.Key
	if key == "" {
		key = "items"
	}
	out := map[string]any{key: shaped, "view": view}
	if spec.Capped {
		out["total_at_least"] = len(ks)
	} else {
		out["total"] = len(ks)
	}
	if end < len(ks) && end > start {
		if spec.Ordered {
			out["next_cursor"] = encodePageCursor(ks[end-1].id, strconv.Itoa(end), spec.Scope)
		} else {
			out["next_cursor"] = encodePageCursor(ks[end-1].id, ks[end-1].key, spec.Scope)
		}
	}
	for k, v := range spec.Extra {
		out[k] = v
	}
	return out, nil
}

// orderedStart is where an Ordered page starts: after the row of the cursor (its id and the offset just past it). The row
// is looked for at its offset first, then anywhere, so a list that only gained or lost rows elsewhere still resumes
// after it; a row that is gone resumes at the offset.
func orderedStart(cur *cursorToken, n int, id func(i int) string) int {
	if cur == nil {
		return 0
	}
	off, err := strconv.Atoi(cur.K)
	if err != nil || off < 0 {
		off = 0
	}
	off = min(off, n)
	if off > 0 && id(off-1) == cur.A {
		return off
	}
	for i := 0; i < n; i++ {
		if id(i) == cur.A {
			return i + 1
		}
	}
	return off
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
		if err := checkFields(sel.Fields, summary, sel.Known, reflect.TypeOf(v), []map[string]any{m}); err != nil {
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
