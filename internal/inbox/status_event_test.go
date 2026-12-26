package inbox

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// statusEvents returns the recorded item status events, oldest first.
func (f *fx) statusEvents(t *testing.T) (payloads []outbox.InboxItemStatusChanged, depths []int64) {
	t.Helper()
	rows, err := f.s.ReadDB().QueryContext(f.ctx, `SELECT type, space_id, correlation_id, payload_json, depth FROM event_outbox WHERE subject = ? ORDER BY created_at, id`,
		outbox.InboxItemStatusName.Subject())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var typ, space, corr, raw string
		var depth int64
		if err := rows.Scan(&typ, &space, &corr, &raw, &depth); err != nil {
			t.Fatal(err)
		}
		var p outbox.InboxItemStatusChanged
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		var keys map[string]any
		if err := json.Unmarshal([]byte(raw), &keys); err != nil {
			t.Fatal(err)
		}
		for k := range keys {
			switch k {
			case "space_id", "item_id", "from", "to", "linked_kind", "linked_id", "correlation_id":
			default:
				t.Fatalf("unexpected data field %q", k)
			}
		}
		if typ != "spaceman.inbox.item_status_changed.v1" || space != p.SpaceID || corr != p.CorrelationID {
			t.Fatalf("envelope %s %s %s for %+v", typ, space, corr, p)
		}
		payloads, depths = append(payloads, p), append(depths, depth)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return payloads, depths
}

// SM-OBS-004: one event for each committed change of an item's status, through SetStatus, SetStatusFiled and
// UpdateStatusTx; none for a refused, rolled-back or same-status change.
func TestStatusEvents(t *testing.T) {
	f := newFx(t)
	f.svc.Outbox = outbox.New(f.s, outbox.Options{Enabled: true, Source: "spaceman-test"})
	in := operator("SECRET-TITLE")
	in.Body, in.SourceTokenID, in.CorrelationID, in.AutomationDepth = "SECRET-BODY", "tkn_1", "corr-1", 2
	it, _, err := f.svc.Create(f.ctx, op, "spc_a", in)
	if err != nil {
		t.Fatal(err)
	}
	count := func(want int, what string) {
		t.Helper()
		if got, _ := f.statusEvents(t); len(got) != want {
			t.Fatalf("%s: %d events, want %d: %+v", what, len(got), want, got)
		}
	}
	count(0, "create")

	set := func(version int64, s StatusInput) *Item {
		t.Helper()
		out, err := f.svc.SetStatus(f.ctx, op, "spc_a", it.ID, version, s)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	until := f.clk.Now().Add(time.Hour)
	d := set(it.Version, StatusInput{Status: StatusDeferred, Reason: "SECRET-REASON", DeferUntil: &until})
	count(1, "defer")
	// The same status with another reason, deferral or link is not a status change.
	later := until.Add(time.Hour)
	d = set(d.Version, StatusInput{Status: StatusDeferred, Reason: "another", DeferUntil: &later, LinkedKind: "task", LinkedID: "tsk_1"})
	count(1, "same status")
	if _, err := f.svc.SetStatus(f.ctx, op, "spc_a", it.ID, it.Version, StatusInput{Status: StatusDone}); apperr.CodeOf(err) != apperr.CodePrecondition {
		t.Fatalf("stale version: %v", err)
	}
	count(1, "refused")

	// A transaction that fails after the change publishes nothing.
	boom := errors.New("boom")
	err = f.s.W().TxNamed(f.ctx, "test.rollback", func(tx *store.Tx) error {
		r, err := tx.Q.GetInboxItem(f.ctx, it.ID)
		if err != nil {
			return err
		}
		if err := f.svc.UpdateStatusTx(f.ctx, tx, r, StatusInput{Status: StatusDone}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	count(1, "rolled back")

	// A link that is not a plain identifier is left out.
	out, err := f.svc.SetStatusFiled(f.ctx, op, "spc_a", it.ID, d.Version,
		StatusInput{Status: StatusRejected, LinkedKind: "task", LinkedID: "SECRET words here"}, Filer{UserID: op.ID, TokenID: "tkn_1"})
	if err != nil {
		t.Fatal(err)
	}
	set(out.Version, StatusInput{Status: StatusDone, LinkedKind: "task", LinkedID: "tsk_2"})

	got, depths := f.statusEvents(t)
	base := outbox.InboxItemStatusChanged{SpaceID: "spc_a", ItemID: it.ID, CorrelationID: "corr-1"}
	want := []outbox.InboxItemStatusChanged{base, base, base}
	want[0].From, want[0].To = StatusNew, StatusDeferred
	want[1].From, want[1].To, want[1].LinkedKind = StatusDeferred, StatusRejected, "task"
	want[2].From, want[2].To, want[2].LinkedKind, want[2].LinkedID = StatusRejected, StatusDone, "task", "tsk_2"
	if len(got) != len(want) {
		t.Fatalf("events %+v", got)
	}
	for i := range want {
		if got[i] != want[i] || depths[i] != 2 {
			t.Fatalf("event %d: %+v depth %d, want %+v depth 2", i, got[i], depths[i], want[i])
		}
	}

	// Without a correlation ID the item's own ID is used.
	plain, _, err := f.svc.Create(f.ctx, op, "spc_a", operator("plain"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetStatus(f.ctx, op, "spc_a", plain.ID, plain.Version, StatusInput{Status: StatusInProgress}); err != nil {
		t.Fatal(err)
	}
	got, _ = f.statusEvents(t)
	if len(got) != 4 || got[3].ItemID != plain.ID || got[3].CorrelationID != plain.ID {
		t.Fatalf("events %+v", got)
	}
}
