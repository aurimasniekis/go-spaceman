package agenttools

import (
	"fmt"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/store"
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

// bulkFinal inserts n final actions copied from template (an action of this space with no run), each created after it.
// Creating that many one by one is too slow, and one statement per chunk keeps each write transaction under the test
// guard's bound (MaxTxDuration).
func bulkFinal(t *testing.T, f *fx, template string, n int) {
	t.Helper()
	const cols = "id, space_id, type, type_version, type_version_id, type_slug, title, body, request_json, requester_kind, requester_id, " +
		"requester_role, requester_run, requester_session, requester_label, task_id, inbox_item_id, correlation_id, dedup_key, blocks_task, " +
		"priority, rank, due_at, expires_at, assignee, status, outcome, response_json, responded_by, responded_at, status_reason, " +
		"follow_up_of, created_at, created_by, updated_at, version, reminder_count, reminded_at, next_reminder_at, escalate_at, " +
		"escalated_at, escalated_from"
	const q = "WITH RECURSIVE n(i) AS (SELECT ? UNION ALL SELECT i + 1 FROM n WHERE i < ?) " +
		"INSERT INTO human_actions (" + cols + ") SELECT 'hum_bulk' || printf('%06d', n.i), t.space_id, t.type, t.type_version, " +
		"t.type_version_id, t.type_slug, t.title, t.body, t.request_json, t.requester_kind, t.requester_id, t.requester_role, '', " +
		"t.requester_session, t.requester_label, t.task_id, t.inbox_item_id, t.correlation_id, 'bulk' || printf('%06d', n.i), t.blocks_task, t.priority, " +
		"t.rank + n.i, t.due_at, t.expires_at, t.assignee, 'cancelled', 'cancelled', t.response_json, t.responded_by, t.responded_at, " +
		"t.status_reason, t.follow_up_of, t.created_at + n.i, t.created_by, t.updated_at, 1, t.reminder_count, t.reminded_at, " +
		"t.next_reminder_at, t.escalate_at, t.escalated_at, t.escalated_from FROM human_actions t, n WHERE t.id = ?"
	const chunk = 500
	for from := 1; from <= n; from += chunk {
		to := min(from+chunk-1, n)
		must(t, f.s.W().TxNamed(f.ctx, "bulk", func(tx *store.Tx) error {
			_, err := tx.SQL.ExecContext(f.ctx, q, from, to, template)
			return err
		}))
	}
}

// operatorAction is an action of the space asked by no run, the template of bulkFinal.
func operatorAction(t *testing.T, f *fx, title string) string {
	t.Helper()
	a, _, err := f.d.Human.Create(f.ctx, audit.System, "spc_a", human.CreateInput{Type: "question", Title: title,
		Requester: human.Requester{Kind: "operator", ID: "usr_a"}})
	must(t, err)
	return a.ID
}

// Above the cap the tool says total_at_least, not total, and pages through the newest 500 without repeats.
func TestHumanListAboveFiveHundredSaysAtLeast(t *testing.T) {
	f := newFx(t)
	tmpl := operatorAction(t, f, "template")
	bulkFinal(t, f, tmpl, 600)
	newest := "hum_bulk000600"
	type page struct {
		Actions      []map[string]any `json:"actions"`
		Total        *int             `json:"total"`
		TotalAtLeast *int             `json:"total_at_least"`
		NextCursor   string           `json:"next_cursor"`
	}
	seen := map[any]bool{}
	cursor := ""
	for i := 0; ; i++ {
		var p page
		args := map[string]any{"all": true, "limit": 100}
		if cursor != "" {
			args["cursor"] = cursor
		}
		must(t, f.call(f.wrk, "spaceman_human_list", args, &p))
		if p.Total != nil || p.TotalAtLeast == nil || *p.TotalAtLeast != 500 {
			t.Fatalf("page %d: total set = %t, total_at_least = %v; want total_at_least 500 and no total", i, p.Total != nil, p.TotalAtLeast)
		}
		if i == 0 && p.Actions[0]["id"] != newest {
			t.Fatalf("first row = %v, want the newest %s", p.Actions[0]["id"], newest)
		}
		for _, a := range p.Actions {
			if seen[a["id"]] {
				t.Fatalf("row %v listed twice", a["id"])
			}
			seen[a["id"]] = true
		}
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	if len(seen) != 500 {
		t.Fatalf("paged %d rows, want the 500 the cap loads", len(seen))
	}
}

// The per-run filter reads only the newest rows of the space. When the run's own actions are older than that read, the
// listing says total_at_least rather than an exact total.
func TestHumanListRunFilterBeyondTheReadSaysAtLeast(t *testing.T) {
	f := newFx(t)
	for i := range 2 {
		must(t, f.call(f.wrk, "spaceman_human_ask", map[string]any{"type": "question", "title": fmt.Sprintf("Old%d", i)}, nil))
	}
	mine, err := f.d.Human.List(f.ctx, "spc_a", human.ListFilter{})
	must(t, err)
	for _, a := range mine {
		if a.RequesterRun != "run_w" {
			continue
		}
		_, err := f.d.Human.Cancel(f.ctx, audit.System, "spc_a", a.ID, a.Version, "")
		must(t, err)
	}
	tmpl := operatorAction(t, f, "template")
	bulkFinal(t, f, tmpl, 5600)
	var own struct {
		Actions      []map[string]any `json:"actions"`
		Total        *int             `json:"total"`
		TotalAtLeast *int             `json:"total_at_least"`
	}
	must(t, f.call(f.wrk, "spaceman_human_list", map[string]any{}, &own))
	if own.Total != nil || own.TotalAtLeast == nil {
		t.Fatalf("own list: total set = %t, total_at_least set = %t; want total_at_least only", own.Total != nil, own.TotalAtLeast != nil)
	}
	if len(own.Actions) != 0 || *own.TotalAtLeast != 0 {
		t.Fatalf("own list: rows = %d, total_at_least = %d; the run's rows are past the read", len(own.Actions), *own.TotalAtLeast)
	}
}
