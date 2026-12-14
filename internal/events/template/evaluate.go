package template

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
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

// AccountWide reports whether the subscription has no repository or owner filter: it delivers every repository of its
// account (ADR-0123 §4 (3)).
func (b *Bound) AccountWide() bool {
	for _, f := range b.Filters {
		if f.Path == "data.repository.full_name" || f.Path == "data.repository.owner.login" {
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
		{&r.Correlation, b.Def.Correlation, 256, false}} {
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
