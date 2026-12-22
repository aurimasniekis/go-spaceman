package app_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-spaceman/internal/agent"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
)

// ADR-0127, SM-NODE-009, SM-MCP-001: a run that survives an agent restart keeps its SpaceMan tools. The fake harness is one
// MCP session on the real stdio bridge, open across the restart as a harness's is, and calls a tool the node answers and
// one central answers before and after it.
func TestToolCallsSurviveAgentRestart(t *testing.T) {
	// Not parallel: t.Setenv (the bridge reads SPACEMAN_RUN_TOKEN), and the restart must finish within the node lease.
	e := newFleetEnv(t, longLease)
	ctx := context.Background()
	e.enroll()
	e.startAgent()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	nodeID := nodes[0].ID
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodeID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "adopted-tools", Name: "Adopted tools", NodeID: nodeID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	wrk, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: "implementor", Harness: hns.KindClaude})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "run running", func() bool { return e.run1(wrk.ID).Observed == "running" })

	token := e.runToken(wrk.ID)
	t.Setenv("SPACEMAN_RUN_TOKEN", token)
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	bctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- agent.MCPBridge(bctx, sr, sw, wrk.ID, e.bridge) }()
	t.Cleanup(func() {
		cancel()
		_ = cw.Close()
		_ = sw.Close()
		if err := <-done; err != nil && bctx.Err() == nil {
			t.Errorf("bridge: %v", err)
		}
	})
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "harness", Version: "test"}, nil).Connect(ctx, &mcp.IOTransport{Reader: cr, Writer: cw}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(when, tool string, args, out any) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s the restart: %s: %v", when, tool, err)
		}
		if len(res.Content) == 0 {
			t.Fatalf("%s the restart: %s: no content", when, tool)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError || json.Unmarshal([]byte(text), out) != nil {
			t.Fatalf("%s the restart: %s: %s", when, tool, text)
		}
	}
	useTools := func(when string) {
		t.Helper()
		var who agent.WhoAmI
		call(when, "spaceman_whoami", map[string]any{}, &who)
		if who.RunID != wrk.ID {
			t.Fatalf("%s the restart: whoami %+v", when, who)
		}
		eventually(t, "agent connected to central", func() bool {
			var pong struct {
				Connected bool `json:"central_connected"`
			}
			call(when, "spaceman_ping", map[string]any{}, &pong)
			return pong.Connected
		})
		var item struct {
			ID string `json:"id"`
		}
		call(when, "spaceman_inbox_add", map[string]any{"body": "Found " + when + " the restart"}, &item)
		got, err := e.c.Inbox.Get(ctx, sp.ID, item.ID)
		if err != nil || got.SourceID != wrk.ID {
			t.Fatalf("%s the restart: inbox item %+v %v", when, got, err)
		}
	}
	useTools("before")

	starts := e.run.StartCount()
	e.stopAgent()
	e.startAgent()
	eventually(t, "bridge socket back", func() bool {
		c, err := net.DialTimeout("unix", e.bridge, time.Second)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	})
	useTools("after")
	if got := e.run.StartCount(); got != starts {
		t.Fatalf("the restart started programs: starts %d → %d", starts, got)
	}
	if res := e.bridgeCall(wrk.ID, "spaceman_rn_wrong", "whoami", nil); res.OK || res.Error != "unauthenticated run" {
		t.Fatalf("wrong token after the restart: %+v", res)
	}

	// The run's end ends its access.
	e.run.Exit(e.run.LiveByLabel("spaceman.run", wrk.ID)[0].ID, 0, "exited")
	eventually(t, "run exited", func() bool { return e.run1(wrk.ID).Observed == "exited" })
	if res := e.bridgeCall(wrk.ID, token, "whoami", nil); res.OK {
		t.Fatalf("an ended run's token still works: %+v", res)
	}
}
