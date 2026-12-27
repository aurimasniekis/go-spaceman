package cli

import (
	"strings"
	"testing"
)

// SM-LIMIT-011: the table of a node's slots lists the spaces below the counts, one line each.
func TestNodeSlotsTable(t *testing.T) {
	body := []byte(`{"node_id":"nod_a","version":3,"capacity":4,"used":3,"moving":0,"held":1,"reserved":0,"free":0,"reserved_total":1,"spaces":[
		{"space_id":"spc_a","name":"Alpha","slug":"alpha","in_use":3,"reserved_slots":2,"reservation_counts":false},
		{"space_id":"spc_b","name":"Beta","slug":"beta","in_use":0,"reserved_slots":1,"reservation_counts":true,"waiting_since":"2026-12-27T14:05:00Z","spaces_ahead":2,
			"reserved_for_others":"all"},
		{"space_id":"spc_c","name":"Gamma","slug":"gamma","in_use":0,"reserved_slots":0,"reservation_counts":false,"waiting_since":"2026-12-27T14:05:00Z",
			"spaces_ahead":0,"hold_until":"2026-12-27T14:10:00Z"}]}`)
	var b strings.Builder
	if err := render(&b, FormatTable, body, slotsView()); err != nil {
		t.Fatal(err)
	}
	counts, table, ok := strings.Cut(b.String(), "\nSpaces:\n")
	if !ok || !strings.HasPrefix(counts, "capacity:") || strings.Contains(counts, "spaces:") || strings.Contains(counts, "alpha") {
		t.Fatalf("table:\n%s", b.String())
	}
	lines := strings.Split(strings.TrimRight(table, "\n"), "\n")
	for i, want := range [][]string{{"SPACE", "PLACE"}, {"alpha", "2 (does not count)", " -"},
		{"beta", "waiting since 2026-12-27 14:05:00Z, 2 ahead, all slots reserved for others"}, {"gamma", "slot held until 2026-12-27 14:10:00Z"}} {
		for _, w := range want {
			if len(lines) != 4 || !strings.Contains(lines[i], w) {
				t.Fatalf("line %d lacks %q:\n%s", i, w, b.String())
			}
		}
	}
}
