package agent

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// ageShipRun sets an ended run of a shipEnv as last updated d ago.
func ageShipRun(t *testing.T, a *Agent, id string, d time.Duration) {
	t.Helper()
	if err := a.j.s.W().TxNamed(context.Background(), "test.age", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(context.Background(), `UPDATE runs SET updated_at = ? WHERE run_id = ?`, a.now().Add(-d).UnixMicro(), id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// refusedByCentral applies what central receives until the node took its refusal of each run.
func (e *shipEnv) refusedByCentral(runs ...string) {
	e.t.Helper()
	for _, id := range runs {
		for deadline := time.Now().Add(10 * time.Second); !e.a.isRecordingGone(id); e.applyFor(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				e.t.Fatalf("the refusal of %s was not taken", id)
			}
		}
	}
}

// A run that ends while a wrong backup refuses it is not in the reconcile of the right database, which applies its end
// from the hello first. The new connection alone has its recording shipped, and the run stays until central holds it.
func TestNewConnectionShipsARefusedRecording(t *testing.T) {
	for _, c := range []struct {
		name string
		// acked is what the run directory says was acknowledged before; holds is what the right database holds.
		acked, holds uint64
	}{
		{"nothing stored", 0, 0},
		{"part stored", 5, 3},
		{"all acknowledged, part stored", 8, 3},
		{"holds what was acknowledged", 5, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			shortSeqWait(t, 200*time.Millisecond)
			ctx := context.Background()
			e := newShipEnv(t)
			e.run("run_back")
			e.add("run_back", 8)
			if c.acked > 0 {
				e.a.saveAck("run_back", c.acked)
			}
			e.gone = map[string]string{"run_back": proto.RecordingRefused}
			var cut atomic.Bool
			e.drop = func(proto.Envelope) bool { return cut.CompareAndSwap(true, false) }
			e.connect()
			e.refusedByCentral("run_back")
			e.idle()
			endShipRun(t, e.a, "run_back")
			ageShipRun(t, e.a, "run_back", 45*day)

			// The right database is back, and holds the run as ended: its reconcile does not list it.
			e.gone, e.base = nil, map[string]uint64{"run_back": c.holds}
			e.reconnect(&cut)
			e.whole("run_back", c.holds+1, 8)
			e.idle()
			e.a.finalAck(ctx, proto.Reconcile{})
			if got := runIDs(t, e.a); len(got) != 0 {
				t.Fatalf("journal holds %v once central holds the recording", got)
			}
		})
	}
}

// A purged space: central refuses its runs again on every connection, once, without their records being sent again, and
// they are pruned after the retention.
func TestPurgedRunsArePrunedAcrossReconnects(t *testing.T) {
	shortSeqWait(t, 200*time.Millisecond)
	ctx := context.Background()
	e := newShipEnv(t)
	purged, acked := ids.New(ids.Run), ids.New(ids.Run)
	e.gone = map[string]string{}
	for _, id := range []string{purged, acked} {
		e.run(id)
		e.add(id, 5)
		endShipRun(t, e.a, id)
		ageShipRun(t, e.a, id, 45*day)
		e.gone[id] = proto.RecordingRefused
	}
	e.a.saveAck(acked, 5) // central stored it all before the purge
	var cut atomic.Bool
	e.drop = func(proto.Envelope) bool { return cut.CompareAndSwap(true, false) }
	e.connect()
	e.refusedByCentral(purged)
	e.idle()
	e.applyFor(200 * time.Millisecond)
	for range 2 {
		clear(e.got)
		clear(e.gotRecs)
		e.reconnect(&cut)
		e.refusedByCentral(purged, acked)
		e.idle()
		e.applyFor(200 * time.Millisecond)
		for _, id := range []string{purged, acked} {
			if n, recs := e.got[id], e.gotRecs[id]; n == 0 || n > 2 || recs != 0 {
				t.Fatalf("central got %d messages with %d records of %s on one connection, want its probe", n, recs, id)
			}
		}
	}
	e.a.finalAck(ctx, proto.Reconcile{})
	if got := runIDs(t, e.a); len(got) != 0 {
		t.Fatalf("journal holds %v, want the purged runs pruned", got)
	}
	if _, err := os.Stat(e.a.RecordingDir(purged)); !os.IsNotExist(err) {
		t.Fatalf("the purged run's recording is still there: %v", err)
	}
}
