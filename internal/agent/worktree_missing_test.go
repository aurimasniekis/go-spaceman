package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

func (e *rmEnv) launch(branch string) (string, error) {
	return prepareWorktree(context.Background(), e.space, proto.Worktree{Repo: "repos/api", Branch: branch})
}

// A launch on the branch of a worktree whose folder is gone gets a full checkout, not git's stale entry. The entry of
// another worktree that is away stays.
func TestPrepareWorktreeMissingFolder(t *testing.T) {
	for name, gone := range map[string]func(t *testing.T, e *rmEnv, dir string){
		"deleted folder": func(t *testing.T, _ *rmEnv, dir string) { removeAll(t, dir) },
		"deleted worktrees folder, space behind a link": func(t *testing.T, e *rmEnv, _ string) {
			removeAll(t, filepath.Join(e.space, "worktrees"))
			link := filepath.Join(t.TempDir(), "space")
			symlink(t, e.space, link)
			e.space = link
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRmEnv(t)
			away := e.worktree(t, "spaceman/away", false)
			rename(t, away, filepath.Join(e.space, "away"))
			dir := e.worktree(t, "spaceman/gone", false)
			head := gitRun(t, dir, "rev-parse", "HEAD")
			gone(t, e, dir)

			again, err := e.launch("spaceman/gone")
			if err != nil {
				t.Fatal(err)
			}
			mustExist(t, filepath.Join(again, "README.md"))
			mustExist(t, filepath.Join(again, "work.txt"))
			if b, h := gitRun(t, again, "branch", "--show-current"), gitRun(t, again, "rev-parse", "HEAD"); b != "spaceman/gone" || h != head {
				t.Fatalf("checked out %q at %s, want spaceman/gone at %s", b, h, head)
			}
			if st := gitRun(t, again, "status", "--porcelain"); st != "" {
				t.Fatalf("not a full checkout:\n%s", st)
			}
			gitRun(t, filepath.Join(e.space, "away"), "rev-parse", "HEAD")
		})
	}
}

// The entry of a gone folder is kept, and the launch fails, when dropping it could lose something.
func TestPrepareWorktreeMissingFolderKeepsTheEntry(t *testing.T) {
	e := newRmEnv(t)
	locked := e.worktree(t, "spaceman/locked", false)
	gitRun(t, e.repo, "worktree", "lock", locked)
	removeAll(t, locked)
	detached := e.worktree(t, "spaceman/detached", false)
	gitRun(t, detached, "checkout", "-q", "--detach")
	gitRun(t, detached, "commit", "-q", "--allow-empty", "-m", "on no branch")
	head := gitRun(t, detached, "rev-parse", "HEAD")
	removeAll(t, detached)
	before := e.entries(t)

	for branch, want := range map[string]string{"spaceman/locked": "locked", "spaceman/detached": head} {
		if _, err := e.launch(branch); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error with %q", branch, err, want)
		}
	}
	if after := e.entries(t); after != before {
		t.Fatalf("git's entries changed:\n%s\nwas:\n%s", after, before)
	}
	// Once a branch holds the commit, the launch goes ahead.
	gitRun(t, e.repo, "branch", "kept", head)
	again, err := e.launch("spaceman/detached")
	if err != nil {
		t.Fatal(err)
	}
	mustExist(t, filepath.Join(again, "work.txt"))
}

// Removing one worktree leaves git's entry of a worktree moved by hand: its index and its detached commit stay usable.
func TestRemoveWorktreeKeepsMovedEntry(t *testing.T) {
	e := newRmEnv(t)
	dir := e.worktree(t, "spaceman/moved", false)
	gitRun(t, dir, "checkout", "-q", "--detach")
	gitRun(t, dir, "commit", "-q", "--allow-empty", "-m", "on no branch")
	head := gitRun(t, dir, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(dir, "staged.txt"), "staged\n")
	gitRun(t, dir, "add", "staged.txt")
	moved := filepath.Join(e.space, "moved")
	rename(t, dir, moved)
	e.worktree(t, "spaceman/pushed", true)

	if _, err := e.remove("spaceman-pushed"); err != nil {
		t.Fatal(err)
	}
	if h := gitRun(t, moved, "rev-parse", "HEAD"); h != head {
		t.Fatalf("HEAD %s, want %s", h, head)
	}
	if st := gitRun(t, moved, "status", "--porcelain"); st != "A  staged.txt" {
		t.Fatalf("the index is gone: %q", st)
	}
}

// tree is every path below dir with its size, to show that nothing in it changed.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		size := fi.Size()
		if d.IsDir() {
			size = 0
		}
		_, err = fmt.Fprintln(&b, p, size)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// gitFails runs a git command that stops at a conflict.
func gitFails(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.test"}, args...)...)
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("git %v did not stop:\n%s", args, out)
	}
}

// A moved folder looks like a deleted one. Whatever only git's entry holds keeps the entry, for a launch and for a
// removal, and both say what it is.
func TestGoneWorktreeKeepsAnEntryThatHoldsSomething(t *testing.T) {
	// conflict commits another content of work.txt on a side branch and on the worktree's own branch.
	conflict := func(t *testing.T, dir string) {
		gitRun(t, dir, "checkout", "-q", "-b", "side")
		writeFile(t, filepath.Join(dir, "work.txt"), "side\n")
		gitRun(t, dir, "commit", "-q", "-am", "side")
		gitRun(t, dir, "checkout", "-q", "spaceman/x")
		writeFile(t, filepath.Join(dir, "work.txt"), "own\n")
		gitRun(t, dir, "commit", "-q", "-am", "own")
	}
	admin := func(e *rmEnv, p ...string) string {
		return filepath.Join(append([]string{e.repo, ".git", "worktrees", "spaceman-x"}, p...)...)
	}
	for name, tc := range map[string]struct {
		to, code, want string
		do             func(t *testing.T, e *rmEnv, dir string)
	}{
		"staged change": {code: RefuseDirty, want: "staged.txt", do: func(t *testing.T, _ *rmEnv, dir string) {
			writeFile(t, filepath.Join(dir, "staged.txt"), "staged\n")
			gitRun(t, dir, "add", "staged.txt")
		}},
		"merge": {code: RefuseDirty, want: "a merge is in progress", do: func(t *testing.T, _ *rmEnv, dir string) {
			conflict(t, dir)
			gitFails(t, dir, "merge", "side")
		}},
		"merge without a change to the index": {code: RefuseDirty, want: "a merge is in progress", do: func(t *testing.T, _ *rmEnv, dir string) {
			conflict(t, dir)
			gitRun(t, dir, "merge", "-q", "--no-commit", "-s", "ours", "side")
		}},
		"rebase": {code: RefuseDirty, want: "a rebase is in progress", do: func(t *testing.T, _ *rmEnv, dir string) {
			conflict(t, dir)
			gitFails(t, dir, "rebase", "side")
		}},
		"cherry-pick": {code: RefuseDirty, want: "a cherry-pick is in progress", do: func(t *testing.T, _ *rmEnv, dir string) {
			conflict(t, dir)
			gitFails(t, dir, "cherry-pick", "side")
		}},
		"revert": {code: RefuseDirty, want: "a revert is in progress", do: func(t *testing.T, _ *rmEnv, dir string) {
			conflict(t, dir)
			gitFails(t, dir, "revert", "--no-edit", "side")
		}},
		"bisect": {code: RefuseDirty, want: "a bisect is in progress", do: func(t *testing.T, _ *rmEnv, dir string) {
			gitRun(t, dir, "bisect", "start")
		}},
		"submodule repository": {code: RefuseDirty, want: "modules", do: func(t *testing.T, e *rmEnv, _ string) {
			if err := os.Mkdir(admin(e, "modules"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		"rebase state with REBASE_HEAD": {code: RefuseDirty, want: "a rebase is in progress", do: func(t *testing.T, e *rmEnv, _ string) {
			if err := os.Mkdir(admin(e, "rebase-merge"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, admin(e, "REBASE_HEAD"), "0000000000000000000000000000000000000000\n")
		}},
		"unknown name": {code: RefuseDirty, want: "FOO_HEAD", do: func(t *testing.T, e *rmEnv, _ string) {
			writeFile(t, admin(e, "FOO_HEAD"), "unknown\n")
		}},
		"reference of its own": {code: RefuseUnpushed, want: "references of its own", do: func(t *testing.T, _ *rmEnv, dir string) {
			gitRun(t, dir, "update-ref", "refs/worktree/kept", "HEAD")
		}},
		"unreadable index": {code: RefuseGit, want: "compare its index", do: func(t *testing.T, e *rmEnv, _ string) {
			writeFile(t, admin(e, "index"), "no index")
		}},
		"renamed in worktrees": {to: "worktrees/renamed", code: RefuseOutside, want: "not certain", do: func(*testing.T, *rmEnv, string) {}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRmEnv(t)
			dir := e.worktree(t, "spaceman/x", true)
			tc.do(t, e, dir)
			if tc.to == "" {
				tc.to = "moved"
			}
			rename(t, dir, filepath.Join(e.space, filepath.FromSlash(tc.to)))
			before := tree(t, admin(e))

			_, err := e.launch("spaceman/x")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "move it back") || !strings.Contains(err.Error(), "git worktree remove refuses while it is there") || strings.Contains(err.Error(), "worktree not removed") {
				t.Errorf("launch: %v, want an error with %q and what to do", err, tc.want)
			}
			_, err = e.remove("spaceman-x")
			wantRefused(t, err, tc.code)
			if after := tree(t, admin(e)); after != before {
				t.Fatalf("git's entry changed:\n%s\nwas:\n%s", after, before)
			}
			if _, err := os.Lstat(dir); err == nil {
				t.Fatal("something was checked out")
			}
			// What the reason names works: moving the folder back, and git's command for this one entry.
			rename(t, filepath.Join(e.space, filepath.FromSlash(tc.to)), dir)
			if _, err := e.launch("spaceman/x"); err != nil {
				t.Fatalf("moved back: %v", err)
			}
			removeAll(t, dir)
			gitRun(t, e.repo, "worktree", "remove", "worktrees/spaceman-x")
		})
	}
}

// A launch into a deleted folder once left an empty folder without a checkout. It is checked out again, and a removal
// clears it. The empty folder stays when the entry does.
func TestEmptyWorktreeFolder(t *testing.T) {
	e := newRmEnv(t)
	empty := func(dir string) {
		removeAll(t, dir)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dir := e.worktree(t, "spaceman/empty", false)
	empty(dir)
	if _, err := e.launch("spaceman/empty"); err != nil {
		t.Fatal(err)
	}
	mustExist(t, filepath.Join(dir, "work.txt"))

	empty(dir)
	if _, err := e.remove("spaceman-empty"); err != nil {
		t.Fatal(err)
	}
	wantRemoved(t, dir)
	if strings.Contains(e.entries(t), "spaceman-empty") {
		t.Fatal("the entry stays")
	}

	// Without an entry (a prune took it) the launch checks out into it too; a removal knows nothing about it.
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := e.remove("spaceman-empty"); err == nil {
		t.Fatal("answered removed while the folder stays")
	}
	if _, err := e.launch("spaceman/empty"); err != nil {
		t.Fatal(err)
	}
	mustExist(t, filepath.Join(dir, "work.txt"))

	writeFile(t, filepath.Join(dir, "staged.txt"), "staged\n")
	gitRun(t, dir, "add", "staged.txt")
	empty(dir)
	if _, err := e.launch("spaceman/empty"); err == nil || !strings.Contains(err.Error(), "staged.txt") {
		t.Fatalf("%v, want an error about staged.txt", err)
	}
	mustExist(t, dir)
}

// A folder that lost its .git file but holds files is never touched.
func TestWorktreeFolderWithoutGitFile(t *testing.T) {
	e := newRmEnv(t)
	dir := e.worktree(t, "spaceman/lost", true)
	if err := os.Remove(filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	before, entries := tree(t, dir), e.entries(t)
	if _, err := e.launch("spaceman/lost"); err == nil || !strings.Contains(err.Error(), "has no .git file") {
		t.Fatalf("%v, want an error about the .git file", err)
	}
	if _, err := e.remove("spaceman-lost"); err == nil {
		t.Fatal("removed")
	}
	if tree(t, dir) != before || e.entries(t) != entries {
		t.Fatal("the folder or its entry changed")
	}
}

// A gone worktree at another folder that git still has on the branch: the launch says so and what to do, without the
// space's own path, and the removal it names frees the branch.
func TestLaunchOnABranchHeldByAGoneWorktree(t *testing.T) {
	e := newRmEnv(t)
	dir := e.worktree(t, "spaceman/a", false)
	gitRun(t, dir, "checkout", "-q", "-b", "spaceman/b")
	held := func(branch string, want ...string) {
		t.Helper()
		_, err := e.launch(branch)
		if err == nil {
			t.Fatalf("%s: launched", branch)
		}
		for _, w := range want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %v, want %q in it", branch, err, w)
			}
		}
		if strings.Contains(err.Error(), e.space) {
			t.Errorf("%s: the error names the space's path: %v", branch, err)
		}
	}
	removeAll(t, filepath.Join(dir, ".git"))
	held("spaceman/b", "worktrees/spaceman-a, which has files but no .git file")
	removeAll(t, dir)
	held("spaceman/b", "folder is gone", "spaceman_worktree_remove with repo repos/api and name spaceman-a")
	if _, err := e.remove("spaceman-a"); err != nil {
		t.Fatal(err)
	}
	again, err := e.launch("spaceman/b")
	if err != nil {
		t.Fatal(err)
	}
	mustExist(t, filepath.Join(again, "work.txt"))

	// Outside worktrees/ the removal can't reach it.
	gitRun(t, e.repo, "worktree", "add", "-q", "-b", "out", filepath.Join(e.space, "out"))
	removeAll(t, filepath.Join(e.space, "out"))
	held("out", "outside worktrees/", "git worktree remove <folder>")

	// A rebase holds its branch with a detached HEAD.
	dir = e.worktree(t, "spaceman/c", false)
	gitRun(t, dir, "checkout", "-q", "-b", "spaceman/d")
	gitFails(t, dir, "rebase", "--exec", "false", "HEAD~1")
	removeAll(t, dir)
	held("spaceman/d", "worktrees/spaceman-c")
	_, err = e.remove("spaceman-c")
	wantRefused(t, err, RefuseDirty)
}

// The entry of a gone worktree stays while a live run is recorded in it.
func TestRemoveGoneWorktreeOfALiveRun(t *testing.T) {
	e := newRmEnv(t)
	dir := e.worktree(t, "spaceman/live", true)
	id := e.liveRun(t, e.spaceID, dir)
	removeAll(t, dir)
	_, err := e.remove("spaceman-live")
	wantRefused(t, err, RefuseLiveRun)
	if !strings.Contains(e.entries(t), "spaceman-live") {
		t.Fatal("the entry is gone")
	}
	e.endRun(t, id)
	if _, err := e.remove("spaceman-live"); err != nil {
		t.Fatal(err)
	}
}

func removeAll(t *testing.T, p string) {
	t.Helper()
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
}

// A rebase whose last commit stopped at a conflict leaves REBASE_HEAD in a worktree's entry when it is finished, with
// nothing in progress: a gone folder's entry holding only that is dropped, for a launch and for a removal.
func TestGoneWorktreeFinishedRebase(t *testing.T) {
	for _, kind := range []string{"launch", "removal"} {
		t.Run(kind, func(t *testing.T) {
			e := newRmEnv(t)
			dir := e.worktree(t, "spaceman/done", true)
			finishRebaseWithConflict(t, dir, "spaceman/done")
			if _, err := os.Stat(filepath.Join(e.repo, ".git", "worktrees", "spaceman-done", "REBASE_HEAD")); os.IsNotExist(err) {
				t.Skip("this git does not leave REBASE_HEAD after a finished rebase")
			}
			removeAll(t, dir)

			if kind == "launch" {
				again, err := e.launch("spaceman/done")
				if err != nil {
					t.Fatal(err)
				}
				mustExist(t, filepath.Join(again, "work.txt"))
				if st := gitRun(t, again, "status", "--porcelain"); st != "" {
					t.Fatalf("not a full checkout:\n%s", st)
				}
				return
			}
			if _, err := e.remove("spaceman-done"); err != nil {
				t.Fatal(err)
			}
			wantRemoved(t, dir)
			if strings.Contains(e.entries(t), "spaceman-done") {
				t.Fatal("the entry stays")
			}
		})
	}
}

// finishRebaseWithConflict rebases branch onto a base that changed the same file, so that the last commit stops at a
// conflict. The conflict is resolved and the rebase continued to its end, as a person would do it.
func finishRebaseWithConflict(t *testing.T, dir, branch string) {
	t.Helper()
	gitRun(t, dir, "checkout", "-q", "-b", "base")
	writeFile(t, filepath.Join(dir, "conflict.txt"), "theirs\n")
	gitRun(t, dir, "add", "conflict.txt")
	gitRun(t, dir, "commit", "-q", "-m", "theirs")
	gitRun(t, dir, "checkout", "-q", branch)
	writeFile(t, filepath.Join(dir, "first.txt"), "first\n")
	gitRun(t, dir, "add", "first.txt")
	gitRun(t, dir, "commit", "-q", "-m", "first")
	writeFile(t, filepath.Join(dir, "conflict.txt"), "mine\n")
	gitRun(t, dir, "add", "conflict.txt")
	gitRun(t, dir, "commit", "-q", "-m", "last")
	gitFails(t, dir, "rebase", "base")
	writeFile(t, filepath.Join(dir, "conflict.txt"), "resolved\n")
	gitRun(t, dir, "add", "conflict.txt")
	gitRun(t, dir, "-c", "core.editor=true", "rebase", "--continue")
}

// A tag that failed leaves TAG_EDITMSG in a worktree's entry with nothing in progress, so a gone folder's entry holding
// only that is dropped, for a launch and for a removal.
func TestGoneWorktreeFailedTagFile(t *testing.T) {
	name := "TAG_EDITMSG"
	t.Run("launch", func(t *testing.T) {
		e := newRmEnv(t)
		dir := e.worktree(t, "spaceman/done", true)
		writeFile(t, filepath.Join(e.repo, ".git", "worktrees", "spaceman-done", name), "left behind\n")
		removeAll(t, dir)

		again, err := e.launch("spaceman/done")
		if err != nil {
			t.Fatal(err)
		}
		mustExist(t, filepath.Join(again, "work.txt"))
		if st := gitRun(t, again, "status", "--porcelain"); st != "" {
			t.Fatalf("not a full checkout:\n%s", st)
		}
	})
	t.Run("removal", func(t *testing.T) {
		e := newRmEnv(t)
		dir := e.worktree(t, "spaceman/done", true)
		writeFile(t, filepath.Join(e.repo, ".git", "worktrees", "spaceman-done", name), "left behind\n")
		removeAll(t, dir)

		if _, err := e.remove("spaceman-done"); err != nil {
			t.Fatal(err)
		}
		wantRemoved(t, dir)
		if strings.Contains(e.entries(t), "spaceman-done") {
			t.Fatal("the entry stays")
		}
	})
}

// The launch error says that an empty folder left in place makes git's "worktree remove" fail, and the command really does
// fail until the folder is deleted.
func TestGoneWorktreeEmptyFolderHint(t *testing.T) {
	e := newRmEnv(t)
	dir := e.worktree(t, "spaceman/x", true)
	writeFile(t, filepath.Join(dir, "staged.txt"), "staged\n")
	gitRun(t, dir, "add", "staged.txt")
	rename(t, dir, filepath.Join(e.space, "moved"))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	_, err := e.launch("spaceman/x")
	if err == nil || !strings.Contains(err.Error(), "delete the empty folder at worktrees/spaceman-x") {
		t.Fatalf("launch: %v, want the empty folder hint", err)
	}
	gitFails(t, e.repo, "worktree", "remove", "worktrees/spaceman-x")
	removeAll(t, dir)
	gitRun(t, e.repo, "worktree", "remove", "worktrees/spaceman-x")
}
