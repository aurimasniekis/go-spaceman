package app_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/agent"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
)

// guardEnds lets the space's lease guard find the lease expired, as after a node that stalled: the guard's program ends
// by itself and herdr-core ends the runs under it, while the agent lives on. The guard runs on a copy of the lease file,
// so that central's next grant does not renew it first.
func (e *fleetEnv) guardEnds(spaceID string) {
	e.t.Helper()
	guards := e.run.LiveByLabel("spaceman.guard", spaceID)
	if len(guards) != 1 {
		e.t.Fatalf("%d guards", len(guards))
	}
	copied := filepath.Join(e.t.TempDir(), "lease.json")
	b, err := json.Marshal(agent.LeaseFile{SpaceID: spaceID, Generation: 1, ValidUntil: time.Now().Add(-time.Second)})
	if err == nil {
		err = os.WriteFile(copied, b, 0o600)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	if err := agent.LeaseGuard(context.Background(), copied, time.Now); err == nil || !strings.Contains(err.Error(), "lease expired at ") {
		e.t.Fatalf("guard: %v", err)
	}
	note, err := os.ReadFile(copied + ".ended")
	if err == nil {
		err = os.WriteFile(filepath.Join(e.agentDir, "leases", spaceID+".json.ended"), note, 0o600)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	e.run.Exit(guards[0].ID, 1, "exited")
}

// Runs a space's lease guard ended, with the agent still alive, say so: in the agent's log, in each run's end reason and
// error, and in what control is told.
func TestLeaseGuardEndIsRecorded(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	log := &lockedBuffer{}
	e.agentLog = slog.New(slog.NewTextHandler(log, nil))
	ctx := context.Background()
	e.enroll()
	e.startAgent()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "guard-end", Name: "Guard", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	launch := func(kind, role string) *fleet.Run {
		r, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: kind, Role: role, Harness: hns.KindClaude})
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, role+" running", func() bool { return e.run1(r.ID).Observed == "running" })
		return r
	}
	ctrl := launch("control", "control")
	a, b := launch("worker", "implementor"), launch("worker", "reviewer")

	e.guardEnds(sp.ID)

	for _, r := range []*fleet.Run{ctrl, a, b} {
		eventually(t, r.Role+" ended", func() bool { return e.run1(r.ID).EndedAt != nil })
		got := e.run1(r.ID)
		if got.Observed != "exited" || got.EndReason != fleet.EndLeaseExpired || !got.Interrupted() ||
			!strings.HasPrefix(got.Error, "the space's lease guard ended this run: lease expired at ") {
			t.Fatalf("%s: %s, reason %q, error %q", r.Role, got.Observed, got.EndReason, got.Error)
		}
	}
	// The control that replaces the ended one is told what became of the workers.
	eventually(t, "control is told", func() bool {
		l, _ := e.c.Messages.List(ctx, sp.ID, 100)
		n := 0
		for _, m := range l {
			if m.ToKind == "control" && strings.HasSuffix(m.Subject, " run ended (exited)") &&
				strings.Contains(m.Body, "ended: exited: the space's lease guard ended this run: lease expired at ") {
				n++
			}
		}
		return n == 2
	})
	if got := strings.Count(log.String(), "the space's lease guard ended its runs"); got != 1 {
		t.Fatalf("%d log lines about the guard:\n%s", got, log.String())
	}
	if line := log.String(); !strings.Contains(line, "lease expired at ") || !strings.Contains(line, sp.ID) {
		t.Fatalf("log:\n%s", line)
	}
}
