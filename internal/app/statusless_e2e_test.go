package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// ADR-0133, through the real bridge socket, node agent and central: a control and a worker whose Claude Code never sends
// OSC 7501 get their message notices once their hooks say that they wait at their prompt, and not in the middle of a
// turn (notice_while_working is on), their turns count, and the watchdog reminds that control.
func TestStatuslessClaudeRuns(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "silent", Name: "Silent", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	ctrl, _ := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "control", Role: "control", Harness: hns.KindClaude})
	wrk, _ := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: "implementor", Harness: hns.KindClaude})
	eventually(t, "runs running", func() bool { return e.run1(ctrl.ID).Observed == "running" && e.run1(wrk.ID).Observed == "running" })
	nctx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	go e.c.Notifier.Run(nctx) // Serve runs it; the test central is not served

	both := []string{ctrl.ID, wrk.ID}
	term := map[string]string{}
	hook := func(run, event string) {
		t.Helper()
		if res := e.bridgeCall(run, e.runToken(run), "hook.turn", map[string]any{"event": event}); !res.OK {
			t.Fatalf("hook %s: %+v", event, res)
		}
	}
	send := func(from, to string) {
		t.Helper()
		if res := e.bridgeCall(from, e.runToken(from), "spaceman_message_send", map[string]any{"to": to, "subject": "News"}); !res.OK {
			t.Fatalf("send: %+v", res)
		}
	}
	for _, id := range both {
		term[id] = e.run1(id).TerminalID
		e.run.SetStatusReport(term[id], runner.Status{}) // the fake program starts with a status: this one has none
	}
	eventually(t, "no status", func() bool { return e.run1(ctrl.ID).Status == "" && e.run1(wrk.ID).Status == "" })
	for _, id := range both {
		hook(id, "prompt")
	}
	// The hooks count once the program had its time (10 s) to report by itself.
	eventuallyFor(t, "turns known from the hooks", 60*time.Second, func() bool {
		return e.run1(ctrl.ID).StatusKind == proto.StatusKindHooks && e.run1(wrk.ID).StatusKind == proto.StatusKindHooks
	})
	send(wrk.ID, "control")
	send(ctrl.ID, "run:"+wrk.ID)
	for _, id := range both {
		hook(id, "stop")
	}
	e.c.Notifier.Kick()
	time.Sleep(300 * time.Millisecond)
	for _, id := range both {
		if in := e.run.Inputs(term[id]); len(in) != 0 {
			t.Fatalf("typed into a turn: %q", in)
		}
		hook(id, "idle")
	}
	for _, id := range both {
		eventuallyFor(t, "notice typed", 30*time.Second, func() bool { return len(e.run.Inputs(term[id])) == 1 })
		if in := e.run.Inputs(term[id])[0]; !strings.HasPrefix(in, "SpaceMan: 1 new message") {
			t.Fatalf("notice %q", in)
		}
		if r := e.run1(id); r.Status != "done" || r.Turn != 1 {
			t.Fatalf("status %q turn %d", r.Status, r.Turn)
		}
	}

	// Control leaves the message: the watchdog ("1 minute" is 150 ms here) reminds it.
	e.c.Supervisor.IdleUnit = 150 * time.Millisecond
	if _, err := e.c.Limits.Set(ctx, admin, sp.ID, 0, limits.Input{Values: map[string]int64{limits.ControlWatchdog: 1}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "watchdog reminder queued", func() bool {
		e.c.Watchdog.Pass(ctx)
		return e.auditCount("control.watchdog_nudged", audit.OutcomeSuccess) >= 1
	})
	eventually(t, "watchdog reminder typed", func() bool {
		in := e.run.Inputs(term[ctrl.ID])
		return len(in) > 1 && strings.HasPrefix(in[1], "SpaceMan watchdog:")
	})
}

// A tool call shows that a run got its prompt, whatever its node says about its status (an agent from before ADR-0133
// says nothing); the tool list the bridge fetches at the start does not.
func TestToolCallShowsThatRunWorked(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "worked", Name: "Worked", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	wrk, _ := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: "implementor", Harness: hns.KindClaude})
	eventually(t, "run running", func() bool { return e.run1(wrk.ID).Observed == "running" })
	e.run.SetStatusReport(e.run1(wrk.ID).TerminalID, runner.Status{})
	eventually(t, "no status", func() bool { return e.run1(wrk.ID).Status == "" })
	if err := e.c.Store.W().TxNamed(ctx, "seed", func(tx *store.Tx) error { // the fake program starts with a status
		_, err := tx.SQL.ExecContext(ctx, `UPDATE runs SET worked = 0 WHERE id = ?`, wrk.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if res := e.bridgeCall(wrk.ID, e.runToken(wrk.ID), proto.ToolCatalog, nil); !res.OK {
		t.Fatalf("catalog: %+v", res)
	}
	if e.run1(wrk.ID).Worked {
		t.Fatal("the tool list counted as work")
	}
	if res := e.bridgeCall(wrk.ID, e.runToken(wrk.ID), "spaceman_messages", map[string]any{}); !res.OK {
		t.Fatalf("messages: %+v", res)
	}
	if !e.run1(wrk.ID).Worked {
		t.Fatal("a tool call did not count as work")
	}
}
