package agent

import (
	"context"
	"os"
	"path/filepath"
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

// A git whose rev-parse of HEAD fails (exit 128) is not an unborn checkout: prepare takes the normal path and leaves the
// checkout alone. Read as unborn, the setup would reset the clean checkout to shared main and drop its local commit.
func TestPrepareKeepsCheckoutWhenHeadCannotBeResolved(t *testing.T) {
	m, shared, one := repairFixture(t)
	ctx := context.Background()
	write(t, one, "local.md", "unpublished\n")
	localCommit(t, one, "local")
	head := m.git.RevParse(ctx, one, "HEAD")
	if head == "" || head == m.git.RevParse(ctx, shared, "refs/heads/main") {
		t.Fatal("the checkout has no unpublished local commit")
	}
	gitBin := m.git.Bin
	tmp := t.TempDir()
	script := "#!/bin/sh\ncase \" $* \" in *\" rev-parse \"*\" HEAD \"*) exit 128;; esac\nexec '" + gitBin + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(tmp, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // test wrapper
		t.Fatal(err)
	}
	m.git.Bin = filepath.Join(tmp, "git")
	// Restored on every path, including a failed Fatal below; the explicit restore before the checks is needed because
	// they run git HEAD lookups through the same manager.
	t.Cleanup(func() { m.git.Bin = gitBin })
	_, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_one")
	m.git.Bin = gitBin
	if err != nil {
		t.Fatalf("prepare with an unresolvable HEAD: %v", err)
	}
	if got := m.git.RevParse(ctx, one, "HEAD"); got != head {
		t.Fatalf("HEAD moved from %q to %q", head, got)
	}
	if _, err := m.git.Run(ctx, one, nil, "cat-file", "-e", head+"^{commit}"); err != nil {
		t.Fatalf("the unpublished commit was lost: %v", err)
	}
	if read(t, one, "local.md") != "unpublished\n" {
		t.Fatal("the unpublished file was lost")
	}
}

// A shared repository with no main is seeded by an unborn checkout that already holds a README.md of its own: the
// seeding never overwrites it.
func TestSeedingKeepsOwnReadme(t *testing.T) {
	m, shared, _ := repairFixture(t)
	ctx := context.Background()
	if _, err := m.git.Run(ctx, shared, nil, "update-ref", "-d", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	two := unbornInstance(t, m, "spc_a", "implementor-backend", "ins_two")
	const own = "# My notes\n\nkeep me\n"
	write(t, two, "README.md", own)
	got, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_two")
	if err != nil {
		t.Fatal(err)
	}
	if read(t, got, "README.md") != own {
		t.Fatalf("the seeding overwrote the checkout's README: %q", read(t, got, "README.md"))
	}
	if m.git.RevParse(ctx, shared, "refs/heads/main") == "" {
		t.Fatal("the unborn checkout did not seed shared main")
	}
}
