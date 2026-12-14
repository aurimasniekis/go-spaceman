package app_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// ADR-0123 §9.3: an instance that ended while central was not watching (nothing called the end check) is settled once at
// central's start: its open wait is cancelled (end reason ended). Before Serve runs nothing does it.
func TestEventWaitOfAnEndedInstanceIsSettledAtStart(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	e := newFleetEnv(t, func(c *config.Config) { c.HTTP.Listen = addr })
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "waitstart", Name: "waitstart", NodeID: nodes[0].ID, StarterRoles: true})
	if err != nil {
		t.Fatal(err)
	}
	coverWaits(t, e.c, sp.ID)
	// A wait of an instance that has no run at all: it ended for good, and nothing told the end check.
	cr, err := e.c.EventWaits.Create(ctx, eventwaits.CreateInput{SpaceID: sp.ID, InstanceID: "ins_gone", RunID: "run_gone", RunKind: "worker",
		Actor: audit.Actor{Type: audit.ActorAgent, ID: "run_gone"}, Matcher: eventwaits.Matcher{Kind: eventwaits.KindWorkflowRun, Repository: "o/r", HeadSHA: waitSHA('a')},
		Timeout: time.Hour})
	if err != nil || !cr.Wait.Open() {
		t.Fatalf("create: %+v %v", cr, err)
	}
	time.Sleep(300 * time.Millisecond)
	if !getWait(t, e.c, sp.ID, cr.Wait.ID).Open() {
		t.Fatal("the wait was settled before central started serving")
	}
	sctx, stop := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- e.c.Serve(sctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-served:
			if err != nil && sctx.Err() == nil {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("Serve did not stop")
		}
	})
	eventually(t, "the wait of the ended instance cancelled at start", func() bool { return !getWait(t, e.c, sp.ID, cr.Wait.ID).Open() })
	if w := getWait(t, e.c, sp.ID, cr.Wait.ID); w.State != eventwaits.StateCancelled || w.EndReason != eventwaits.EndReasonEnded {
		t.Fatalf("wait %s/%s", w.State, w.EndReason)
	}
}
