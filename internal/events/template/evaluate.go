package template

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Event is one delivered event (the go-pulse envelope fields SpaceMan uses).
type Event struct {
	ID          string
	Subject     string
	Type        string
	Source      string
	ContentType string
	Time        time.Time
	Data        []byte
	// Depth is the raw spaceman-depth header (ADR-0049): SpaceMan's own extension, not part of the Pulse envelope.
	// Definitions never see it; ingestion uses it to bound automation depth.
	Depth string
}

// Result is the outcome of applying a bound definition to an event.
type Result struct {
	// Accepted is false when a filter rejected the event (not an error: the event is acknowledged and recorded).
	Accepted     bool
	SkipReason   string
	Title        string
	Body         string
	Instructions string
	Correlation  string
	Urgency      string
}

// MaxKey is the longest dedup or correlation key the inbox takes, in bytes.
const MaxKey = 256

// BoundKey keeps a dedup or correlation key within MaxKey. A key that fits is returned as it is; a longer one becomes
// its start, then "#" and the SHA-256 of the whole key, so two long keys that begin alike stay apart.
func BoundKey(key string) string {
	if len(key) <= MaxKey {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	tail := "#" + hex.EncodeToString(sum[:])
	cut := MaxKey - len(tail)
	for cut > 0 && !utf8.RuneStart(key[cut]) {
		cut--
	}
	return key[:cut] + tail
}

// ErrInvalid marks an event that does not satisfy the definition's input requirements; it goes to quarantine.
var ErrInvalid = errors.New("invalid event")

func decode(data []byte) (any, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	if !json.Valid(data) {
		return string(data), nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func eventMap(e Event) map[string]any {
	return map[string]any{"id": e.ID, "subject": e.Subject, "type": e.Type, "source": e.Source, "content_type": e.ContentType,
		"time": e.Time.UTC().Format(time.RFC3339Nano)}
}

func (f Filter) match(root map[string]any) bool {
	v, ok := Lookup(root, f.Path)
	switch f.Op {
	case "exists":
		return ok && v != nil
	case "absent":
		return !ok || v == nil
	}
	s := stringify(v)
	switch f.Op {
	case "eq":
		return ok && s == f.Value
	case "ne":
		return !ok || s != f.Value
	case "in":
		for _, x := range f.Values {
			if ok && s == x {
				return true
			}
		}
		return false
	case "prefix":
		return ok && strings.HasPrefix(s, f.Value)
	}
	return false
}

// scopePaths are the payload paths that scope a subscription to a repository (the GitHub built-ins' schema_version,
// repository and owner filters).
var scopePaths = map[string]bool{"data.schema_version": true, "data.repository.full_name": true, "data.repository.owner.login": true}

// InScope reports whether the event is inside the subscription's repository scope: it applies only the bound filters on
// data.schema_version, data.repository.full_name and data.repository.owner.login and ignores every other filter. An event
// the filters otherwise drop therefore still counts, which is how event waits see completions the CI templates filter
// out by default (ADR-0123 §5.1). A payload that is not decodable JSON is not in scope.
func (b *Bound) InScope(e Event) bool {
	data, err := decode(e.Data)
	if err != nil {
		return false
	}
	root := Context{Event: eventMap(e), Data: data, Vars: b.Vars}.root()
	for _, f := range b.Filters {
		if scopePaths[f.Path] && !f.match(root) {
			return false
		}
	}
	return true
}

// Repository scope paths (ADR-0123 §4).
const (
	repoPath  = "data.repository.full_name"
	ownerPath = "data.repository.owner.login"
)

// repoFilters are the bound filters on the repository or its owner, whatever their operator.
func (b *Bound) repoFilters() []Filter {
	var out []Filter
	for _, f := range b.Filters {
		if f.Path == repoPath || f.Path == ownerPath {
			out = append(out, f)
		}
	}
	return out
}

// AccountWide reports whether the subscription has no filter of any operator on the repository or its owner: it
// delivers every repository of its account (ADR-0123 §4 (3)). It is the one definition ingestion (coverage evidence) and
// the wait coverage check (Admits) share: a subscription with an ne, in, prefix, exists or absent filter on those paths
// is not account-wide, so it never leaves coverage evidence and covers a repository only through Admits.
func (b *Bound) AccountWide() bool { return len(b.repoFilters()) == 0 }

// Admits reports whether the subscription's repository scope names the repository (owner/name; compared without regard
// to case, as GitHub does): every filter on the repository or its owner admits it, and at least one of them is an eq or
// in filter that names it (ADR-0123 §4 (2)). An account-wide subscription admits nothing here: it covers a repository
// only with evidence of having delivered it. A scope made only of ne, prefix, exists or absent filters names no
// repository and admits nothing either.
func (b *Bound) Admits(repository string) bool {
	owner, _, ok := strings.Cut(repository, "/")
	if !ok {
		return false
	}
	named := false
	for _, f := range b.repoFilters() {
		v := repository
		if f.Path == ownerPath {
			v = owner
		}
		switch f.Op {
		case "eq":
			if !strings.EqualFold(f.Value, v) {
				return false
			}
			named = true
		case "in":
			in := false
			for _, x := range f.Values {
				in = in || strings.EqualFold(x, v)
			}
			if !in {
				return false
			}
			named = true
		case "ne":
			if strings.EqualFold(f.Value, v) {
				return false
			}
		case "prefix":
			if !strings.HasPrefix(strings.ToLower(v), strings.ToLower(f.Value)) {
				return false
			}
		case "absent":
			return false
		}
	}
	return named
}

// AdmitsBelow reports whether the subscription's scope is a group of the repository: a prefix filter on the full name
// that ends at a path segment names it, and no other filter on the repository or its owner excludes it (ADR-0129: a
// GitLab subscription scoped by group covers that group's projects).
func (b *Bound) AdmitsBelow(repository string) bool {
	owner, _, ok := strings.Cut(repository, "/")
	if !ok {
		return false
	}
	named := false
	for _, f := range b.repoFilters() {
		v := repository
		if f.Path == ownerPath {
			v = owner
		}
		switch f.Op {
		case "eq":
			if !strings.EqualFold(f.Value, v) {
				return false
			}
		case "in":
			if !slices.ContainsFunc(f.Values, func(x string) bool { return strings.EqualFold(x, v) }) {
				return false
			}
		case "ne":
			if strings.EqualFold(f.Value, v) {
				return false
			}
		case "prefix":
			if !strings.HasPrefix(strings.ToLower(v), strings.ToLower(f.Value)) {
				return false
			}
			named = named || (f.Path == repoPath && strings.HasSuffix(f.Value, "/"))
		case "absent":
			return false
		}
	}
	return named
}

// FiltersMatch reports whether an event passes every filter (the generic event-wait matcher, ADR-0123 §3.1), as Apply's
// filters see it: a payload that is not JSON is its text. Filter values are literal (no placeholders).
func FiltersMatch(e Event, filters []Filter) bool {
	data, err := decode(e.Data)
	if err != nil {
		return false
	}
	root := Context{Event: eventMap(e), Data: data}.root()
	for _, f := range filters {
		if !f.match(root) {
			return false
		}
	}
	return true
}

// Apply validates, filters and renders an event. It returns ErrInvalid (wrapped) for events that fail the input schema;
// a filtered event is a Result with Accepted=false.
func (b *Bound) Apply(e Event) (*Result, error) {
	data, err := decode(e.Data)
	if err != nil {
		return nil, fmt.Errorf("%w: payload is not decodable JSON: %w", ErrInvalid, err)
	}
	if b.schema != nil {
		inst, err := decode(e.Data)
		if err == nil {
			err = b.schema.Validate(normalizeNumbers(inst))
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
	}
	ctx := Context{Event: eventMap(e), Data: data, Vars: b.Vars}
	root := ctx.root()
	for _, f := range b.Filters {
		if !f.match(root) {
			return &Result{Accepted: false, SkipReason: fmt.Sprintf("filter %s %s did not match", f.Path, f.Op)}, nil
		}
	}
	if b.Def.FactsOnly {
		return &Result{Accepted: false, SkipReason: FactsOnlySkipReason}, nil
	}
	r := &Result{Accepted: true, Urgency: b.Def.Urgency}
	if r.Urgency == "" {
		r.Urgency = "normal"
	}
	for _, x := range []struct {
		dst  *string
		tmpl string
		max  int
		vars bool
	}{{&r.Title, b.Def.Title, MaxTitle, false}, {&r.Body, b.Def.Body, MaxBody, false}, {&r.Instructions, b.Def.Instructions, MaxInstructions, true},
		{&r.Correlation, b.Def.Correlation, 0, false}} {
		c := ctx
		if x.vars {
			// Trusted instructions see only the template's variables, also for versions stored before validation
			// refused event references in them.
			c = Context{Vars: ctx.Vars}
		}
		if *x.dst, err = Render(x.tmpl, c, x.max); err != nil {
			return nil, err
		}
	}
	// A rendered key is not cut like text: the mark Render appends would put it over the inbox's limit.
	r.Correlation = BoundKey(r.Correlation)
	r.Title = strings.Join(strings.Fields(r.Title), " ")
	if r.Title == "" {
		r.Title = e.Type
	}
	return r, nil
}

// normalizeNumbers converts json.Number to float64 for the schema validator.
func normalizeNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		for k, val := range x {
			x[k] = normalizeNumbers(val)
		}
	case []any:
		for i, val := range x {
			x[i] = normalizeNumbers(val)
		}
	}
	return v
}
