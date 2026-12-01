package agent

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// unbornHead needs positive evidence: an initialised checkout without commits is unborn; one whose branch exists (as
// a loose or a packed ref), a detached HEAD, or any checkout under an ended context is not.
func TestUnbornHeadNeedsPositiveEvidence(t *testing.T) {
	a := memAgent(t)
	ctx := context.Background()
	m := a.mem
	col := statusFleet(t, m, 1, 1)[0]
	sp, role := col[0], col[1]
	stopSyncs(m)
	born := m.instance(sp, role, "ins_0")
	if m.unbornHead(ctx, born) {
		t.Fatal("a checkout with commits read as unborn")
	}
	gitIn := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...) //nolint:gosec // test
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	dir := unbornInstance(t, m, sp, role, "ins_1")
	if !m.unbornHead(ctx, dir) {
		t.Fatal("an initialised checkout without commits did not read as unborn")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if m.unbornHead(cctx, dir) {
		t.Fatal("an unborn checkout read as unborn under an ended context")
	}
	// A packed entry for HEAD's branch (pointing at a commit the checkout lacks, so git cannot resolve it) is not unborn.
	head := m.git.RevParse(ctx, m.shared(sp, role), "refs/heads/main")
	if err := os.WriteFile(filepath.Join(dir, ".git", "packed-refs"), []byte("# pack-refs with: peeled fully-peeled sorted\n"+head+" refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m.unbornHead(ctx, dir) {
		t.Fatal("a branch with a packed ref read as unborn")
	}
	if !branchAbsent(filepath.Join(dir, ".git"), "refs/heads/other") || branchAbsent(filepath.Join(dir, ".git"), "refs/heads/main") {
		t.Fatal("packed-refs lookup is wrong")
	}
	// A detached HEAD is not unborn either.
	gitIn(born, "checkout", "-q", "--detach")
	if m.unbornHead(ctx, born) {
		t.Fatal("a detached HEAD read as unborn")
	}
}

// A rev-parse that fails with any exit other than "no such commit" is not unborn, and it is logged as a warning; the
// "no such commit" exit itself is not.
func TestUnbornHeadWarnsOnUnexpectedRevParseExit(t *testing.T) {
	a := memAgent(t)
	ctx := context.Background()
	m := a.mem
	logs := &lockedBuffer{}
	a.log = slog.New(slog.NewTextHandler(logs, nil))
	col := statusFleet(t, m, 1, 1)[0]
	sp, role := col[0], col[1]
	stopSyncs(m)
	dir := unbornInstance(t, m, sp, role, "ins_1")
	if !m.unbornHead(ctx, dir) {
		t.Fatal("an initialised checkout without commits did not read as unborn")
	}
	if strings.Contains(logs.String(), "level=WARN") {
		t.Fatalf("the expected no-commit exit was logged:\n%s", logs.String())
	}
	real := m.git.Bin
	tmp := t.TempDir()
	script := "#!/bin/sh\ncase \" $* \" in *\" rev-parse \"*\" HEAD \"*) exit 128;; esac\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(tmp, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // test wrapper
		t.Fatal(err)
	}
	m.git.Bin = filepath.Join(tmp, "git")
	t.Cleanup(func() { m.git.Bin = real })
	if m.unbornHead(ctx, dir) {
		t.Fatal("a checkout whose HEAD rev-parse exited 128 read as unborn")
	}
	if got := logs.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "exit_code=128") || !strings.Contains(got, "memory.instance=ins_1") {
		t.Fatalf("no warning for an unexpected rev-parse exit:\n%s", got)
	}
	// A rev-parse still running when the context ends is killed by it: that is the end of the context, not an unexpected
	// exit, so it is not logged as a warning.
	blocked := &lockedBuffer{}
	a.log = slog.New(slog.NewTextHandler(blocked, nil))
	hang := t.TempDir()
	hangScript := "#!/bin/sh\ncase \" $* \" in *\" rev-parse \"*\" HEAD \"*) exec sleep 30;; esac\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(hang, "git"), []byte(hangScript), 0o700); err != nil { //nolint:gosec // test wrapper
		t.Fatal(err)
	}
	m.git.Bin = filepath.Join(hang, "git")
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := time.AfterFunc(200*time.Millisecond, cancel)
	defer timer.Stop()
	start := time.Now()
	if m.unbornHead(cctx, dir) {
		t.Fatal("a checkout whose HEAD rev-parse was cancelled read as unborn")
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("the cancelled rev-parse was not stopped by its context (%v)", d)
	}
	if got := blocked.String(); strings.Contains(got, "level=WARN") {
		t.Fatalf("a rev-parse killed by an ended context was logged as an unexpected exit:\n%s", got)
	}
}
