package cli

import (
	"strings"
	"testing"
)

// The node table's STATE shows a drain (effective_state), and state from a central without that field.
func TestNodeListState(t *testing.T) {
	var b strings.Builder
	body := []byte(`{"items":[{"id":"nod_a","state":"active","effective_state":"draining"},{"id":"nod_b","state":"disabled"}]}`)
	if err := render(&b, FormatTable, body, view{items: "items", cols: nodeCols}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], "draining") || strings.Contains(lines[1], "active") || !strings.Contains(lines[2], "disabled") {
		t.Fatalf("table:\n%s", b.String())
	}
}
