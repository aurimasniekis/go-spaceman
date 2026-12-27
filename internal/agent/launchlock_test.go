package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist/disttest"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// logLines is a slog handler that keeps each record as "message key=value ..." (its own attributes only).
type logLines struct {
	mu    *sync.Mutex
	lines *[]string
}

func newLogLines() logLines { return logLines{mu: &sync.Mutex{}, lines: &[]string{}} }

func (h logLines) Enabled(context.Context, slog.Level) bool { return true }
func (h logLines) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h logLines) WithGroup(string) slog.Handler            { return h }
func (h logLines) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		if a.Key != "waited" {
			fmt.Fprintf(&b, " %s=%s", a.Key, a.Value.String())
		}
		return true
	})
	h.mu.Lock()
	*h.lines = append(*h.lines, b.String())
	h.mu.Unlock()
	return nil
}

func (h logLines) has(s string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range *h.lines {
		if l == s {
			return true
		}
	}
	return false
}

func (h logLines) dump() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(*h.lines, "\n")
}

func shortLaunchWaits(t *testing.T) {
	t.Helper()
	old, oldCh := launchWaitAfter, launchChannelWaitAfter
	launchWaitAfter, launchChannelWaitAfter = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { launchWaitAfter, launchChannelWaitAfter = old, oldCh })
}

// lockEnv is an agent on the in-memory runner whose space has a configured repository api (cloned unless missing).
func lockEnv(t *testing.T, cloned bool) (*Agent, logLines, string, proto.RepoSource) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	_, bare, _ := reposFixture(t)
	dir := t.TempDir()
	a, _ := ccAgent(t, dir, nil, nil)
	logs := newLogLines()
	a.log = slog.New(logs)
	space := a.spaceDir("cc")
	if err := os.MkdirAll(space, 0o700); err != nil {
		t.Fatal(err)
	}
	if cloned {
		gitRun(t, space, "clone", "-q", bare, filepath.Join(space, "api"))
	}
	src := proto.RepoSource{ID: "rep_api", Name: "api", Path: "api", URL: bare, DefaultBranch: "main", ClonePolicy: proto.CloneOnDemand}
	return a, logs, space, src
}

func repoLaunch(a *Agent, runID string, src *proto.RepoSource) {
	p := proto.LaunchPayload{Harness: harness.KindCodex, Kind: "worker", Role: "implementor", InstanceID: "ins_" + runID, Prompt: "hello"}
	if src != nil {
		p.Worktree, p.Repository = &proto.Worktree{Repo: src.Path, Branch: "spaceman/" + runID}, src
	}
	a.launch(context.Background(), proto.Command{CommandID: "cmd_" + runID, Kind: proto.CmdLaunch, SpaceID: ccSpace, RunID: runID, Generation: 1}, p)
}

// goLaunch runs repoLaunch in the background; the result waits for it (failing after 10 s).
func goLaunch(t *testing.T, a *Agent, runID string, src *proto.RepoSource) (wait func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); repoLaunch(a, runID, src) }()
	return func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("the launch of %s did not finish", runID)
		}
	}
}

// slowStatusGit puts a git wrapper first on PATH whose repository status (the sync's: --untracked-files=normal) waits
// until release is called; started is closed once one is waiting.
func slowStatusGit(t *testing.T) (started <-chan struct{}, release func()) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	bin := t.TempDir()
	mark, rel := filepath.Join(bin, "started"), filepath.Join(bin, "release")
	script := "#!/bin/sh\ncase \" $* \" in *\" --untracked-files=normal \"*)\n  : > '" + mark + "'\n  while [ ! -e '" + rel + "' ]; do sleep 0.05; done;;\nesac\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ch := make(chan struct{})
	go func() {
		for {
			if _, err := os.Stat(mark); err == nil {
				close(ch)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	var once sync.Once
	release = func() { once.Do(func() { _ = os.WriteFile(rel, nil, 0o600) }) }
	t.Cleanup(release)
	return ch, release
}

// A launch of an already-cloned repository does not wait for a sync of the space's repositories in progress: the sync
// holds the repository lock across its (here endless) git status, and the launch never needs that lock.
func TestLaunchNotBlockedBySync(t *testing.T) {
	a, _, space, src := lockEnv(t, true)
	started, release := slowStatusGit(t)
	synced := make(chan struct{})
	go func() {
		defer close(synced)
		a.syncRepos(context.Background(), ccSpace, space, proto.ReposSyncPayload{Repositories: []proto.RepoSource{src}, Fetch: []string{src.ID}})
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the sync never reached its status")
	}
	goLaunch(t, a, "run_wt", &src)()
	if r := getRun(t, a, "run_wt"); r.State != proto.RunRunning {
		t.Fatalf("launch during a sync: state %s (%s)", r.State, r.Error)
	}
	if !isRepoDir(filepath.Join(space, "api")) {
		t.Fatal("no repository")
	}
	release()
	<-synced
}

// A launch that has to clone waits for the repository lock without the guard lock (the lock order is guard, then
// repository, and the launch takes the repository lock first and releases it): another launch of the space is not
// blocked meanwhile. The wait is logged, naming the lock and its holder.
func TestLaunchCloneWaitsWithoutGuardLock(t *testing.T) {
	shortLaunchWaits(t)
	a, logs, space, src := lockEnv(t, false)
	unlockRepo := a.lockHeld(a.repoLock(ccSpace), repoKey(ccSpace), "repository sync")
	wait := goLaunch(t, a, "run_clone", &src)
	waitFor(t, "the repository lock wait to be logged", func() bool {
		return logs.has("launch waiting stage=repository lock held_by=repository sync")
	})
	gl := a.guardLock(ccSpace)
	if !gl.TryLock() {
		unlockRepo()
		wait()
		t.Fatal("the guard lock is held while the launch waits for the repository lock")
	}
	gl.Unlock()
	goLaunch(t, a, "run_other", nil)()
	if r := getRun(t, a, "run_other"); r.State != proto.RunRunning {
		t.Fatalf("another launch while the first waited: state %s (%s)", r.State, r.Error)
	}
	unlockRepo()
	wait()
	if r := getRun(t, a, "run_clone"); r.State != proto.RunRunning || !isRepoDir(filepath.Join(space, "api")) {
		t.Fatalf("after the wait: state %s (%s)\n%s", r.State, r.Error, logs.dump())
	}
	if !logs.has("launch wait over stage=repository lock") {
		t.Fatalf("no end of the wait in the log:\n%s", logs.dump())
	}
}

// A launch that finds the repository's .git while a clone of this agent is still writing it waits for the clone (the
// repository lock) instead of using a half-cloned repository.
func TestEnsureRepoWaitsForClone(t *testing.T) {
	shortLaunchWaits(t)
	a, logs, space, src := lockEnv(t, true)
	dir := filepath.Join(space, "api")
	unlockRepo := a.lockHeld(a.repoLock(ccSpace), repoKey(ccSpace), "repository sync")
	cloneDone := make(chan struct{})
	go func() {
		_ = a.whileCloning(dir, func() error { <-cloneDone; return nil })
	}()
	waitFor(t, "the clone mark", func() bool { return a.isCloning(dir) })
	errc := make(chan error, 1)
	go func() { errc <- a.ensureRepo(context.Background(), a.log, "run_x", ccSpace, space, src) }()
	waitFor(t, "the repository lock wait", func() bool { return logs.has("launch waiting stage=repository lock held_by=repository sync") })
	select {
	case err := <-errc:
		t.Fatalf("ensureRepo returned during the clone: %v", err)
	default:
	}
	close(cloneDone)
	unlockRepo()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

// A launch waiting for the space's guard lock logs it once the wait is long, naming the holder, and logs its end.
func TestLaunchGuardLockWaitLogged(t *testing.T) {
	shortLaunchWaits(t)
	a, logs, _, _ := lockEnv(t, false)
	unlock := a.lockHeld(a.guardLock(ccSpace), guardKey(ccSpace), "guard retirement")
	wait := goLaunch(t, a, "run_g", nil)
	waitFor(t, "the guard lock wait to be logged", func() bool {
		return logs.has("launch waiting stage=guard lock held_by=guard retirement")
	})
	unlock()
	wait()
	if r := getRun(t, a, "run_g"); r.State != proto.RunRunning {
		t.Fatalf("state %s (%s)", r.State, r.Error)
	}
	if !logs.has("launch wait over stage=guard lock") {
		t.Fatalf("no end of the wait in the log:\n%s", logs.dump())
	}
}

// A managed launch logs when it begins waiting for the Claude Code download.
func TestLaunchLogsClaudeDownloadWait(t *testing.T) {
	srv := disttest.New(t)
	srv.Add("2.1.7", disttest.StubBinary("2.1.7"))
	srv.SetPointer(dist.ChannelLatest, "2.1.7")
	srv.Hold()
	dir := t.TempDir()
	m := srv.Manager(t, filepath.Join(dir, "cc"), nil)
	a, _ := ccAgent(t, dir, m, nil)
	logs := newLogLines()
	a.log = slog.New(logs)
	done := make(chan struct{})
	go func() { defer close(done); ccLaunch(a, "run_dl") }()
	waitFor(t, "the download wait to be logged", func() bool { return logs.has("launch waiting stage=claude code download version=2.1.7") })
	srv.Release()
	<-done
	if r := getRun(t, a, "run_dl"); r.State != proto.RunRunning {
		t.Fatalf("state %s (%s)", r.State, r.Error)
	}
}

// A sync refreshes the index of a worktree no run uses before its status, so a status that does not take index.lock
// does not hash its files again on every sync (an LFS repository runs its clean filter over each). A worktree a live run
// works in is left alone.
func TestSyncRefreshesIdleWorktreeIndex(t *testing.T) {
	a, _, space, src := lockEnv(t, true)
	repo := filepath.Join(space, "api")
	idle, busy := filepath.Join(space, "worktrees", "idle"), filepath.Join(space, "worktrees", "busy")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "idle", idle, "main")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "busy", busy, "main")
	// The files' stat data no longer matches the indexes (as after a relocation rewrote them); their content does.
	old := time.Now().Add(-time.Hour)
	for _, wt := range []string{idle, busy} {
		if err := os.Chtimes(filepath.Join(wt, "README.md"), old, old); err != nil {
			t.Fatal(err)
		}
		if got := gitRun(t, wt, "diff-files", "--name-only"); got != "README.md" {
			t.Fatalf("%s: stat-dirty %q before the sync", wt, got)
		}
	}
	if err := a.j.insertRun(context.Background(), runRow{RunID: "run_busy", SpaceID: ccSpace, Generation: 1, TerminalName: RunName("run_busy"),
		InstanceID: "ins_busy", Desired: "running", State: proto.RunRunning}); err != nil {
		t.Fatal(err)
	}
	if err := a.recordWorkdir("run_busy", space, busy); err != nil {
		t.Fatal(err)
	}
	rep := a.syncRepos(context.Background(), ccSpace, space, proto.ReposSyncPayload{Repositories: []proto.RepoSource{src}})
	if len(rep.Repositories) != 1 || rep.Repositories[0].Check == nil || len(rep.Repositories[0].Check.Worktrees) != 2 {
		t.Fatalf("report %+v", rep)
	}
	for _, w := range rep.Repositories[0].Check.Worktrees {
		if w.Dirty != 0 || w.Untracked != 0 || w.Error != "" {
			t.Fatalf("worktree %+v", w)
		}
	}
	if got := gitRun(t, idle, "diff-files", "--name-only"); got != "" {
		t.Fatalf("the idle worktree's index was not refreshed: %q", got)
	}
	if got := gitRun(t, busy, "diff-files", "--name-only"); got != "README.md" {
		t.Fatalf("the busy worktree's index was touched: %q", got)
	}
}

// A run that launches into a worktree after the sync started must not get its index refreshed: whether a worktree is
// idle is decided right before its refresh, not when the sync starts.
func TestWorktreeIdleEvaluatedPerWorktree(t *testing.T) {
	a, _, space, _ := lockEnv(t, true)
	wt := filepath.Join(space, "worktrees", "late")
	check := a.worktreeIdle(context.Background(), ccSpace) // taken when the sync starts
	if !check(wt) {
		t.Fatal("no run: the worktree is idle")
	}
	if err := a.j.insertRun(context.Background(), runRow{RunID: "run_late", SpaceID: ccSpace, Generation: 1, TerminalName: RunName("run_late"),
		InstanceID: "ins_late", Desired: "running", State: proto.RunRunning}); err != nil {
		t.Fatal(err)
	}
	if err := a.recordWorkdir("run_late", space, wt); err != nil {
		t.Fatal(err)
	}
	if check(wt) {
		t.Fatal("a run launched into the worktree after the sync started: no refresh")
	}
	if !check(filepath.Join(space, "worktrees", "other")) {
		t.Fatal("a run elsewhere does not block the refresh")
	}
}

// A launching run that has not recorded its work folder yet may be about to work anywhere: no refresh at all.
func TestWorktreeIdleBlockedByLaunchingRunWithoutWorkdir(t *testing.T) {
	a, _, space, _ := lockEnv(t, true)
	if err := a.j.insertRun(context.Background(), runRow{RunID: "run_new", SpaceID: ccSpace, Generation: 1, TerminalName: RunName("run_new"),
		InstanceID: "ins_new", Desired: "running", State: proto.RunRunning}); err != nil {
		t.Fatal(err)
	}
	if a.worktreeIdle(context.Background(), ccSpace)(filepath.Join(space, "worktrees", "any")) {
		t.Fatal("a run without a workdir file must block the refresh")
	}
}

// What can't be read never counts as idle: a run's empty work folder record, or a journal that can't be read.
func TestWorktreeIdleFailsClosed(t *testing.T) {
	a, _, space, _ := lockEnv(t, true)
	wt := filepath.Join(space, "worktrees", "any")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if a.worktreeIdle(cancelled, ccSpace)(wt) {
		t.Fatal("a journal read error must not count as idle")
	}
	if err := a.j.insertRun(context.Background(), runRow{RunID: "run_empty", SpaceID: ccSpace, Generation: 1, TerminalName: RunName("run_empty"),
		InstanceID: "ins_empty", Desired: "running", State: proto.RunRunning}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(a.runDir("run_empty"), workdirFile), "")
	if a.worktreeIdle(context.Background(), ccSpace)(wt) {
		t.Fatal("an empty work folder record must not count as idle")
	}
}
