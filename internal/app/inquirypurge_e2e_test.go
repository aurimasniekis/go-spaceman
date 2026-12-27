package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// SM-INQ-020 (simulated: in-process agent, fake runner): purging a space reaches the node that ran its inquiries over the
// hub, which deletes their folders and recordings and answers, so that the command ends.
func TestPurgeSpaceDeletesInquiryTextOnNode(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	ctx := context.Background()
	e.enroll()
	nodes, err := e.c.Fleet.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "asked", Name: "Asked", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	e.startAgent()
	run := ids.New(ids.Run)
	if err := e.c.Store.W().TxNamed(ctx, "test.inquiry_run", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(ctx, `INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json,
			created_at, created_by, updated_at, ended_at) VALUES (?, ?, ?, 1, 'inquiry', 'r', 'claude-code', ?, 'stopped', 'exited', '{}', 0, 't', 0, 0)`,
			run, sp.ID, nodes[0].ID, ids.New(ids.Instance))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// What the run left: its folder, named after a hash of the run, and its recording.
	sum := sha256.Sum256([]byte(strings.ToLower(run)))
	left := []string{filepath.Join(e.agentDir, "inquiries", hex.EncodeToString(sum[:16])), e.agent.RecordingDir(run)}
	for _, dir := range left {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "text"), []byte("the question"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := e.c.Fleet.GetSpace(ctx, sp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.Fleet.SetSpaceState(ctx, admin, sp.ID, s.Version, "archived", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Fleet.PurgeSpace(ctx, admin, sp.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the node deleted it and said so", func() bool {
		for _, dir := range left {
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				return false
			}
		}
		cmds, err := e.c.Store.R().ListUndeliveredCommands(ctx, nodes[0].ID)
		return err == nil && len(cmds) == 0
	})
}
