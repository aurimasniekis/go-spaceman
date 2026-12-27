package app_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// A cancel while the destination never got the prepare removes nothing there: an older folder of the space, which the
// prepare would only have moved aside, stays.
func TestRelocationCancelKeepsOlderDestinationFolder(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newFleetEnv(t)
	ctx := context.Background()
	a, b := e.addNode("node-a"), e.addNode("node-b")
	sp := setupRelocSpace(t, e, a, "older-folder").sp
	b.stop()
	var older []string
	for _, dir := range []string{filepath.Join("spaces", sp.Workdir), filepath.Join("memory", sp.ID), filepath.Join("automemory", sp.ID)} {
		p := filepath.Join(b.dir, dir, "old", "work.txt")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("only copy\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		older = append(older, p)
	}
	e.pause(sp.ID)
	if _, err := e.c.Fleet.StartRelocation(ctx, admin, sp.ID, fleet.StartRelocationInput{DestinationNodeID: b.id}); err != nil {
		t.Fatal(err)
	}
	r := e.waitRelocation(sp.ID, fleet.RelocPreparing, fleet.RelocBlocked, fleet.RelocFailed)
	eventually(t, "prepare queued", func() bool {
		x, _ := e.c.Store.R().GetRelocation(ctx, r.ID)
		return x.StepCommandID != ""
	})
	if _, err := e.c.Fleet.CancelRelocation(ctx, admin, sp.ID); err != nil {
		t.Fatal(err)
	}
	b.start()
	eventuallyFor(t, "the discard is reported", 20*time.Second, func() bool { return e.auditCount("relocation.destination_discarded", "success") == 1 })
	for _, p := range older {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("the cancel deleted an older folder: %v", err)
		}
	}
}

// A destination that accepted the prepare and restarted before it was done gets it again when it connects.
func TestRelocationResumesAfterNodeRestart(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newFleetEnv(t)
	ctx := context.Background()
	a, b := e.addNode("node-a"), e.addNode("node-b")
	rs := setupRelocSpace(t, e, a, "node-restart")
	b.stop()
	e.pause(rs.sp.ID)
	if _, err := e.c.Fleet.StartRelocation(ctx, admin, rs.sp.ID, fleet.StartRelocationInput{DestinationNodeID: b.id}); err != nil {
		t.Fatal(err)
	}
	r := e.waitRelocation(rs.sp.ID, fleet.RelocPreparing, fleet.RelocBlocked, fleet.RelocFailed)
	var cmd string
	eventually(t, "prepare queued", func() bool {
		x, _ := e.c.Store.R().GetRelocation(ctx, r.ID)
		cmd = x.StepCommandID
		return cmd != ""
	})
	if err := e.c.Store.W().TxNamed(ctx, "test.accepted", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(ctx, `UPDATE node_commands SET state = 'accepted' WHERE id = ?`, cmd)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	b.start()
	if r := e.waitRelocation(rs.sp.ID, fleet.RelocDone, fleet.RelocBlocked, fleet.RelocFailed); r.State != fleet.RelocDone {
		t.Fatalf("relocation %s: %s", r.State, r.Error)
	}
	dest := filepath.Join(b.dir, "spaces", rs.sp.Workdir)
	if got := git(t, filepath.Join(dest, "app"), "rev-parse", "HEAD"); got != rs.head {
		t.Fatalf("destination head %s, source %s", got, rs.head)
	}
	// The marker of the prepared copy goes when the node gets the lease: from then on it is the only copy.
	eventually(t, "marker removed", func() bool { _, err := os.Stat(filepath.Join(dest, ".spaceman-relocation")); return os.IsNotExist(err) })
}

// A move that exports work and fails to prepare can be retried until it finishes, and cancelled at any step without
// leaving a copy on the destination. With recovery "delete" the retry exports again, with other contents.
func TestRelocationRetryAfterExport(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	for _, recovery := range []string{"retain", "delete"} {
		for _, cancel := range []bool{false, true} {
			name := recovery + "/finish"
			if cancel {
				name = recovery + "/cancel"
			}
			t.Run(name, func(t *testing.T) {
				e := newFleetEnv(t)
				ctx := context.Background()
				a, b := e.addNode("node-a"), e.addNode("node-b")
				rs := setupRelocSpace(t, e, a, "retry-export")
				sp := rs.sp
				scratch := filepath.Join(rs.repo, "scratch.txt")
				put := func(s string) {
					t.Helper()
					if err := os.WriteFile(scratch, []byte(s), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				put("one\n")
				// A second, clean repository is cloned on the destination, which fails while its origin is away.
				origin := filepath.Join(t.TempDir(), "lib.git")
				git(t, "/", "clone", "-q", "--bare", rs.origin, origin)
				git(t, "/", "clone", "-q", origin, filepath.Join(filepath.Dir(rs.repo), "lib"))
				if err := os.Rename(origin, origin+".away"); err != nil {
					t.Fatal(err)
				}
				e.pause(sp.ID)
				if _, err := e.c.Fleet.StartRelocation(ctx, admin, sp.ID, fleet.StartRelocationInput{DestinationNodeID: b.id, Recovery: recovery,
					DirtyState: "export"}); err != nil {
					t.Fatal(err)
				}
				blocked := func(step string) {
					t.Helper()
					r := e.waitRelocation(sp.ID, fleet.RelocBlocked, fleet.RelocDone, fleet.RelocFailed)
					if r.State != fleet.RelocBlocked || r.BlockedStep != step {
						t.Fatalf("relocation %s/%s, want blocked/%s: %s", r.State, r.BlockedStep, step, r.Error)
					}
				}
				retry := func() {
					t.Helper()
					if _, err := e.c.Fleet.RetryRelocation(ctx, admin, sp.ID, fleet.RetryRelocationInput{Version: e.relocation(sp.ID).Version}); err != nil {
						t.Fatal(err)
					}
				}
				dest := filepath.Join(b.dir, "spaces", sp.Workdir)
				blocked("prepare")
				if _, err := os.Stat(dest); err != nil {
					t.Fatalf("test setup: no copy on the destination: %v", err)
				}
				if recovery == "delete" {
					put("two\n") // the second export differs
				}
				if cancel {
					step := "prepare"
					if recovery == "delete" {
						step = "check" // the retry goes back there, and a nested repository blocks it
						git(t, rs.repo, "init", "-q", "nestedrepo")
					}
					retry()
					blocked(step)
					if _, err := e.c.Fleet.CancelRelocation(ctx, admin, sp.ID); err != nil {
						t.Fatal(err)
					}
					eventually(t, "the copy on the destination is discarded", func() bool { _, err := os.Stat(dest); return os.IsNotExist(err) })
					if _, err := os.Stat(scratch); err != nil {
						t.Fatalf("the source lost its work: %v", err)
					}
					return
				}
				retry()
				blocked("prepare")
				if err := os.Rename(origin+".away", origin); err != nil {
					t.Fatal(err)
				}
				retry()
				if r := e.waitRelocation(sp.ID, fleet.RelocDone, fleet.RelocBlocked, fleet.RelocFailed); r.State != fleet.RelocDone {
					t.Fatalf("retried relocation %s/%s: %s", r.State, r.BlockedStep, r.Error)
				}
				want := "one\n"
				if recovery == "delete" {
					want = "two\n"
				}
				if got, err := os.ReadFile(filepath.Join(dest, "app", "scratch.txt")); err != nil || string(got) != want {
					t.Fatalf("carried work %q %v", got, err)
				}
			})
		}
	}
}
