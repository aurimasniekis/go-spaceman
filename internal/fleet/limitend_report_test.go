package fleet

import (
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// A limit that first arrives with the report that ends the run (a run killed at Claude Code's limit prompt, its
// transcript scanned only as it ended) opens the hold in the same transaction as the end, before OnRunEnded runs, so the
// relaunch that hook starts is placed on another account. (The node sends the limit before the ended report since
// ADR-0124; this is central's half: either order must hold the account before the relaunch is decided.)
func TestLimitFirstSeenWithEndedReportHoldsBeforeRelaunch(t *testing.T) {
	e := newPoolEnv(t)
	e.movePool() // the role's pool is acc_1 and acc_3
	e.running("run_e", "worker", 2)
	var heldAtEnd = -1
	e.svc.opts.OnRunEnded = func(string) { heldAtEnd = e.openHolds("spc_a") }
	r := e.observed("run_e")
	if _, err := e.svc.applyReport(e.ctx, "nod_1", proto.RunReport{RunID: "run_e", SpaceID: "spc_a", Generation: 1, State: proto.RunExited,
		Reason: "stopped", Turn: 2, SessionID: r.SessionID, ObservedAt: e.clk.Now(),
		Limit: e.limit(proto.LimitSevenDay, dur(30*time.Hour))}); err != nil {
		t.Fatal(err)
	}
	if heldAtEnd != 1 {
		t.Fatalf("%d holds open when OnRunEnded ran, want 1 (the account held before the relaunch decides)", heldAtEnd)
	}
	if got := e.relaunch("run_e", nil); got != "acc_3" {
		t.Fatalf("the relaunch ran on %q, want acc_3: acc_1 is held", got)
	}
}
