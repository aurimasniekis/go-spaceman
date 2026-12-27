package agenttools

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
)

// SM-OBS-004: the two agent tools that change an item's status (setting it, and creating a task from it) publish one
// status event per change.
func TestInboxStatusEvents(t *testing.T) {
	f := newFx(t)
	f.d.Inbox.Outbox = outbox.New(f.s, outbox.Options{Enabled: true, Source: "spaceman-test"})
	count := func(item, from, to string) (n, all int) {
		t.Helper()
		must(t, f.s.ReadDB().QueryRowContext(f.ctx, `SELECT count(*) FILTER (WHERE payload_json ->> 'from' = ? AND payload_json ->> 'to' = ?), count(*)
			FROM event_outbox WHERE subject = ? AND payload_json ->> 'item_id' = ?`, from, to, outbox.InboxItemStatusName.Subject(), item).Scan(&n, &all))
		return n, all
	}
	var item inbox.Item
	must(t, f.call(f.wrk, "spaceman_inbox_add", map[string]any{"view": "full", "title": "Finding", "body": "details"}, &item))

	args := map[string]any{"item_id": item.ID, "status": "in_progress"}
	must(t, f.call(f.ctrl, "spaceman_inbox_set_status", args, nil))
	must(t, f.call(f.ctrl, "spaceman_inbox_set_status", args, nil))
	if n, all := count(item.ID, "new", "in_progress"); n != 1 || all != 1 {
		t.Fatalf("set status: %d of %d", n, all)
	}

	must(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"title": "Do it", "from_inbox_item": item.ID}, nil))
	if n, all := count(item.ID, "in_progress", "done"); n != 1 || all != 2 {
		t.Fatalf("task from item: %d of %d", n, all)
	}
	// The item is done already: another task from it changes nothing.
	must(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"title": "And this", "from_inbox_item": item.ID}, nil))
	if _, all := count(item.ID, "in_progress", "done"); all != 2 {
		t.Fatalf("done item: %d events", all)
	}
}
