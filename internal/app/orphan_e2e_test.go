package app_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
)

// ADR-0127, SM-NODE-009: a run whose program outlived the agent while its journal row did not (a journal restored from a
// snapshot) is stopped by the next agent and ends at central with the reason central resumes task workers for (ADR-0098),
// under the run's own lease generation, which only central knows. A journaled run next to it is adopted.
func TestRunMissingFromTheJournalIsStoppedAndReported(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t, longLease)
	ctx := context.Background()
	e.enroll()
	e.startAgent()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	nodeID := nodes[0].ID
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodeID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "orphans", Name: "Orphans", NodeID: nodeID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	launch := func() string {
		t.Helper()
		r, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: "implementor", Harness: hns.KindClaude})
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "run running", func() bool { return e.run1(r.ID).Observed == "running" })
		return r.ID
	}
	kept, orphan := launch(), launch()

	e.stopAgent()
	d, err := sql.Open("sqlite", "file:"+filepath.Join(e.agentDir, "journal", "spaceman.db"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.ExecContext(ctx, "DELETE FROM runs WHERE run_id = ?", orphan)
	if cerr := d.Close(); err != nil || cerr != nil {
		t.Fatal(err, cerr)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("deleted %d journal rows, want the orphan's", n)
	}
	starts := e.run.StartCount()
	e.startAgent()

	eventually(t, "the orphan ended at central", func() bool { return e.run1(orphan).Observed == "exited" })
	if r := e.run1(orphan); r.EndReason != fleet.EndStoppedByRestart || r.Error == "" {
		t.Fatalf("the orphan ended %q (%q)", r.EndReason, r.Error)
	}
	if n := len(e.run.LiveByLabel("spaceman.run", orphan)); n != 0 {
		t.Fatalf("%d live programs of the orphan", n)
	}
	eventually(t, "the journaled run adopted", func() bool { return e.run1(kept).Observed == "running" })
	if n := len(e.run.LiveByLabel("spaceman.run", kept)); n != 1 || e.run.StartCount() != starts {
		t.Fatalf("the journaled run has %d programs, starts %d → %d", n, starts, e.run.StartCount())
	}
}
