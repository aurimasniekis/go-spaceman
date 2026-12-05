//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// dskWide builds depth nested folders "d" below base, each level with sides folders "s0".. holding a file, and a folder
// "bottom" with a file at the deepest level. The walk has to come back to levels whose descriptors it closed. It returns
// the path of level n ("d" repeated n times).
func dskWide(t *testing.T, base string, depth, sides int) func(n int) string {
	t.Helper()
	at := func(n int) string { return filepath.Join(base, strings.Repeat("d/", n)) }
	for i := 0; i <= depth; i++ {
		for s := range sides {
			dskFile(t, filepath.Join(at(i), "s"+string(rune('0'+s)), "f"), 10)
		}
	}
	dskFile(t, filepath.Join(at(depth), "bottom", "f"), 10)
	return func(n int) string { return filepath.Clean(at(n)) }
}

func openFds(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc/self/fd")
	}
	return len(es)
}

// The walk keeps at most diskOpenWindow folders open (plus the data directory and the one being opened), however deep
// the tree, and closes every descriptor it opened: the count before and after is the same.
func TestDiskWalkDescriptorWindowAndLeaks(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	work := filepath.Join(root, "spaces", "alpha", "work")
	level := dskWide(t, work, 100, 8)
	want := du(t, work)
	in := dskInput(root)
	before := openFds(t)
	peak := 0
	in.beforeOpen = func(string) { peak = max(peak, openFds(t)) }
	rep, res := dskScan(t, in)
	after := openFds(t)
	got := dskSpace(t, rep, "", "alpha").Categories[proto.DiskWork]
	if !rep.Complete || got.Files != want.Files {
		t.Fatalf("complete %v work %+v want %d files, errors %v (level 50: %s)", rep.Complete, got, want.Files, res.errs, level(50))
	}
	if after != before {
		t.Errorf("descriptors: %d before the walk, %d after", before, after)
	}
	// The data directory, the window, the folder being opened and one reopened component.
	if bound := before + 1 + diskOpenWindow + 2; peak > bound || peak == 0 {
		t.Errorf("at most %d descriptors expected during the walk, saw %d", bound, peak)
	}
}

// A folder whose descriptor was closed is opened again from its parent and checked: an ancestor swapped for another
// folder (its whole subtree moved into it, so every name still resolves) is noticed by its inode.
func TestDiskWalkReopenChecksSwappedAncestor(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	work := filepath.Join(root, "spaces", "alpha", "work")
	level := dskWide(t, work, 60, 8)
	in := dskInput(root)
	in.beforeOpen = func(name string) {
		if name != "bottom" {
			return // every ancestor but the root is closed by now, or soon will be
		}
		old := level(10)
		if err := os.Rename(old, old+".old"); err != nil {
			t.Error(err)
			return
		}
		if err := os.Mkdir(old, 0o755); err != nil {
			t.Error(err)
			return
		}
		if err := os.Rename(filepath.Join(old+".old", "d"), filepath.Join(old, "d")); err != nil {
			t.Error(err)
		}
	}
	rep, res := dskScan(t, in)
	w := dskSpace(t, rep, "", "alpha").Categories[proto.DiskWork]
	if rep.Complete || w.Complete || res.errs["work/changed"] == 0 {
		t.Fatalf("complete %v work %+v errors %v", rep.Complete, w, res.errs)
	}
}

// statMnt simulates a bind mount (same device, another mount ID), which a test cannot create. It needs a kernel that
// gives mount IDs (statx).
func dskNeedMnt(t *testing.T, root string) {
	t.Helper()
	fd, err := diskOpenat(-100, root, dirOpenFlags)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	// Asked of the kernel directly, not through the walk's own reading (which a bug could make say "none").
	var x unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &x); err != nil || x.Mask&unix.STATX_MNT_ID == 0 {
		t.Skip("the kernel gives no mount IDs")
	}
}

// A folder of another mount (same device) is not counted or entered: seen at the listing, it is a skipped mount.
func TestDiskWalkSkipsOtherMount(t *testing.T) {
	root := dskTree(t)
	dskNeedMnt(t, root)
	mnt := filepath.Join(root, "spaces", "alpha", "work", "mnt")
	dskFile(t, filepath.Join(mnt, "bind-mounted"), 1<<20)
	in := dskTreeInput(root)
	in.statMnt = func(name string, m uint64) uint64 {
		if name == "mnt" {
			return m + 1
		}
		return m
	}
	rep, _ := dskScan(t, in)
	a := filepath.Join(root, "spaces", "alpha")
	wantFig(t, "work without the mount", dskSpace(t, rep, dskSpaceA, "alpha").Categories[proto.DiskWork],
		sumFigs(du(t, filepath.Join(a, "work"), mnt), du(t, filepath.Join(a, "dreams"))))
	if rep.SkippedMounts != 1 || !rep.Complete {
		t.Fatalf("skipped %d complete %v", rep.SkippedMounts, rep.Complete)
	}
}

// A folder that became another mount between its listing and its open (a mount over it) is not entered: its figure is
// incomplete.
func TestDiskWalkMountOverFolderAfterListing(t *testing.T) {
	root := dskTree(t)
	dskNeedMnt(t, root)
	mounted := false
	in := dskTreeInput(root)
	in.beforeOpen = func(name string) { mounted = mounted || name == "feat-x" }
	in.statMnt = func(name string, m uint64) uint64 {
		if mounted && name == "feat-x" {
			return m + 1
		}
		return m
	}
	before := openFds(t)
	rep, res := dskScan(t, in)
	if after := openFds(t); after != before {
		t.Errorf("descriptors: %d before the walk, %d after (the refused folder's descriptor leaked)", before, after)
	}
	wt := dskSpace(t, rep, dskSpaceA, "alpha").Categories[proto.DiskWorktrees]
	if rep.Complete || wt.Complete || res.errs["worktrees/changed"] != 1 {
		t.Fatalf("complete %v worktrees %+v errors %v", rep.Complete, wt, res.errs)
	}
}

// The checks of a folder opened again: one that became another mount while its descriptor was closed is not entered.
func TestDiskWalkReopenChecksMount(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	work := filepath.Join(root, "spaces", "alpha", "work")
	dskWide(t, work, 60, 8)
	dskNeedMnt(t, root)
	mounted := false
	in := dskInput(root)
	in.beforeOpen = func(name string) { mounted = mounted || name == "bottom" }
	in.statMnt = func(name string, m uint64) uint64 {
		if mounted && name == "d" {
			return m + 1
		}
		return m
	}
	rep, res := dskScan(t, in)
	w := dskSpace(t, rep, "", "alpha").Categories[proto.DiskWork]
	if rep.Complete || w.Complete || res.errs["work/changed"] == 0 {
		t.Fatalf("complete %v work %+v errors %v", rep.Complete, w, res.errs)
	}
}
