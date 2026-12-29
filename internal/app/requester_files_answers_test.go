package app_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/app"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
	"github.com/aurimasniekis/go-spaceman/internal/requesterfiles"
)

// ADR-0132: who handed a file over is left out of every answer without full read, and one function does it for a fixed
// set of answer types. This walks the OpenAPI answers, so an operation that starts to answer with a handed-over file in
// another type fails here instead of showing the field.
func TestEveryRequesterFileAnswerIsHandled(t *testing.T) {
	t.Parallel()
	// Types the rule leaves as they are, each with the reason and the permission every operation answering with it needs.
	exempt := map[reflect.Type]struct {
		reason string
		needs  authz.Permission
	}{
		reflect.TypeFor[queue.Selection](): {"queue-next needs queue:read, which is full read of the task it carries", authz.QueueRead},
	}

	d := app.SpecDeps()
	a := api.Register(http.NewServeMux(), d)
	spec := a.OpenAPI()
	registry := spec.Components.Schemas
	fileType := reflect.TypeFor[requesterfiles.File]()

	var reaches func(s *huma.Schema, seen map[string]bool) bool
	reaches = func(s *huma.Schema, seen map[string]bool) bool {
		if s == nil {
			return false
		}
		if s.Ref != "" {
			if seen[s.Ref] {
				return false
			}
			seen[s.Ref] = true
			return registry.TypeFromRef(s.Ref) == fileType || reaches(registry.SchemaFromRef(s.Ref), seen)
		}
		next := slices.Concat([]*huma.Schema{s.Items, s.Not}, s.OneOf, s.AnyOf, s.AllOf)
		if extra, ok := s.AdditionalProperties.(*huma.Schema); ok {
			next = append(next, extra)
		}
		for _, p := range s.Properties {
			next = append(next, p)
		}
		return slices.ContainsFunc(next, func(n *huma.Schema) bool { return reaches(n, seen) })
	}

	found, used := map[string]bool{}, map[reflect.Type]bool{}
	for _, item := range spec.Paths {
		for _, op := range []*huma.Operation{item.Get, item.Post, item.Put, item.Patch, item.Delete} {
			if op == nil {
				continue
			}
			for status, res := range op.Responses {
				for _, media := range res.Content {
					if !reaches(media.Schema, map[string]bool{}) {
						continue
					}
					found[op.OperationID] = true
					typ := registry.TypeFromRef(media.Schema.Ref)
					if typ == nil {
						t.Errorf("%s: the answer with a handed-over file has no named type; hideHandlers cannot handle it", op.OperationID)
						continue
					}
					if e, ok := exempt[typ]; ok {
						used[typ] = true
						if rule, _ := d.RuleFor(op.OperationID); rule.Perm != e.needs || rule.Own != (authz.Permission{}) {
							t.Errorf("%s: %s is exempt because %s, but its rule is %+v", op.OperationID, typ, e.reason, rule)
						}
						continue
					}
					checkHidden(t, a, op, status, typ)
				}
			}
		}
	}
	for _, id := range []string{"list-tasks", "get-task", "get-inbox-item", "queue-next"} {
		if !found[id] {
			t.Errorf("%s not found: the walk misses answers", id)
		}
	}
	for typ := range exempt {
		if !used[typ] {
			t.Errorf("%s is exempt but no answer has it", typ)
		}
	}
}

// checkHidden fills an answer of type typ with handed-over files and runs it through the API's transformers as a caller
// without any permission.
func checkHidden(t *testing.T, a huma.API, op *huma.Operation, status string, typ reflect.Type) {
	t.Helper()
	const marker = "handed-over-by-marker"
	v := reflect.New(typ)
	fillRequesterFiles(v.Elem(), marker, map[reflect.Type]bool{})
	marshal := func(x any) string {
		t.Helper()
		b, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !strings.Contains(marshal(v.Interface()), marker) {
		t.Fatalf("%s: no handed-over file could be put into %s", op.OperationID, typ)
	}
	ctx := humatest.NewContext(op, httptest.NewRequest(op.Method, "/", nil), httptest.NewRecorder())
	out, err := a.Transform(ctx, status, v.Interface())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(marshal(out), marker) {
		t.Errorf("%s: hideHandlers does not handle %s: handle it, or exempt it here with a reason", op.OperationID, typ)
	}
}

// fillRequesterFiles gives every place in v that can hold a handed-over file one that names marker as who handed it over.
func fillRequesterFiles(v reflect.Value, marker string, path map[reflect.Type]bool) {
	typ := v.Type()
	if typ == reflect.TypeFor[requesterfiles.File]() {
		v.FieldByName("HandedOverBy").SetString(marker)
		return
	}
	if path[typ] {
		return
	}
	path[typ] = true
	defer delete(path, typ)
	switch typ.Kind() {
	case reflect.Pointer:
		p := reflect.New(typ.Elem())
		fillRequesterFiles(p.Elem(), marker, path)
		v.Set(p)
	case reflect.Slice:
		s := reflect.MakeSlice(typ, 1, 1)
		fillRequesterFiles(s.Index(0), marker, path)
		v.Set(s)
	case reflect.Struct:
		for i := range typ.NumField() {
			if typ.Field(i).IsExported() {
				fillRequesterFiles(v.Field(i), marker, path)
			}
		}
	}
}
