package app_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// ADR-0127, simulated with a real node agent and a stand-in for the harness's program: a drain with park finds a worker in
// the middle of a tool call of its first turn, interrupts it at the deadline, and is lifted. The program that comes back is
// started with the conversation of the old one, for Claude Code (its session ID is chosen at launch) and for Codex (it is
// read from the session file Codex writes).
func TestParkedByForceResumesTheConversation(t *testing.T) {
	for _, c := range []struct{ harness, role string }{{hns.KindClaude, "implementor-backend"}, {hns.KindCodex, "reviewer"}} {
		t.Run(c.harness, func(t *testing.T) {
			t.Parallel()
			e := newFleetEnv(t, longLease)
			ctx := context.Background()
			e.enroll()
			e.startAgent()
			nodes, _ := e.c.Fleet.ListNodes(ctx)
			node := nodes[0].ID
			eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, node); return n.Connected })
			sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "parked", Name: "Parked", NodeID: node})
			if err != nil {
				t.Fatal(err)
			}
			bindStubAccounts(t, e.c, sp.ID)
			eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
			r, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: c.role, Harness: c.harness, Prompt: "do the task"})
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, "working", func() bool { x := e.run1(r.ID); return x.Observed == "running" && x.Status == "working" })
			session := e.run1(r.ID).SessionID
			if c.harness == hns.KindCodex {
				session = "019f0000-0000-7000-8000-000000000001"
				homes, _ := filepath.Glob(filepath.Join(e.agentDir, "spaces", "*", "instances", r.InstanceID, "codex"))
				if len(homes) != 1 {
					t.Fatalf("CODEX_HOME: %v", homes)
				}
				at := time.Now().UTC()
				dir := filepath.Join(homes[0], "sessions", at.Format("2006/01/02"))
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				line := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"timestamp":%q,"source":"cli"}}`, session, at.Format(time.RFC3339Nano))
				if err := os.WriteFile(filepath.Join(dir, "rollout-"+at.Format("2006-01-02T15-04-05")+"-"+session+".jsonl"), []byte(line+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			term := e.run.LiveByLabel("spaceman.run", r.ID)[0].ID
			e.run.SetStatusReport(term, runner.Status{State: "working", Message: "running a command"})

			if _, err := e.c.Fleet.DrainNode(ctx, admin, node, fleet.DrainPark, ""); err != nil {
				t.Fatal(err)
			}
			// The deadline has passed.
			if err := e.c.Store.W().TxNamed(ctx, "test.deadline", func(tx *store.Tx) error {
				_, err := tx.SQL.ExecContext(ctx, `UPDATE nodes SET drain_deadline = 1 WHERE id = ?`, node)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			runLimitWaits(t, e)
			eventually(t, "interrupted", func() bool {
				x := e.run1(r.ID)
				return x.Observed == "exited" && x.EndReason == fleet.EndPlannedRestart
			})
			if x := e.run1(r.ID); x.Turn != 0 {
				t.Fatalf("the run finished a turn: %+v", x)
			}
			if _, err := e.c.Fleet.LiftNodeDrain(ctx, admin, node); err != nil {
				t.Fatal(err)
			}
			e.c.Human.Kick()
			var next string
			eventually(t, "resumed", func() bool {
				w, _ := e.c.Fleet.LimitWaitForRun(ctx, r.ID)
				if w != nil {
					next = w.NewRunID
				}
				return next != "" && len(e.run.LiveByLabel("spaceman.run", next)) == 1
			})
			resume := map[string]string{hns.KindClaude: "--resume", hns.KindCodex: "resume"}[c.harness]
			argv := e.run.LiveByLabel("spaceman.run", next)[0].Argv
			if i := slices.Index(argv, resume); i < 0 || argv[i+1] != session || slices.Contains(argv, "do the task") {
				t.Fatalf("started without conversation %s: %q", session, argv)
			}
		})
	}
}
