// Package spacemanmcp is the SpaceMan admin MCP (ADR-0063): SpaceMan's own API offered to a space's runs as MCP
// tools, one per API operation, executed in process with a secretless internal token's principal.
//
// The catalog is generated from the build's in-memory OpenAPI document and the API's Rule table. A reviewed
// classification (Table) puts every operation in a class; operations that need a person at the keyboard are excluded
// automatically from their rule (AutoExcluded). TestEveryOperationIsClassified keeps the table complete.
package spacemanmcp

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
	"github.com/aurimasniekis/go-spaceman/internal/api"
)

const (
	// MaxSlug is the longest server slug the gateway accepts (internal/gateway reSlug).
	MaxSlug = 31
	// Separator joins a server's slug and a tool name, as the gateway does.
	Separator = "__"
	// MaxToolName is the longest namespaced tool name: model APIs accept up to 64 characters.
	MaxToolName = 64

	// ArgBody and ArgIfMatch are the tool arguments that carry the request body and the If-Match version.
	ArgBody    = "body"
	ArgIfMatch = "if_match"

	maxDescription = 1024
)

var reToolName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Tool is one API operation as an MCP tool.
type Tool struct {
	// Name is the tool name without the server's slug: the operation ID with "-" replaced by "_".
	Name        string
	OperationID string
	Method      string
	// Path is the operation's path below the API prefix, with {param} placeholders.
	Path   string
	Class  Class
	Reason string
	Rule   api.Rule
	// Summary is the operation's summary; Tags are its OpenAPI tags (the UI groups tools by them).
	Summary string
	Tags    []string
	// Description is the operation's summary and description, with the class.
	Description string
	// InputSchema is a self-contained JSON Schema object: path and query parameters, body and if_match.
	InputSchema json.RawMessage
	PathParams  []string
	QueryParams []string
	// Body is set when the operation takes a JSON body; BodyRequired when it must.
	Body, BodyRequired bool
	// IfMatch is set when the operation takes If-Match; IfMatchRequired when it must.
	IfMatch, IfMatchRequired bool
	// Shape is set when the tool takes the view arguments (view, fields): a read of a list or of one object with an id.
	// ListKey is the response's array key for a list. Paged is set when the executor pages the list (limit, cursor), and
	// Capped when the API caps the rows it returns, so that the count is a lower bound.
	Shape, Paged, Capped bool
	ListKey              string
	// Ordered is set when the executor pages the list in the API's own order (every paged list but the keysetLists). APILimit is the
	// limit the executor sends the API of a Paged list that takes one (the API's maximum), and Window the rows the API
	// returns at most: a capped list reaches no further. Fields are the names the API's schema gives a row.
	Ordered          bool
	APILimit, Window int
	Fields           []string
	// Idempotent operations take an Idempotency-Key, which the executor derives from the call.
	Idempotent bool
	// EndpointOnly says why a space's runs never get the tool; only the external MCP endpoint offers it. Empty: both do.
	EndpointOnly string
}

// ReadOnly reports whether the tool only reads.
func (t *Tool) ReadOnly() bool { return t.Class == Read || t.Class == SensitiveRead }

// ApprovalRequired reports whether every call needs a person's approval, whatever the server's approval setting:
// dangerous tools always do (ADR-0063 §Decision 7; enforced by the gateway in AM-5).
func (t *Tool) ApprovalRequired() bool { return t.Class == Dangerous }

// FullName is the tool's name as a run sees it on the server with this slug.
func (t *Tool) FullName(slug string) string { return slug + Separator + t.Name }

// Catalog is every operation the SpaceMan MCP may offer, and why the others are excluded.
type Catalog struct {
	tools    []*Tool
	byName   map[string]*Tool
	excluded map[string]string
}

// RuleFunc returns an operation's authorization rule (api.Deps.RuleFor).
type RuleFunc func(op string) (api.Rule, bool)

// Build generates the catalog from the API document and its rules. It fails when an operation has no rule or no
// classification, or when a tool cannot be expressed (an unknown parameter kind, a name clash, a schema cycle).
func Build(spec *huma.OpenAPI, rules RuleFunc) (*Catalog, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	c := &Catalog{byName: map[string]*Tool{}, excluded: map[string]string{}}
	var problems []string
	for _, path := range sortedKeys(doc.Paths) {
		for _, method := range []string{"get", "post", "put", "patch", "delete"} {
			opRaw, ok := doc.Paths[path][method]
			if !ok {
				continue
			}
			var op operation
			if err := json.Unmarshal(opRaw, &op); err != nil {
				return nil, fmt.Errorf("%s %s: %w", method, path, err)
			}
			rule, ok := rules(op.OperationID)
			if !ok {
				problems = append(problems, op.OperationID+": no authorization rule")
				continue
			}
			e, ok := Classify(op.OperationID, rule)
			switch {
			case !ok:
				problems = append(problems, op.OperationID+": not classified")
				continue
			case e.Class == Excluded:
				c.excluded[op.OperationID] = e.Reason
				continue
			}
			t, err := newTool(op, strings.ToUpper(method), path, rule, e, doc.Components.Schemas)
			if err != nil {
				problems = append(problems, op.OperationID+": "+err.Error())
				continue
			}
			if prev, dup := c.byName[t.Name]; dup {
				problems = append(problems, fmt.Sprintf("%s: tool name %s already used by %s", op.OperationID, t.Name, prev.OperationID))
				continue
			}
			c.byName[t.Name] = t
			c.tools = append(c.tools, t)
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("spacemanmcp: %s", strings.Join(problems, "; "))
	}
	sort.Slice(c.tools, func(i, j int) bool { return c.tools[i].Name < c.tools[j].Name })
	return c, nil
}

// Tools returns every offerable tool, sorted by name.
func (c *Catalog) Tools() []*Tool { return append([]*Tool(nil), c.tools...) }

// Tool returns the tool with this name (without the slug).
func (c *Catalog) Tool(name string) (*Tool, bool) {
	t, ok := c.byName[name]
	return t, ok
}

// Excluded returns the excluded operation IDs with the reason.
func (c *Catalog) Excluded() map[string]string {
	out := make(map[string]string, len(c.excluded))
	for k, v := range c.excluded {
		out[k] = v
	}
	return out
}

type operation struct {
	OperationID string   `json:"operationId"`
	Summary     string   `json:"summary"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Parameters  []struct {
		Name        string `json:"name"`
		In          string `json:"in"`
		Description string `json:"description"`
		Required    bool   `json:"required"`
		Schema      any    `json:"schema"`
	} `json:"parameters"`
	Responses map[string]struct {
		Content map[string]map[string]any `json:"content"`
	} `json:"responses"`
	RequestBody *struct {
		Required bool                      `json:"required"`
		Content  map[string]map[string]any `json:"content"`
	} `json:"requestBody"`
}

func newTool(op operation, method, path string, rule api.Rule, e Entry, components map[string]any) (*Tool, error) {
	t := &Tool{Name: strings.ReplaceAll(op.OperationID, "-", "_"), OperationID: op.OperationID, Method: method, Path: path,
		Class: e.Class, Reason: e.Reason, EndpointOnly: endpointOnly[op.OperationID], Rule: rule, Summary: op.Summary, Tags: append([]string{}, op.Tags...)}
	if !reToolName.MatchString(t.Name) {
		return nil, fmt.Errorf("tool name %q is not [a-z][a-z0-9_]*", t.Name)
	}
	if len(t.FullName(strings.Repeat("s", MaxSlug))) > MaxToolName {
		return nil, fmt.Errorf("tool name %q is too long for a %d-character slug", t.Name, MaxSlug)
	}
	props := map[string]any{}
	var required []string
	if method == "GET" && (e.Class == Read || e.Class == SensitiveRead) {
		var hasID bool
		t.ListKey, hasID, t.Fields = responseShape(op, components)
		t.Shape = t.ListKey != "" || hasID
		queried := map[string]bool{}
		var apiMax int
		for _, p := range op.Parameters {
			if p.In == "query" {
				queried[p.Name] = true
				if m, _ := p.Schema.(map[string]any); p.Name == ArgLimit && m != nil {
					if f, ok := m["maximum"].(float64); ok {
						apiMax = int(f)
					}
				}
			}
		}
		t.Paged = t.ListKey != "" && (!queried[ArgCursor] || !queried[ArgLimit])
		t.Ordered = t.Paged && !keysetLists[op.OperationID]
		if t.Paged && queried[ArgLimit] {
			// The API returns at most its limit of rows: ask for all it can give, and count them as a lower bound.
			t.Capped, t.APILimit = true, apiMax
			t.Window = apiMax
		}
	}
	add := func(name string, schema any, req bool) error {
		if _, dup := props[name]; dup {
			return fmt.Errorf("argument %q appears twice", name)
		}
		props[name] = schema
		if req {
			required = append(required, name)
		}
		return nil
	}
	for _, p := range op.Parameters {
		switch p.In {
		case "path", "query":
			if t.Paged && p.In == "query" && (p.Name == ArgLimit || p.Name == ArgCursor) {
				continue // the executor pages the list: its limit and cursor replace the API's
			}
			s, err := inline(p.Schema, components, 0)
			if err != nil {
				return nil, err
			}
			m, _ := s.(map[string]any)
			if m == nil {
				m = map[string]any{}
			}
			if p.Description != "" {
				m["description"] = p.Description
			}
			if n := pageDefaults[op.OperationID]; n > 0 && p.Name == ArgLimit {
				m["default"] = n
			}
			if p.Name == ArgBody || p.Name == ArgIfMatch {
				return nil, fmt.Errorf("parameter %q clashes with a tool argument", p.Name)
			}
			if err := add(p.Name, m, p.In == "path" || p.Required); err != nil {
				return nil, err
			}
			if p.In == "path" {
				t.PathParams = append(t.PathParams, p.Name)
			} else {
				t.QueryParams = append(t.QueryParams, p.Name)
			}
		case "header":
			switch p.Name {
			case "If-Match":
				// Most If-Match headers are required (SM-API-002: a missing one is a 428), though the OpenAPI header is
				// not marked so, to keep the REST answer a 428 rather than a validation error. Operations whose handler
				// also works without one (a missing header means create or overwrite) use api.OptionalIfMatch, whose
				// description carries api.OptionalIfMatchMarker; those stay optional here and make no 428 promise.
				t.IfMatch = true
				t.IfMatchRequired = !strings.Contains(p.Description, api.OptionalIfMatchMarker)
				desc := "Optional: the resource's current version (its version field or ETag, e.g. 3). With it the update is checked against that version (a stale one is a conflict); without it the resource is created or overwritten"
				if t.IfMatchRequired {
					desc = "Required: the resource's current version (its version field or ETag, e.g. 3); read it first. A missing version is refused (428) and a stale one is a conflict"
				}
				if err := add(ArgIfMatch, map[string]any{"type": "string", "description": desc}, t.IfMatchRequired); err != nil {
					return nil, err
				}
			case "Idempotency-Key":
				t.Idempotent = true // derived by the executor, not an argument
			default:
				return nil, fmt.Errorf("header parameter %q is not supported", p.Name)
			}
		default:
			return nil, fmt.Errorf("%s parameter %q is not supported", p.In, p.Name)
		}
	}
	if rb := op.RequestBody; rb != nil {
		media, ok := rb.Content["application/json"]
		if !ok || len(rb.Content) != 1 {
			return nil, fmt.Errorf("request body is not JSON only")
		}
		s, err := inline(media["schema"], components, 0)
		if err != nil {
			return nil, err
		}
		t.Body, t.BodyRequired = true, rb.Required
		if err := add(ArgBody, s, rb.Required); err != nil {
			return nil, err
		}
	}
	if t.Shape {
		if err := add(ArgView, map[string]any{"type": "string", "enum": []string{ViewSimple, ViewAdvanced}, "default": ViewSimple,
			"description": "simple (default): ids, names, status, kind and dates only; advanced: every field of the API's object"}, false); err != nil {
			return nil, err
		}
		if err := add(ArgFields, map[string]any{"type": "array", "items": map[string]any{"type": "string"},
			"description": "an allow-list of top-level field names to return instead of the view's fields (the id is always kept); unknown names are refused"}, false); err != nil {
			return nil, err
		}
	}
	if t.Paged {
		if err := add(ArgLimit, map[string]any{"type": "integer", "minimum": 1, "maximum": agenttools.MaxPageSize,
			"description": "rows per page: default 20, at most 100"}, false); err != nil {
			return nil, err
		}
		if err := add(ArgCursor, map[string]any{"type": "string",
			"description": "next_cursor from the previous page; use it with the same other arguments. A row that stays in the list for the whole walk is returned exactly once"}, false); err != nil {
			return nil, err
		}
	}
	sort.Strings(required)
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	var err error
	if t.InputSchema, err = json.Marshal(schema); err != nil {
		return nil, err
	}
	t.Description = describe(op, e, t.IfMatchRequired, t.hint())
	return t, nil
}

// hint ends the description of a tool that takes the view arguments.
func (t *Tool) hint() string {
	if !t.Shape {
		return ""
	}
	h := shapeHint
	if t.Ordered {
		h += " Pages in the API's own order (limit, cursor): if the list is reordered between pages, a row may be skipped or repeated."
	}
	if t.Capped {
		if t.Window > 0 {
			h += fmt.Sprintf(" The API returns at most %d rows, so total_at_least is a lower bound and the rest is out of reach: narrow with the filters.", t.Window)
		} else {
			h += " The API caps the rows it returns, so total_at_least is a lower bound: narrow with the filters."
		}
	}
	return h
}

func describe(op operation, e Entry, ifMatchRequired bool, hint string) string {
	d := strings.TrimSpace(op.Summary)
	if desc := strings.TrimSpace(op.Description); desc != "" {
		if d != "" {
			d += ". "
		}
		d += desc
	}
	if d == "" {
		d = op.OperationID
	}
	if ifMatchRequired {
		d += ". Requires if_match: the resource's current version (read it first), or the call is refused with 428"
	}
	prefix := "[SpaceMan · " + string(e.Class) + "] "
	if len(prefix)+len(d)+len(hint) > maxDescription {
		d = truncateUTF8(d, maxDescription-len(prefix)-len(hint)-len("…")) + "…"
	}
	return prefix + d + hint
}

func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

const maxSchemaDepth = 64

// inline returns schema with every "$ref" to a component replaced by the component itself, without huma's read-only
// "$schema" link property. It fails on a reference cycle (a tool's schema must be self-contained).
func inline(schema any, components map[string]any, depth int) (any, error) {
	if depth > maxSchemaDepth {
		return nil, fmt.Errorf("schema nests deeper than %d levels (a reference cycle?)", maxSchemaDepth)
	}
	switch v := schema.(type) {
	case map[string]any:
		if ref, ok := v["$ref"].(string); ok {
			name, found := strings.CutPrefix(ref, "#/components/schemas/")
			target, exists := components[name]
			if !found || !exists {
				return nil, fmt.Errorf("unresolvable schema reference %q", ref)
			}
			return inline(target, components, depth+1)
		}
		out := make(map[string]any, len(v))
		for k, x := range v {
			y, err := inline(x, components, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = y
		}
		if props, ok := out["properties"].(map[string]any); ok {
			if _, has := props["$schema"]; has {
				delete(props, "$schema")
				if req, ok := out["required"].([]any); ok {
					kept := req[:0:0]
					for _, r := range req {
						if r != "$schema" {
							kept = append(kept, r)
						}
					}
					out["required"] = kept
				}
			}
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			y, err := inline(x, components, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = y
		}
		return out, nil
	}
	return schema, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
