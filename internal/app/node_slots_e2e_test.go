package app_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/app"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// slotEnv is a fleetEnv with a node shared by several spaces.
type slotEnv struct {
	*fleetEnv
	ctx  context.Context
	node string
	stop context.CancelFunc
	// asks counts the launches each space's control tried.
	asks map[string]int
}

const heldSubject = "A worker slot is held for this space"

func newSlotEnv(e *fleetEnv) *slotEnv {
	s := &slotEnv{fleetEnv: e, ctx: context.Background(), asks: map[string]int{}}
	nodes, err := e.c.Fleet.ListNodes(s.ctx)
	if err != nil || len(nodes) != 1 {
		e.t.Fatalf("nodes: %v %v", nodes, err)
	}
	s.node = nodes[0].ID
	s.runJobs()
	e.t.Cleanup(func() { s.stop() })
	return s
}

// runJobs runs central's deadline loop with the slot and limit-wait jobs, as Serve does (the test central isn't served).
func (s *slotEnv) runJobs() {
	ctx, cancel := context.WithCancel(s.ctx)
	s.stop = cancel
	go s.c.Human.Run(ctx, human.Deadline{Name: "limit_waits", Next: s.c.Fleet.NextLimitWait, Due: s.c.Fleet.LimitWaitsDue},
		human.Deadline{Name: "node_slots", Next: s.c.Limits.NextSlots, Due: s.c.Limits.SlotsDue})
}

func (s *slotEnv) space(slug string) string {
	s.t.Helper()
	sp, err := s.c.Fleet.CreateSpace(s.ctx, admin, fleet.CreateSpaceInput{Slug: slug, Name: slug, NodeID: s.node})
	if err != nil {
		s.t.Fatal(err)
	}
	bindStubAccounts(s.t, s.c, sp.ID)
	s.leased(sp.ID)
	return sp.ID
}

func (s *slotEnv) leased(space string) {
	s.t.Helper()
	eventually(s.t, "lease granted", func() bool { sp, _ := s.c.Fleet.GetSpace(s.ctx, space); return sp.Lease != nil && sp.Lease.Valid })
}

func (s *slotEnv) capacity(n int64) {
	s.t.Helper()
	eventually(s.t, "capacity set", func() bool { // a hello can change the node in between
		cur, err := s.c.Fleet.GetNode(s.ctx, s.node)
		if err != nil {
			s.t.Fatal(err)
		}
		_, err = s.c.Fleet.SetNodeCapacity(s.ctx, admin, s.node, cur.Version, &n)
		return err == nil
	})
}

// ask is a worker launch by the space's control; nil when the node is full. The worker runs when it returns.
func (s *slotEnv) ask(space string) *fleet.Run {
	s.t.Helper()
	s.asks[space]++
	r, err := s.c.Fleet.LaunchRun(s.ctx, audit.Actor{Type: audit.ActorAgent, ID: "run_control"}, space,
		fleet.LaunchInput{Kind: "worker", Role: "implementor", Harness: "claude-code", Prompt: "go"})
	if fleet.IsNodeFull(err) {
		return nil
	} else if err != nil {
		s.t.Fatal(err)
	}
	eventually(s.t, "worker running", func() bool { return s.run1(r.ID).Observed == proto.RunRunning })
	return r
}

func (s *slotEnv) finish(id string) {
	s.t.Helper()
	s.run.Exit(s.run1(id).TerminalID, 0, "")
	eventually(s.t, "worker ended", func() bool { return !fleet.Live(s.run1(id).Observed) })
}

// held returns whether the space has a place, and until when a slot is held for it (0: it isn't).
func (s *slotEnv) held(space string) (waits bool, until int64) {
	s.t.Helper()
	if err := s.c.Store.ReadDB().QueryRowContext(s.ctx, `SELECT count(*), coalesce(max(hold_until), 0) FROM node_slot_requests WHERE space_id = ?`, space).
		Scan(&waits, &until); err != nil {
		s.t.Fatal(err)
	}
	return waits, until
}

func (s *slotEnv) waitHeld(space string) {
	s.t.Helper()
	eventually(s.t, "slot held", func() bool { _, until := s.held(space); return until > 0 })
}

func (s *slotEnv) waitTakenBack(space string) {
	s.t.Helper()
	eventually(s.t, "hold taken back, place kept", func() bool { waits, until := s.held(space); return waits && until == 0 })
}

// SM-LIMIT-004, SM-LIMIT-006 end to end (real agent, fake runner): on a node with two slots one space with four ready
// tasks asks only when it is told that a slot is held for it, or right after a launch that worked, while two others ask
// again and again. All its tasks run, it never asks in vain more than once per task, and the others get their share.
func TestNodeSlotsFourTasksBesideTwoThatAsk(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t, longLease)
	e.enroll()
	e.startAgent()
	s := newSlotEnv(e)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(s.ctx, s.node); return n.Connected })
	if !slices.Contains(app.DeadlineNames(e.c), "node_slots") {
		t.Fatal("the deadline timer does not run the slot job")
	}
	a, b, c := s.space("four-tasks"), s.space("asks-one"), s.space("asks-two")
	s.capacity(2)
	var live []string
	got := map[string]int{}
	ask := func(space string) bool {
		r := s.ask(space)
		if r == nil {
			return false
		}
		live = append(live, r.ID)
		got[space]++
		return true
	}
	ask(b)
	ask(c)
	told := 0
	for step := 0; got[a] < 4; step++ {
		if step == 20 {
			t.Fatalf("after %d ended workers: %v", step, got)
		}
		// A follows its messages; its first launch needs none.
		if n := systemToControl(t, e, a, heldSubject); step == 0 || n > told {
			told = n
			for got[a] < 4 && ask(a) {
				continue
			}
		}
		ask(b)
		ask(c)
		if len(live) > 2 {
			t.Fatalf("%d live workers on two slots", len(live))
		}
		// The oldest worker ends; its slot is held for somebody, or already used.
		s.finish(live[0])
		live = live[1:]
		eventually(t, "the free slot is held", func() bool {
			var n int
			if err := e.c.Store.ReadDB().QueryRowContext(s.ctx, `SELECT count(*) FROM node_slot_requests WHERE hold_until IS NOT NULL`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n == 1
		})
	}
	if s.asks[a] > 8 {
		t.Errorf("four tasks took %d launches", s.asks[a])
	}
	if got[b] < 2 || got[c] < 2 {
		t.Errorf("workers per space: %v", got)
	}
}

// SM-LIMIT-008, SM-LIMIT-010 end to end (real agent, fake runner): an open hold outlives a restart of central with its
// full time; a lowered capacity and a drain take it back without stopping anything, and the space keeps its place.
func TestNodeSlotsRestartCapacityAndDrain(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t, longLease)
	e.enroll()
	e.startAgent()
	s := newSlotEnv(e)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(s.ctx, s.node); return n.Connected })
	a, b := s.space("slots-a"), s.space("slots-b")
	s.capacity(2)
	a1, a2 := s.ask(a), s.ask(a)
	if a1 == nil || a2 == nil || s.ask(b) != nil {
		t.Fatal("two slots: A fills them, B is refused")
	}
	s.finish(a1.ID)
	s.waitHeld(b)
	_, before := s.held(b)
	eventually(t, "B told", func() bool { return systemToControl(t, e, b, heldSubject) == 1 })

	s.stop()
	e.restartCentral()
	s.runJobs()
	eventually(t, "hold renewed", func() bool { _, until := s.held(b); return until > before })
	eventually(t, "node back", func() bool { n, _ := e.c.Fleet.GetNode(s.ctx, s.node); return n.Connected })
	s.leased(a)
	s.leased(b)
	if s.ask(a) != nil {
		t.Fatal("A took the slot held for B")
	}

	s.capacity(1)
	s.waitTakenBack(b)
	s.capacity(2)
	s.waitHeld(b)

	if _, err := e.c.Fleet.DrainNode(s.ctx, admin, s.node, fleet.DrainWait, "maintenance"); err != nil {
		t.Fatal(err)
	}
	s.waitTakenBack(b)
	if _, err := e.c.Fleet.LiftNodeDrain(s.ctx, admin, s.node); err != nil {
		t.Fatal(err)
	}
	s.waitHeld(b)
	if s.ask(b) == nil {
		t.Fatal("B's hold didn't admit its launch")
	}
	if waits, _ := s.held(b); waits {
		t.Fatal("B still waits after its launch")
	}
	if r := e.run1(a2.ID); r.Observed != proto.RunRunning || r.Desired != "running" {
		t.Fatalf("A's worker was touched: %+v", r)
	}
	if n := systemToControl(t, e, b, heldSubject); n != 3 {
		t.Fatalf("B was told %d times, want once per hold (3)", n)
	}
}

// SM-LIMIT-005, SM-LIMIT-006 end to end (simulated: a scripted node, fake clock): a run parked at its usage limit comes
// back to a full node. It waits for a slot, gets the one another space's worker frees, and resumes; control isn't told.
func TestNodeSlotsParkedRunResumes(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	e := newFleetEnvClock(t, clk, func(c *config.Config) { c.Limits.MaxTopLevelTasks = 5 })
	e.enroll()
	n, sp := hvNode(t, e, "slots-parked", proto.MinorUsageLimit, false)
	s := newSlotEnv(e)
	other := s.space("slots-other")
	s.capacity(1)
	w1, gen, _ := assignedWorker(t, e, n, sp.ID, "Park me", "")
	reset := clk.Now().Add(2 * time.Hour)
	limited := &proto.RunLimit{Kind: proto.LimitFiveHour, ResetsAt: &reset, Since: clk.Now()}
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunRunning, Status: "idle", Turn: 1,
		SessionID: "ses-slots", Limit: limited, ObservedAt: time.Now().UTC()})
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunLost, Reason: "lost", Turn: 1,
		SessionID: "ses-slots", Limit: limited, ObservedAt: time.Now().UTC()})
	eventually(t, "parked", func() bool { w, _ := e.c.Fleet.LimitWaitForRun(s.ctx, w1.ID); return w != nil })
	// A run parked until its reset has given its slot up.
	w2, gen2 := launchGen(t, e, n, other, fleet.LaunchInput{Role: "free", Kind: "worker", Harness: "claude-code", Prompt: "go"})

	clk.Set(reset.Add(2 * time.Minute))
	n.send(t, proto.TypeHeartbeat, proto.Heartbeat{Leases: []proto.LeaseState{}}) // renews the leases at the new time
	s.leased(sp.ID)
	s.leased(other)
	e.c.Human.Kick()
	eventually(t, "waits for a slot", func() bool {
		w, _ := e.c.Fleet.LimitWaitForRun(s.ctx, w1.ID)
		waits, _ := s.held(sp.ID)
		return w.State == fleet.WaitWaiting && w.LastError == fleet.WaitNodeFull && waits
	})
	n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w2.ID, SpaceID: other, Generation: gen2, State: proto.RunExited, Reason: "exited", Turn: 1,
		ObservedAt: time.Now().UTC()})
	_, p := n.launchFor(t, w1.InstanceID, w1.ID)
	if p.SessionID != "ses-slots" || !p.Resume || !strings.Contains(p.Prompt, "usage limit; it has reset") {
		t.Fatalf("resume launch %+v", p)
	}
	eventually(t, "place used", func() bool { waits, _ := s.held(sp.ID); return !waits })
	if n := systemToControl(t, e, sp.ID, heldSubject); n != 0 {
		t.Fatalf("control was told %d times about a slot for a parked run", n)
	}
}
