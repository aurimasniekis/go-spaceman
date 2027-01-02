package agenttools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
)

// A status change keeps the item's link unless it names another one or unlink removes it (ADR-0132).
func TestInboxSetStatusLink(t *testing.T) {
	f := newFx(t)
	f.d.Inbox.Outbox = outbox.New(f.s, outbox.Options{Enabled: true, Source: "spaceman-test"})
	first, second := f.task("spc_a", "", ""), f.task("spc_a", "", "")
	var item inbox.Item
	must(t, f.call(f.wrk, "spaceman_inbox_add", map[string]any{"view": "full", "title": "Request", "body": "please"}, &item))

	set := func(args map[string]any, linked string) {
		t.Helper()
		args["item_id"], args["view"] = item.ID, "full"
		var got inbox.Item
		must(t, f.call(f.ctrl, "spaceman_inbox_set_status", args, &got))
		kind := ""
		if linked != "" {
			kind = "task"
		}
		if got.LinkedKind != kind || got.LinkedID != linked {
			t.Fatalf("%v: link %q %q, want %q", args, got.LinkedKind, got.LinkedID, linked)
		}
		var event string
		must(t, f.s.ReadDB().QueryRowContext(f.ctx, `SELECT coalesce(payload_json ->> 'linked_id', '') FROM event_outbox
			WHERE subject = ? AND payload_json ->> 'item_id' = ? AND payload_json ->> 'version' = ?`,
			outbox.InboxItemStatusName.Subject(), item.ID, got.Version).Scan(&event))
		if event != linked {
			t.Fatalf("%v: event link %q, want %q", args, event, linked)
		}
	}
	set(map[string]any{"status": "in_progress", "linked_kind": "task", "linked_id": first}, first)
	set(map[string]any{"status": "done"}, first)
	set(map[string]any{"status": "new"}, first)
	set(map[string]any{"status": "in_progress", "linked_kind": "task", "linked_id": second}, second)

	code(t, f.call(f.ctrl, "spaceman_inbox_set_status", map[string]any{"item_id": item.ID, "status": "done", "unlink": true,
		"linked_kind": "task", "linked_id": first}, nil), apperr.CodeInvalid)

	// One item as read back has both lists, also empty; the list of items has neither.
	raw := func(tool string, args map[string]any) string {
		t.Helper()
		var out json.RawMessage
		must(t, f.call(f.ctrl, tool, args, &out))
		return string(out)
	}
	if got := raw("spaceman_inbox_get", map[string]any{"item_id": item.ID}); !strings.Contains(got, `"requester_files":[]`) ||
		!strings.Contains(got, `"requester_files_taken_back":[]`) {
		t.Fatalf("get: %s", got)
	}
	if got := raw("spaceman_inbox_list", map[string]any{"view": "full"}); strings.Contains(got, "requester_files") {
		t.Fatalf("list: %s", got)
	}

	set(map[string]any{"status": "done", "unlink": true}, "")
	set(map[string]any{"status": "new"}, "")
}
