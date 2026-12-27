package app_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/backup"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/keyring"
	"github.com/aurimasniekis/go-spaceman/internal/memory"
)

// Central is backed up at every step of a relocation, the move finishes, and the space comes back to its source or stays on
// the destination and gets new work. Each backup is then restored from its files while both nodes keep their journals and
// send their old reports again. No folder is touched, the space stays on the node it had at the backup, the space names the
// other node when the newer work is there, and a new relocation can start at once and carries the work.
func TestRestoreDuringRelocation(t *testing.T) {
	// Not parallel: central restarts must finish within the node lease, which parallel tests can starve.
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	// The likeliest losses first: later restores find newer leases on the nodes.
	all := []string{fleet.RelocPreparing, fleet.RelocFinal, fleet.RelocExporting, fleet.RelocBlocked, fleet.RelocChecking, fleet.RelocDraining}
	for _, tc := range []struct {
		name, recovery string
		back           bool
		steps          []string
	}{
		{"retain, came back", "retain", true, all},
		{"delete, came back", "delete", true, all},
		{"delete, stayed", "delete", false, all[:2]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFleetEnv(t)
			ctx := context.Background()
			a, b := e.addNode("node-a"), e.addNode("node-b")
			rs := setupRelocSpace(t, e, a, "restored-move")
			sp := rs.sp
			if err := os.WriteFile(filepath.Join(rs.repo, "scratch.txt"), []byte("before the backup\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			b.stop() // the move waits for it
			e.pause(sp.ID)
			move := func(to *node, recovery string) *fleet.Relocation {
				t.Helper()
				r, err := e.c.Fleet.StartRelocation(ctx, admin, sp.ID, fleet.StartRelocationInput{DestinationNodeID: to.id, DirtyState: "export", Recovery: recovery})
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			moved := func(id string, to *node) {
				t.Helper()
				if r := e.waitRelocation(sp.ID, fleet.RelocDone, fleet.RelocBlocked, fleet.RelocFailed); r.State != fleet.RelocDone || r.ID != id {
					t.Fatalf("relocation %s: %s", r.State, r.Error)
				}
				eventuallyFor(t, "the source is released", 20*time.Second, func() bool { return slices.Contains([]string{"retained", "deleted"}, e.sourceState(id)) })
				eventuallyFor(t, "the destination holds the lease", 20*time.Second, func() bool {
					s, _ := e.c.Fleet.GetSpace(ctx, sp.ID)
					return s.Lease != nil && s.Lease.NodeID == to.id && s.Lease.Valid
				})
			}
			first := move(b, tc.recovery).ID
			if r := e.waitRelocation(sp.ID, fleet.RelocPreparing, fleet.RelocBlocked, fleet.RelocFailed); r.State != fleet.RelocPreparing {
				t.Fatalf("setup: %s: %s", r.State, r.Error)
			}
			var prepare string
			eventually(t, "prepare queued", func() bool {
				x, _ := e.c.Store.R().GetRelocation(ctx, first)
				prepare = x.StepCommandID
				return prepare != ""
			})

			// One backup per step, with the command that the step waits for.
			backups := map[string]string{}
			command := map[string]string{fleet.RelocChecking: "space.relocate.check", fleet.RelocExporting: "space.relocate.export", fleet.RelocPreparing: "space.relocate.prepare"}
			for _, step := range tc.steps {
				blocked := ""
				if step == fleet.RelocBlocked {
					blocked = "prepare"
				}
				e.sql(`UPDATE relocations SET state = ?1, blocked_step = ?2, step_command_id = coalesce((SELECT id FROM node_commands WHERE space_id = ?3 AND kind = ?4), '')
					WHERE id = ?5`, step, blocked, sp.ID, command[step], first)
				it, err := e.c.Backups.Start(ctx, admin, backup.TriggerManual)
				if err != nil {
					t.Fatal(err)
				}
				e.c.Backups.Wait()
				backups[step] = filepath.Join(e.cfg.DataDir, "backups", it.ID)
			}
			e.sql(`UPDATE relocations SET state = 'preparing_destination', blocked_step = '', step_command_id = ? WHERE id = ?`, prepare, first)

			b.start()
			moved(first, b)
			holder, other := b, a
			if tc.back {
				moved(move(a, "retain").ID, a)
				holder, other = a, b
			}
			newer := filepath.Join(holder.dir, "spaces", sp.Workdir, "app", "newer.txt")
			if err := os.WriteFile(newer, []byte("exists nowhere else\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			kek, err := keyring.LoadKEK(keyring.Source{Kind: "file", File: e.cfg.KEK.File, Production: true})
			if err != nil {
				t.Fatal(err)
			}
			stopTimer := func() {}
			defer func() { stopTimer() }()
			for _, step := range tc.steps {
				stopTimer()
				e.srv.CloseClientConnections()
				_ = e.c.Close()
				dir := filepath.Join(t.TempDir(), "restored")
				if _, err := backup.Restore(ctx, backups[step], backup.RestoreOptions{DataDir: dir, KEK: kek, Git: &memory.Git{Bin: gitBin}}); err != nil {
					t.Fatal(err)
				}
				e.cfg.DataDir = dir
				e.startCentral()
				if e.c.Restored == nil || e.c.Restored.RelocationsEnded != 1 {
					t.Fatalf("%s: restore state %+v", step, e.c.Restored)
				}
				rctx, cancel := context.WithCancel(ctx)
				timer := make(chan struct{})
				go func(c *fleet.Service) { c.RunRelocations(rctx); close(timer) }(e.c.Fleet)
				stopTimer = func() { cancel(); <-timer }
				eventuallyFor(t, "both nodes are back", 30*time.Second, func() bool {
					x, _ := e.c.Fleet.GetNode(ctx, a.id)
					y, _ := e.c.Fleet.GetNode(ctx, b.id)
					s, _ := e.c.Fleet.GetSpace(ctx, sp.ID)
					return x.Connected && y.Connected && s.Lease != nil && s.Lease.Valid
				})
				// Its report comes after the ones that the nodes send again when they connect.
				if _, err := e.c.Fleet.StartRelocation(ctx, admin, sp.ID, fleet.StartRelocationInput{DestinationNodeID: b.id, Precheck: true}); err != nil {
					t.Fatalf("%s: no new relocation can start: %v", step, err)
				}
				e.waitRelocation(sp.ID, fleet.RelocChecked)

				got, err := e.c.Store.R().GetRelocation(ctx, first)
				if err != nil || got.State != fleet.RelocCancelled || got.SourceState != "kept" {
					t.Fatalf("%s: relocation %s, source %q %v", step, got.State, got.SourceState, err)
				}
				var releases int
				if err := e.c.Store.ReadDB().QueryRowContext(ctx, `SELECT count(*) FROM node_commands WHERE kind = 'space.relocate.release'`).Scan(&releases); err != nil || releases != 0 {
					t.Fatalf("%s: %d releases after the restore %v", step, releases, err)
				}
				s, err := e.c.Fleet.GetSpace(ctx, sp.ID)
				if err != nil || s.NodeID != a.id || s.DesiredNodeID != "" || s.State != "paused" {
					t.Fatalf("%s: space %+v %v", step, s, err)
				}
				var want []string
				if !tc.back {
					want = []string{b.id}
				}
				if !slices.Equal(s.NewerNodeIDs, want) {
					t.Fatalf("%s: the newer work is said to be on %q, want %q", step, s.NewerNodeIDs, want)
				}
				if _, err := os.Stat(newer); err != nil {
					t.Fatalf("%s: the newer work is gone: %v", step, err)
				}
			}
			if !tc.back {
				return
			}
			moved(move(other, tc.recovery).ID, other)
			if _, err := os.Stat(filepath.Join(other.dir, "spaces", sp.Workdir, "app", "newer.txt")); err != nil {
				t.Fatalf("the relocation after the restore did not carry the work: %v", err)
			}
		})
	}
}
