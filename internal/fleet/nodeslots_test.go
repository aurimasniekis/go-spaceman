package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// A refusal of Admit made with KeepOnRefusal commits what Admit wrote and nothing of the launch; any other refusal
// leaves nothing (ADR-0131).
func TestLaunchKeepsWhatARefusalRecorded(t *testing.T) {
	e := newParkEnv(t)
	keep := true
	e.svc.opts.Admit = func(ctx context.Context, tx *store.Tx, a Admission) error {
		if _, err := tx.SQL.ExecContext(ctx, `INSERT INTO node_slot_requests (space_id, id, since, control_asked) VALUES (?, 'nsr_1', 0, 1)`, a.SpaceID); err != nil {
			return err
		}
		err := NodeFull(apperr.New(apperr.CodeRateLimited, "node_full: full"))
		if keep {
			return KeepOnRefusal(err)
		}
		return err
	}
	before := e.writes()
	for _, k := range []bool{false, true} {
		keep = k
		if _, err := e.launch("spc_a", "acc_1"); !IsNodeFull(err) || apperr.CodeOf(err) != apperr.CodeRateLimited || err.Error() != "node_full: full" {
			t.Fatalf("launch: %v", err)
		}
		want := map[bool]int{true: 1}[k]
		if n := e.count(`SELECT count(*) FROM node_slot_requests`); n != want || e.writes() != before {
			t.Fatalf("keep %v: %d requests, %d other rows", k, n, e.writes()-before)
		}
	}
}

// A parked run that waits for a worker slot keeps its place while its space can't start it for a while (paused, its node
// drained); a reason of its own (its account) ends the waiting. A hold given while its refused launch was on its way is
// taken up at once.
func TestNodeFullWaitKeepsItsPlace(t *testing.T) {
	e := newParkEnv(t)
	changed := 0
	e.svc.opts.OnSlotsChanged = func() { changed++ }
	full := true
	e.svc.opts.Admit = func(_ context.Context, _ *store.Tx, a Admission) error {
		if a.LimitWaitID == "" {
			t.Error("a resume without its wait's ID")
		}
		if full {
			return NodeFull(apperr.New(apperr.CodeRateLimited, "node_full: full"))
		}
		return nil
	}
	e.limited("run_w", "worker", proto.LimitFiveHour, dur(time.Hour), 0, 1)
	e.end("run_w", proto.RunExited, "exited")
	w := e.waitOf("run_w")
	want := func(reason string, in time.Duration) {
		t.Helper()
		e.due()
		if w = e.wait(w.ID); w.State != WaitWaiting || w.LastError != reason || w.ResumeAt != e.clk.Now().Add(in).UnixMicro() {
			t.Fatalf("wait %+v, want %s in %v", w, reason, in)
		}
	}
	e.clk.Advance(time.Hour + 2*time.Minute)
	want(WaitNodeFull, limitRetrySlot)
	if changed == 0 {
		t.Fatal("the slot job wasn't told")
	}
	e.exec(`UPDATE spaces SET state = 'paused' WHERE id = 'spc_a'`)
	e.clk.Advance(limitRetrySlot)
	want(WaitNodeFull, limitRetrySlot)
	e.exec(`UPDATE spaces SET state = 'active' WHERE id = 'spc_a'`)
	e.drain(DrainWait)
	e.clk.Advance(limitRetrySlot)
	want(WaitNodeFull, min(limitRetrySlot, limitRetryNode))
	e.lift()
	// The hold came while the refusal was on its way: due at once.
	e.exec(`INSERT INTO node_slot_requests (space_id, id, since, control_asked, hold_until, hold_wait_id) VALUES ('spc_a', 'nsr_1', 0, 0, ?, ?)`,
		e.clk.Now().Add(time.Hour).UnixMicro(), w.ID)
	e.clk.Advance(limitRetrySlot)
	want(WaitNodeFull, 0)
	full = false
	e.due()
	if w = e.wait(w.ID); w.State != WaitResumed {
		t.Fatalf("wait %+v", w)
	}
}

// A parked run whose space lost its place for a slot while it was paused or its node away is looked at again as soon as
// that ends; with a place, the hold wakes it.
func TestNodeFullWaitWithoutAPlaceWakes(t *testing.T) {
	e := newParkEnv(t)
	e.svc.opts.Admit = func(context.Context, *store.Tx, Admission) error {
		return NodeFull(apperr.New(apperr.CodeRateLimited, "node_full: full"))
	}
	e.limited("run_w", "worker", proto.LimitFiveHour, dur(time.Hour), 0, 1)
	e.end("run_w", proto.RunExited, "exited")
	e.clk.Advance(time.Hour + 2*time.Minute)
	e.due()
	w := e.waitOf("run_w")
	due := func(want bool) {
		t.Helper()
		got := e.wait(w.ID)
		if got.LastError != WaitNodeFull || (got.ResumeAt <= e.clk.Now().UnixMicro()) != want {
			t.Fatalf("wait %+v, due %v", got, want)
		}
	}
	due(false)
	e.exec(`INSERT INTO node_slot_requests (space_id, id, since, control_asked) VALUES ('spc_a', 'nsr_1', 0, 0)`)
	e.svc.wakeWaits(e.ctx, []string{"spc_a"}, WaitSpacePaused)
	due(false)
	e.exec(`DELETE FROM node_slot_requests`)
	e.svc.wakeWaits(e.ctx, []string{"spc_a"}, WaitSpaceRelocating)
	due(false)
	e.svc.wakeWaits(e.ctx, []string{"spc_a"}, WaitSpacePaused)
	due(true)
}

// Lifting a drain starts the claims of the runs it held back, and only theirs (ADR-0131 decision 7).
func TestLiftedDrainStartsSlotClaims(t *testing.T) {
	e := newParkEnv(t)
	e.running("run_m", "worker", "running", 1)
	e.running("run_o", "worker", "running", 1)
	e.task("tsk_m", "run_m", "running")
	e.task("tsk_o", "run_o", "running")
	e.end("run_m", proto.RunExited, EndStoppedByRestart)
	e.end("run_o", proto.RunExited, EndStoppedByRestart)
	e.exec(`UPDATE limit_waits SET last_error = 'account_held', resume_at = ? WHERE run_id = 'run_o'`, e.us(100*time.Hour))
	e.drain(DrainWait)
	e.clk.Advance(time.Minute)
	e.due()
	if w := e.waitOf("run_m"); w.LastError != WaitNodeDraining || w.SlotClaimFrom.Valid {
		t.Fatalf("drained wait %+v", w)
	}
	e.clk.Advance(time.Hour)
	e.lift()
	if w := e.waitOf("run_m"); w.SlotClaimFrom.Int64 != e.clk.Now().UnixMicro() {
		t.Fatalf("lifted wait %+v", w)
	}
	if w := e.waitOf("run_o"); w.SlotClaimFrom.Valid {
		t.Fatalf("another wait %+v", w)
	}
}
