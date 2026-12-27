package agent

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// A purged space: central has no row for its runs. An agent started after the purge (it holds nothing in memory) asks
// about each, takes the refusal, and its journal rows and recordings go with journal_retention on that one connection:
// central's reconcile, built before the old runs' follow-up reports, does not have to come a second time.
func TestPruneRunsCentralHasNoRowFor(t *testing.T) {
	shortSeqWait(t, 200*time.Millisecond)
	ctx := context.Background()
	e := newShipEnv(t)
	age := func(id string, d time.Duration) {
		t.Helper()
		if err := e.a.j.s.W().TxNamed(ctx, "test.age", func(tx *store.Tx) error {
			_, err := tx.SQL.ExecContext(ctx, `UPDATE runs SET updated_at = ? WHERE run_id = ?`, e.a.now().Add(-d).UnixMicro(), id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	e.gone = map[string]string{}
	seed := func(id string, records int, d time.Duration) {
		e.run(id)
		e.add(id, records)
		endShipRun(t, e.a, id)
		if records > 0 {
			e.a.saveAck(id, uint64(records)) // central stored it all before the purge
		}
		age(id, d)
		e.gone[id] = proto.RecordingRefused
	}
	purged, silent, young, deleted := ids.New(ids.Run), ids.New(ids.Run), ids.New(ids.Run), ids.New(ids.Run)
	seed(purged, 5, 45*day)
	seed(silent, 0, 45*day) // a program that wrote nothing
	seed(young, 3, 2*day)   // inside the retention
	// Central still has this one and deleted only its recording: its final state waits for a reconcile as before.
	seed(deleted, 3, 45*day)
	e.gone[deleted] = proto.RecordingDeleted

	e.connect()
	e.idle()
	for deadline := time.Now().Add(10 * time.Second); ; e.applyFor(5 * time.Millisecond) {
		e.a.mu.Lock()
		sent := len(e.a.finalSent)
		e.a.mu.Unlock()
		if sent == 4 && e.a.isRecordingGone(purged) && e.a.isRecordingGone(silent) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d final states sent, refusals not taken", sent)
		}
	}
	e.a.pruneRuns(ctx)
	rows, err := e.a.j.runs(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := runRowIDs(rows); len(got) != 2 || !slices.Contains(got, deleted) || !slices.Contains(got, young) {
		t.Fatalf("journal holds %v, want %s and %s", got, deleted, young)
	}
	if _, err := os.Stat(e.a.RecordingDir(purged)); !os.IsNotExist(err) {
		t.Fatalf("the purged run's recording is still there: %v", err)
	}
	if _, err := os.Stat(e.a.RecordingDir(young)); err != nil {
		t.Fatalf("a recording inside the retention: %v", err)
	}
}

// A refused run whose final state this process has not sent is kept: central has not been shown how it ended.
func TestPruneRunsKeepsARefusedRunNotSent(t *testing.T) {
	a := pruneAgent(t, t.TempDir())
	ctx := context.Background()
	seedRuns(t, a, seededRun{"run_unsent", proto.RunExited, 45 * day})
	a.recordingRefused = map[string]bool{"run_unsent": true}
	if n := a.pruneRuns(ctx); n != 0 {
		t.Fatalf("%d runs pruned before their final state was sent", n)
	}
	rows, err := a.j.runs(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	a.noteSent(rows)
	if n := a.pruneRuns(ctx); n != 1 {
		t.Fatalf("%d runs pruned once sent, want 1", n)
	}
}

// A central that lists a run it refused earlier (another database: an old backup, then the right one) holds it after
// all: the old ended run, refused and sent by this connection's follow-up, is kept until a reconcile stops listing it.
func TestFinalAckWithdrawsARefusalForAListedRun(t *testing.T) {
	a := pruneAgent(t, t.TempDir())
	ctx := context.Background()
	seedRuns(t, a, seededRun{"run_back", proto.RunExited, 45 * day})
	_, follow, err := a.helloRuns(ctx)
	if err != nil || len(follow) != 1 {
		t.Fatalf("follow-up %v, %v", follow, err)
	}
	a.noteSent(follow)
	a.recordingRefused = map[string]bool{"run_back": true}
	ack(a, "run_back")
	if got := runIDs(t, a); !slices.Equal(got, []string{"run_back"}) {
		t.Fatalf("journal holds %v, want the listed run", got)
	}
	// The listing marked the recording to be shipped again; the catch-up pass of a connected agent does that, and this
	// run has none, so the pass only takes the mark off.
	a.mu.Lock()
	marked := a.unshipped["run_back"]
	delete(a.unshipped, "run_back")
	a.mu.Unlock()
	if !marked {
		t.Fatal("the listed run's recording was not marked to be shipped")
	}
	ack(a) // no longer listed: acknowledged as any run, and pruned
	if got := runIDs(t, a); len(got) != 0 {
		t.Fatalf("journal holds %v after central stopped listing it", got)
	}
}

// A run refused by a wrong backup and listed by the right database has its recording shipped after all, from the start:
// this database may hold less than was acknowledged before, or nothing. Until it has, the run is not pruned.
func TestFinalAckShipsARefusedRecordingOfAListedRun(t *testing.T) {
	for _, c := range []struct {
		name string
		// acked is what the run directory says was acknowledged before; holds is what the right database holds.
		acked, holds uint64
	}{
		{"nothing stored", 0, 0},
		{"part stored", 5, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			shortSeqWait(t, 200*time.Millisecond)
			ctx := context.Background()
			e := newShipEnv(t)
			e.run("run_back")
			e.add("run_back", 8)
			endShipRun(t, e.a, "run_back")
			if c.acked > 0 {
				e.a.saveAck("run_back", c.acked)
			}
			e.gone = map[string]string{"run_back": proto.RecordingRefused}
			e.connect()
			e.idle()
			for deadline := time.Now().Add(10 * time.Second); !e.a.isRecordingGone("run_back"); e.applyFor(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the refusal was not taken")
				}
			}
			// The right database is back.
			e.gone, e.base = nil, map[string]uint64{"run_back": c.holds}
			e.a.finalAck(ctx, proto.Reconcile{Runs: []proto.DesiredRun{{RunID: "run_back"}}})
			if !e.a.recordingPending("run_back") {
				t.Fatal("the recording is not pending: a prune could delete it unshipped")
			}
			e.whole("run_back", c.holds+1, 8)
			e.idle()
			if e.a.recordingPending("run_back") {
				t.Fatal("still pending once central holds all of it")
			}
		})
	}
}
