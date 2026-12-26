package app_test

import (
	"context"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// SM-OBS-004 over HTTP: setting an item's status and creating a task from an item publish one status event per change.
func TestInboxStatusEventsOverHTTP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.c.Inbox.Outbox = outbox.New(h.c.Store, outbox.Options{Enabled: true, Source: "spaceman-e2e"})
	ctx := context.Background()
	rootSecret, _, _ := h.c.Auth.IssueRootToken(ctx)
	root := h.client()
	root.bearer = rootSecret
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, err := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: "alpha", Name: "Alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	base := "/spaces/" + sp.ID
	changes := func(item string) (got []string) {
		t.Helper()
		rows, err := h.c.Store.ReadDB().QueryContext(ctx, `SELECT payload_json ->> 'from' || '>' || (payload_json ->> 'to') || ' ' || coalesce(payload_json ->> 'linked_id', '')
			FROM event_outbox WHERE subject = ? AND payload_json ->> 'item_id' = ? ORDER BY created_at, id`, outbox.InboxItemStatusName.Subject(), item)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return got
	}

	var item inbox.Item
	root.do("POST", base+"/inbox", map[string]any{"body": "Add rate limiting"}).json(t, &item)
	body := map[string]any{"status": "in_progress"}
	expect(t, root.do("POST", base+"/inbox/"+item.ID+"/status", body, "If-Match", `"1"`), 200)
	expect(t, root.do("POST", base+"/inbox/"+item.ID+"/status", body, "If-Match", `"1"`), 409)
	expect(t, root.do("POST", base+"/inbox/"+item.ID+"/status", body, "If-Match", `"2"`), 200)
	if got := changes(item.ID); len(got) != 1 || got[0] != "new>in_progress " {
		t.Fatalf("set status: %q", got)
	}

	r := root.do("POST", base+"/tasks", map[string]any{"title": "Rate-limit", "from_inbox_item": item.ID})
	expect(t, r, 201)
	var task queue.Task
	r.json(t, &task)
	if got := changes(item.ID); len(got) != 2 || got[1] != "in_progress>done "+task.ID {
		t.Fatalf("task from item: %q", got)
	}
}
