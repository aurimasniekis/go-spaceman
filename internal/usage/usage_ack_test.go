package usage

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Acknowledged final usage reports and change entries (ADR-0112).

func (f *ledgerFx) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if err := f.s.W().TxNamed(f.ctx, "test.exec", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, q, args...)
		return err
	}); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// changeEntries counts the run's change entries.
func (f *ledgerFx) changeEntries(t *testing.T, run string) int {
	t.Helper()
	return countRows(t, f, `SELECT count(*) FROM changes WHERE resource_type = 'run' AND resource_id = ?`, run)
}

func (f *ledgerFx) row(t *testing.T, run string) db.RunUsage {
	t.Helper()
	u, err := f.s.R().GetRunUsage(f.ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// settled reports rep from nod_1 and fails unless it was settled without a refusal.
func (f *ledgerFx) settled(t *testing.T, rep proto.UsageReport) proto.UsageAck {
	t.Helper()
	ack, ok := f.svc.Report(f.ctx, "nod_1", rep)
	if !ok || ack.Error != "" || ack.RunID != rep.RunID {
		t.Fatalf("report %+v: ack %+v settled %v", rep, ack, ok)
	}
	return ack
}

func idleReport(run string, in int64) proto.UsageReport {
	return proto.UsageReport{RunID: run, Source: proto.UsageClaudeTranscript, Models: []proto.ModelUsage{mu("m", in, 10, 0, 0, 2)},
		Estimate: &proto.CostEstimate{USD: 0.1, Source: "t", Assumptions: "t"}}
}

// A report equal to the stored usage writes nothing: no change entry, updated_at kept, nothing booked. One that differs
// only in a NULL column (transcript_bytes) is a change. A repeat whose windows moved stores the windows, still without a
// change entry. After the final report nothing writes a change entry, and the ack says the usage is final.
func TestReportUnchangedWritesNoChangeEntry(t *testing.T) {
	t.Parallel()
	f := newLedger(t)
	rep := idleReport(lrA, 100)
	if ack := f.settled(t, rep); ack.Final {
		t.Fatalf("idle report acked as final: %+v", ack)
	}
	first := f.row(t, lrA).UpdatedAt
	f.clk.Advance(time.Minute)
	f.settled(t, rep)
	if n := f.changeEntries(t, lrA); n != 1 {
		t.Fatalf("change entries after a repeat: %d", n)
	}
	if u := f.row(t, lrA); u.UpdatedAt != first {
		t.Fatalf("a repeat rewrote updated_at: %d, was %d", u.UpdatedAt, first)
	}
	// Only transcript_bytes changes, from NULL: a change (a plain != would compare NULL as unknown and refuse it).
	rep.Transcript = &proto.TranscriptRef{Path: "p", Bytes: 5}
	f.settled(t, rep)
	if n := f.changeEntries(t, lrA); n != 2 {
		t.Fatalf("change entries after a changed report: %d", n)
	}
	// The same report with new windows: the windows are stored, no change entry.
	rep.Windows = []proto.UsageWindow{{Kind: proto.WindowFiveHour, UsedPct: 42, ObservedAt: f.clk.Now()}}
	f.settled(t, rep)
	if n := f.changeEntries(t, lrA); n != 2 {
		t.Fatalf("change entries after a repeat with new windows: %d", n)
	}
	if n := countRows(t, f, `SELECT count(*) FROM account_windows WHERE account_id = 'acc_1' AND used_pct = 42`); n != 1 {
		t.Fatal("the windows of an unchanged report were not stored")
	}
	final := rep
	final.Final = true
	final.Models = []proto.ModelUsage{mu("m", 150, 10, 0, 0, 3)}
	if ack := f.settled(t, final); !ack.Final {
		t.Fatalf("final report not acked as final: %+v", ack)
	}
	if n := f.changeEntries(t, lrA); n != 3 {
		t.Fatalf("change entries after the final report: %d", n)
	}
	// A late idle report and the final report again (a resend whose ack was lost): settled, final, nothing written.
	before := f.buckets(t)
	for _, late := range []proto.UsageReport{idleReport(lrA, 999), final} {
		f.clk.Advance(time.Minute)
		late.Windows = []proto.UsageWindow{{Kind: proto.WindowFiveHour, UsedPct: 77, ObservedAt: f.clk.Now()}}
		if ack := f.settled(t, late); !ack.Final {
			t.Fatalf("report after the final one: %+v", ack)
		}
	}
	if n := f.changeEntries(t, lrA); n != 3 {
		t.Fatalf("change entries after the final report: %d", n)
	}
	if after := f.buckets(t); len(after) != len(before) || sumIn(after, "*") != 150 {
		t.Fatalf("buckets after the final report %+v (before %+v)", after, before)
	}
	if n := countRows(t, f, `SELECT count(*) FROM account_windows WHERE used_pct = 77`); n != 0 {
		t.Fatal("windows of a report after the final one were stored")
	}
}

// The upsert's WHERE is ((A) OR (B)) AND (row) IS NOT (excluded row). Branch A (the row is not final) refuses an
// unchanged report (TestReportUnchangedWritesNoChangeEntry: without the outer parentheses AND would bind to B only) and
// keeps a changed one. Branch B (a harness report replaces Harbor Pilot's usage, even when final) keeps a changed report
// and, once replaced, the same report is refused. An unchanged report cannot reach branch B on its own: B needs the
// row's source to be harbor-pilot and the report's to be another, so the two rows always differ there.
func TestUpsertWhereGroupingBothBranches(t *testing.T) {
	t.Parallel()
	f := newLedger(t)
	hp := func(run string, final int) {
		f.exec(t, `INSERT INTO run_usage (run_id, space_id, source, models_json, estimate_json, transcript_bytes, final, note, updated_at)
			VALUES (?, 'spc_a', 'harbor-pilot', '[]', '', NULL, ?, '', 1)`, run, final)
	}
	upsert := func(rep proto.UsageReport) int64 {
		t.Helper()
		var kept int64
		if err := f.s.W().TxNamed(f.ctx, "test.upsert", func(tx *store.Tx) error {
			var err error
			final := int64(0)
			if rep.Final {
				final = 1
			}
			kept, err = tx.Q.UpsertRunUsage(f.ctx, db.UpsertRunUsageParams{RunID: rep.RunID, SpaceID: "spc_a", Source: rep.Source, ModelsJson: `[{"model":"m"}]`,
				Final: final, Note: rep.Note, UpdatedAt: tx.NowMicros()})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return kept
	}
	// Branch A only.
	a := proto.UsageReport{RunID: lrB, Source: proto.UsageClaudeTranscript}
	if upsert(a) != 1 {
		t.Fatal("first report not stored")
	}
	if upsert(a) != 0 {
		t.Fatal("branch A: an unchanged report was kept")
	}
	if a.Note = "changed"; upsert(a) != 1 {
		t.Fatal("branch A: a changed report was refused")
	}
	// Branch B only: Harbor Pilot's final usage is replaced by the harness's.
	hp(lrC, 1)
	b := proto.UsageReport{RunID: lrC, Source: proto.UsageClaudeTranscript, Final: true}
	if upsert(b) != 1 {
		t.Fatal("branch B: the harness's report did not replace Harbor Pilot's")
	}
	if upsert(b) != 0 {
		t.Fatal("the same report after the replacement was kept")
	}
	// Neither branch: "unavailable" never replaces Harbor Pilot's usage, final or not.
	hp(lrD, 0)
	if upsert(proto.UsageReport{RunID: lrD, Source: proto.UsageUnavailable, Note: "x"}) != 0 {
		t.Fatal("an unavailable report replaced Harbor Pilot's usage")
	}
}

// Central acks with Error only when the refusal is certain (an invalid run ID, an unknown run, another node's run, an
// invalid report). A run that could not be read for another reason, or a transaction that failed, is not settled: no
// ack, and the node sends the report again, which is then stored.
func TestReportAckOnErrors(t *testing.T) {
	t.Parallel()
	f := newLedger(t)
	final := func(run string) proto.UsageReport {
		r := idleReport(run, 100)
		r.Final = true
		return r
	}
	tooMany := final(lrA)
	for range 51 {
		tooMany.Models = append(tooMany.Models, mu("m", 1, 1, 0, 0, 1))
	}
	bad := final(lrA)
	bad.Source = "made-up"
	for _, c := range []struct {
		name, node string
		rep        proto.UsageReport
	}{
		{"malformed run ID", "nod_1", final("run_x")},
		{"unknown run", "nod_1", final("run_01zzzzzzzzzzzzzzzzzzzzzzzz")},
		{"another node's run", "nod_2", final(lrA)},
		{"invalid source", "nod_1", bad},
		{"too many models", "nod_1", tooMany},
	} {
		ack, ok := f.svc.Report(f.ctx, c.node, c.rep)
		if !ok || ack.Error == "" || ack.Final || ack.RunID != c.rep.RunID {
			t.Errorf("%s: ack %+v settled %v, want a refusal", c.name, ack, ok)
		}
	}
	// The run cannot be read (here: the context ended): not a refusal.
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	if ack, ok := f.svc.Report(ctx, "nod_1", final(lrA)); ok {
		t.Fatalf("a failed run read was settled: %+v", ack)
	}
	// The transaction fails: not settled, nothing stored.
	f.exec(t, `CREATE TRIGGER test_fail_usage BEFORE INSERT ON run_usage BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	if ack, ok := f.svc.Report(f.ctx, "nod_1", final(lrA)); ok {
		t.Fatalf("a failed transaction was settled: %+v", ack)
	}
	if _, err := f.s.R().GetRunUsage(f.ctx, lrA); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("usage stored by a failed transaction: %v", err)
	}
	f.exec(t, `DROP TRIGGER test_fail_usage`)
	if ack := f.settled(t, final(lrA)); !ack.Final {
		t.Fatalf("resend: %+v", ack)
	}
}

// A final report that arrives late (its first copy was lost) is booked into the hour it arrives in, under the account
// the run was launched with (runAccount), and only with the growth the idle reports had not booked; resending it again
// books nothing.
func TestLateFinalReportBooksIntoItsArrivalHour(t *testing.T) {
	t.Parallel()
	f := newLedger(t)
	hour := HourStart(f.clk.Now())
	f.settled(t, idleReport(lrA, 100))
	final := idleReport(lrA, 160)
	final.Final = true
	f.exec(t, `CREATE TRIGGER test_fail_usage BEFORE UPDATE ON run_usage BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	if _, ok := f.svc.Report(f.ctx, "nod_1", final); ok {
		t.Fatal("a failed transaction was settled")
	}
	f.exec(t, `DROP TRIGGER test_fail_usage`)
	f.clk.Advance(3 * time.Hour)
	f.settled(t, final)
	f.settled(t, final)
	bs := f.buckets(t)
	if len(bs) != 2 || bs[0].hour != hour || bs[0].in != 100 || bs[1].hour != hour+(3*time.Hour).Microseconds() || bs[1].in != 60 || bs[1].account != "acc_1" {
		t.Fatalf("buckets %+v", bs)
	}
	if u := f.row(t, lrA); u.Final != 1 {
		t.Fatal("the late final report did not make the usage final")
	}
}

// Windows count whatever the usage source: an "unavailable" report's windows are stored (validWindow still applies).
func TestUnavailableReportWindowsStored(t *testing.T) {
	t.Parallel()
	f := newLedger(t)
	now := f.clk.Now()
	f.settled(t, proto.UsageReport{RunID: lrA, Source: proto.UsageUnavailable, Note: "no transcript",
		Windows: []proto.UsageWindow{{Kind: proto.WindowFiveHour, UsedPct: 12, ObservedAt: now}, {Kind: proto.WindowSevenDay, UsedPct: 3, ObservedAt: now.Add(time.Hour)}}})
	if n := countRows(t, f, `SELECT count(*) FROM account_windows WHERE account_id = 'acc_1' AND kind = 'five_hour' AND used_pct = 12`); n != 1 {
		t.Fatal("the window of an unavailable report was not stored")
	}
	if n := countRows(t, f, `SELECT count(*) FROM account_windows WHERE kind = 'seven_day'`); n != 0 {
		t.Fatal("a window from the future was stored")
	}
}
