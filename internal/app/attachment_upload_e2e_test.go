package app_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-spaceman/internal/agent"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0109 end to end: a worker uploads a PNG from its working folder (relative path) and a file from its own
// instance folder (absolute path) through the real stdio MCP bridge, the node agent and central. Each becomes an
// attachment of the run's space holding exactly the file's bytes, sniffed as what it is, attributed to the run in the
// audit, and referenced as spaceman://attachment/<id>. Paths that leave the run's folders and links are refused.
func TestAttachmentUploadOverBridge(t *testing.T) {
	// Not parallel: t.Setenv (the bridge reads SPACEMAN_RUN_TOKEN).
	e := newFleetEnv(t)
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "uploads", Name: "Uploads", NodeID: nodes[0].ID})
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
	space, _ := e.c.Fleet.GetSpace(ctx, sp.ID)
	agentReal, err := filepath.EvalSymlinks(e.agentDir)
	if err != nil {
		t.Fatal(err)
	}
	spaceDir := filepath.Join(agentReal, "spaces", space.Workdir)
	work := filepath.Join(spaceDir, "work")
	inst := filepath.Join(spaceDir, "instances", wrk.InstanceID)

	png := make([]byte, 1<<20+12345) // over one part
	_, _ = rand.Read(png)
	copy(png, "\x89PNG\r\n\x1a\n")
	report := []byte("all green\n")
	for p, b := range map[string][]byte{filepath.Join(work, "screens", "shot.png"): png, filepath.Join(inst, "out", "report.txt"): report} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/hostname", filepath.Join(work, "host.txt")); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SPACEMAN_RUN_TOKEN", e.runToken(wrk.ID))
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
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(tools.Tools, func(x *mcp.Tool) bool { return x.Name == proto.ToolAttachmentUpload }) {
		t.Fatal("the bridge does not offer " + proto.ToolAttachmentUpload)
	}
	call := func(args map[string]any) (string, map[string]any) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: proto.ToolAttachmentUpload, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError {
			return text, nil
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatal(err)
		}
		return "", m
	}
	check := func(out map[string]any, want []byte, name, mime string) {
		t.Helper()
		id, _ := out["id"].(string)
		if out["reference"] != "spaceman://attachment/"+id || out["name"] != name || out["mime"] != mime || out["uploaded_by"] != wrk.ID ||
			out["space_id"] != sp.ID {
			t.Fatalf("uploaded %v", out)
		}
		a, rc, err := e.c.Attachments.Open(ctx, sp.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, want) || a.Size != int64(len(want)) {
			t.Fatalf("stored %d of %d bytes", len(got), len(want))
		}
		var actorType, actorID string
		if err := e.c.Store.ReadDB().QueryRowContext(ctx, `SELECT actor_type, actor_id FROM audit_events WHERE action = 'attachment.uploaded' AND target_id = ?`, id).
			Scan(&actorType, &actorID); err != nil || actorType != string(audit.ActorAgent) || actorID != wrk.ID {
			t.Fatalf("audit: %s %s %v", actorType, actorID, err)
		}
	}
	msg, out := call(map[string]any{"path": "screens/shot.png"})
	if msg != "" {
		t.Fatalf("upload: %s", msg)
	}
	check(out, png, "shot.png", "image/png")
	msg, out = call(map[string]any{"path": filepath.Join(inst, "out", "report.txt"), "name": "Report.txt"})
	if msg != "" {
		t.Fatalf("upload: %s", msg)
	}
	check(out, report, "Report.txt", "text/plain; charset=utf-8")

	for p, want := range map[string]string{
		"../instances/" + wrk.InstanceID + "/out/report.txt": "'..'",
		"/etc/hostname": "outside your working folder",
		"host.txt":      "not a regular file",
		filepath.Join(inst, "claude", "settings.json"): "harness configuration",
	} {
		if msg, _ := call(map[string]any{"path": p}); !strings.Contains(msg, want) {
			t.Errorf("upload %s: %q, want %q", p, msg, want)
		}
	}
}
