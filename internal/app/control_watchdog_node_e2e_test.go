package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// SM-CTRL-008, SM-LIMIT-002: a node's capacity is shared by every space on it, so a control with a ready task and free
// slots of its own is offered no slot while another space's runs fill the node, and is offered one once there is room.
func TestControlWatchdogFullNode(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	e.enroll()
	e.startAgent() // capacity 4
	ctx := context.Background()
	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	space := func(slug string) string {
		sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: slug, Name: slug, NodeID: nodes[0].ID})
		if err != nil {
			t.Fatal(err)
		}
		bindStubAccounts(t, e.c, sp.ID)
		eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
		if _, err := e.c.Limits.Set(ctx, admin, sp.ID, 0, limits.Input{Values: map[string]int64{limits.ConcurrentRuns: 8,
			limits.ControlWatchdog: 1, limits.ControlWatchdogNudges: 0, limits.WorkerStartWatchdog: 0}}); err != nil {
			t.Fatal(err)
		}
		return sp.ID
	}
	watched, other := space("watched"), space("other")
	launch := func(spaceID, kind, role string) string {
		r, err := e.c.Fleet.LaunchRun(ctx, admin, spaceID, fleet.LaunchInput{Kind: kind, Role: role, Harness: hns.KindClaude})
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "run running", func() bool { return e.run1(r.ID).Observed == "running" })
		return r.ID
	}
	var busy []string
	for _, role := range []string{"one", "two", "three", "four"} {
		busy = append(busy, launch(other, "worker", role))
	}
	ctrl := launch(watched, "control", "control")
	e.run.SetStatus(e.run1(ctrl).TerminalID, "idle")
	eventually(t, "control idle", func() bool { return e.run1(ctrl).Status == "idle" })
	e.c.Supervisor.IdleUnit = 150 * time.Millisecond
	if _, _, err := e.c.Queue.Create(ctx, admin, watched, queue.CreateInput{Title: "Waiting task", Status: queue.Ready}); err != nil {
		t.Fatal(err)
	}

	// The queue's own notices to control may wake it; the ready task it could not launch must not. After two quiet units
	// the task is old enough to count.
	time.Sleep(2 * e.c.Supervisor.IdleUnit)
	e.c.Watchdog.Pass(ctx)
	if s, _ := e.c.Watchdog.State(watched); s.Backlog.Startable != 0 || s.Backlog.FreeSlots != 0 {
		t.Fatalf("a full node offered a slot: %+v", s)
	}

	if _, err := e.c.Fleet.StopRun(ctx, admin, busy[0], "kill", "done"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the ready task counts once there is room", func() bool {
		e.c.Watchdog.Pass(ctx)
		s, _ := e.c.Watchdog.State(watched)
		return s.Backlog.Startable == 1 && s.Backlog.FreeSlots == 1
	})
}
