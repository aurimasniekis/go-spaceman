package gitlab

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func FuzzNormalise(f *testing.F) {
	files, err := filepath.Glob(filepath.Join("testdata", "derived", "*.json"))
	if err != nil || len(files) == 0 {
		f.Fatal("no samples", err)
	}
	for _, p := range files {
		f.Add(sample(f, strings.TrimSuffix(filepath.Base(p), ".json")))
	}
	f.Add([]byte(`{"object_kind":"pipeline","project":{"path_with_namespace":"a/b"},"source_pipeline":{}}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		ev, err := Normalise(body, testOptions)
		if err != nil {
			return
		}
		if len(ev.Data.ForStorage()) > MaxData || !json.Valid(ev.Data.ForStorage()) {
			t.Fatalf("size %d", len(ev.Data.ForStorage()))
		}
		data, err := ev.Data.Filter(func(string) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			return // numbers beyond float64 are valid JSON
		}
		if _, ok := doc[refsKey]; ok {
			t.Fatal("marks left")
		}
		// Member names come from the allowlist only.
		if bad := forbidden(doc); len(bad) != 0 {
			t.Fatalf("forbidden members: %v", bad)
		}
		if up := at(doc, "payload.source_pipeline"); up != nil {
			p, _ := at(up, "project.path_with_namespace").(string)
			if !strings.EqualFold(p, ev.Project) {
				t.Fatalf("foreign upstream left: %s", data)
			}
		}
	})
}
