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
// carried. A retry is the confirmation.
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
	e.pause(sp.ID)
	if _, err := e.c.Fleet.StartRelocation(ctx, admin, sp.ID, fleet.StartRelocationInput{DestinationNodeID: b.id, Recovery: "delete"}); err != nil {
		t.Fatal(err)
	}
	r := e.waitRelocation(sp.ID, fleet.RelocBlocked, fleet.RelocDone, fleet.RelocFailed)
	if r.State != fleet.RelocBlocked || r.BlockedStep != "check" || !strings.Contains(r.Error, "app/deps/vendored") {
		t.Fatalf("relocation %s/%s: %s", r.State, r.BlockedStep, r.Error)
	}
	if _, err := e.c.Fleet.RetryRelocation(ctx, admin, sp.ID, fleet.RetryRelocationInput{}); err != nil {
		t.Fatal(err)
	}
	r = e.waitRelocation(sp.ID, fleet.RelocDone, fleet.RelocBlocked, fleet.RelocFailed)
	if r.State != fleet.RelocDone {
		t.Fatalf("confirmed relocation %s: %s", r.State, r.Error)
	}
}
