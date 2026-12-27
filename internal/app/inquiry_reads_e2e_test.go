package app_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-spaceman/internal/agent"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/inquiries"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/repos"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// inquiryLauncher starts inquiry runs for this test. SpaceMan itself has nothing that does yet (INQ-8).
type inquiryLauncher struct{ f *fleet.Service }

func (l inquiryLauncher) Launch(ctx context.Context, in inquiries.Launch) error {
	_, err := l.f.LaunchInquiry(ctx, in.SpaceID, fleet.InquiryLaunch{RunID: in.RunID, SystemText: "system", Prompt: "prompt", Model: "claude-sonnet-5-6", AccountRef: in.AccountID})
	return err
}

func (l inquiryLauncher) Stop(ctx context.Context, runID string) error {
	_, err := l.f.StopRun(ctx, admin, runID, "kill", "the inquiry is over")
	return err
}

// inquirySession is the MCP session of an inquiry run's program on the real stdio bridge.
func inquirySession(t *testing.T, e *fleetEnv, run string) *mcp.ClientSession {
	t.Helper()
	t.Setenv("SPACEMAN_RUN_TOKEN", e.runToken(run))
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = agent.MCPInquiryBridge(ctx, sr, sw, run, e.bridge) }()
	t.Cleanup(func() {
		cancel()
		_ = cw.Close()
		_ = sw.Close()
		<-done
	})
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "harness", Version: "test"}, nil).Connect(ctx, &mcp.IOTransport{Reader: cr, Writer: cw}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// SM-INQ-004, SM-INQ-010…014, ADR-0130: an inquiry from its launch to its recorded reads, with a real central, node agent,
// bridge and Git repository; only the program is a fake. The node fetches the allowed repository before the program starts,
// the program has the read tools only, and what it gets is recorded, masked and within the limits.
func TestInquiryReadsAreRecorded(t *testing.T) {
	// Not parallel: t.Setenv, and the agent's restart must finish within the node lease.
	e := newFleetEnv(t, longLease)
	ctx := context.Background()
	e.claude = filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(e.claude, []byte("#!/bin/sh\necho '2.1.358 (Claude Code)'\n"), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	if e.c.Fleet.Hub().InquiryCall != nil {
		t.Error("central answers inquiry runs already: this test's wiring is no longer needed")
	}
	svc := inquiries.New(e.c.Store, e.c.Audit, nil, inquiries.Options{Launcher: inquiryLauncher{e.c.Fleet},
		Gate: func(context.Context, *store.Tx, string, string) error { return nil }})
	e.c.Fleet.Hub().InquiryCall = svc.NodeCall
	e.enroll()
	e.startAgent()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "asked", Name: "Asked", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	account := bindStubAccounts(t, e.c, sp.ID)["claude_oauth_token"]
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })

	secret := "ghp_" + strings.Repeat("a1B2", 9)
	repository := func(name string) (id, dir, commit string) {
		t.Helper()
		dir = filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o700); err != nil {
			t.Fatal(err)
		}
		for file, body := range map[string]string{"README.md": "The needle.\n", ".env": "NEEDLE=needle\n", "docs/setup.md": "First.\nUse " + secret + " here.\nLast needle.\n"} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		gitIn(t, dir, "init", "-q", "-b", "main")
		gitIn(t, dir, "add", "-A", "-f")
		gitIn(t, dir, "commit", "-q", "-m", "x")
		r, err := e.c.Repos.Create(ctx, admin, sp.ID, repos.Input{Name: name, URL: dir, ClonePolicy: "on_demand"})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID, dir, gitIn(t, dir, "rev-parse", "HEAD")
	}
	app, origin, commit := repository("internal-app")
	repository("internal-other") // the space has it, but its inquiries may not read it
	configure := func(change func(*inquiries.Settings)) {
		t.Helper()
		set, err := svc.GetSettings(ctx, sp.ID)
		if err != nil {
			t.Fatal(err)
		}
		change(&set)
		if _, err := svc.SetSettings(ctx, admin, set); err != nil {
			t.Fatal(err)
		}
	}
	configure(func(s *inquiries.Settings) {
		s.Enabled, s.MaxLevel, s.Limits.DailyTokens, s.Limits.Reads = true, inquiries.TechnicalReadOnly, 1000, 4
		s.Repositories = []inquiries.Repository{{RepositoryID: app, Branch: "main", PublicLabel: "app"}}
	})
	start := func(key string) (inquiry, run string) {
		t.Helper()
		in, _, err := svc.Create(ctx, inquiries.Asker{UserID: "usr_asker"}, sp.ID, key, inquiries.Request{Question: "What is it?", Level: inquiries.Documentation})
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.Start(ctx, in.ID, account); err != nil {
			t.Fatal(err)
		}
		if err := e.c.Store.ReadDB().QueryRowContext(ctx, `SELECT run_id FROM inquiries WHERE id = ?`, in.ID).Scan(&run); err != nil {
			t.Fatal(err)
		}
		return in.ID, run
	}
	records := func(inquiry string) (out []string) {
		t.Helper()
		rows, err := e.c.Store.ReadDB().QueryContext(ctx, `SELECT seq, run_id, kind, repository_id, path, commit_id, line_from, line_to FROM inquiry_reads WHERE inquiry_id = ? ORDER BY seq`, inquiry)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var seq, from, to int64
			var run, kind, repo, path, rev string
			if err := rows.Scan(&seq, &run, &kind, &repo, &path, &rev, &from, &to); err != nil {
				t.Fatal(err)
			}
			if repo != app || rev != commit || run == "" {
				t.Errorf("record %d of repository %s at %s by %q", seq, repo, rev, run)
			}
			out = append(out, fmt.Sprintf("%d %s %s %d-%d", seq, kind, path, from, to))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	copies := func(run string) bool {
		_, err := os.Lstat(filepath.Join(e.agentDir, "runs", run, "sources"))
		return err == nil
	}

	inquiry, run := start("one")
	eventually(t, "the program started", func() bool { return e.run1(run).Observed == "running" })
	if !copies(run) {
		t.Error("the program runs without its repositories")
	}
	cs := inquirySession(t, e, run)
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, x := range list.Tools {
		names = append(names, x.Name)
	}
	slices.Sort(names)
	if want := []string{"repo_list", "repo_read", "repo_search"}; !slices.Equal(names, want) {
		t.Errorf("tools %v, want %v", names, want)
	}
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if strings.Contains(text, secret) || strings.Contains(text, "internal-") || strings.Contains(text, e.agentDir) {
			t.Errorf("%s %v tells too much: %s", tool, args, text)
		}
		return text, !res.IsError
	}
	gives := func(want string, tool string, args map[string]any) {
		t.Helper()
		if text, ok := call(tool, args); !ok || !strings.Contains(text, want) {
			t.Errorf("%s %v: %s; want %q", tool, args, text, want)
		}
	}
	refuses := func(want string, tool string, args map[string]any) {
		t.Helper()
		if text, ok := call(tool, args); ok || !strings.Contains(text, want) {
			t.Errorf("%s %v: %s; want it refused with %q", tool, args, text, want)
		}
	}
	gives("Repositories:\napp (commit "+commit+")\n", "repo_list", nil)
	gives("\nREADME.md\ndocs/setup.md\n", "repo_list", map[string]any{"repository": "app"})
	gives("1: The needle.", "repo_read", map[string]any{"repository": "app", "path": "README.md"})
	refuses("there is no such file", "repo_read", map[string]any{"repository": "app", "path": ".env"})
	refuses("there is no such file", "repo_read", map[string]any{"repository": "app", "path": "gone.md"})
	for _, other := range []string{"internal-other", "internal-app", "other"} {
		refuses("there is no such repository", "repo_read", map[string]any{"repository": other, "path": "README.md"})
	}
	gives("2: Use [masked] here.\n3: Last needle.", "repo_read", map[string]any{"repository": "app", "path": "docs/setup.md", "from": 2})

	// The run and its copies outlive the agent; so does what it may still read.
	e.stopAgent()
	e.startAgent()
	eventually(t, "bridge socket back", func() bool {
		c, err := net.DialTimeout("unix", e.bridge, time.Second)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
	gives("2 matching lines", "repo_search", map[string]any{"repository": "app", "query": "needle"})
	refuses("used up what it may read", "repo_read", map[string]any{"repository": "app", "path": "README.md"})
	if got, want := records(inquiry), []string{"1000 file  0-0", "2000 file README.md 1-1", "3000 file docs/setup.md 2-3", "4000 search_match README.md 1-1",
		"4001 search_match docs/setup.md 3-3"}; !slices.Equal(got, want) {
		t.Errorf("records\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Turned off, the inquiry is over: its run is stopped and its copies go.
	configure(func(s *inquiries.Settings) { s.Enabled = false })
	eventually(t, "the run ended", func() bool { r := e.run1(run); return r.Observed == "exited" && !copies(run) })
	if len(records(inquiry)) != 5 {
		t.Error("the records changed")
	}

	// A run whose repository can't be fetched starts no program, and central learns nothing but that.
	configure(func(s *inquiries.Settings) { s.Enabled = true })
	if err := os.Rename(origin, origin+"-moved"); err != nil {
		t.Fatal(err)
	}
	starts := e.run.StartCount()
	_, run = start("two")
	eventually(t, "the run failed", func() bool { return e.run1(run).Observed == "failed" })
	if r := e.run1(run); r.Error != proto.InquiryNoSource || len(e.run.LiveByLabel("spaceman.run", run)) != 0 || copies(run) {
		t.Errorf("run %s: %q, copies %v", r.Observed, r.Error, copies(run))
	}
	if n := e.run.StartCount() - starts; n > 1 { // the space's lease guard is a program too
		t.Errorf("%d programs were started", n)
	}
}
