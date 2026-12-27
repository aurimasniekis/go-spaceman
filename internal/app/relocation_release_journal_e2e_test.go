package app_test

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// copyPrivate copies a folder with the modes the agent asks of its journal, whatever the umask.
func copyPrivate(dst, src string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(to, b, 0o600)
	})
}

// Asking again for the source folder of a relocation whose space came back never deletes the space there: not with the
// node's journal as it is, and not with one restored from a snapshot taken before the space left, which records an older
// lease generation than the release carries.
func TestAskedAgainReleaseSparesSpaceThatCameBack(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	for _, restored := range []bool{false, true} {
		name := "current journal"
		if restored {
			name = "restored journal"
		}
		t.Run(name, func(t *testing.T) {
			e := newFleetEnv(t)
			ctx := context.Background()
			a, b := e.addNode("node-a"), e.addNode("node-b")
			sp := setupRelocSpace(t, e, a, "came-back").sp
			e.pause(sp.ID)

			journal, snapshot := filepath.Join(a.dir, "journal"), filepath.Join(t.TempDir(), "journal")
			a.stop()
			if err := copyPrivate(snapshot, journal); err != nil {
				t.Fatal(err)
			}
			a.start()
			connected := func() {
				eventuallyFor(t, "node-a connected", 20*time.Second, func() bool {
					n, err := e.c.Fleet.GetNode(ctx, a.id)
					return err == nil && n.Connected
				})
			}
			connected()

			// The release fails: the retained copies have nowhere to go.
			block := filepath.Join(a.dir, "retained")
			if err := os.WriteFile(block, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := e.c.Fleet.StartRelocation(ctx, admin, sp.ID, fleet.StartRelocationInput{DestinationNodeID: b.id}); err != nil {
				t.Fatal(err)
			}
			r := e.waitRelocation(sp.ID, fleet.RelocDone, fleet.RelocBlocked, fleet.RelocFailed)
			if r.State != fleet.RelocDone {
				t.Fatalf("relocation %s: %s", r.State, r.Error)
			}
			first := r.ID
			eventuallyFor(t, "the first release failed", 20*time.Second, func() bool { return e.sourceState(first) == "unreachable" })
			if err := os.Remove(block); err != nil {
				t.Fatal(err)
			}
			e.moveTo(sp.ID, "retain", a)

			work := filepath.Join(a.dir, "spaces", sp.Workdir, "only.txt")
			if err := os.WriteFile(work, []byte("exists nowhere else\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			s, _ := e.c.Fleet.GetSpace(ctx, sp.ID)
			if _, err := e.c.Fleet.SetSpaceState(ctx, admin, sp.ID, s.Version, "archived", ""); err != nil {
				t.Fatal(err)
			}
			eventuallyFor(t, "no lease on the node", 20*time.Second, func() bool {
				s, _ := e.c.Fleet.GetSpace(ctx, sp.ID)
				return s.Lease == nil || !s.Lease.Valid
			})
			if restored {
				a.stop()
				if err := os.RemoveAll(journal); err != nil {
					t.Fatal(err)
				}
				if err := copyPrivate(journal, snapshot); err != nil {
					t.Fatal(err)
				}
				a.start()
				connected()
			}

			if _, err := e.c.Fleet.ReleaseRelocationSource(ctx, admin, sp.ID, first); err != nil {
				t.Fatal(err)
			}
			eventuallyFor(t, "the first relocation's source is deleted", 30*time.Second, func() bool { return e.sourceState(first) == "deleted" })
			if _, err := os.Stat(work); err != nil {
				t.Fatalf("the release of the earlier relocation took the space's work: %v", err)
			}
		})
	}
}
