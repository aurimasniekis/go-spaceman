package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// ADR-0113: a final usage report central failed to store is not acknowledged; the node keeps it journaled and sends it
// again after the next welcome, and central stores it then: the run's usage becomes final and the node's row is
// acknowledged.
func TestLostFinalUsageReportRecovered(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	ctx := context.Background()
	e.enroll()
	e.startAgent()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "usage-final", Name: "Usage final", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	r, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: "dev", Harness: hns.KindClaude})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "running", func() bool { return e.run1(r.ID).Observed == "running" })
	exec := func(q string) {
		t.Helper()
		if err := e.c.Store.W().TxNamed(ctx, "test.exec", func(tx *store.Tx) error {
			_, err := tx.SQL.ExecContext(ctx, q)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Every usage write of the run fails at central, as a busy database or a shutdown would make it.
	for _, op := range []string{"INSERT", "UPDATE"} {
		exec(`CREATE TRIGGER test_fail_usage_` + op + ` BEFORE ` + op + ` ON run_usage WHEN NEW.run_id = '` + r.ID + `' BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	}
	if _, err := e.c.Fleet.StopRun(ctx, admin, r.ID, "kill", "test"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "exited", func() bool { o := e.run1(r.ID).Observed; return o == "exited" || o == "failed" })
	eventually(t, "final report sent", func() bool { n, _, _, _ := e.agentJ.UsageFinalState(ctx, r.ID); return n >= 1 })
	// Central had the report and failed to store it: no ack, so the node still holds it.
	time.Sleep(time.Second)
	if n, acked, _, _ := e.agentJ.UsageFinalState(ctx, r.ID); acked || n != 1 {
		t.Fatalf("after a failed store: attempts %d acked %v", n, acked)
	}
	if u, err := e.c.Store.R().GetRunUsage(ctx, r.ID); err == nil && u.Final == 1 {
		t.Fatal("usage final although every write failed")
	}
	for _, op := range []string{"INSERT", "UPDATE"} {
		exec(`DROP TRIGGER test_fail_usage_` + op)
	}
	// The connection drops; the welcome of the next one sends the report again (the backoff timer is a minute away).
	e.c.Fleet.Hub().Disconnect(nodes[0].ID, "test: connection lost")
	eventually(t, "the node's report acknowledged", func() bool { _, acked, _, _ := e.agentJ.UsageFinalState(ctx, r.ID); return acked })
	if n, _, _, _ := e.agentJ.UsageFinalState(ctx, r.ID); n != 2 {
		t.Fatalf("attempts %d, want the first send and the welcome's resend", n)
	}
	u, err := e.c.Store.R().GetRunUsage(ctx, r.ID)
	if err != nil || u.Final != 1 {
		t.Fatalf("central's usage after the resend: %+v %v", u, err)
	}
}
