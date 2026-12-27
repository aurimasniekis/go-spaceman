package inbox

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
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
			case "space_id", "item_id", "from", "to", "linked_kind", "linked_id", "version", "correlation_id":
			default:
				t.Fatalf("unexpected data field %q", k)
			}
		}
		// The header carries the item's correlation, else its ID; the data only the correlation, and no empty key.
		want := p.CorrelationID
		if _, has := keys["correlation_id"]; !has {
			want = p.ItemID
		} else if want == "" {
			t.Fatalf("empty correlation_id in %s", raw)
		}
		if typ != "spaceman.inbox.item_status_changed.v1" || space != p.SpaceID || corr != want {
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

	// A link with a part that is not a plain identifier is left out whole.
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
	want[1].From, want[1].To = StatusDeferred, StatusRejected
	want[2].From, want[2].To, want[2].LinkedKind, want[2].LinkedID = StatusRejected, StatusDone, "task", "tsk_2"
	// Each event has the item's version after its change: the same-status change took one too.
	want[0].Version, want[1].Version, want[2].Version = it.Version+1, it.Version+3, it.Version+4
	if len(got) != len(want) {
		t.Fatalf("events %+v", got)
	}
	for i := range want {
		if got[i] != want[i] || depths[i] != 2 {
			t.Fatalf("event %d: %+v depth %d, want %+v depth 2", i, got[i], depths[i], want[i])
		}
	}

	// An unusable kind leaves the ID out too.
	set(out.Version+1, StatusInput{Status: StatusNew, LinkedKind: "SECRET words here", LinkedID: "tsk_2"})
	if got, _ = f.statusEvents(t); len(got) != 4 || got[3].LinkedKind != "" || got[3].LinkedID != "" {
		t.Fatalf("events %+v", got)
	}
}

// SM-OBS-004: the data carries the item's correlation only when it is a plain identifier of at most 128 characters.
func TestStatusEventCorrelation(t *testing.T) {
	f := newFx(t)
	f.svc.Outbox = outbox.New(f.s, outbox.Options{Enabled: true, Source: "spaceman-test"})
	long := strings.Repeat("a", 128)
	for i, c := range []struct{ name, corr, want string }{
		{"none", "", ""},
		{"spaces", "order 42", ""},
		{"too long", long + "a", ""},
		{"longest", long, long},
		{"usable", "order-42", "order-42"},
	} {
		in := operator(c.name)
		in.CorrelationID = c.corr
		it, _, err := f.svc.Create(f.ctx, op, "spc_a", in)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.SetStatus(f.ctx, op, "spc_a", it.ID, it.Version, StatusInput{Status: StatusDone}); err != nil {
			t.Fatal(err)
		}
		// statusEvents checks the header's fallback. The events may share a timestamp: find this item's.
		got, _ := f.statusEvents(t)
		n := slices.IndexFunc(got, func(p outbox.InboxItemStatusChanged) bool { return p.ItemID == it.ID })
		if len(got) != i+1 || n < 0 || got[n].CorrelationID != c.want {
			t.Fatalf("%s: %+v, want correlation %q", c.name, got, c.want)
		}
	}
}

// UpdateStatusTx on a row read before another change writes nothing and publishes nothing.
func TestStatusEventStaleRow(t *testing.T) {
	f := newFx(t)
	f.svc.Outbox = outbox.New(f.s, outbox.Options{Enabled: true, Source: "spaceman-test"})
	it, _, err := f.svc.Create(f.ctx, op, "spc_a", operator("stale"))
	if err != nil {
		t.Fatal(err)
	}
	err = f.s.W().TxNamed(f.ctx, "test.stale", func(tx *store.Tx) error {
		r, err := tx.Q.GetInboxItem(f.ctx, it.ID)
		if err != nil {
			return err
		}
		r.Version--
		// Returning nil here commits, so a missing check would leave an event behind.
		if err := f.svc.UpdateStatusTx(f.ctx, tx, r, StatusInput{Status: StatusDone}); apperr.CodeOf(err) != apperr.CodePrecondition {
			t.Errorf("stale row: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := f.statusEvents(t); len(got) != 0 {
		t.Fatalf("events %+v", got)
	}
}
