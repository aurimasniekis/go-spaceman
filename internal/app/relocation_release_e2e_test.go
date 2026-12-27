package app_test

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

func (e *fleetEnv) sql(q string, args ...any) {
	e.t.Helper()
	ctx := context.Background()
	if err := e.c.Store.W().TxNamed(ctx, "test.sql", func(tx *store.Tx) error { _, err := tx.SQL.ExecContext(ctx, q, args...); return err }); err != nil {
		e.t.Fatal(err)
	}
}

// moveTo relocates a paused space and waits until the destination has the lease and the source released its folder.
func (e *fleetEnv) moveTo(spaceID, recovery string, to *node) string {
	e.t.Helper()
	ctx := context.Background()
	if _, err := e.c.Fleet.StartRelocation(ctx, admin, spaceID, fleet.StartRelocationInput{DestinationNodeID: to.id, Recovery: recovery}); err != nil {
		e.t.Fatal(err)
	}
	r := e.waitRelocation(spaceID, fleet.RelocDone, fleet.RelocBlocked, fleet.RelocFailed)
	if r.State != fleet.RelocDone {
		e.t.Fatalf("relocation %s: %s", r.State, r.Error)
	}
	want := map[string]string{"retain": "retained", "delete": "deleted"}[recovery]
	eventuallyFor(e.t, "source folder "+want, 20*time.Second, func() bool { return e.sourceState(r.ID) == want })
	eventuallyFor(e.t, "destination holds the lease", 20*time.Second, func() bool {
		s, _ := e.c.Fleet.GetSpace(ctx, spaceID)
		return s.Lease != nil && s.Lease.NodeID == to.id && s.Lease.Valid
	})
	return r.ID
}

func (e *fleetEnv) sourceState(relocationID string) string {
	r, err := e.c.Store.R().GetRelocation(context.Background(), relocationID)
	if err != nil {
		e.t.Fatal(err)
	}
	return r.SourceState
}

// A release of an earlier relocation never touches a space that came back to its node, although nothing there holds a lease
// because the space is archived or is moving away: neither the end of the retention when the retained copy was removed by
// hand (case A), nor an interrupted release that is sent again when the node connects (case B).
func TestEarlierReleaseSparesSpaceThatCameBack(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	for _, tc := range []struct {
		name, recovery string
		interrupted    bool // case B
		action         string
	}{
		{name: "copy removed by hand", recovery: "retain"},
		{name: "retain interrupted", recovery: "retain", interrupted: true, action: "retain_source"},
		{name: "delete interrupted", recovery: "delete", interrupted: true, action: "delete_source"},
		{name: "retain interrupted, queued by an older central", recovery: "retain", interrupted: true, action: "retain"},
		{name: "delete interrupted, queued by an older central", recovery: "delete", interrupted: true, action: "delete"},
	} {
		for _, leaving := range []bool{false, true} {
			if leaving && (tc.action == "retain" || tc.action == "delete") {
				continue // the same on central, and the node is sent nothing
			}
			name := tc.name + "/archived"
			if leaving {
				name = tc.name + "/moving away"
			}
			t.Run(name, func(t *testing.T) {
				e := newFleetEnv(t)
				ctx := context.Background()
				a, b := e.addNode("node-a"), e.addNode("node-b")
				sp := setupRelocSpace(t, e, a, "came-back").sp
				e.pause(sp.ID)
				first := e.moveTo(sp.ID, tc.recovery, b)
				e.moveTo(sp.ID, "retain", a)
				files := []string{filepath.Join("spaces", sp.Workdir, "work", "only.txt"), filepath.Join("memory", sp.ID, "only.txt"),
					filepath.Join("automemory", sp.ID, "only.txt")}
				for i, f := range files {
					files[i] = filepath.Join(a.dir, f)
					if err := os.MkdirAll(filepath.Dir(files[i]), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(files[i], []byte("exists nowhere else\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.RemoveAll(filepath.Join(a.dir, "retained")); err != nil {
					t.Fatal(err)
				}
				if leaving {
					c := e.addNode("node-c")
					c.stop() // the move waits for it
					if _, err := e.c.Fleet.StartRelocation(ctx, admin, sp.ID, fleet.StartRelocationInput{DestinationNodeID: c.id, DirtyState: "export"}); err != nil {
						t.Fatal(err)
					}
					if r := e.waitRelocation(sp.ID, fleet.RelocPreparing, fleet.RelocBlocked, fleet.RelocFailed); r.State != fleet.RelocPreparing {
						t.Fatalf("setup: %s: %s", r.State, r.Error)
					}
				} else {
					s, _ := e.c.Fleet.GetSpace(ctx, sp.ID)
					if _, err := e.c.Fleet.SetSpaceState(ctx, admin, sp.ID, s.Version, "archived", ""); err != nil {
						t.Fatal(err)
					}
				}
				eventuallyFor(t, "no lease on the node", 20*time.Second, func() bool {
					s, _ := e.c.Fleet.GetSpace(ctx, sp.ID)
					return s.Lease == nil || !s.Lease.Valid
				})
				want := "deleted" // the copy, which is gone already
				if tc.interrupted {
					want = "kept"
					a.stop()
					forgetReleases(t, a)
					e.sql(`UPDATE relocations SET source_state = 'pending', release_command_id = (SELECT id FROM node_commands WHERE node_id = ?1
						AND kind = 'space.relocate.release' AND json_extract(payload_json, '$.relocation_id') = ?2) WHERE id = ?2`, a.id, first)
					e.sql(`UPDATE node_commands SET state = 'accepted', payload_json = json_set(payload_json, '$.action', ?) WHERE id =
						(SELECT release_command_id FROM relocations WHERE id = ?)`, tc.action, first)
					a.start()
				} else {
					e.sql(`UPDATE relocations SET retain_until = 1 WHERE id = ?`, first)
					rctx, stop := context.WithCancel(ctx)
					timer := make(chan struct{})
					go func() { e.c.Fleet.RunRelocations(rctx); close(timer) }()
					t.Cleanup(func() { stop(); <-timer })
				}
				eventuallyFor(t, "the first relocation's source is "+want, 30*time.Second, func() bool { return e.sourceState(first) == want })
				for _, f := range files {
					if _, err := os.Stat(f); err != nil {
						t.Fatalf("the release of the earlier relocation took the space's work: %v", err)
					}
				}
			})
		}
	}
}

// forgetReleases drops the outcomes of releases from a stopped node's journal, as if the agent had stopped during them.
func forgetReleases(t *testing.T, n *node) {
	t.Helper()
	d, err := sql.Open("sqlite", "file:"+filepath.Join(n.dir, "journal", store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.ExecContext(context.Background(), `DELETE FROM relocation_results WHERE kind = 'space.relocate.release'`); err != nil {
		t.Fatal(err)
	}
}
