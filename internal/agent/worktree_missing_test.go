package agent

import (
	"context"
	"os"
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

func removeAll(t *testing.T, p string) {
	t.Helper()
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
}
