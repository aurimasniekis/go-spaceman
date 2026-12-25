package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/recording"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

func pruneAgent(t *testing.T, dir string) *Agent {
	t.Helper()
	j, err := OpenJournal(context.Background(), filepath.Join(dir, "journal"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	a := New(j, Options{DataDir: dir, Clock: clock.System{}, Log: slog.New(slog.DiscardHandler)})
	return a
}

// seededRun is a run for seedRuns: journaled in state, last updated age ago.
type seededRun struct {
	id, state string
	age       time.Duration
}

// seedRun journals a run in state, last updated age ago.
func seedRun(t *testing.T, a *Agent, id, state string, age time.Duration) {
	t.Helper()
	seedRuns(t, a, seededRun{id, state, age})
}

// seedRuns journals the runs in one write transaction, each the way seedRun does (the same row insertRun writes, then
// its state, terminal and last update). A transaction per run made seeding thousands of runs cost seconds under -race.
func seedRuns(t *testing.T, a *Agent, runs ...seededRun) {
	t.Helper()
	ctx := context.Background()
	err := a.j.s.W().TxNamed(ctx, "test.seed", func(tx *store.Tx) error {
		stmt, err := tx.SQL.PrepareContext(ctx, `INSERT INTO runs (run_id, space_id, generation, kind, role, harness, instance_id, terminal_name, desired, state,
			terminal_id, session_id, created_at, updated_at) VALUES (?, 'spc_1', 1, 'worker', 'r', ?, 'ins_1', ?, 'running', ?, ?, '', ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, r := range runs {
			if _, err := stmt.ExecContext(ctx, r.id, harness.KindClaude, "t_"+r.id, r.state, "term_"+r.id, tx.NowMicros(), a.now().Add(-r.age).UnixMicro()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func runIDs(t *testing.T, a *Agent) []string {
	t.Helper()
	rs, err := a.j.runs(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range rs {
		ids = append(ids, r.RunID)
	}
	return ids
}

// ack runs the connect exchange for the ended runs sent so far: central lists activeAtCentral as active.
func ack(a *Agent, activeAtCentral ...string) {
	var rec proto.Reconcile
	for _, id := range activeAtCentral {
		rec.Runs = append(rec.Runs, proto.DesiredRun{RunID: id})
	}
	a.finalAck(context.Background(), rec)
}

const day = 24 * time.Hour

// The hello is bounded by live and recent runs, not by history: 2500 ended runs add nothing to it.
func TestHelloBoundedByLiveAndRecentRuns(t *testing.T) {
	a := pruneAgent(t, t.TempDir())
	ctx := context.Background()
	var runs []seededRun
	for i := range 2500 {
		runs = append(runs, seededRun{fmt.Sprintf("run_old_%04d", i), proto.RunExited, 3*day + time.Duration(i)*time.Minute})
	}
	runs = append(runs,
		seededRun{"run_live", proto.RunRunning, 5 * day},
		seededRun{"run_adopt", proto.RunStarting, 40 * day},
		seededRun{"run_recent", proto.RunFailed, time.Hour})
	seedRuns(t, a, runs...)

	hello, follow, err := a.helloRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := func(rs []runRow) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.RunID)
		}
		return out
	}
	if got := ids(hello); !slices.Equal(got, []string{"run_adopt", "run_live", "run_recent"}) {
		t.Fatalf("hello runs %v", got)
	}
	if len(follow) != 2500 {
		t.Fatalf("follow-up %d runs, want the 2500 older ended ones", len(follow))
	}
	h := proto.Hello{Runs: []proto.RunReport{}}
	for _, r := range hello {
		h.Runs = append(h.Runs, r.report(a.now()))
	}
	b, _ := json.Marshal(h)
	if len(b) > 4096 {
		t.Fatalf("hello is %d bytes with 3 runs", len(b))
	}

	// The follow-up goes out after the welcome; the next connection's hello does not repeat it, and central's reconcile
	// acknowledges what central no longer lists as active.
	a.noteSent(hello)
	a.noteSent(follow)
	hello, follow, _ = a.helloRuns(ctx)
	if len(follow) != 0 || !slices.Equal(ids(hello), []string{"run_adopt", "run_live", "run_recent"}) {
		t.Fatalf("second hello %v, follow-up %d", ids(hello), len(follow))
	}
	ack(a, "run_old_0007") // central still lists this one as active: its report did not apply
	hello, follow, _ = a.helloRuns(ctx)
	if got := ids(hello); !slices.Equal(got, []string{"run_adopt", "run_live"}) {
		t.Fatalf("hello after the acknowledgement %v", got)
	}
	if got := ids(follow); !slices.Equal(got, []string{"run_old_0007"}) {
		t.Fatalf("follow-up after the acknowledgement %v", got)
	}
}

// An unacknowledged ended run is sent again by every hello (while recent), and a run that changed after it was sent is
// not covered by the earlier acknowledgement.
func TestHelloKeepsUnacknowledgedRuns(t *testing.T) {
	a := pruneAgent(t, t.TempDir())
	ctx := context.Background()
	seedRun(t, a, "run_a", proto.RunExited, time.Hour)
	hello, _, _ := a.helloRuns(ctx)
	a.noteSent(hello)
	ack(a, "run_a") // central still has it active
	if hello, _, _ = a.helloRuns(ctx); len(hello) != 1 {
		t.Fatalf("unacknowledged run dropped from the hello: %d", len(hello))
	}
	a.noteSent(hello) // central listed it: it was reported again, and the next connection's hello sends it too
	ack(a)
	if hello, _, _ = a.helloRuns(ctx); len(hello) != 0 {
		t.Fatalf("acknowledged run still in the hello: %d", len(hello))
	}
	// Its final state changes (for example a transcript summary updates the row): sent and acknowledged again.
	row, _ := a.j.getRun(ctx, "run_a")
	row.Reason = "changed"
	if err := a.j.updateRun(ctx, row); err != nil {
		t.Fatal(err)
	}
	if hello, _, _ = a.helloRuns(ctx); len(hello) != 1 {
		t.Fatalf("changed run not sent again: %d", len(hello))
	}
}

// Each guard of the deletion keeps its run.
func TestPruneGuards(t *testing.T) {
	ctx := context.Background()
	a := pruneAgent(t, t.TempDir())
	old := 45 * day
	seed := func(id, state string, age time.Duration, sent bool) {
		seedRun(t, a, id, state, age)
		if sent {
			r, _ := a.j.getRun(ctx, id)
			a.noteSent([]runRow{r})
		}
	}
	seed("run_prune", proto.RunExited, old, true)          // the one that goes
	seed("run_prune_lost", proto.RunLost, old, true)       // lost and failed count as ended too
	seed("run_live", proto.RunRunning, old, true)          // not ended: live or adoptable (adoption after a restart)
	seed("run_starting", proto.RunStarting, old, true)     // a run adoption may still resolve
	seed("run_recent", proto.RunExited, 3*day, true)       // inside the retention
	seed("run_unacked", proto.RunExited, old, false)       // central was never shown its final state
	seed("run_central_active", proto.RunExited, old, true) // central still lists it as active
	seed("run_transcript", proto.RunExited, old, true)     // transcript upload unfinished
	seed("run_dream", proto.RunExited, old, true)          // a dream's evidence positions reference it
	seed("run_recording", proto.RunExited, old, true)      // recording segments central has not acknowledged
	seed("run_held", proto.RunExited, old, true)           // records kept back from a shipment
	seed("run_recorder", proto.RunExited, old, true)       // recorder still open
	err := a.j.s.W().TxNamed(ctx, "test.guards", func(tx *store.Tx) error {
		if _, err := tx.SQL.ExecContext(ctx, `INSERT INTO transcript_uploads (run_id, path, size, sha256, done, updated_at) VALUES ('run_transcript', 'p', 1, 'x', 0, 1)`); err != nil {
			return err
		}
		_, err := tx.SQL.ExecContext(ctx, `INSERT INTO dream_pending (run_id, config_id, path, offset) VALUES ('run_dream', 'c', 'p', 1)`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	w, err := recording.Open(recording.Options{Dir: a.RecordingDir("run_recording")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(recording.Record{Seq: 1, Kind: recording.KindOut, Data: []byte("hi")}); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	a.held = map[string]*heldRecords{"run_held": {}}
	a.recorders = map[string]*recorder{"run_recorder": {}}

	ack(a, "run_central_active")
	want := []string{"run_central_active", "run_dream", "run_held", "run_live", "run_recent", "run_recorder", "run_recording", "run_starting",
		"run_transcript", "run_unacked"}
	if got := runIDs(t, a); !slices.Equal(got, want) {
		t.Fatalf("journal after prune %v\nwant %v", got, want)
	}

	// Once the transcript is uploaded and the dream committed, the run goes with its finished upload row.
	err = a.j.s.W().TxNamed(ctx, "test.release", func(tx *store.Tx) error {
		if _, err := tx.SQL.ExecContext(ctx, `UPDATE transcript_uploads SET done = 1`); err != nil {
			return err
		}
		_, err := tx.SQL.ExecContext(ctx, `DELETE FROM dream_pending`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := a.pruneRuns(ctx); n != 2 {
		t.Fatalf("pruned %d, want the run with the finished transcript and the run of the committed dream", n)
	}
	var rows int
	_ = a.j.s.ReadDB().QueryRow(`SELECT COUNT(*) FROM transcript_uploads`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("%d transcript upload rows left", rows)
	}
}

// A run that changed since central saw it is not deleted on the strength of the older acknowledgement.
func TestPruneSkipsRunChangedSinceAck(t *testing.T) {
	ctx := context.Background()
	a := pruneAgent(t, t.TempDir())
	seedRun(t, a, "run_x", proto.RunExited, 45*day)
	r, _ := a.j.getRun(ctx, "run_x")
	a.noteSent([]runRow{r})
	a.finalAck(ctx, proto.Reconcile{})
	if _, err := a.j.deleteEndedRun(ctx, runRow{RunID: "run_x", UpdatedAt: r.UpdatedAt - 1}); err != nil {
		t.Fatal(err)
	}
	if got := runIDs(t, a); len(got) != 0 {
		// finalAck already pruned it: seed again and change it behind the pass's back.
		t.Fatalf("expected the acknowledged run to go, have %v", got)
	}
	seedRun(t, a, "run_y", proto.RunExited, 45*day)
	r, _ = a.j.getRun(ctx, "run_y")
	if ok, err := a.j.deleteEndedRun(ctx, runRow{RunID: "run_y", UpdatedAt: r.UpdatedAt - 1}); ok || err != nil {
		t.Fatalf("deleted a run whose row changed: %v %v", ok, err)
	}
	if ok, err := a.j.deleteEndedRun(ctx, r); !ok || err != nil {
		t.Fatalf("did not delete the unchanged run: %v %v", ok, err)
	}
}

// Retention never goes below the pin window: a configured shorter one is raised to it, so the journal still knows the pins
// the cache's GC protects; GC's in-use set reads live runs, which are never pruned.
func TestPruneKeepsGCPins(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := pruneAgent(t, dir)
	a.o.JournalRetention = time.Hour
	if a.retention() != claudePinWindow {
		t.Fatalf("retention %v", a.retention())
	}
	for id, v := range map[string]string{"run_pin": "2.1.1", "run_live": "2.1.2", "run_gone": "2.1.3"} {
		age := 20 * day
		state := proto.RunExited
		switch id {
		case "run_live":
			state, age = proto.RunRunning, 90*day
		case "run_gone":
			age = 60 * day // past the pin window: nothing pinned by it any more
		}
		seedRun(t, a, id, state, age)
		if err := a.j.setRunHarness(ctx, id, harnessRun{Version: v, Path: "/c/" + v, Requested: v}); err != nil {
			t.Fatal(err)
		}
		// setRunHarness stamps updated_at: put the age back.
		_ = a.j.s.W().TxNamed(ctx, "test.age", func(tx *store.Tx) error {
			_, err := tx.SQL.ExecContext(ctx, `UPDATE runs SET updated_at = ? WHERE run_id = ?`, a.now().Add(-age).UnixMicro(), id)
			return err
		})
		r, _ := a.j.getRun(ctx, id)
		a.noteSent([]runRow{r})
	}
	ack(a)
	if got := runIDs(t, a); !slices.Equal(got, []string{"run_live", "run_pin"}) {
		t.Fatalf("journal after prune %v", got)
	}
	if used, _ := a.j.harnessVersionsInUse(ctx, harness.KindClaude); !slices.Equal(used, []string{"2.1.2"}) {
		t.Fatalf("in use %v", used)
	}
	if p := a.claudePinned(ctx, nil); !slices.Equal(p, []string{"2.1.1"}) {
		t.Fatalf("pinned %v", p)
	}
}

// Adoption after a restart: the live runs of the old process are all still in the journal and in the hello of the new
// one, whatever was pruned; what was ended and never acknowledged by the old process is not deleted by the new one
// before its own connection acknowledged it.
func TestPruneAfterRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	j, err := OpenJournal(ctx, filepath.Join(dir, "journal"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := New(j, Options{DataDir: dir, Clock: clock.System{}, Log: slog.New(slog.DiscardHandler)})
	seedRun(t, a, "run_live", proto.RunRunning, 50*day)
	seedRun(t, a, "run_old", proto.RunExited, 50*day)
	r, _ := a.j.getRun(ctx, "run_old")
	a.noteSent([]runRow{r})
	ack(a) // pruned: acknowledged in this process
	seedRun(t, a, "run_old2", proto.RunExited, 50*day)
	_ = j.Close()

	a = pruneAgent(t, dir)
	if n := a.pruneRuns(ctx); n != 0 {
		t.Fatalf("a fresh process pruned %d runs without an acknowledgement", n)
	}
	hello, follow, err := a.helloRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hello) != 1 || hello[0].RunID != "run_live" || len(follow) != 1 || follow[0].RunID != "run_old2" {
		t.Fatalf("hello %v follow-up %v", hello, follow)
	}
	live, _ := a.j.runs(ctx, true)
	if len(live) != 1 || live[0].RunID != "run_live" {
		t.Fatalf("adoptable runs %v", live)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

// Segments on disk while central's acknowledgement is unknown (after a restart) keep the run even when reading them yields
// no records: the recording may still be shipped (or relocated), so nothing is deleted on a guess.
func TestPruneKeepsRecordingWithUnknownAckAndNoRecords(t *testing.T) {
	ctx := context.Background()
	a := pruneAgent(t, t.TempDir())
	seedRun(t, a, "run_seg", proto.RunExited, 45*day)
	dir := a.RecordingDir("run_seg")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, recording.SegmentName(1)), nil, 0o600); err != nil { // a segment holding no record
		t.Fatal(err)
	}
	if !hasSegments(dir) {
		t.Fatal("setup: no segment")
	}
	if res, err := recording.Read(dir, 0); err != nil || len(res.Records) != 0 {
		t.Fatalf("setup: %d records, %v", len(res.Records), err)
	}
	r, _ := a.j.getRun(ctx, "run_seg")
	a.noteSent([]runRow{r})
	ack(a)
	if got := runIDs(t, a); !slices.Equal(got, []string{"run_seg"}) {
		t.Fatalf("run with segments and an unknown acknowledgement was pruned: %v", got)
	}
	// Once central acknowledged the recording (known), nothing is left to ship and the run goes.
	a.mu.Lock()
	a.acked = map[string]uint64{"run_seg": 0}
	a.mu.Unlock()
	if n := a.pruneRuns(ctx); n != 1 {
		t.Fatalf("pruned %d with the acknowledgement known", n)
	}
}

// The follow-up goes out on the connection it was started for, and skips a run whose row changed since the snapshot.
func TestSendFollowUpSkipsChangedRowAndUsesItsConn(t *testing.T) {
	ctx := context.Background()
	a := pruneAgent(t, t.TempDir())
	conn, reports := wsSink(t, a)
	a.mu.Lock()
	a.conn = nil // the agent's current connection is not the one the follow-up belongs to
	a.mu.Unlock()
	seedRun(t, a, "run_a", proto.RunExited, 3*day)
	seedRun(t, a, "run_b", proto.RunExited, 3*day)
	seedRun(t, a, "run_c", proto.RunExited, 3*day)
	_, follow, _ := a.helloRuns(ctx)
	row, _ := a.j.getRun(ctx, "run_b")
	row.Reason = "changed"
	if err := a.j.updateRun(ctx, row); err != nil {
		t.Fatal(err)
	}
	a.sendFollowUp(ctx, conn, follow)
	expectReport(t, reports, "run_a")
	expectReport(t, reports, "run_c")
	select {
	case id := <-reports:
		t.Fatalf("unexpected report for %s", id)
	case <-time.After(200 * time.Millisecond):
	}
	a.mu.Lock()
	_, sentB := a.finalSent["run_b"]
	a.mu.Unlock()
	if sentB {
		t.Fatal("the skipped run was marked sent")
	}
}

// A pruned run's recording directory goes with it, and so do its quota file and its now-empty run directory; the
// directory of a run that stays is untouched, and a run directory holding something else stays.
func TestPruneRemovesRecordingDir(t *testing.T) {
	ctx := context.Background()
	a := pruneAgent(t, t.TempDir())
	oldID, recentID, otherID := ids.New(ids.Run), ids.New(ids.Run), ids.New(ids.Run)
	seedRun(t, a, oldID, proto.RunExited, 45*day)
	seedRun(t, a, recentID, proto.RunExited, time.Hour)
	seedRun(t, a, otherID, proto.RunExited, 45*day)
	for _, id := range []string{oldID, recentID, otherID} {
		w, err := recording.Open(recording.Options{Dir: a.RecordingDir(id)})
		if err != nil {
			t.Fatal(err)
		}
		_ = w.Close() // no records: nothing to ship
		if err := a.saveRecordingQuota(id, 5<<20); err != nil {
			t.Fatal(err)
		}
		r, _ := a.j.getRun(ctx, id)
		a.noteSent([]runRow{r})
	}
	if err := os.WriteFile(filepath.Join(a.runDir(otherID), "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.finalAck(ctx, proto.Reconcile{})
	if _, err := os.Stat(a.RecordingDir(oldID)); !os.IsNotExist(err) {
		t.Fatalf("pruned run's recording dir still there: %v", err)
	}
	if _, err := os.Stat(a.runDir(oldID)); !os.IsNotExist(err) {
		t.Fatalf("pruned run's empty run dir still there: %v", err)
	}
	if _, err := os.Stat(a.RecordingDir(recentID)); err != nil {
		t.Fatalf("recording dir of a run still in the journal was removed: %v", err)
	}
	if _, err := os.Stat(a.RecordingDir(otherID)); !os.IsNotExist(err) {
		t.Fatalf("recording dir of the pruned run kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.runDir(otherID), "keep.txt")); err != nil {
		t.Fatalf("a file the prune does not own was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.runDir(otherID), recordingQuotaFile)); err != nil {
		t.Fatalf("quota file removed from a run dir that holds something else: %v", err)
	}
}

// A run whose journal prune is refused (a pending transcript upload) keeps its recording dir.
func TestPruneKeepsRecordingDirWhenRowStays(t *testing.T) {
	ctx := context.Background()
	for name, insert := range map[string]string{
		"transcript upload": `INSERT INTO transcript_uploads (run_id, path, size, sha256, done, updated_at) VALUES (?, 'p', 1, 'x', 0, 1)`,
		"dream pending":     `INSERT INTO dream_pending (run_id, config_id, path, offset) VALUES (?, 'c', 'p', 0)`,
	} {
		t.Run(name, func(t *testing.T) {
			a := pruneAgent(t, t.TempDir())
			id := ids.New(ids.Run)
			seedRun(t, a, id, proto.RunExited, 45*day)
			w, err := recording.Open(recording.Options{Dir: a.RecordingDir(id)})
			if err != nil {
				t.Fatal(err)
			}
			_ = w.Close()
			err = a.j.s.W().TxNamed(ctx, "test.hold", func(tx *store.Tx) error {
				_, err := tx.SQL.ExecContext(ctx, insert, id)
				return err
			})
			if err != nil {
				t.Fatalf("seeding %s: %v", name, err)
			}
			r, _ := a.j.getRun(ctx, id)
			a.noteSent([]runRow{r})
			a.finalAck(ctx, proto.Reconcile{})
			if got := runIDs(t, a); len(got) != 1 {
				t.Fatalf("run pruned despite the %s: %v", name, got)
			}
			if _, err := os.Stat(a.RecordingDir(id)); err != nil {
				t.Fatalf("recording dir removed although the run stayed: %v", err)
			}
		})
	}
}

// A malformed run ID removes nothing.
func TestRemoveRecordingRejectsMalformedID(t *testing.T) {
	a := pruneAgent(t, t.TempDir())
	d := a.RecordingDir("run_old")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	a.removeRecording("run_old")
	a.removeRecording("../../x")
	if _, err := os.Stat(d); err != nil {
		t.Fatalf("a malformed ID removed a directory: %v", err)
	}
}

// The periodic prune deletes a run once the clock passes its retention, without a reconcile.
func TestPruneLoopPrunesOnTimer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := clock.NewFake(time.Now())
	a := pruneAgent(t, t.TempDir())
	a.o.Clock = fake
	old := pruneEvery
	pruneEvery = 10 * time.Millisecond
	t.Cleanup(func() { pruneEvery = old })
	seedRun(t, a, "run_x", proto.RunExited, time.Hour)
	r, _ := a.j.getRun(ctx, "run_x")
	a.noteSent([]runRow{r})
	a.mu.Lock()
	a.finalAcked = map[string]int64{"run_x": r.UpdatedAt}
	a.mu.Unlock()
	go a.pruneLoop(ctx)
	time.Sleep(100 * time.Millisecond) // ticks pass; inside the retention nothing goes
	if got := runIDs(t, a); len(got) != 1 {
		t.Fatalf("pruned inside the retention: %v", got)
	}
	fake.Advance(a.retention() + time.Hour)
	deadline := time.Now().Add(5 * time.Second)
	for len(runIDs(t, a)) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("periodic prune did not delete the run")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The sweep removes only old, unreferenced, segmentless recording dirs of well-formed run IDs, and follows no symlink.
func TestSweepOrphanRecordings(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := pruneAgent(t, dir)
	mk := func(id string, age time.Duration) string {
		d := a.RecordingDir(id)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(d, "notes.txt")
		if err := os.WriteFile(f, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-age)
		for _, p := range []string{f, d} {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	oldOrphan, freshOrphan := ids.New(ids.Run), ids.New(ids.Run)
	journaled, pinned := ids.New(ids.Run), ids.New(ids.Run)
	oldDir := mk(oldOrphan, 48*time.Hour)
	freshDir := mk(freshOrphan, time.Hour)
	jDir := mk(journaled, 48*time.Hour)
	pDir := mk(pinned, 48*time.Hour)
	badDir := mk("not-a-run", 48*time.Hour)
	seedRun(t, a, journaled, proto.RunExited, 45*day)
	a.mu.Lock()
	a.recorders = map[string]*recorder{pinned: {}} // in use
	a.mu.Unlock()
	// A symlinked run folder pointing at an old orphan outside the runs folder.
	outside := filepath.Join(t.TempDir(), "recording")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "runs", ids.New(ids.Run))
	if err := os.Symlink(filepath.Dir(outside), link); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(outside, old, old)

	if n := a.sweepOrphanRecordings(ctx); n != 1 {
		t.Fatalf("swept %d dirs, want 1", n)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("old orphan kept: %v", err)
	}
	for name, d := range map[string]string{"fresh orphan": freshDir, "journaled": jDir, "in use": pDir, "bad name": badDir, "symlink target": outside} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s was removed: %v", name, err)
		}
	}
}

// writeSegmented writes a real recording (one record, so a seg-*.smrec.zst segment) into the run's recording dir and ages
// everything under it.
func writeSegmented(t *testing.T, a *Agent, id string, age time.Duration) string {
	t.Helper()
	d := a.RecordingDir(id)
	w, err := recording.Open(recording.Options{Dir: d})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Add(recording.Record{Kind: "out", Data: []byte("hello")}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if !hasSegments(d) {
		t.Fatal("the writer left no segment")
	}
	old := time.Now().Add(-age)
	_ = filepath.WalkDir(d, func(p string, _ os.DirEntry, _ error) error { return os.Chtimes(p, old, old) })
	return d
}

// A recording with real segments and no journal row is kept however old it is, and the sweep does not decode it.
func TestSweepKeepsSegmentedRecordingWithoutJournalRow(t *testing.T) {
	a := pruneAgent(t, t.TempDir())
	id := ids.New(ids.Run)
	d := writeSegmented(t, a, id, 48*time.Hour)
	reads := 0
	old := readRecording
	readRecording = func(dir string, after uint64) (recording.ReadResult, error) { reads++; return old(dir, after) }
	t.Cleanup(func() { readRecording = old })
	if n := a.sweepOrphanRecordings(context.Background()); n != 0 {
		t.Fatalf("swept %d dirs, want 0", n)
	}
	if !hasSegments(d) {
		t.Fatal("a segmented recording without a journal row was removed")
	}
	if reads != 0 {
		t.Fatalf("an unknown run's recording was decoded %d times", reads)
	}
}

// For a run central's acknowledgement is unknown for, any segment counts as pending without a decode: a corrupt segment
// is pending too, and the decoder is never called.
func TestRecordingPendingUnknownRunIsNotDecoded(t *testing.T) {
	a := pruneAgent(t, t.TempDir())
	id := ids.New(ids.Run)
	d := a.RecordingDir(id)
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "seg-000001.smrec.zst"), []byte("not zstd"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := readRecording
	readRecording = func(string, uint64) (recording.ReadResult, error) {
		t.Error("recording decoded for an unknown run")
		return recording.ReadResult{}, nil
	}
	t.Cleanup(func() { readRecording = old })
	if !a.recordingPending(id) {
		t.Fatal("a segmented recording of an unknown run is not pending")
	}
}

// The periodic loop also runs the orphan sweep.
func TestPruneLoopRunsSweep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := clock.NewFake(time.Now())
	a := pruneAgent(t, t.TempDir())
	a.o.Clock = fake
	old := pruneEvery
	pruneEvery = 10 * time.Millisecond
	t.Cleanup(func() { pruneEvery = old })
	id := ids.New(ids.Run)
	d := a.RecordingDir(id)
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(d, past, past)
	go a.pruneLoop(ctx)
	time.Sleep(100 * time.Millisecond) // too young: kept
	if _, err := os.Stat(d); err != nil {
		t.Fatalf("a young orphan was swept: %v", err)
	}
	fake.Advance(48 * time.Hour)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(d); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the periodic loop did not sweep the orphan")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
