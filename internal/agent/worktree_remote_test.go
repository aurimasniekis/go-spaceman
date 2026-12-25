package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
)

// remoteGit puts a git wrapper first on PATH that logs every fetch and ls-remote, and whose fetch can be made slow
// (delay), failing (fail) or a no-op that succeeds without fetching (skip), by writing those files in its folder.
type remoteGit struct{ dir string }

func newRemoteGit(t *testing.T) *remoteGit {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	bin := t.TempDir()
	q := func(name string) string { return "'" + filepath.Join(bin, name) + "'" }
	script := "#!/bin/sh\ncase \" $* \" in\n" +
		"*\" fetch \"*)\n  echo fetch >> " + q("log") + "\n" +
		"  [ -e " + q("delay") + " ] && sleep \"$(cat " + q("delay") + ")\"\n" +
		"  [ -e " + q("fail") + " ] && { echo 'fatal: remote unreachable' >&2; exit 128; }\n" +
		"  [ -e " + q("skip") + " ] && exit 0;;\n" +
		"*\" ls-remote \"*)\n  echo ls-remote >> " + q("log") + "\n" +
		"  echo \"$GIT_DIR $PWD $*\" >> " + q("listings") + "\n" +
		"  [ -e " + q("faillist") + " ] && { echo 'fatal: remote unreachable' >&2; exit 128; }\n" +
		"  [ -e " + q("hang") + " ] && exec sleep 600;;\n" +
		"esac\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &remoteGit{dir: bin}
}

// set writes (or with on false removes) one of the wrapper's switches.
func (g *remoteGit) set(t *testing.T, name, content string, on bool) {
	t.Helper()
	p := filepath.Join(g.dir, name)
	if !on {
		_ = os.Remove(p)
		return
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// count is how many fetches or listings (kind "fetch" or "ls-remote") ran since the last reset.
func (g *remoteGit) count(kind string) int {
	b, _ := os.ReadFile(filepath.Join(g.dir, "log"))
	n := 0
	for ln := range strings.SplitSeq(string(b), "\n") {
		if ln == kind {
			n++
		}
	}
	return n
}

// listings is one line per ls-remote that ran: its GIT_DIR, its folder and its arguments.
func (g *remoteGit) listings(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(g.dir, "listings"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// ownCommit adds a commit no other worktree has (worktrees made in the same second share their first commit).
func ownCommit(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "own.txt"), dir+"\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-q", "-m", "own")
}

func (g *remoteGit) reset() { _ = os.Remove(filepath.Join(g.dir, "log")) }

// ADR-0107 decision 9: removals of one repository that arrive together share one fetch, and every safety refusal
// still holds for the ones among them that are not safe to remove.
func TestRemoveWorktreeBatchSharesOneFetch(t *testing.T) {
	g := newRemoteGit(t)
	e := newRmEnv(t)
	const pushed = 6
	var names []string
	for i := range pushed {
		e.worktree(t, "spaceman/b"+string(rune('a'+i)), true)
		names = append(names, "spaceman-b"+string(rune('a'+i)))
	}
	local := e.worktree(t, "spaceman/local", false)
	ownCommit(t, local)
	dirty := e.worktree(t, "spaceman/dirty", true)
	writeFile(t, filepath.Join(dirty, "README.md"), "changed\n")
	names = append(names, "spaceman-local", "spaceman-dirty")

	g.reset()
	g.set(t, "delay", "0.5", true) // every removal arrives while the first fetch runs
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Go(func() { _, errs[i] = e.remove(n) })
	}
	wg.Wait()

	for i := range pushed {
		if errs[i] != nil {
			t.Errorf("%s: %v", names[i], errs[i])
		}
		if _, err := os.Lstat(filepath.Join(e.space, "worktrees", names[i])); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", names[i], err)
		}
	}
	wantRefused(t, errs[pushed], RefuseUnpushed)
	mustExist(t, filepath.Join(local, "work.txt"))
	wantRefused(t, errs[pushed+1], RefuseDirty)
	mustExist(t, filepath.Join(dirty, "README.md"))
	if n := g.count("fetch"); n != 1 {
		t.Fatalf("%d removals ran %d fetches, want 1", len(names), n)
	}
	if n := g.count("ls-remote"); n < 1 || n >= len(names) {
		t.Fatalf("%d removals ran %d listings, want them shared", len(names), n)
	}
	if list := gitRun(t, e.repo, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 3 {
		t.Fatalf("git lists other worktrees than the main one and the two refused:\n%s", list)
	}
}

// ADR-0107 decision 9: a fetch counts for later removals of the repository only within removalFetchFresh; after it the
// next removal fetches again. Every removal lists the remote's branches itself.
func TestRemoveWorktreeStaleFetchIsRedone(t *testing.T) {
	g := newRemoteGit(t)
	e := newRmEnv(t)
	clk := clock.NewFake(time.Now())
	e.a.o.Clock = clk
	for _, b := range []string{"spaceman/s1", "spaceman/s2", "spaceman/s3"} {
		e.worktree(t, b, true)
	}
	g.reset()
	if _, err := e.remove("spaceman-s1"); err != nil {
		t.Fatal(err)
	}
	clk.Advance(removalFetchFresh / 2)
	if _, err := e.remove("spaceman-s2"); err != nil {
		t.Fatal(err)
	}
	if f, l := g.count("fetch"), g.count("ls-remote"); f != 1 || l != 2 {
		t.Fatalf("within the window: %d fetches and %d listings, want 1 and 2", f, l)
	}
	clk.Advance(removalFetchFresh/2 + time.Second)
	if _, err := e.remove("spaceman-s3"); err != nil {
		t.Fatal(err)
	}
	if f := g.count("fetch"); f != 2 {
		t.Fatalf("after the window: %d fetches, want 2", f)
	}
}

// ADR-0107 decision 9: a shared fetch never vouches for work. Within its window a removal still refuses work the
// remote's own fresh listing does not have (never pushed, or its branch deleted after the fetch), fetches again for a
// commit pushed after the fetch, and fails closed when that fetch fails or still does not bring the commit. A failed
// fetch is never shared with a later removal.
func TestRemoveWorktreeSharedFetchFailsClosed(t *testing.T) {
	g := newRemoteGit(t)
	e := newRmEnv(t)
	e.a.o.Clock = clock.NewFake(time.Now()) // the clock never moves: every fetch stays fresh
	e.worktree(t, "spaceman/first", true)
	local := e.worktree(t, "spaceman/local", false)
	ownCommit(t, local)
	gone := e.worktree(t, "spaceman/gone", false)
	ownCommit(t, gone)
	gitRun(t, gone, "push", "-q", "origin", "spaceman/gone")
	late := e.worktree(t, "spaceman/late", false)
	ownCommit(t, late)
	for _, b := range []string{"spaceman/p1", "spaceman/p2", "spaceman/p3"} {
		e.worktree(t, b, true)
	}
	g.reset()
	if _, err := e.remove("spaceman-first"); err != nil {
		t.Fatal(err)
	}

	// Never pushed.
	_, err := e.remove("spaceman-local")
	wantRefused(t, err, RefuseUnpushed)
	mustExist(t, filepath.Join(local, "work.txt"))

	// Deleted on the remote after the shared fetch: the listing is the removal's own, so the branch no longer counts.
	gitRun(t, e.seed, "push", "-q", "origin", "--delete", "spaceman/gone")
	_, err = e.remove("spaceman-gone")
	wantRefused(t, err, RefuseUnpushed)
	mustExist(t, filepath.Join(gone, "work.txt"))

	// The worktree's own branch pushed after the shared fetch: the remote lists its HEAD, which the repository has.
	gitRun(t, late, "push", "-q", "origin", "spaceman/late")
	if _, err := e.remove("spaceman-late"); err != nil {
		t.Fatal(err)
	}
	if f := g.count("fetch"); f != 1 {
		t.Fatalf("%d fetches so far, want 1", f)
	}

	// Another branch pushed after the shared fetch names a commit the repository lacks.
	pushNew := func(branch string) string {
		gitRun(t, e.seed, "checkout", "-q", "-b", branch, "origin/main")
		writeFile(t, filepath.Join(e.seed, branch+".txt"), "new\n")
		gitRun(t, e.seed, "add", ".")
		gitRun(t, e.seed, "commit", "-q", "-m", branch)
		gitRun(t, e.seed, "push", "-q", "origin", branch)
		return gitRun(t, e.seed, "rev-parse", "HEAD")
	}
	// The fetch again fails: refused.
	pushNew("other1")
	g.set(t, "fail", "", true)
	_, err = e.remove("spaceman-p1")
	wantRefused(t, err, RefuseFetch)
	mustExist(t, filepath.Join(e.space, "worktrees", "spaceman-p1"))
	g.set(t, "fail", "", false)

	// The fetch again succeeds but does not bring the commit: the history check fails closed on it.
	g.set(t, "skip", "", true)
	_, err = e.remove("spaceman-p1")
	wantRefused(t, err, RefuseGit)
	mustExist(t, filepath.Join(e.space, "worktrees", "spaceman-p1"))
	g.set(t, "skip", "", false)

	// The fetch again brings it: removed.
	before := g.count("fetch")
	tip := pushNew("other2")
	if _, err := e.remove("spaceman-p1"); err != nil {
		t.Fatal(err)
	}
	if f := g.count("fetch"); f != before+1 {
		t.Fatalf("a commit pushed after the fetch: %d fetches, want %d", f, before+1)
	}
	if got := gitRun(t, e.repo, "rev-parse", "refs/remotes/origin/other2"); got != tip {
		t.Fatalf("the second fetch did not bring the new branch: %s", got)
	}

	// A failed fetch is not shared: the next removal fetches itself.
	e.a.o.Clock = clock.NewFake(time.Now().Add(time.Hour)) // past the last good fetch's window
	g.set(t, "fail", "", true)
	_, err = e.remove("spaceman-p2")
	wantRefused(t, err, RefuseFetch)
	g.set(t, "fail", "", false)
	before = g.count("fetch")
	if _, err := e.remove("spaceman-p2"); err != nil {
		t.Fatal(err)
	}
	if f := g.count("fetch"); f != before+1 {
		t.Fatalf("after a failed fetch: %d fetches, want %d", f, before+1)
	}
}

// remoteFlight: a removal whose context ends while it waits for a shared call returns its context's error; the call
// goes on for the others.
func TestRemoteFlightWaiterContextEnds(t *testing.T) {
	a := &Agent{o: Options{Clock: clock.System{}}}
	var f remoteFlight
	release := make(chan struct{})
	started := make(chan struct{})
	go func() {
		_, _ = f.do(context.Background(), a, func(*remoteCall) bool { return true }, func(context.Context) ([]string, error) {
			close(started)
			<-release
			return []string{"x"}, nil
		})
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.do(ctx, a, func(*remoteCall) bool { return true }, nil); err == nil {
		t.Fatal("a cancelled waiter got a result")
	}
	close(release)
	c, err := f.do(context.Background(), a, func(*remoteCall) bool { return true }, nil)
	if err != nil || len(c.tips) != 1 {
		t.Fatalf("the call did not finish for the others: %v %v", c, err)
	}
}

// ADR-0107 decision 9: removals waiting on one shared fetch that fails are each refused as fetch_failed, none is
// removed, and the failure is not kept for a later removal.
func TestRemoveWorktreeSharedFetchFailureRefusesEveryWaiter(t *testing.T) {
	g := newRemoteGit(t)
	e := newRmEnv(t)
	const n = 4
	dirs := make([]string, n)
	names := make([]string, n)
	for i := range n {
		names[i] = "spaceman-w" + string(rune('a'+i))
		dirs[i] = e.worktree(t, "spaceman/w"+string(rune('a'+i)), true)
	}
	g.reset()
	g.set(t, "delay", "0.5", true) // every removal arrives while the one fetch runs
	g.set(t, "fail", "", true)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { _, errs[i] = e.remove(names[i]) })
	}
	wg.Wait()
	for i := range n {
		wantRefused(t, errs[i], RefuseFetch)
		mustExist(t, filepath.Join(dirs[i], "work.txt"))
	}
	if f := g.count("fetch"); f != 1 {
		t.Fatalf("%d removals ran %d fetches, want 1", n, f)
	}

	// The failure is not shared with a later removal: once the remote is back, it fetches again and succeeds.
	g.set(t, "fail", "", false)
	g.set(t, "delay", "", false)
	if _, err := e.remove(names[0]); err != nil {
		t.Fatalf("after the remote came back: %v", err)
	}
	if f := g.count("fetch"); f != 2 {
		t.Fatalf("%d fetches, want 2", f)
	}
}

// ADR-0107 decision 9: the last re-check, the git worktree remove and the prune run one at a time per repository, though
// the removals reach that step together; and the removal happens inside the serial section.
func TestRemoveWorktreeSerialHookRunsOneAtATime(t *testing.T) {
	newRemoteGit(t)
	e := newRmEnv(t)
	const n = 5
	names := make([]string, n)
	dirs := make([]string, n)
	for i := range n {
		names[i] = "spaceman-s" + string(rune('a'+i))
		dirs[i] = e.worktree(t, "spaceman/s"+string(rune('a'+i)), true)
	}
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu       sync.Mutex // the serial section itself
		meta     sync.Mutex // the bookkeeping below
		active   int
		maxSeen  int
		entered  int
		repoDirs = map[string]bool{}
	)
	// Each removal has its own hooks, so the serial section knows which folder its removal is for. The folder must be
	// there when the section is entered and gone when it is left: a removal moved out of the section (before it or after
	// it) fails here.
	var problems []string // guarded by meta
	hooksFor := func(i int) removalHooks {
		return removalHooks{
			fetch: func(ctx context.Context, repoDir string) ([]string, error) {
				return e.a.removalTips(ctx, g, e.spaceID, repoDir, e.src)
			},
			claim: func(context.Context, string) (func(), error) { return func() {}, nil },
			serial: func(repoDir string) func() {
				mu.Lock()
				meta.Lock()
				active++
				entered++
				maxSeen = max(maxSeen, active)
				repoDirs[repoDir] = true
				if _, err := os.Lstat(dirs[i]); err != nil {
					problems = append(problems, names[i]+" is not there when the serial section is entered: "+err.Error())
				}
				meta.Unlock()
				time.Sleep(50 * time.Millisecond) // long enough for the others to pile up at the lock
				return func() {
					meta.Lock()
					if _, err := os.Lstat(dirs[i]); err == nil {
						problems = append(problems, names[i]+" is still there when the serial section is left")
					}
					active--
					meta.Unlock()
					mu.Unlock()
				}
			},
		}
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			_, errs[i] = removeWorktreeSafely(context.Background(), g, worktreeRemoval{Space: e.space, Repo: "repos/api", Name: names[i]}, hooksFor(i))
		})
	}
	wg.Wait()
	for _, p := range problems {
		t.Error(p)
	}
	for i := range n {
		if errs[i] != nil {
			t.Errorf("%s: %v", names[i], errs[i])
		}
		if _, err := os.Lstat(dirs[i]); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", names[i], err)
		}
	}
	if entered != n || maxSeen != 1 {
		t.Fatalf("serial section entered %d times (want %d), at most %d at once (want 1)", entered, n, maxSeen)
	}
	if len(repoDirs) != 1 {
		t.Fatalf("serial hook saw %d repository folders, want 1: %v", len(repoDirs), repoDirs)
	}
	if list := gitRun(t, e.repo, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Fatalf("git still lists worktrees:\n%s", list)
	}
}
