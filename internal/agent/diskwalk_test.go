//go:build linux

package agent

import (
	"context"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

const (
	dskSpaceA = "spc_aaaaaaaaaaaaaaaaaaaaaaaaaa"
	dskSpaceB = "spc_bbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// dskFile writes a file of size bytes (non-zero content, so it takes blocks), creating its folders.
func dskFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func dskDir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// du is an independent measurement: allocated bytes and entries of path and everything below it (lstat, no link
// followed), leaving out the subtrees in skip. Hard links are counted every time.
func du(t *testing.T, path string, skip ...string) proto.DiskFigure {
	t.Helper()
	var f proto.DiskFigure
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		for _, s := range skip {
			if p == s {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return err
		}
		f.Bytes += st.Blocks * 512
		f.Files++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.Complete = true
	return f
}

func sumFigs(fs ...proto.DiskFigure) proto.DiskFigure {
	out := proto.DiskFigure{Complete: true}
	for _, f := range fs {
		out.Bytes += f.Bytes
		out.Files += f.Files
		out.Complete = out.Complete && f.Complete
	}
	return out
}

func dskInput(root string) diskInput {
	return diskInput{root: root, leases: map[string]string{}, workdirs: map[string]string{}, runs: map[string]string{}, budget: time.Minute}
}

func dskScan(t *testing.T, in diskInput) (proto.DiskUsageReport, diskResult) {
	t.Helper()
	res := walkDisk(context.Background(), in)
	now := time.Now()
	rep := res.report(now, now, time.Hour)
	if err := rep.Validate(); err != nil {
		t.Fatalf("invalid report: %v", err)
	}
	if clean, dropped := rep.Sanitize(); dropped != 0 || len(clean.Spaces) != len(rep.Spaces) {
		t.Fatalf("central would drop %d parts of the report", dropped)
	}
	return rep, res
}

func dskSpace(t *testing.T, rep proto.DiskUsageReport, id, workdir string) proto.DiskSpace {
	t.Helper()
	for _, s := range rep.Spaces {
		if s.SpaceID == id && s.Workdir == workdir {
			return s
		}
	}
	t.Fatalf("no entry %q/%q in %+v", id, workdir, rep.Spaces)
	return proto.DiskSpace{}
}

func wantFig(t *testing.T, what string, got, want proto.DiskFigure) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %+v, want %+v", what, got, want)
	}
}

// dskTree builds a data directory with every kind of place (plan §2) and returns the root.
func dskTree(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "data")
	a := filepath.Join(root, "spaces", "alpha")
	dskFile(t, filepath.Join(a, "repo1", "README"), 5000)
	dskFile(t, filepath.Join(a, "repo1", ".git", "HEAD"), 30)
	dskFile(t, filepath.Join(a, "stray.txt"), 100)
	dskFile(t, filepath.Join(a, "worktrees", "feat-x", "main.go"), 9000)
	dskFile(t, filepath.Join(a, "work", "notes.md"), 2000)
	dskFile(t, filepath.Join(a, "dreams", "run_d1", "memory", "m.md"), 300)
	ins := filepath.Join(a, "instances", "ins_1")
	dskFile(t, filepath.Join(ins, "claude", "projects", "key", "t.jsonl"), 70000)
	dskFile(t, filepath.Join(ins, "claude", "settings.json"), 400)
	dskFile(t, filepath.Join(ins, "claude", "shell-snapshots", "s.sh"), 1200)
	dskFile(t, filepath.Join(ins, "codex", "sessions", "2026", "s.jsonl"), 33000)
	dskFile(t, filepath.Join(ins, "codex", "cache", "c.bin"), 8000)
	dskFile(t, filepath.Join(ins, "attachments", "a.png"), 12000)
	dskFile(t, filepath.Join(ins, "loose.txt"), 10)
	dskFile(t, filepath.Join(root, "spaces", "beta", "api", "go.mod"), 50)
	dskFile(t, filepath.Join(root, "spaces", "bad name!", "x"), 4000) // not a valid workdir: unattributed
	dskFile(t, filepath.Join(root, "spaces", "loose-file"), 10)       // a file in spaces/: unattributed
	dskFile(t, filepath.Join(root, "memory", dskSpaceA, "implementor", "shared.git", "HEAD"), 30)
	dskFile(t, filepath.Join(root, "memory", "not-a-space", "x"), 600)
	dskFile(t, filepath.Join(root, "automemory", dskSpaceA, "ins_1", "projects", "k", "memory", "MEMORY.md"), 900)
	dskFile(t, filepath.Join(root, "automemory", dskSpaceB, "ins_9", "m.md"), 700) // a space with no lease and no folder
	dskFile(t, filepath.Join(root, "runs", "run_a1", "ack"), 20)
	dskFile(t, filepath.Join(root, "runs", "run_b1", "ack"), 20)
	dskFile(t, filepath.Join(root, "runs", "run_gone", "ack"), 20)
	alphaKey := ClaudeProjectKey(a)
	dskFile(t, filepath.Join(root, "tmp", "claude-1000", alphaKey+"-work", "scratch"), 3000)
	dskFile(t, filepath.Join(root, "tmp", "claude-1000", "-somewhere-else", "scratch"), 1500)
	dskFile(t, filepath.Join(root, "tmp", "go-build123", "x.o"), 2500)
	dskFile(t, filepath.Join(root, "harness", "claude-code", "2.1.900", "claude"), 20000)
	dskFile(t, filepath.Join(root, "journal", "journal.db"), 16000)
	dskFile(t, filepath.Join(root, "hc", "state"), 100)
	dskFile(t, filepath.Join(root, "leases", dskSpaceA+".json"), 80)
	dskFile(t, filepath.Join(root, "retained", "alpha-moved", "x"), 5000)
	dskFile(t, filepath.Join(root, "relocations", "rel_1", "export", "blob"), 6000)
	dskFile(t, filepath.Join(root, "operator-cache", "big"), 40000)
	dskFile(t, filepath.Join(root, "node.credential"), 64)
	return root
}

func dskTreeInput(root string) diskInput {
	in := dskInput(root)
	in.leases["alpha"], in.workdirs[dskSpaceA] = dskSpaceA, "alpha"
	in.runs["run_a1"], in.runs["run_b1"] = dskSpaceA, dskSpaceB
	return in
}

// ADR-0121 §2: every place in the data directory goes to its category, by path alone; the figures match an independent
// lstat walk, and together they cover everything but the data directory's own entry.
func TestDiskWalkCategories(t *testing.T) {
	root := dskTree(t)
	rep, res := dskScan(t, dskTreeInput(root))
	if !rep.Complete || rep.SkippedMounts != 0 {
		t.Fatalf("complete %v, skipped %d, errors %v", rep.Complete, rep.SkippedMounts, res.errs)
	}
	a := filepath.Join(root, "spaces", "alpha")
	ins := filepath.Join(a, "instances", "ins_1")
	alpha := dskSpace(t, rep, dskSpaceA, "alpha")
	wantFig(t, "repositories", alpha.Categories[proto.DiskRepositories],
		du(t, a, filepath.Join(a, "worktrees"), filepath.Join(a, "work"), filepath.Join(a, "dreams"), filepath.Join(a, "instances")))
	wantFig(t, "worktrees", alpha.Categories[proto.DiskWorktrees], du(t, filepath.Join(a, "worktrees")))
	wantFig(t, "work", alpha.Categories[proto.DiskWork], sumFigs(du(t, filepath.Join(a, "work")), du(t, filepath.Join(a, "dreams"))))
	wantFig(t, "sessions", alpha.Categories[proto.DiskSessions], sumFigs(du(t, filepath.Join(ins, "claude", "projects")), du(t, filepath.Join(ins, "codex", "sessions"))))
	wantFig(t, "attachments", alpha.Categories[proto.DiskAttachments], du(t, filepath.Join(ins, "attachments")))
	wantFig(t, "harness", alpha.Categories[proto.DiskHarness], du(t, filepath.Join(a, "instances"),
		filepath.Join(ins, "claude", "projects"), filepath.Join(ins, "codex", "sessions"), filepath.Join(ins, "attachments")))
	wantFig(t, "memory", alpha.Categories[proto.DiskMemory], sumFigs(du(t, filepath.Join(root, "memory", dskSpaceA)), du(t, filepath.Join(root, "automemory", dskSpaceA))))
	alphaKey := ClaudeProjectKey(a)
	wantFig(t, "runs", alpha.Categories[proto.DiskRuns], sumFigs(du(t, filepath.Join(root, "runs", "run_a1")),
		du(t, filepath.Join(root, "tmp", "claude-1000", alphaKey+"-work"))))
	// A space folder the node holds no lease of goes by workdir (central resolves it); a space known only by its memory
	// or its runs goes by ID.
	beta := dskSpace(t, rep, "", "beta")
	wantFig(t, "beta repositories", beta.Categories[proto.DiskRepositories], du(t, filepath.Join(root, "spaces", "beta")))
	b := dskSpace(t, rep, dskSpaceB, "")
	wantFig(t, "B memory", b.Categories[proto.DiskMemory], du(t, filepath.Join(root, "automemory", dskSpaceB)))
	wantFig(t, "B runs", b.Categories[proto.DiskRuns], du(t, filepath.Join(root, "runs", "run_b1")))
	if len(rep.Spaces) != 3 {
		t.Errorf("%d space entries, want 3: %+v", len(rep.Spaces), rep.Spaces)
	}
	for _, s := range rep.Spaces {
		if len(s.Categories) != len(proto.DiskSpaceCategories) {
			t.Errorf("entry %s/%s has %d categories, want every one", s.SpaceID, s.Workdir, len(s.Categories))
		}
	}
	n := rep.Node
	wantFig(t, "unattributed", n[proto.DiskUnattributed], sumFigs(du(t, filepath.Join(root, "spaces", "bad name!")), du(t, filepath.Join(root, "spaces", "loose-file")),
		du(t, filepath.Join(root, "memory", "not-a-space")), du(t, filepath.Join(root, "runs", "run_gone"))))
	wantFig(t, "tmp", n[proto.DiskTmp], du(t, filepath.Join(root, "tmp"), filepath.Join(root, "tmp", "claude-1000", alphaKey+"-work")))
	wantFig(t, "harness_versions", n[proto.DiskHarnessVersions], du(t, filepath.Join(root, "harness")))
	wantFig(t, "journal", n[proto.DiskJournal], sumFigs(du(t, filepath.Join(root, "journal")), du(t, filepath.Join(root, "hc")), du(t, filepath.Join(root, "leases")),
		du(t, filepath.Join(root, "node.credential"))))
	wantFig(t, "retained", n[proto.DiskRetained], du(t, filepath.Join(root, "retained")))
	wantFig(t, "relocations", n[proto.DiskRelocations], du(t, filepath.Join(root, "relocations")))
	containers := proto.DiskFigure{Complete: true}
	for _, d := range []string{"spaces", "memory", "automemory", "runs"} {
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(root, d), &st); err != nil {
			t.Fatal(err)
		}
		containers.Bytes += st.Blocks * 512
		containers.Files++
	}
	wantFig(t, "other", n[proto.DiskOther], sumFigs(du(t, filepath.Join(root, "operator-cache")), containers))
	// Everything is counted once.
	var sum proto.DiskFigure
	for _, s := range rep.Spaces {
		for _, f := range s.Categories {
			sum = sumFigs(sum, f)
		}
	}
	for _, f := range rep.Node {
		sum = sumFigs(sum, f)
	}
	all := du(t, root)
	var st unix.Stat_t
	_ = unix.Lstat(root, &st)
	if sum.Bytes != all.Bytes-st.Blocks*512 || sum.Files != all.Files-1 || rep.Entries != all.Files {
		t.Fatalf("sum %+v entries %d, du %+v", sum, rep.Entries, all)
	}
}

// A symbolic link is counted as itself and never followed, to a folder or to a file outside the data directory.
func TestDiskWalkSymlinksNotFollowed(t *testing.T) {
	root := dskTree(t)
	outside := filepath.Join(t.TempDir(), "outside")
	dskFile(t, filepath.Join(outside, "huge"), 1<<20)
	repo := filepath.Join(root, "spaces", "alpha", "repo1")
	for name, target := range map[string]string{"to-dir": outside, "to-file": filepath.Join(outside, "huge"), "to-root": "/"} {
		if err := os.Symlink(target, filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
	}
	rep, _ := dskScan(t, dskTreeInput(root))
	a := filepath.Join(root, "spaces", "alpha")
	got := dskSpace(t, rep, dskSpaceA, "alpha").Categories[proto.DiskRepositories]
	want := du(t, a, filepath.Join(a, "worktrees"), filepath.Join(a, "work"), filepath.Join(a, "dreams"), filepath.Join(a, "instances"))
	wantFig(t, "repositories with links", got, want)
	if got.Bytes >= 1<<20 || !rep.Complete {
		t.Fatalf("the link target was counted: %+v (complete %v)", got, rep.Complete)
	}
}

// A file with several links is counted once, for the first place the fixed order reaches: space folders by workdir,
// then memory.
func TestDiskWalkHardLinksCountedOnce(t *testing.T) {
	root := dskTree(t)
	obj := filepath.Join(root, "spaces", "alpha", "repo1", ".git", "objects", "pack.pack")
	dskFile(t, obj, 256<<10)
	for _, l := range []string{filepath.Join(root, "spaces", "beta", "api", ".git", "objects", "pack.pack"), filepath.Join(root, "memory", dskSpaceA, "linked.pack")} {
		dskDir(t, filepath.Dir(l))
		if err := os.Link(obj, l); err != nil {
			t.Fatal(err)
		}
	}
	rep, _ := dskScan(t, dskTreeInput(root))
	var st unix.Stat_t
	if err := unix.Lstat(obj, &st); err != nil {
		t.Fatal(err)
	}
	beta := dskSpace(t, rep, "", "beta").Categories[proto.DiskRepositories]
	wantBeta := du(t, filepath.Join(root, "spaces", "beta"))
	wantBeta.Bytes -= st.Blocks * 512
	wantBeta.Files--
	wantFig(t, "beta (second link)", beta, wantBeta)
	mem := dskSpace(t, rep, dskSpaceA, "alpha").Categories[proto.DiskMemory]
	wantMem := sumFigs(du(t, filepath.Join(root, "memory", dskSpaceA)), du(t, filepath.Join(root, "automemory", dskSpaceA)))
	wantMem.Bytes -= st.Blocks * 512
	wantMem.Files--
	wantFig(t, "memory (third link)", mem, wantMem)
	a := filepath.Join(root, "spaces", "alpha")
	wantFig(t, "alpha (first link)", dskSpace(t, rep, dskSpaceA, "alpha").Categories[proto.DiskRepositories],
		du(t, a, filepath.Join(a, "worktrees"), filepath.Join(a, "work"), filepath.Join(a, "dreams"), filepath.Join(a, "instances")))
}

// A folder on another device (a mount point; simulated through the statDev hook, as a test cannot mount) is skipped:
// not counted, not entered, counted as a skipped mount. The figure stays complete: it is not this disk's.
func TestDiskWalkSkipsOtherDevice(t *testing.T) {
	root := dskTree(t)
	mnt := filepath.Join(root, "spaces", "alpha", "work", "mnt")
	dskFile(t, filepath.Join(mnt, "on-another-disk"), 1<<20)
	in := dskTreeInput(root)
	in.statDev = func(name string, dev uint64) uint64 {
		if name == "mnt" {
			return dev + 1
		}
		return dev
	}
	rep, _ := dskScan(t, in)
	a := filepath.Join(root, "spaces", "alpha")
	wantFig(t, "work without the mount", dskSpace(t, rep, dskSpaceA, "alpha").Categories[proto.DiskWork],
		sumFigs(du(t, filepath.Join(a, "work"), mnt), du(t, filepath.Join(a, "dreams"))))
	if rep.SkippedMounts != 1 || !rep.Complete {
		t.Fatalf("skipped %d complete %v", rep.SkippedMounts, rep.Complete)
	}
}

// The budget turns every stop into incomplete figures, never a wrong complete one: stopping the walk after each possible
// number of entries, every figure reported complete equals the full walk's.
func TestDiskWalkStopNeverWrongComplete(t *testing.T) {
	root := dskTree(t)
	dskStopsNeverWrongComplete(t, func() diskInput { return dskTreeInput(root) })
}

// The same on a tree deeper than the descriptor window with side folders the walk comes back to: stops land in the
// reopening of closed folders too.
func TestDiskWalkStopDuringReopenNeverWrongComplete(t *testing.T) {
	root := dskTree(t)
	dskDeep(t, filepath.Join(root, "spaces", "alpha", "worktrees"), 3*diskOpenWindow, 5)
	dskStopsNeverWrongComplete(t, func() diskInput { return dskTreeInput(root) })
}

// dskStopsNeverWrongComplete stops the walk at every check (diskCheckEvery 1) in turn and compares every figure reported
// complete with the full walk's.
func dskStopsNeverWrongComplete(t *testing.T, input func() diskInput) {
	t.Helper()
	full, _ := dskScan(t, input())
	if !full.Complete {
		t.Fatal("the full walk is incomplete")
	}
	old := diskCheckEvery
	diskCheckEvery = 1
	t.Cleanup(func() { diskCheckEvery = old })
	fullSpaces := map[string]proto.DiskSpace{}
	for _, s := range full.Spaces {
		fullSpaces[s.SpaceID+"/"+s.Workdir] = s
	}
	sawComplete, stops := 0, 0
	for k := 0; ; k++ {
		in := input()
		base, calls := time.Now(), 0
		in.now = func() time.Time {
			calls++
			if calls > k+1 {
				return base.Add(time.Hour)
			}
			return base
		}
		rep, res := dskScan(t, in)
		if (rep.Entries < full.Entries || !res.complete) && rep.Complete {
			t.Fatalf("stopped after %d of %d entries but complete", rep.Entries, full.Entries)
		}
		if res.complete {
			break // k is past the walk's last check
		}
		stops++
		for _, s := range rep.Spaces {
			fs, ok := fullSpaces[s.SpaceID+"/"+s.Workdir]
			for c, f := range s.Categories {
				if !f.Complete {
					continue
				}
				sawComplete++
				if !ok || f != fs.Categories[c] {
					t.Fatalf("stop at %d: %s/%s %s complete %+v, full walk %+v", k, s.SpaceID, s.Workdir, c, f, fs.Categories[c])
				}
			}
		}
		for c, f := range rep.Node {
			if f.Complete && f != full.Node[c] {
				t.Fatalf("stop at %d: node %s complete %+v, full walk %+v", k, c, f, full.Node[c])
			}
		}
	}
	if sawComplete == 0 || stops < int(full.Entries)-1 {
		t.Fatalf("%d stops, %d complete figures seen: the check proves nothing", stops, sawComplete)
	}
}

// A folder that can be listed but not searched: every child's lstat fails, so every figure a child folder could have fed
// is incomplete (not a complete zero). The same for spaces/ itself, where an unknown space folder also leaves the tmp
// attribution open.
func TestDiskWalkUnsearchableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches every folder")
	}
	t.Run("space folder", func(t *testing.T) {
		root := dskTree(t)
		a := filepath.Join(root, "spaces", "alpha")
		if err := os.Chmod(a, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(a, 0o755) })
		rep, _ := dskScan(t, dskTreeInput(root))
		alpha := dskSpace(t, rep, dskSpaceA, "alpha")
		for _, c := range []string{proto.DiskRepositories, proto.DiskWorktrees, proto.DiskWork, proto.DiskSessions, proto.DiskHarness, proto.DiskAttachments} {
			if alpha.Categories[c].Complete {
				t.Errorf("%s complete: %+v", c, alpha.Categories[c])
			}
		}
		if !alpha.Categories[proto.DiskMemory].Complete || rep.Complete {
			t.Errorf("memory %+v, report complete %v", alpha.Categories[proto.DiskMemory], rep.Complete)
		}
	})
	t.Run("spaces", func(t *testing.T) {
		root := dskTree(t)
		s := filepath.Join(root, "spaces")
		if err := os.Chmod(s, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(s, 0o755) })
		rep, _ := dskScan(t, dskTreeInput(root))
		alpha := dskSpace(t, rep, dskSpaceA, "alpha")
		for _, c := range []string{proto.DiskRepositories, proto.DiskRuns} {
			if alpha.Categories[c].Complete {
				t.Errorf("%s complete: %+v", c, alpha.Categories[c])
			}
		}
		if rep.Node[proto.DiskTmp].Complete || rep.Node[proto.DiskUnattributed].Complete {
			t.Errorf("tmp %+v unattributed %+v", rep.Node[proto.DiskTmp], rep.Node[proto.DiskUnattributed])
		}
	})
	// spaces/ itself cannot be opened: no scratch folder in tmp/ can be told from a space's, so the node's tmp and every
	// space's runs are incomplete too.
	t.Run("spaces cannot be opened", func(t *testing.T) {
		root := dskTree(t)
		s := filepath.Join(root, "spaces")
		if err := os.Chmod(s, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(s, 0o755) })
		rep, res := dskScan(t, dskTreeInput(root))
		alpha := dskSpace(t, rep, dskSpaceA, "alpha")
		if alpha.Categories[proto.DiskRuns].Complete || alpha.Categories[proto.DiskRepositories].Complete {
			t.Errorf("runs %+v repositories %+v", alpha.Categories[proto.DiskRuns], alpha.Categories[proto.DiskRepositories])
		}
		if rep.Node[proto.DiskTmp].Complete || rep.Node[proto.DiskUnattributed].Complete || rep.Complete {
			t.Errorf("tmp %+v unattributed %+v complete %v", rep.Node[proto.DiskTmp], rep.Node[proto.DiskUnattributed], rep.Complete)
		}
		if !rep.Node[proto.DiskJournal].Complete {
			t.Errorf("journal %+v", rep.Node[proto.DiskJournal])
		}
		if len(res.errs) == 0 {
			t.Error("no error counted")
		}
	})
}

// A real budget expiry: the report is incomplete.
func TestDiskWalkBudgetExpiry(t *testing.T) {
	root := dskTree(t)
	old := diskCheckEvery
	diskCheckEvery = 5
	t.Cleanup(func() { diskCheckEvery = old })
	in := dskTreeInput(root)
	in.budget = time.Nanosecond
	rep, res := dskScan(t, in)
	if rep.Complete || res.complete || rep.Entries > 6 {
		t.Fatalf("complete %v entries %d", rep.Complete, rep.Entries)
	}
}

// An unreadable folder marks its category incomplete; the rest stays complete.
func TestDiskWalkUnreadableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	root := dskTree(t)
	locked := filepath.Join(root, "spaces", "alpha", "worktrees", "feat-x")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	rep, res := dskScan(t, dskTreeInput(root))
	alpha := dskSpace(t, rep, dskSpaceA, "alpha")
	if rep.Complete || alpha.Categories[proto.DiskWorktrees].Complete {
		t.Fatalf("complete %v worktrees %+v", rep.Complete, alpha.Categories[proto.DiskWorktrees])
	}
	for c, f := range alpha.Categories {
		if c != proto.DiskWorktrees && !f.Complete {
			t.Errorf("%s incomplete", c)
		}
	}
	if res.errs["worktrees/permission"] != 1 {
		t.Fatalf("errors %v", res.errs)
	}
}

// FIFOs and sockets are counted as entries and never opened (the walk would block on a FIFO).
func TestDiskWalkFIFOAndSocket(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "dsk") // short: a socket path is limited to 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	work := filepath.Join(base, "spaces", "alpha", "work")
	dskDir(t, work)
	if err := unix.Mkfifo(filepath.Join(work, "f"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(work, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	done := make(chan proto.DiskUsageReport, 1)
	go func() { rep, _ := dskScan(t, dskInput(base)); done <- rep }()
	select {
	case rep := <-done:
		w := dskSpace(t, rep, "", "alpha").Categories[proto.DiskWork]
		if !rep.Complete || w.Files != 3 {
			t.Fatalf("complete %v work %+v", rep.Complete, w)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the walk blocked on a FIFO or socket")
	}
}

// dskDeep builds depth nested folders "d" below base with fds (the path is far beyond PATH_MAX), a folder "s" holding
// a file next to every sideEvery-th level, and a file at the bottom. It returns the entries it made.
func dskDeep(t *testing.T, base string, depth, sideEvery int) int64 {
	t.Helper()
	fd, err := unix.Open(base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	mkfile := func(dirfd int, name string) {
		f, err := unix.Openat(dirfd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_CLOEXEC, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = unix.Write(f, []byte("deep"))
		_ = unix.Close(f)
	}
	var n int64
	for i := range depth {
		if err := unix.Mkdirat(fd, "d", 0o755); err != nil {
			t.Fatal(err)
		}
		n++
		if i%sideEvery == 0 {
			if err := unix.Mkdirat(fd, "s", 0o755); err != nil {
				t.Fatal(err)
			}
			s, err := unix.Openat(fd, "s", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			mkfile(s, "f")
			_ = unix.Close(s)
			n += 2
		}
		next, err := unix.Openat(fd, "d", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		_ = unix.Close(fd)
		fd = next
	}
	mkfile(fd, "bottom")
	_ = unix.Close(fd)
	return n + 1
}

// 10,000 nested folders (with side folders the walk comes back to through closed descriptors): no stack overflow, no
// descriptor exhaustion, every entry counted.
func TestDiskWalkDeepNesting(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	work := filepath.Join(root, "spaces", "alpha", "work")
	dskDir(t, work)
	made := dskDeep(t, work, 10_000, 997)
	rep, res := dskScan(t, dskInput(root))
	w := dskSpace(t, rep, "", "alpha").Categories[proto.DiskWork]
	if !rep.Complete || w.Files != made+1 || !w.Complete {
		t.Fatalf("complete %v work %+v (want %d files), errors %v", rep.Complete, w, made+1, res.errs)
	}
}

// Claude Code scratch folders in tmp/ go to the one space folder whose key starts their name (followed by "-"); with two
// candidates ("a" and "a-b" give overlapping keys) or none, to the node's tmp.
func TestDiskWalkTmpKeys(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	for _, w := range []string{"alpha", "alpha-b", "alphab"} {
		dskDir(t, filepath.Join(root, "spaces", w))
	}
	key := func(w string) string { return ClaudeProjectKey(filepath.Join(root, "spaces", w)) }
	ct := filepath.Join(root, "tmp", "claude-1000")
	dskFile(t, filepath.Join(ct, key("alpha")+"-work", "x"), 1000)                  // only alpha (alpha-b's key is not a prefix)
	dskFile(t, filepath.Join(ct, key("alpha")+"-b-worktrees-x", "x"), 2000)         // alpha and alpha-b: ambiguous
	dskFile(t, filepath.Join(ct, key("alphab"), "x"), 3000)                         // exactly alphab's folder
	dskFile(t, filepath.Join(ct, strings.TrimSuffix(key("alpha"), "a"), "x"), 4000) // a prefix of a key: nobody's
	rep, _ := dskScan(t, dskInput(root))
	wantFig(t, "alpha", dskSpace(t, rep, "", "alpha").Categories[proto.DiskRuns], du(t, filepath.Join(ct, key("alpha")+"-work")))
	wantFig(t, "alphab", dskSpace(t, rep, "", "alphab").Categories[proto.DiskRuns], du(t, filepath.Join(ct, key("alphab"))))
	if f := dskSpace(t, rep, "", "alpha-b").Categories[proto.DiskRuns]; f.Files != 0 {
		t.Errorf("alpha-b got %+v", f)
	}
	wantFig(t, "tmp", rep.Node[proto.DiskTmp], sumFigs(du(t, filepath.Join(root, "tmp"), filepath.Join(ct, key("alpha")+"-work"), filepath.Join(ct, key("alphab")))))
}

// A folder swapped for a symbolic link between the listing and the open is not followed, and its category is
// incomplete; a folder swapped for another folder is noticed by its inode.
func TestDiskWalkTreeChangedUnderTheWalk(t *testing.T) {
	for _, swap := range []string{"symlink", "folder"} {
		t.Run(swap, func(t *testing.T) {
			root := dskTree(t)
			outside := filepath.Join(t.TempDir(), "outside")
			dskFile(t, filepath.Join(outside, "huge"), 1<<20)
			victim := filepath.Join(root, "spaces", "alpha", "worktrees", "feat-x")
			in := dskTreeInput(root)
			in.beforeOpen = func(name string) {
				if name != "feat-x" {
					return
				}
				if err := os.Rename(victim, victim+".old"); err != nil {
					t.Error(err)
				}
				if swap == "symlink" {
					if err := os.Symlink(outside, victim); err != nil {
						t.Error(err)
					}
				} else {
					dskFile(t, filepath.Join(victim, "other"), 1<<20)
				}
			}
			before := openFds(t)
			rep, res := dskScan(t, in)
			if after := openFds(t); after != before {
				t.Errorf("descriptors: %d before the walk, %d after (the refused folder's descriptor leaked)", before, after)
			}
			wt := dskSpace(t, rep, dskSpaceA, "alpha").Categories[proto.DiskWorktrees]
			if rep.Complete || wt.Complete || wt.Bytes >= 1<<20 {
				t.Fatalf("complete %v worktrees %+v", rep.Complete, wt)
			}
			if res.errs["worktrees/changed"] != 1 {
				t.Fatalf("errors %v", res.errs)
			}
		})
	}
}

// Past the hard-link set's bound a file with several links may be counted twice: its figure is incomplete. Past the
// bound of folders waiting, a folder is not walked and its figures are incomplete.
func TestDiskWalkMemoryBounds(t *testing.T) {
	root := dskTree(t)
	for i, name := range []string{"one", "two"} {
		p := filepath.Join(root, "spaces", "alpha", "work", name)
		dskFile(t, p, 100*(i+1))
		if err := os.Link(p, p+".link"); err != nil {
			t.Fatal(err)
		}
	}
	oldLinks, oldPending := diskMaxLinks, diskMaxPending
	t.Cleanup(func() { diskMaxLinks, diskMaxPending = oldLinks, oldPending })
	diskMaxLinks = 1
	rep, _ := dskScan(t, dskTreeInput(root))
	if f := dskSpace(t, rep, dskSpaceA, "alpha").Categories[proto.DiskWork]; f.Complete || rep.Complete {
		t.Fatalf("link set full: work %+v complete %v", f, rep.Complete)
	}
	diskMaxLinks, diskMaxPending = oldLinks, 3
	rep, res := dskScan(t, dskTreeInput(root))
	if rep.Complete || len(res.errs) == 0 {
		t.Fatalf("pending bound: complete %v errors %v", rep.Complete, res.errs)
	}
}

// More than proto.DiskMaxSpaces entries: the largest are reported, the rest go to unattributed.
func TestDiskReportFoldsExtraSpaces(t *testing.T) {
	d := newDiskAttr(dskInput("/data"))
	for i := range proto.DiskMaxSpaces + 5 {
		e := d.byWorkdir("w" + strconv.Itoa(i))
		e.cats[catWork].bytes, e.cats[catWork].files = int64(i+1)*512, 1
	}
	rep := diskResult{attr: d, complete: true}.report(time.Now(), time.Now(), time.Hour)
	if err := rep.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(rep.Spaces) != proto.DiskMaxSpaces || rep.Node[proto.DiskUnattributed].Files != 5 || rep.Node[proto.DiskUnattributed].Bytes != (1+2+3+4+5)*512 {
		t.Fatalf("%d spaces, unattributed %+v", len(rep.Spaces), rep.Node[proto.DiskUnattributed])
	}
}
