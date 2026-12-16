package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/dialog"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	rt "github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

func ccTranscript(dir, session string) string {
	return filepath.Join(dir, "spaces", "cc", "instances", "ins_cc", "claude", "projects", "-work", session+".jsonl")
}

// A limit only the run's end scan finds (a run killed at Claude Code's limit prompt: no turn ended, so no scan ran) is
// journaled before the ended report goes, and that report carries it: central's OnRunEnded acts on it, and a relaunch
// placed before the hold existed went back to the same account (ADR-0124 follow-up).
func TestUsageLimitFoundBeforeEndedReport(t *testing.T) {
	old := limitSettle
	limitSettle = time.Hour // only the scans of the run's end
	t.Cleanup(func() { limitSettle = old })
	dir := t.TempDir()
	a, f := ccAgent(t, dir, nil, nil)
	fc := newWSCentral(t, proto.MinorUsageLimit)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	startAgent(t, a, fc, clk)
	fc.next(t, proto.TypeHello)

	const runID = "run_limit_endfirst"
	ccLaunchEarlier(t, a, runID)
	row := getRun(t, a, runID)
	transcript := ccTranscript(dir, row.SessionID)
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	at := clk.Now().Add(-time.Minute)
	reset := at.Add(30 * time.Hour).Truncate(time.Second)
	if err := rt.AppendTranscript(transcript, rt.TypedRecord(at), rt.LimitRecord(proto.LimitSevenDay, reset, at), rt.NoticeRecord(at)); err != nil {
		t.Fatal(err)
	}
	fc.collectAtLeast(t, runID, 1, 300*time.Millisecond) // the launch's reports
	f.Exit(row.TerminalID, 0, "exited")
	rs := fc.collectAtLeast(t, runID, 1, 500*time.Millisecond)
	var ended int
	for _, r := range rs {
		if r.State != proto.RunExited {
			continue
		}
		ended++
		wantOpen(t, "the ended report", r, proto.LimitSevenDay, reset, at)
	}
	if ended == 0 {
		t.Fatalf("no ended report among %d", len(rs))
	}
}

// The wait for the end's scan is bounded: a scan stuck behind the node-wide scan lock does not hold the ended report
// back, and the limit it finds afterwards is still sent.
func TestUsageLimitEndScanIsBounded(t *testing.T) {
	old, oldBound := limitSettle, limitEndBound
	limitSettle, limitEndBound = time.Hour, 50*time.Millisecond
	t.Cleanup(func() { limitSettle, limitEndBound = old, oldBound })
	dir := t.TempDir()
	a, f := ccAgent(t, dir, nil, nil)
	fc := newWSCentral(t, proto.MinorUsageLimit)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	startAgent(t, a, fc, clk)
	fc.next(t, proto.TypeHello)

	const runID = "run_limit_endbound"
	ccLaunchEarlier(t, a, runID)
	row := getRun(t, a, runID)
	transcript := ccTranscript(dir, row.SessionID)
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	at := clk.Now().Add(-time.Minute)
	reset := at.Add(5 * time.Hour).Truncate(time.Second)
	if err := rt.AppendTranscript(transcript, rt.TypedRecord(at), rt.LimitRecord(proto.LimitFiveHour, reset, at), rt.NoticeRecord(at)); err != nil {
		t.Fatal(err)
	}
	fc.collectAtLeast(t, runID, 1, 300*time.Millisecond)
	a.limitMu.Lock() // another scan holds the lock
	f.Exit(row.TerminalID, 0, "exited")
	rs := fc.collectAtLeast(t, runID, 1, 400*time.Millisecond)
	if len(rs) == 0 || rs[len(rs)-1].State != proto.RunExited || rs[len(rs)-1].Limit != nil {
		t.Fatalf("the ended report did not go out on time without the limit: %+v", rs)
	}
	a.limitMu.Unlock()
	rs = fc.collectAtLeast(t, runID, 1, 500*time.Millisecond)
	if len(rs) == 0 {
		t.Fatal("the limit found after the bound was never sent")
	}
	wantOpen(t, "after the bound", rs[len(rs)-1], proto.LimitFiveHour, reset, at)
}

// A run that resumes a session starts its scan at the transcript's size at launch: the history is not read again, and a
// limit written after the launch is still found.
func TestUsageLimitScanStartsAtTranscriptSizeAtLaunch(t *testing.T) {
	old := limitSettle
	limitSettle = time.Hour
	t.Cleanup(func() { limitSettle = old })
	dir := t.TempDir()
	a, _ := ccAgent(t, dir, nil, nil)
	fc := newWSCentral(t, proto.MinorUsageLimit)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	startAgent(t, a, fc, clk)
	fc.next(t, proto.TypeHello)

	const (
		runID   = "run_limit_resumeoffset"
		session = "4f1b6d0e-3c5a-4e8b-9d2f-7a1c0b9e5d33"
	)
	transcript := ccTranscript(dir, session)
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	var history []string
	for range 50 {
		history = append(history, rt.TypedRecord(before), rt.AssistantRecord("m", before))
	}
	if err := rt.AppendTranscript(transcript, history...); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(transcript)
	a.launch(context.Background(), proto.Command{CommandID: "cmd_" + runID, Kind: proto.CmdLaunch, SpaceID: ccSpace, RunID: runID, Generation: 1},
		proto.LaunchPayload{Harness: harness.KindClaude, Kind: "worker", Role: "implementor", InstanceID: "ins_cc", Prompt: "hello", SessionID: session})
	row := getRun(t, a, runID)
	if row.SessionID != session {
		t.Fatalf("the run did not resume the session: %q", row.SessionID)
	}
	if row.Limit.Offset != fi.Size() {
		t.Fatalf("offset after launch %d, want the transcript's size %d", row.Limit.Offset, fi.Size())
	}
	launched := time.UnixMicro(row.CreatedAt).UTC()
	at := launched.Add(time.Second).Truncate(time.Second)
	reset := at.Add(5 * time.Hour).Truncate(time.Second)
	if err := rt.AppendTranscript(transcript, rt.TypedRecord(at), rt.LimitRecord(proto.LimitFiveHour, reset, at), rt.NoticeRecord(at)); err != nil {
		t.Fatal(err)
	}
	if !a.limitScan(context.Background(), runID, false) {
		t.Fatal("not scanned")
	}
	if got := getRun(t, a, runID).Limit; got.Kind != proto.LimitFiveHour || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) {
		t.Fatalf("the limit written after the launch was not found: %+v", got)
	}
}

// Records written before a run started are read past, not applied, so skipping them changes nothing: the same
// transcript scanned from 0 and from its size at launch gives the same limit.
func TestLimitScanSkippingHistoryChangesNothing(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	before := start.Add(-time.Hour)
	history := []string{rt.TypedRecord(before), rt.LimitRecord(proto.LimitFiveHour, before.Add(5*time.Hour), before), rt.NoticeRecord(before),
		rt.WrapUpRecord(before), rt.AssistantRecord("m", before)}
	after := start.Add(time.Minute)
	reset := after.Add(5 * time.Hour).Truncate(time.Second)
	tail := []string{rt.TypedRecord(after), rt.LimitRecord(proto.LimitSevenDay, reset, after), rt.NoticeRecord(after)}
	histPath := writeTranscript(t, history...)
	fi, _ := os.Stat(histPath)
	if err := rt.AppendTranscript(histPath, tail...); err != nil {
		t.Fatal(err)
	}
	full, err := scanLimit(histPath, runLimit{}, false, start, start)
	if err != nil {
		t.Fatal(err)
	}
	skip, err := scanLimit(histPath, runLimit{Offset: fi.Size()}, false, start, start)
	if err != nil {
		t.Fatal(err)
	}
	if !full.lim.same(skip.lim) || full.lim.Kind != proto.LimitSevenDay || full.lim.Offset != skip.lim.Offset {
		t.Fatalf("from 0: %+v, from the launch size: %+v", full.lim, skip.lim)
	}
}

// A run flagged at a dialog (Claude Code's limit prompt shows no idle status) is scanned for a limit at once, so its hold
// is placed while it is live.
func TestUsageLimitScannedWhenDialogFlagged(t *testing.T) {
	old := limitSettle
	limitSettle = 10 * time.Millisecond
	t.Cleanup(func() { limitSettle = old })
	dir := t.TempDir()
	a, _ := ccAgent(t, dir, nil, nil)
	fc := newWSCentral(t, proto.MinorUsageLimit)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	startAgent(t, a, fc, clk)
	fc.next(t, proto.TypeHello)

	const runID = "run_limit_dialog"
	ccLaunchEarlier(t, a, runID)
	row := getRun(t, a, runID)
	transcript := ccTranscript(dir, row.SessionID)
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	at := clk.Now().Add(-time.Minute)
	reset := at.Add(30 * time.Hour).Truncate(time.Second)
	if err := rt.AppendTranscript(transcript, rt.TypedRecord(at), rt.LimitRecord(proto.LimitSevenDay, reset, at), rt.NoticeRecord(at)); err != nil {
		t.Fatal(err)
	}
	a.dlg.mu.Lock()
	a.dlg.runs = map[string]*dialogWatch{runID: {}}
	a.dlg.mu.Unlock()
	a.dialogFlag(context.Background(), row, dialog.Result{ID: "unknown", Signal: "screen_prompt"})
	deadline := time.Now().Add(5 * time.Second)
	for getRun(t, a, runID).Limit.Kind == "" {
		if time.Now().After(deadline) {
			t.Fatal("no limit was journaled after the dialog was flagged")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := getRun(t, a, runID); got.State != proto.RunRunning {
		t.Fatalf("run %s: the scan was meant to find the limit while the run is live", got.State)
	}
}

// A pass whose offset can not be journaled is not repeated: the same bytes would be read again, forever. The scan
// ends, journals nothing and sends nothing.
func TestLimitScanJournalErrorEndsTheScan(t *testing.T) {
	dir := t.TempDir()
	a, _ := ccAgent(t, dir, nil, nil)
	const runID = "run_limit_journalerr"
	ccLaunchEarlier(t, a, runID)
	row := getRun(t, a, runID)
	transcript := ccTranscript(dir, row.SessionID)
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	var recs []string
	for range 100 {
		recs = append(recs, rt.TypedRecord(at), rt.AssistantRecord("m", at))
	}
	if err := rt.AppendTranscript(transcript, recs...); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(transcript)
	smallScanBudget(t, fi.Size()/4)
	if err := a.j.s.W().TxNamed(context.Background(), "test.break_limit_writes", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(context.Background(), `CREATE TRIGGER no_limit_offset BEFORE UPDATE OF limit_offset ON runs
			BEGIN SELECT RAISE(ABORT, 'test'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() { done <- a.limitScan(context.Background(), runID, false) }()
	select {
	case read := <-done:
		if !read {
			t.Fatal("the transcript was read: want true")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the scan never ended: a pass that can not journal its offset is repeated")
	}
	if got := getRun(t, a, runID).Limit; got.Offset != 0 {
		t.Fatalf("offset %d journaled despite the error", got.Offset)
	}
}

// Several runs that end at once (a runner restart) do not each wait the bound for a stuck end scan: the monitor's total
// wait is bounded, and every ended report still goes out.
func TestUsageLimitEndScansOfManyRunsAreBoundedInTotal(t *testing.T) {
	old, oldBound := limitSettle, limitEndBound
	limitSettle, limitEndBound = time.Hour, 300*time.Millisecond
	t.Cleanup(func() { limitSettle, limitEndBound = old, oldBound })
	dir := t.TempDir()
	a, f := ccAgent(t, dir, nil, nil)
	fc := newWSCentral(t, proto.MinorUsageLimit)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	startAgent(t, a, fc, clk)
	fc.next(t, proto.TypeHello)

	const n = 5
	ids := make([]string, n)
	terms := make([]string, n)
	for i := range n {
		ids[i] = fmt.Sprintf("run_limit_many%d", i)
		ccLaunchEarlier(t, a, ids[i])
		terms[i] = getRun(t, a, ids[i]).TerminalID
	}
	time.Sleep(200 * time.Millisecond)
	a.limitMu.Lock() // every end scan is stuck behind another scan
	start := time.Now()
	for _, term := range terms {
		f.Exit(term, 0, "exited")
	}
	seen := map[string]bool{}
	timeout := time.After(3 * time.Second)
	for len(seen) < n {
		select {
		case env := <-fc.msgs:
			var r proto.RunReport
			if env.Type == proto.TypeRunReport && env.Decode(&r) == nil && r.State == proto.RunExited {
				seen[r.RunID] = true
			}
		case <-timeout:
			a.limitMu.Unlock()
			t.Fatalf("only %d of %d ended reports after %v", len(seen), n, time.Since(start))
		}
	}
	took := time.Since(start)
	a.limitMu.Unlock()
	// Serial waits would take n*bound (1.5 s); the budget keeps it near one bound.
	if took > 3*limitEndBound {
		t.Fatalf("the ended reports took %v for %d runs; the wait is not bounded in total", took, n)
	}
}

// Runs that end apart from each other, even closer than the bound, each get their full end scan before the ended
// report: only a timeout is charged to the monitor's budget, not the window since an earlier run's end.
func TestUsageLimitEndScansOfStaggeredRunsAreNotSkipped(t *testing.T) {
	old, oldBound := limitSettle, limitEndBound
	limitSettle, limitEndBound = time.Hour, 500*time.Millisecond
	t.Cleanup(func() { limitSettle, limitEndBound = old, oldBound })
	dir := t.TempDir()
	a, f := ccAgent(t, dir, nil, nil)
	fc := newWSCentral(t, proto.MinorUsageLimit)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	startAgent(t, a, fc, clk)
	fc.next(t, proto.TypeHello)

	ids := []string{"run_limit_stag0", "run_limit_stag1"}
	terms := make([]string, len(ids))
	for i, id := range ids {
		ccLaunchEarlier(t, a, id)
		terms[i] = getRun(t, a, id).TerminalID
	}
	time.Sleep(200 * time.Millisecond)
	hold := limitEndBound / 4
	for i, term := range terms {
		if i > 0 {
			time.Sleep(limitEndBound * 6 / 5) // the second ends 1.2x the bound after the first
		}
		a.limitMu.Lock() // the end scan has to wait for this
		start := time.Now()
		f.Exit(term, 0, "exited")
		time.Sleep(hold)
		a.limitMu.Unlock()
		timeout := time.After(3 * time.Second)
	wait:
		for {
			select {
			case env := <-fc.msgs:
				var r proto.RunReport
				if env.Type == proto.TypeRunReport && env.Decode(&r) == nil && r.RunID == ids[i] && r.State == proto.RunExited {
					break wait
				}
			case <-timeout:
				t.Fatalf("run %d: no ended report", i)
			}
		}
		if took := time.Since(start); took < hold {
			t.Fatalf("run %d: ended report after %v, before its end scan could run (%v): the scan was skipped", i, took, hold)
		}
	}
}
