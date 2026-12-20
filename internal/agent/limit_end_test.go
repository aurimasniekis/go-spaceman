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
// wait is at most the bound plus the time it did not wait, and every ended report still goes out.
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
	a.endWait.mu.Lock()
	waited := a.endWait.total
	a.endWait.mu.Unlock()
	// Serial waits would be n*bound (1.5 s) out of a little more than that; the budget allows one bound plus the time
	// spent not waiting.
	if waited > limitEndBound+(took-waited)+10*time.Millisecond {
		t.Fatalf("the monitor waited %v of %v for %d stuck end scans; want at most the bound %v plus the %v it did not wait",
			waited, took, n, limitEndBound, took-waited)
	}
}

// limitInTranscript writes a weekly limit record into a run's transcript and returns its reset and since.
func limitInTranscript(t *testing.T, a *Agent, dir string, clk *clock.Fake, runID string) (reset, at time.Time) {
	t.Helper()
	transcript := ccTranscript(dir, getRun(t, a, runID).SessionID)
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	at = clk.Now().Add(-time.Minute)
	reset = at.Add(30 * time.Hour).Truncate(time.Second)
	if err := rt.AppendTranscript(transcript, rt.TypedRecord(at), rt.LimitRecord(proto.LimitSevenDay, reset, at), rt.NoticeRecord(at)); err != nil {
		t.Fatal(err)
	}
	return reset, at
}

// endedReport waits for a run's ended report.
func endedReport(t *testing.T, fc *wsCentral, runID string) proto.RunReport {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case env := <-fc.msgs:
			var r proto.RunReport
			if env.Type == proto.TypeRunReport && env.Decode(&r) == nil && r.RunID == runID && r.State == proto.RunExited {
				return r
			}
		case <-timeout:
			t.Fatalf("run %s: no ended report", runID)
			return proto.RunReport{}
		}
	}
}

// Runs that end apart from each other each get their full end scan before the ended report, also when a run ends
// within two bounds of an earlier one: a fast scan costs the budget nothing (it was a fixed window from the first end,
// which skipped this second run's scan). The limit in each run's transcript is in its ended report.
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
	for _, id := range ids {
		ccLaunchEarlier(t, a, id)
		fc.collectAtLeast(t, id, 1, 100*time.Millisecond) // the launch's reports
	}
	for i, id := range ids {
		if i > 0 {
			time.Sleep(limitEndBound * 6 / 5) // the second ends 1.2x the bound after the first
		}
		reset, at := limitInTranscript(t, a, dir, clk, id)
		f.Exit(getRun(t, a, id).TerminalID, 0, "exited")
		wantOpen(t, fmt.Sprintf("run %d's ended report", i), endedReport(t, fc, id), proto.LimitSevenDay, reset, at)
	}
}

// A burst of runs whose end scans are each slow but finish inside the bound is bounded in total too: every wait is
// charged for the time it took, so once about one bound has been waited, the remaining runs' ended reports go without
// waiting (and without the limit), and the limit follows from their end's own scan. Waits charged only on a timeout
// let each scan wait its full time, the bursts' total growing with the number of runs.
func TestUsageLimitEndScansOfSlowBurstAreBoundedInTotal(t *testing.T) {
	old, oldBound := limitSettle, limitEndBound
	limitSettle, limitEndBound = time.Hour, 400*time.Millisecond
	t.Cleanup(func() { limitSettle, limitEndBound = old, oldBound })
	dir := t.TempDir()
	a, f := ccAgent(t, dir, nil, nil)
	// Each end scan before the ended report takes 0.7x the bound: one fits in the bound, two do not.
	a.beforeLimitPass = func(_ string, final, send bool) {
		if final && !send {
			time.Sleep(limitEndBound * 7 / 10)
		}
	}
	fc := newWSCentral(t, proto.MinorUsageLimit)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	startAgent(t, a, fc, clk)
	fc.next(t, proto.TypeHello)

	const n = 5
	ids := make([]string, n)
	terms := make([]string, n)
	type want struct{ reset, at time.Time }
	wants := map[string]want{}
	for i := range n {
		ids[i] = fmt.Sprintf("run_limit_burst%d", i)
		ccLaunchEarlier(t, a, ids[i])
		terms[i] = getRun(t, a, ids[i]).TerminalID
		reset, at := limitInTranscript(t, a, dir, clk, ids[i])
		wants[ids[i]] = want{reset, at}
	}
	time.Sleep(200 * time.Millisecond)
	burstStart := time.Now()
	for _, term := range terms {
		f.Exit(term, 0, "exited")
	}
	ended := map[string]*proto.RunLimit{}
	limited := map[string]bool{}
	timeout := time.After(20 * time.Second)
	for len(ended) < n || len(limited) < n {
		select {
		case env := <-fc.msgs:
			var r proto.RunReport
			if env.Type != proto.TypeRunReport || env.Decode(&r) != nil || wants[r.RunID] == (want{}) {
				continue
			}
			if _, seen := ended[r.RunID]; !seen && r.State == proto.RunExited {
				ended[r.RunID] = r.Limit
			}
			if _, seen := ended[r.RunID]; seen && r.Limit != nil {
				w := wants[r.RunID]
				wantOpen(t, r.RunID, r, proto.LimitSevenDay, w.reset, w.at)
				limited[r.RunID] = true
			}
		case <-timeout:
			t.Fatalf("after the burst: %d of %d ended reports, %d of %d limits", len(ended), n, len(limited), n)
		}
	}
	took := time.Since(burstStart)
	// Which reports carried their limit depends on how loaded the machine is (a delayed scheduler refills the budget),
	// so the test asserts the budget's guarantee on its own record of the wait instead: over the burst, the time waited
	// is at most one bound plus the time of the burst spent not waiting. A loaded runner only grows the time not
	// waited, so this cannot flake, while charging a wait only on timeout would let all n scans wait their full
	// 0.7x bound (n*0.7 bounds in total, with next to nothing spent not waiting) and fail it.
	a.endWait.mu.Lock()
	waited := a.endWait.total
	a.endWait.mu.Unlock()
	if waited > limitEndBound+(took-waited)+10*time.Millisecond {
		t.Fatalf("the monitor waited %v of %v for %d slow end scans; want at most the bound %v plus the %v it did not wait",
			waited, took, n, limitEndBound, took-waited)
	}
}

// The budget charges what was waited and refills only while nothing is waited for.
func TestEndWaitBudget(t *testing.T) {
	oldBound := limitEndBound
	limitEndBound = time.Second
	t.Cleanup(func() { limitEndBound = oldBound })
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	t0 := time.Now()
	at := func(n int) time.Time { return t0.Add(ms(n)) }
	check := func(what string, got, want time.Duration) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: %v, want %v", what, got, want)
		}
	}

	var b endWaitBudget
	check("first", b.take(at(0)), ms(1000))
	b.spent(at(5), ms(5))
	check("a fast scan costs only its wait, refilled since", b.take(at(10)), ms(1000))
	b.spent(at(10), 0)
	check("staggered by 1.2 bounds", b.take(at(1210)), ms(1000))
	b.spent(at(1210), 0)

	// A burst of slow scans: 700 ms waited, then the rest of the bound, then (nearly) nothing.
	check("burst 1", b.take(at(2000)), ms(1000))
	b.spent(at(2700), ms(700))
	check("burst 2", b.take(at(2700)), ms(300))
	b.spent(at(3000), ms(300))
	check("burst 3", b.take(at(3000)), 0)
	check("burst 4, after 2 ms of other work", b.take(at(3002)), ms(2))
	b.spent(at(3004), ms(2))
	check("refilled after a pause", b.take(at(3504)), ms(500))
	b.spent(at(3504), 0)
	check("full again", b.take(at(6000)), ms(1000))

	// Concurrent waits: no refill while one is waited for, and both are charged.
	check("concurrent 2", b.take(at(6100)), ms(1000))
	b.spent(at(6600), ms(600))
	b.spent(at(6600), ms(500))
	check("after concurrent waits", b.take(at(6600)), 0)
}
