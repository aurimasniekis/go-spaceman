package agent

import (
	"context"
	"testing"
)

// repairFixture prepares ins_one (which seeds shared main) and returns the manager and the shared path.
func repairFixture(t *testing.T) (*memManager, string, string) {
	t.Helper()
	a := memAgent(t)
	m := a.mem
	inst, err := m.prepare(context.Background(), "spc_a", "implementor-backend", "ins_one")
	if err != nil {
		t.Fatal(err)
	}
	stopSyncs(m)
	return m, m.shared("spc_a", "implementor-backend"), inst
}

// A launch that stopped after git init left an unborn checkout; the next prepare fetches shared main into it.
func TestPrepareRepairsUnbornCheckoutWithSharedMain(t *testing.T) {
	m, shared, one := repairFixture(t)
	ctx := context.Background()
	write(t, one, "notes.md", "shared\n")
	if err := m.checkpointErr(ctx, "spc_a", "implementor-backend", "ins_one", "idle"); err != nil {
		t.Fatal(err)
	}
	two := unbornInstance(t, m, "spc_a", "implementor-backend", "ins_two")
	got, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_two")
	if err != nil {
		t.Fatal(err)
	}
	want := m.git.RevParse(ctx, shared, "refs/heads/main")
	if want == "" || m.git.RevParse(ctx, got, "HEAD") != want {
		t.Fatalf("HEAD %q is not shared main %q", m.git.RevParse(ctx, got, "HEAD"), want)
	}
	if got != two || read(t, got, "notes.md") != "shared\n" || read(t, got, "README.md") == "" {
		t.Fatal("the shared files are missing from the repaired checkout")
	}
}

// A shared repository whose seeding failed has no main: an unborn checkout seeds it again, and a checkout with
// commits creates it from its first publish.
func TestSharedWithoutMainDoesNotBlockPublishing(t *testing.T) {
	m, shared, one := repairFixture(t)
	ctx := context.Background()
	if _, err := m.git.Run(ctx, shared, nil, "update-ref", "-d", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	write(t, one, "notes.md", "first\n")
	if err := m.checkpointErr(ctx, "spc_a", "implementor-backend", "ins_one", "idle"); err != nil {
		t.Fatalf("publish into a shared repository with no main: %v", err)
	}
	if m.git.RevParse(ctx, shared, "refs/heads/main") != m.git.RevParse(ctx, one, "HEAD") {
		t.Fatal("shared main was not created from the publish")
	}
	// Seeding again: unborn checkout, no main.
	if _, err := m.git.Run(ctx, shared, nil, "update-ref", "-d", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	unbornInstance(t, m, "spc_a", "implementor-backend", "ins_two")
	got, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_two")
	if err != nil {
		t.Fatal(err)
	}
	if m.git.RevParse(ctx, shared, "refs/heads/main") != m.git.RevParse(ctx, got, "HEAD") || m.git.RevParse(ctx, got, "HEAD") == "" {
		t.Fatal("the unborn checkout did not seed shared main")
	}
}

// A normal existing checkout is left as it is: its own commit and a modified tracked file survive prepare.
func TestPrepareLeavesNormalCheckoutAlone(t *testing.T) {
	m, _, one := repairFixture(t)
	ctx := context.Background()
	write(t, one, "mine.md", "v1\n")
	if _, err := m.git.RunCheckout(ctx, one, nil, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.git.RunCheckout(ctx, one, ident("ins_one"), "commit", "--quiet", "-m", "local"); err != nil {
		t.Fatal(err)
	}
	head := m.git.RevParse(ctx, one, "HEAD")
	write(t, one, "mine.md", "v2\n")
	write(t, one, "draft.md", "draft\n")
	if _, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_one"); err != nil {
		t.Fatal(err)
	}
	if m.git.RevParse(ctx, one, "HEAD") != head || read(t, one, "mine.md") != "v2\n" || read(t, one, "draft.md") != "draft\n" {
		t.Fatal("a normal checkout changed")
	}
	// Clean tree with a local commit: still untouched (a reset to shared main would drop the commit).
	if _, err := m.git.RunCheckout(ctx, one, nil, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.git.RunCheckout(ctx, one, ident("ins_one"), "commit", "--quiet", "-m", "local 2"); err != nil {
		t.Fatal(err)
	}
	head = m.git.RevParse(ctx, one, "HEAD")
	if _, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_one"); err != nil {
		t.Fatal(err)
	}
	if m.git.RevParse(ctx, one, "HEAD") != head || read(t, one, "mine.md") != "v2\n" {
		t.Fatal("a clean checkout with a local commit changed")
	}
}

// An unborn checkout with local content is never reset: a staged file (a checkpoint stopped between add and commit)
// and an untracked file named like a shared file both survive prepare.
func TestPrepareKeepsLocalContentOfUnbornCheckout(t *testing.T) {
	for _, staged := range []bool{true, false} {
		m, _, one := repairFixture(t)
		ctx := context.Background()
		write(t, one, "notes.md", "shared\n")
		if err := m.checkpointErr(ctx, "spc_a", "implementor-backend", "ins_one", "idle"); err != nil {
			t.Fatal(err)
		}
		two := unbornInstance(t, m, "spc_a", "implementor-backend", "ins_two")
		write(t, two, "notes.md", "local\n")
		write(t, two, "extra.md", "extra\n")
		if staged {
			if _, err := m.git.RunCheckout(ctx, two, nil, "add", "-A"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_two"); err != nil {
			t.Fatal(err)
		}
		if read(t, two, "notes.md") != "local\n" || read(t, two, "extra.md") != "extra\n" {
			t.Fatalf("staged=%v: local content was lost", staged)
		}
	}
}
