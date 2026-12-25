package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// pullRequest makes a worktree whose branch was pushed as pull request number and then deleted on the remote: its commits
// are on no branch of the remote, only under the pull request's ref, as a forge leaves them after a squash merge or a
// close. It returns the folder and the pull request's head.
func (e *rmEnv) pullRequest(t *testing.T, branch string, number int64) (dir, head string) {
	t.Helper()
	dir = e.worktree(t, branch, true)
	ownCommit(t, dir)
	gitRun(t, dir, "push", "-q", "origin", branch, "HEAD:"+pullHeadRef(number))
	gitRun(t, e.seed, "push", "-q", "origin", "--delete", branch)
	return dir, gitRun(t, dir, "rev-parse", "HEAD")
}

func wantRemoved(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s is still there: %v", dir, err)
	}
}

// ADR-0107 decision 10: a squash-merged pull request whose branch is gone. The worktree at exactly its head is removed,
// the report says why, and the branch stays.
func TestRemoveWorktreeMergedPullRequest(t *testing.T) {
	e := newRmEnv(t)
	e.grantLease(t)
	dir, head := e.pullRequest(t, "spaceman/squashed", 12)
	// The squash commit on main has the same content and another ID.
	gitRun(t, e.seed, "fetch", "-q", "origin", pullHeadRef(12))
	gitRun(t, e.seed, "merge", "-q", "--squash", "FETCH_HEAD")
	gitRun(t, e.seed, "commit", "-q", "-m", "work (#12)")
	gitRun(t, e.seed, "push", "-q", "origin", "main")

	// Without central's word that it was merged (an older central, no event) it is refused as before.
	if rep := e.report(t, e.wtCmd(t, "spaceman-squashed")); rep.Code != RefuseUnpushed {
		t.Fatalf("without a merged pull request: %+v", rep)
	}
	mustExist(t, dir)

	e.merged = []proto.MergedPull{{Number: 12, Head: head}}
	rep := e.report(t, e.wtCmd(t, "spaceman-squashed"))
	if rep.Result != proto.WorktreeRemovedOK || rep.Head != head || !strings.Contains(rep.Reason, "merged pull request #12") {
		t.Fatalf("report %+v", rep)
	}
	wantRemoved(t, dir)
	if b := gitRun(t, e.repo, "rev-parse", "refs/heads/spaceman/squashed"); b != head {
		t.Fatalf("the branch moved or went: %s", b)
	}
}

// A worktree the usual rule allows needs no pull request and gives no reason.
func TestRemoveWorktreePushedNeedsNoPullRequest(t *testing.T) {
	e := newRmEnv(t)
	dir := e.worktree(t, "spaceman/pushed", true)
	e.merged = []proto.MergedPull{{Number: 1, Head: gitRun(t, dir, "rev-parse", "HEAD")}}
	if out, err := e.remove("spaceman-pushed"); err != nil || out.Allowed != "" {
		t.Fatalf("%+v %v", out, err)
	}
}

// ADR-0107 decision 10: everything but the exact head of a merged pull request of this repository still refuses.
func TestRemoveWorktreeMergedPullRequestRefusals(t *testing.T) {
	e := newRmEnv(t)
	refused := func(name, dir, code string) {
		t.Helper()
		_, err := e.remove(name)
		wantRefused(t, err, code)
		mustExist(t, dir)
	}

	// A commit on top of the merged head, whether central names the merged head or (wrongly) the new one.
	dir, head := e.pullRequest(t, "spaceman/ontop", 1)
	writeFile(t, filepath.Join(dir, "more.txt"), "more\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-q", "-m", "more")
	e.merged = []proto.MergedPull{{Number: 1, Head: head}}
	refused("spaceman-ontop", dir, RefuseUnpushed)
	e.merged = []proto.MergedPull{{Number: 1, Head: gitRun(t, dir, "rev-parse", "HEAD")}}
	refused("spaceman-ontop", dir, RefuseUnpushed)
	// A commit below the merged head is not the head either.
	gitRun(t, dir, "reset", "-q", "--hard", "HEAD~2")
	e.merged = []proto.MergedPull{{Number: 1, Head: head}}
	refused("spaceman-ontop", dir, RefuseUnpushed)

	// Closed without a merge: the remote keeps the pull request's ref all the same, but central names nothing.
	dir, _ = e.pullRequest(t, "spaceman/closed", 2)
	e.merged = nil
	refused("spaceman-closed", dir, RefuseUnpushed)

	// Central names a pull request the configured remote does not have (another repository, a fork): no proof.
	dir = e.worktree(t, "spaceman/elsewhere", false)
	ownCommit(t, dir)
	head = gitRun(t, dir, "rev-parse", "HEAD")
	e.merged = []proto.MergedPull{{Number: 77, Head: head}}
	refused("spaceman-elsewhere", dir, RefuseUnpushed)
	// The same number exists here, for other work.
	e.merged = []proto.MergedPull{{Number: 2, Head: head}}
	refused("spaceman-elsewhere", dir, RefuseUnpushed)
	// Local refs of that name prove nothing: agents can write them.
	gitRun(t, e.repo, "update-ref", pullHeadRef(77), head)
	e.merged = []proto.MergedPull{{Number: 77, Head: head}}
	refused("spaceman-elsewhere", dir, RefuseUnpushed)
}

// A branch that only looks like a pull request's ref never counts: git ls-remote lists it for the same pattern.
func TestMergedPullIgnoresLookalikeBranch(t *testing.T) {
	e := newRmEnv(t)
	dir := e.worktree(t, "spaceman/fake", false)
	head := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, dir, "push", "-q", "origin", "HEAD:refs/heads/"+pullHeadRef(9))
	if ls := gitRun(t, dir, "ls-remote", e.bare, pullHeadRef(9)); !strings.Contains(ls, head) {
		t.Fatalf("setup: the lookalike must be listed: %q", ls)
	}
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := mergedPull(context.Background(), g, e.src, []proto.MergedPull{{Number: 9, Head: head}}, head); err == nil {
		t.Fatalf("pull request %d was accepted", n)
	}
	// (Not a push: git would take the lookalike branch as its target.)
	gitRun(t, e.bare, "update-ref", pullHeadRef(9), head)
	if n, err := mergedPull(context.Background(), g, e.src, []proto.MergedPull{{Number: 9, Head: head}}, head); err != nil || n != 9 {
		t.Fatalf("the real ref: %d %v", n, err)
	}
	// The remote can't be asked: no proof.
	src := e.src
	src.URL = filepath.Join(t.TempDir(), "missing.git")
	if n, err := mergedPull(context.Background(), g, src, []proto.MergedPull{{Number: 9, Head: head}}, head); err == nil || errors.Is(err, errNoMergedPull) {
		t.Fatalf("an unreachable remote: %d %v", n, err)
	}
}

// A pull request recorded with another head is not asked about at all.
func TestMergedPullAsksOnlyForTheHead(t *testing.T) {
	e := newRmEnv(t)
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	other := []proto.MergedPull{{Number: 9, Head: strings.Repeat("ab", 20)}}
	if _, err := mergedPull(context.Background(), g, e.src, other, strings.Repeat("cd", 20)); !errors.Is(err, errNoMergedPull) {
		t.Fatalf("got %v", err)
	}
}

// A remote that does not answer is given up on (the listing's time limit): no proof.
func TestMergedPullGivesUpOnASilentRemote(t *testing.T) {
	wrapper := newRemoteGit(t)
	e := newRmEnv(t)
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	if lsRemoteBudget != 30*time.Second || g.lsRemoteLimit != 0 {
		t.Fatalf("the default limit changed: %s %s", lsRemoteBudget, g.lsRemoteLimit)
	}
	g.lsRemoteLimit = time.Second
	head := gitRun(t, e.repo, "rev-parse", "HEAD")
	wrapper.set(t, "hang", "", true)
	start := time.Now()
	n, err := mergedPull(context.Background(), g, e.src, []proto.MergedPull{{Number: 9, Head: head}}, head)
	if took := time.Since(start); err == nil || errors.Is(err, errNoMergedPull) || took < g.lsRemoteLimit || took > 20*time.Second {
		t.Fatalf("%d %v after %s", n, err, took)
	}
}

// Being merged excuses only the missing branch: changed and untracked files and a live run refuse as ever.
func TestRemoveWorktreeMergedPullRequestKeepsOtherRefusals(t *testing.T) {
	e := newRmEnv(t)
	dir, head := e.pullRequest(t, "spaceman/merged", 3)
	e.merged = []proto.MergedPull{{Number: 3, Head: head}}

	writeFile(t, filepath.Join(dir, "work.txt"), "changed\n")
	_, err := e.remove("spaceman-merged")
	wantRefused(t, err, RefuseDirty)
	gitRun(t, dir, "checkout", "--", "work.txt")

	writeFile(t, filepath.Join(dir, "notes.md"), "mine\n")
	_, err = e.remove("spaceman-merged")
	wantRefused(t, err, RefuseUntracked)
	if err := os.Remove(filepath.Join(dir, "notes.md")); err != nil {
		t.Fatal(err)
	}

	id := e.liveRun(t, e.spaceID, dir)
	_, err = e.remove("spaceman-merged")
	wantRefused(t, err, RefuseLiveRun)
	e.endRun(t, id)

	if _, err := e.remove("spaceman-merged"); err != nil {
		t.Fatal(err)
	}
	wantRemoved(t, dir)
}

// The folder vanishes after the pull request vouched for it and before the last check: it counts as removed, and the
// answer still says why it was allowed.
func TestRemoveWorktreeMergedPullRequestGoneMeanwhile(t *testing.T) {
	g := newRemoteGit(t)
	e := newRmEnv(t)
	dir, head := e.pullRequest(t, "spaceman/vanishes", 4)
	e.merged = []proto.MergedPull{{Number: 4, Head: head}}
	unlock := e.a.runLock("worktree-remove/" + e.spaceID + "/" + e.repo) // holds the removal before its last check
	g.reset()
	type result struct {
		out removedWorktree
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := e.remove("spaceman-vanishes")
		done <- result{out, err}
	}()
	// The branches are listed first, then the pull request's ref: the clean check is over by then.
	for deadline := time.Now().Add(30 * time.Second); g.count("ls-remote") < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			unlock()
			t.Fatal("the pull request's ref was not asked for")
		}
	}
	err := os.RemoveAll(dir)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil || r.out.Path != "worktrees/spaceman-vanishes" || !strings.Contains(r.out.Allowed, "#4") {
		t.Fatalf("%+v %v", r.out, r.err)
	}
}

// A commit made while the node asks the remote, after the worktree was checked, stays: HEAD is read again last.
func TestRemoveWorktreeMergedPullRequestHeadMovesMeanwhile(t *testing.T) {
	g := newRemoteGit(t)
	e := newRmEnv(t)
	dir, head := e.pullRequest(t, "spaceman/moves", 5)
	e.merged = []proto.MergedPull{{Number: 5, Head: head}}
	unlock := e.a.runLock("worktree-remove/" + e.spaceID + "/" + e.repo) // holds the removal before its last check
	g.reset()
	done := make(chan error, 1)
	go func() {
		_, err := e.remove("spaceman-moves")
		done <- err
	}()
	for deadline := time.Now().Add(30 * time.Second); g.count("ls-remote") < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			unlock()
			t.Fatal("the pull request's ref was not asked for")
		}
	}
	gitRun(t, dir, "commit", "-q", "--allow-empty", "-m", "late")
	unlock()
	err := <-done
	wantRefused(t, err, RefuseUnpushed)
	if !strings.Contains(err.Error(), "HEAD moved") {
		t.Fatal(err)
	}
	mustExist(t, dir)
}
