package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// Archiving a space cancels its open event waits with the end reason space_archived.
func TestArchivingASpaceCancelsItsEventWaits(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	e.enroll()
	ctx := context.Background()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "waitarch", Name: "waitarch", NodeID: nodes[0].ID, StarterRoles: true})
	if err != nil {
		t.Fatal(err)
	}
	coverWaits(t, e.c, sp.ID)
	cr, err := e.c.EventWaits.Create(ctx, eventwaits.CreateInput{SpaceID: sp.ID, InstanceID: "ins_w", RunID: "run_w", RunKind: "worker",
		Actor: audit.Actor{Type: audit.ActorAgent, ID: "run_w"}, Matcher: eventwaits.Matcher{Kind: eventwaits.KindWorkflowRun, Repository: "o/r", HeadSHA: waitSHA('a')},
		Timeout: time.Hour})
	if err != nil || !cr.Wait.Open() {
		t.Fatalf("create: %+v %v", cr, err)
	}
	if _, err := e.c.Fleet.SetSpaceState(ctx, admin, sp.ID, sp.Version, "archived", ""); err != nil {
		t.Fatal(err)
	}
	w := getWait(t, e.c, sp.ID, cr.Wait.ID)
	if w.State != eventwaits.StateCancelled || w.EndReason != eventwaits.EndReasonSpaceArchived {
		t.Fatalf("wait is %s (%q), want cancelled (space_archived)", w.State, w.EndReason)
	}
}
