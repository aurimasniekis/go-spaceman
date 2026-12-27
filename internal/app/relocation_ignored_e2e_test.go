package app_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// A move that deletes the source folder asks first when that folder holds repositories in ignored folders, which are not
// carried. A block for another reason does not ask, so its retry confirms nothing; the question outlasts a restart of
// central, and a repository that appears after it is asked about.
func TestRelocationDeleteConfirmsIgnoredRepositories(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newFleetEnv(t)
	ctx := context.Background()
	a, b := e.addNode("node-a"), e.addNode("node-b")
	rs := setupRelocSpace(t, e, a, "ignored-delete")
	sp := rs.sp
	if err := os.WriteFile(filepath.Join(rs.repo, ".git", "info", "exclude"), []byte("/deps/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, rs.repo, "init", "-q", filepath.Join("deps", "vendored"))
	nested := filepath.Join(rs.repo, "nestedrepo")
	git(t, rs.repo, "init", "-q", "nestedrepo")
	e.pause(sp.ID)
	if _, err := e.c.Fleet.StartRelocation(ctx, admin, sp.ID, fleet.StartRelocationInput{DestinationNodeID: b.id, Recovery: "delete"}); err != nil {
		t.Fatal(err)
	}
	blocked := func(says string) {
		t.Helper()
		r := e.waitRelocation(sp.ID, fleet.RelocBlocked, fleet.RelocDone, fleet.RelocFailed)
		if r.State != fleet.RelocBlocked || r.BlockedStep != "check" || !strings.Contains(r.Error, says) {
			t.Fatalf("relocation %s/%s: %s", r.State, r.BlockedStep, r.Error)
		}
	}
	retry := func() {
		t.Helper()
		r, err := e.c.Fleet.GetRelocation(ctx, sp.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.c.Fleet.RetryRelocation(ctx, admin, sp.ID, fleet.RetryRelocationInput{Version: r.Version}); err != nil {
			t.Fatal(err)
		}
	}
	blocked("nested_repository (app/nestedrepo)")
	if err := os.RemoveAll(nested); err != nil {
		t.Fatal(err)
	}
	retry()
	blocked("will be deleted: app/deps/vendored")

	e.restartCentral()
	eventually(t, "the source is connected again", func() bool {
		n, err := e.c.Fleet.GetNode(ctx, a.id)
		return err == nil && n.Connected
	})
	git(t, rs.repo, "init", "-q", filepath.Join("deps", "later"))
	retry()
	blocked("app/deps/later, app/deps/vendored")
	retry()
	if r := e.waitRelocation(sp.ID, fleet.RelocDone, fleet.RelocBlocked, fleet.RelocFailed); r.State != fleet.RelocDone {
		t.Fatalf("confirmed relocation %s: %s", r.State, r.Error)
	}
}
