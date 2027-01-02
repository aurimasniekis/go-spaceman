package xspace

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// SM-OBS-004: a cross-space request that moves the destination's inbox item publishes one status event per change:
// accept, reply (with the local task linked) and decline; a second reply changes nothing.
func TestInboxStatusEvents(t *testing.T) {
	f := newFx(t)
	f.svc.inbox.Outbox = outbox.New(f.s, outbox.Options{Enabled: true, Source: "spaceman-test"})
	f.allow("spc_a", "spc_b", Inbound{Discover: true, Questions: true, Delegation: true}, all)
	changes := func(item string) (got []string) {
		t.Helper()
		rows, err := f.s.ReadDB().QueryContext(f.ctx, `SELECT payload_json ->> 'from' || '>' || (payload_json ->> 'to') || ' ' || coalesce(payload_json ->> 'linked_id', '')
			FROM event_outbox WHERE subject = ? AND payload_json ->> 'item_id' = ? ORDER BY created_at, id`, outbox.InboxItemStatusName.Subject(), item)
		must(t, err)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var s string
			must(t, rows.Scan(&s))
			got = append(got, s)
		}
		must(t, rows.Err())
		return got
	}
	incoming := func(title string, kind string) (string, string) {
		t.Helper()
		r, err := f.ask(pa, RequestInput{To: "bravo", Kind: kind, Title: title})
		must(t, err)
		in, err := f.svc.Get(f.ctx, "spc_b", r.ID)
		must(t, err)
		return r.ID, in.InboxItemID
	}

	id, item := incoming("Rotate the key", Delegation)
	acc, err := f.svc.Accept(f.ctx, op, "spc_b", id, &TaskInput{Objective: "Rotate it"})
	must(t, err)
	f.clk.Advance(1)
	ok(t)(f.svc.Reply(f.ctx, op, "spc_b", id, "", "done"))
	_, err = f.svc.Reply(f.ctx, op, "spc_b", id, "", "again")
	if err == nil {
		t.Fatal("second reply accepted")
	}
	want := []string{"new>in_progress " + acc.LocalTaskID, "in_progress>done " + acc.LocalTaskID}
	if got := changes(item); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("accept and reply: %q, want %q", got, want)
	}

	id, item = incoming("Anything?", Question)
	ok(t)(f.svc.Decline(f.ctx, op, "spc_b", id, "no"))
	if got := changes(item); len(got) != 1 || got[0] != "new>rejected " {
		t.Fatalf("decline: %q", got)
	}

	// A link set in the destination stays when the request moves the item without naming a task.
	id, item = incoming("And this?", Question)
	it, err := f.s.R().GetInboxItem(f.ctx, item)
	must(t, err)
	must(t, f.s.W().TxNamed(f.ctx, "test.link", func(tx *store.Tx) error {
		return f.svc.inbox.UpdateStatusTx(f.ctx, tx, it, inbox.StatusInput{Status: inbox.StatusInProgress, LinkedKind: "task", LinkedID: "tsk_own"})
	}))
	f.clk.Advance(1)
	ok(t)(f.svc.Decline(f.ctx, op, "spc_b", id, "no"))
	if got := changes(item); len(got) != 2 || got[1] != "in_progress>rejected tsk_own" {
		t.Fatalf("decline of a linked item: %q", got)
	}
	it, err = f.s.R().GetInboxItem(f.ctx, item)
	must(t, err)
	if it.LinkedKind != "task" || it.LinkedID != "tsk_own" {
		t.Fatalf("declined item %+v", it)
	}
}
