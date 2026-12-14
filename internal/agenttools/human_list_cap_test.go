package agenttools

import (
	"fmt"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/human"
)

// A space with more actions than the old 200-row cap: the newest answered ones are listed, the total is honest and the
// per-run filter still finds the run's own (older) actions.
func TestHumanListBeyondTwoHundredActions(t *testing.T) {
	f := newFx(t)
	const mine, others = 5, 230
	for i := range mine {
		must(t, f.call(f.wrk, "spaceman_human_ask", map[string]any{"type": "question", "title": fmt.Sprintf("Mine%d", i)}, nil))
	}
	var newest string
	for i := range others {
		a, _, err := f.d.Human.Create(f.ctx, audit.System, "spc_a", human.CreateInput{Type: "question", Title: fmt.Sprintf("Q%d", i),
			Requester: human.Requester{Kind: "operator", ID: "usr_a"}})
		must(t, err)
		newest = a.ID
		_, err = f.d.Human.Cancel(f.ctx, audit.System, "spc_a", a.ID, a.Version, "")
		must(t, err)
	}
	type page struct {
		Actions      []map[string]any `json:"actions"`
		Total        int              `json:"total"`
		TotalAtLeast int              `json:"total_at_least"`
	}
	var all page
	must(t, f.call(f.wrk, "spaceman_human_list", map[string]any{"all": true, "limit": 100}, &all))
	if all.Total != mine+others || all.TotalAtLeast != 0 {
		t.Fatalf("total = %d, total_at_least = %d, want total %d", all.Total, all.TotalAtLeast, mine+others)
	}
	if len(all.Actions) == 0 || all.Actions[0]["id"] != newest {
		t.Fatalf("newest action is not listed first: %v", all.Actions)
	}
	var own page
	must(t, f.call(f.wrk, "spaceman_human_list", map[string]any{}, &own))
	if own.Total != mine || len(own.Actions) != mine {
		t.Fatalf("own total = %d, rows = %d, want %d", own.Total, len(own.Actions), mine)
	}
}
