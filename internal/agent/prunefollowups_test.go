package agent

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// Follow-ups of the reduction of instance folders (ADR-0126): a fair cap, any folder name, and what tests did not catch.

// A backlog of folders to reduce leaves half of a pass to full deletions.
func TestInstancePruneShareForDeletions(t *testing.T) {
	prev := instancePruneFolders
	instancePruneFolders = 4
	defer func() { instancePruneFolders = prev }()
	e, _ := newIREnv(t)
	for n := 1; n <= 4; n++ { // held by the dream, first in order
		e.full(ipID(n))
	}
	e.verdict = func(id string) *proto.InstanceVerdict {
		if id < ipID(5) {
			return ipPrune(id, "drm_1")
		}
		return ipPrune(id)
	}
	for n := 5; n <= 6; n++ {
		e.folder(ipID(n))
	}
	p := e.a.pruneInstances(context.Background())
	if p.reduced != 2 || p.folders != 2 || !p.capped {
		t.Fatalf("pass %+v\n%s", p, e.log.String())
	}
	if p := e.a.pruneInstances(context.Background()); p.reduced != 2 {
		t.Fatalf("the rest is not reduced: %+v", p)
	}
}

// Each pass starts with the next space.
func TestInstancePruneRotatesSpaces(t *testing.T) {
	prev := instancePruneFolders
	instancePruneFolders = 1
	defer func() { instancePruneFolders = prev }()
	e := newIPEnv(t, proto.MinorInstancePrune)
	e.a.mu.Lock()
	e.a.leases[ipOtherSpace] = leaseRow{SpaceID: ipOtherSpace, Generation: 1, ExpiresAt: e.a.leases[ipSpace].ExpiresAt, Workdir: "beta"}
	e.a.mu.Unlock()
	other := filepath.Join(e.a.o.DataDir, "spaces", "beta", "instances")
	for n := 1; n <= 2; n++ {
		e.folder(ipID(n))
		write(t, filepath.Join(other, ipID(n+10)), "claude/settings.json", "{}")
	}
	left := func() (int, int) {
		a, _ := os.ReadDir(filepath.Join(e.space, "instances"))
		b, _ := os.ReadDir(other)
		return len(a), len(b)
	}
	e.a.pruneInstances(context.Background())
	e.a.pruneInstances(context.Background())
	if a, b := left(); a != 1 || b != 1 {
		t.Fatalf("left %d and %d", a, b)
	}
}

func TestStartAfter(t *testing.T) {
	ids := []string{"a", "b", "c"}
	for last, want := range map[string]string{"": "abc", "a": "bca", "b": "cab", "c": "abc", "bb": "cab"} {
		if got := strings.Join(startAfter(ids, last), ""); got != want {
			t.Errorf("after %q: %s, want %s", last, got, want)
		}
	}
	if len(startAfter(nil, "a")) != 0 || !slices.Equal(ids, []string{"a", "b", "c"}) {
		t.Error("changed its input")
	}
}

// A folder whose name is not valid UTF-8 is looked into like any other, and no warning names a file.
func TestInstancePruneAnyName(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t, proto.MinorInstancePrune)
	dir := e.folder(ipID(1))
	odd := filepath.Join(dir, "claude", "projects", "-w\xff")
	if err := os.Mkdir(odd, 0o700); err != nil {
		t.Skip("the file system takes only UTF-8 names")
	}
	write(t, odd, "notes-secret.txt", "x")
	e.want(e.a.pruneInstances(context.Background()), 1, nil)
	if !gone(dir) {
		t.Fatal("kept")
	}
	// And one that cannot be listed keeps the folder, without its name in the log.
	dir = e.folder(ipID(2))
	hidden := filepath.Join(dir, "claude", "projects", "name-secret")
	if err := os.Mkdir(hidden, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o700) }) //nolint:gosec // a folder
	p := e.a.pruneInstances(context.Background())
	if p.failed != 1 || gone(dir) {
		t.Skipf("the folder can be read all the same (root): %+v", p)
	}
	if s := e.log.String(); strings.Contains(s, "secret") || !strings.Contains(s, "permission denied") {
		t.Fatalf("log %s", s)
	}
}

func openRootT(t *testing.T, dir string) (root *os.Root, dev, mnt uint64) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if dev, mnt, err = folderMount(root); err != nil {
		t.Fatal(err)
	}
	return root, dev, mnt
}

// What is below a folder on another mount is not moved out of it (simulated, as in TestInstancePruneOtherMount).
func TestSiftLeavesOtherMount(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "from/d/t.jsonl", "x")
	write(t, dir, "from/d/junk", "x")
	root, dev, mnt := openRootT(t, dir)
	from, err := openDir(root, "from", false)
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	r := reducer{ctx: context.Background(), dev: dev + 1, mnt: mnt, stage: func() (*os.Root, error) { return openDir(root, "to", true) }}
	defer r.close()
	if _, err := r.sift(from, true); err == nil || gone(filepath.Join(dir, "from", "d", "junk")) {
		t.Fatalf("looked into another mount: %v", err)
	}
}

// A folder that cannot be looked into stays where it is, with the folders it is in.
func TestSiftKeepsUnreadable(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "from/outer/inner/f", "x")
	root, dev, mnt := openRootT(t, dir)
	from, err := openDir(root, "from", false)
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	r := reducer{ctx: context.Background(), dev: dev, mnt: mnt, stage: func() (*os.Root, error) { return openDir(root, "to", true) }}
	defer r.close()
	r.open = func(parent *os.Root, name string, fi fs.FileInfo, dev, mnt uint64) (*os.Root, error) {
		if name == "inner" {
			return nil, errOtherMount
		}
		return openOwn(parent, name, fi, dev, mnt)
	}
	if _, err := r.sift(from, true); err == nil || gone(filepath.Join(dir, "from", "outer", "inner", "f")) {
		t.Fatalf("moved: %v %v", err, folderTree(t, dir))
	}
}

// Nothing moves once the pass has ended.
func TestReducerMoveStopsWithThePass(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "from/f", "x")
	root, dev, mnt := openRootT(t, dir)
	from, err := openDir(root, "from", false)
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := reducer{ctx: ctx, dev: dev, mnt: mnt, stage: func() (*os.Root, error) { return openDir(root, "to", true) }}
	defer r.close()
	if err := r.move(from, "f", 0, "f"); err == nil || gone(filepath.Join(dir, "from", "f")) {
		t.Fatalf("moved: %v", err)
	}
}

// A transcript that grew since the folder was left for a dream gets the full checks again.
func TestInstancePruneHeldTranscriptGrew(t *testing.T) {
	t.Parallel()
	e, _ := newIREnv(t)
	dir := e.folder(ipID(1))
	e.run(ipID(1), proto.RunExited, 48*time.Hour)
	e.want(e.a.pruneInstances(context.Background()), 0, map[string]int{keepDream: 1})
	write(t, dir, "claude/projects/-w/"+ipSession+".jsonl", ipLog+ipLog)
	e.want(e.a.pruneInstances(context.Background()), 0, map[string]int{proto.PruneKeepTranscript: 1})
}

// The labels of a live program can be changed: its run is read from the command the agent started it with, so its folder
// stays whatever the labels say now.
func TestInstancePruneChangedLabels(t *testing.T) {
	t.Parallel()
	run := "run_" + strings.TrimPrefix(ipID(1), "ins_")
	for name, labels := range map[string]map[string]string{
		"unknown run":      {"spaceman.managed": "1", "spaceman.run": "run_gone", "spaceman.space": ipSpace},
		"another run":      {"spaceman.managed": "1", "spaceman.run": "run_" + strings.TrimPrefix(ipID(2), "ins_"), "spaceman.space": ipSpace},
		"no run label":     {"spaceman.managed": "1", "spaceman.space": ipSpace},
		"no managed label": {"spaceman.run": run},
		"no labels":        nil,
	} {
		t.Run(name, func(t *testing.T) {
			e := newIPEnv(t, proto.MinorInstancePrune)
			dir := e.folder(ipID(1))
			e.run(ipID(1), proto.RunLost, 48*time.Hour)
			e.run(ipID(2), proto.RunExited, 48*time.Hour)
			if _, err := e.a.o.Runner.Start(context.Background(), runner.Spec{Name: RunName(run), Labels: labels,
				Argv: []string{"spaceman-agent", "--secrets-file", filepath.Join(e.a.runDir(run), SecretsFile), "--", "claude"}}); err != nil {
				t.Fatal(err)
			}
			e.a.pruneInstances(context.Background())
			if gone(dir) {
				t.Fatalf("deleted the folder of a live program: %s", e.log.String())
			}
		})
	}
}

// A folder that waits for the reductions' share is not checked in full again while the share is used up; once the dream
// has read it, it is.
func TestInstancePruneWaitingChecksOnce(t *testing.T) {
	prev := instancePruneFolders
	instancePruneFolders = 2 // a share of one
	defer func() { instancePruneFolders = prev }()
	e, checked := newIREnv(t)
	for n := 1; n <= 4; n++ {
		e.full(ipID(n))
	}
	if p := e.a.pruneInstances(context.Background()); p.reduced != 1 || !p.capped || *checked != 4 {
		t.Fatalf("pass %+v, %d checked", p, *checked)
	}
	*checked = 0
	if p := e.a.pruneInstances(context.Background()); p.reduced != 1 || !p.capped || *checked != 1 {
		t.Fatalf("pass %+v, %d checked", p, *checked)
	}
	// Read to the end: the two that still wait go, without a share.
	e.dream(1, 1<<20)
	*checked = 0
	if p := e.a.pruneInstances(context.Background()); p.folders != 2 || *checked < 2 {
		t.Fatalf("pass %+v, %d checked\n%s", p, *checked, e.log.String())
	}
}

// Each pass over the scratch folders starts with the next space.
func TestScratchPruneRotatesSpaces(t *testing.T) {
	prev := instancePruneFolders
	instancePruneFolders = 1
	defer func() { instancePruneFolders = prev }()
	e := newSPEnv(t, proto.MinorScratchPrune)
	e.a.mu.Lock()
	e.a.leases[ipOtherSpace] = leaseRow{SpaceID: ipOtherSpace, Generation: 1, ExpiresAt: e.a.leases[ipSpace].ExpiresAt, Workdir: "beta"}
	e.a.mu.Unlock()
	var here, there []string
	for n := 1; n <= 4; n++ {
		session := fmt.Sprintf("cccccccc-1111-2222-3333-%012d", n)
		run := fmt.Sprintf("run_%d", n)
		e.journal(run, n, session, e.work(), proto.RunExited)
		dir := e.scratch(e.work(), session)
		if n > 2 {
			e.exec(`UPDATE runs SET space_id = ? WHERE run_id = ?`, ipOtherSpace, run)
			there = append(there, dir)
		} else {
			here = append(here, dir)
		}
	}
	e.prune()
	e.prune()
	left := func(dirs []string) (n int) {
		for _, d := range dirs {
			if !gone(d) {
				n++
			}
		}
		return n
	}
	if a, b := left(here), left(there); a != 1 || b != 1 {
		t.Fatalf("left %d and %d\n%s", a, b, e.log.String())
	}
}

// Another user's folder, or one anybody may write, is not looked into.
func TestScratchPruneRefusesOpenParent(t *testing.T) {
	t.Parallel()
	e := newSPEnv(t, proto.MinorScratchPrune)
	e.journal("run_1", 1, spSession, e.work(), proto.RunExited)
	dir := e.scratch(e.work(), spSession)
	claude := filepath.Join(e.tmp, claudeScratchRoot())
	if err := os.Chmod(claude, 0o777); err != nil { //nolint:gosec // what the test refuses
		t.Fatal(err)
	}
	if p := e.prune(); p.folders != 0 || gone(dir) {
		t.Fatalf("pass %+v", p)
	}
	if err := os.Chmod(claude, 0o700); err != nil { //nolint:gosec // a folder
		t.Fatal(err)
	}
	if p := e.prune(); p.folders != 1 || !gone(dir) {
		t.Fatalf("pass %+v\n%s", p, e.log.String())
	}
}

// People see that a program no journaled run accounts for holds the prune back, until it is gone.
func TestInstancePruneWarnsOfUnmatchedProgram(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t, proto.MinorInstancePrune)
	dir := e.folder(ipID(1))
	p, err := e.a.o.Runner.Start(context.Background(), runner.Spec{Name: "r-gone", Labels: map[string]string{"spaceman.run": "run_other"},
		Argv: []string{"spaceman-agent", "--secrets-file", filepath.Join(e.a.runDir("run_gone"), SecretsFile), "--", "claude"}})
	if err != nil {
		t.Fatal(err)
	}
	warnings := func() []string { return e.a.capabilities(context.Background()).Warnings }
	e.a.pruneInstances(context.Background())
	if got := warnings(); len(got) != 1 || got[0] != unmatchedWarning {
		t.Fatalf("warnings %v\n%s", got, e.log.String())
	}
	if _, err := e.a.o.Runner.Kill(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	// Also when no folder is left that would make a pass look at the programs.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	e.a.pruneInstances(context.Background())
	if got := warnings(); len(got) != 0 {
		t.Fatalf("still warns: %v", got)
	}
}
