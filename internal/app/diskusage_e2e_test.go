package app_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/agent"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0121 (simulated: in-process agent, fake runner): the node agent's disk usage scan reaches central, which stores it
// by space and category; the space's worktree and memory and a stray space folder land where plan §2 puts them.
func TestDiskUsageEndToEnd(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	ctx := context.Background()
	e.enroll()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	nodeID := nodes[0].ID
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "disk", Name: "Disk", NodeID: nodeID})
	if err != nil {
		t.Fatal(err)
	}
	// What the node holds before it connects: a worktree of the space, its role memory, and a folder no space owns.
	write := func(rel string, size int) {
		p := filepath.Join(e.agentDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(strings.Repeat("x", size)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join("spaces", sp.Workdir, "worktrees", "feat", "main.go"), 64<<10)
	write(filepath.Join("memory", sp.ID, "implementor", "instances", "ins_1", "MEMORY.md"), 8<<10)
	write(filepath.Join("spaces", "stray-folder", "junk"), 16<<10)

	j, err := agent.OpenJournal(ctx, filepath.Join(e.agentDir, "journal"), discard(), nil)
	if err != nil {
		t.Fatal(err)
	}
	actx, cancel := context.WithCancel(ctx)
	a := agent.New(j, agent.Options{DataDir: e.agentDir, CentralURL: e.srv.URL, Credential: e.cred, Runner: e.run,
		RunnerInfo: proto.RunnerInfo{Kind: "fake", CoreID: "fakecore"}, HarnessBinaries: map[string]string{hns.KindClaude: "/usr/bin/true", hns.KindCodex: "/usr/bin/true"},
		AgentBinary: "/usr/bin/true", BridgeSocket: e.bridge, ReconnectMax: 200 * time.Millisecond, MemoryStatusInterval: 200 * time.Millisecond, Capacity: 4, Log: testLog(),
		DiskUsage: &agent.DiskUsageOptions{Interval: time.Hour, Budget: time.Minute, FirstDelay: 500 * time.Millisecond}})
	e.agent, e.agentFn, e.agentJ, e.done = a, cancel, j, make(chan struct{})
	go func() { _ = a.Run(actx); close(e.done) }()

	var got []diskSpaceRow
	eventually(t, "disk usage stored", func() bool {
		us, err := e.c.DiskUsage.ForSpace(ctx, sp.ID, true)
		if err != nil || len(us) != 1 {
			return false
		}
		got = nil
		for _, c := range us[0].Categories {
			got = append(got, diskSpaceRow{c.Name, c.Bytes, c.Complete})
		}
		return us[0].NodeID == nodeID && us[0].Complete
	})
	byName := map[string]diskSpaceRow{}
	for _, r := range got {
		byName[r.name] = r
	}
	if byName[proto.DiskWorktrees].bytes < 64<<10 || byName[proto.DiskMemory].bytes < 8<<10 {
		t.Fatalf("space figures %+v", got)
	}
	n, err := e.c.DiskUsage.ForNode(ctx, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if !n.Scan.Complete || n.Scan.Interval != time.Hour || n.Scan.FSTotal <= 0 {
		t.Fatalf("scan %+v", n.Scan)
	}
	var unattributed int64
	for _, c := range n.Categories {
		if c.Name == proto.DiskUnattributed {
			unattributed = c.Bytes
		}
	}
	if unattributed < 16<<10 {
		t.Fatalf("the stray folder is not unattributed: %+v", n.Categories)
	}
}

type diskSpaceRow struct {
	name     string
	bytes    int64
	complete bool
}
