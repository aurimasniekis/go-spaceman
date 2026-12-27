package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// conflict leaves the work tree at wt in a merge conflict: docs/c.log, ignored but tracked, is deleted on this side and
// changed on the other, and m is changed on both.
func conflict(t *testing.T, e *nestedEnv, wt string) {
	t.Helper()
	writeFile(t, filepath.Join(wt, "docs", "c.log"), "start\n")
	writeFile(t, filepath.Join(wt, "m"), "start\n")
	gitRun(t, wt, "add", "-f", "docs/c.log", "m")
	e.commit(t, wt)
	here := gitRun(t, wt, "branch", "--show-current")
	gitRun(t, wt, "checkout", "-q", "-b", "theirs")
	writeFile(t, filepath.Join(wt, "docs", "c.log"), "theirs\n")
	writeFile(t, filepath.Join(wt, "m"), "theirs\n")
	e.commit(t, wt)
	gitRun(t, wt, "checkout", "-q", here)
	gitRun(t, wt, "rm", "-q", "docs/c.log")
	writeFile(t, filepath.Join(wt, "m"), "ours\n")
	e.commit(t, wt)
	cmd := exec.Command("git", "-C", wt, "merge", "theirs") //nolint:gosec // a test
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "CONFLICT") {
		t.Fatalf("no conflict: %v %s", err, out)
	}
}

// An ignored file in a merge conflict goes into the snapshot as the work tree has it.
func TestRelocationCarriesIgnoredConflictedFiles(t *testing.T) {
	e := newNestedEnv(t)
	writeFile(t, filepath.Join(e.app, ".gitignore"), "*.log\n")
	e.commit(t, e.app)
	conflict(t, e, e.app)
	writeFile(t, filepath.Join(e.app, "docs", "c.log"), "resolved by hand\n")
	head := gitRun(t, e.app, "rev-parse", "HEAD")
	snap, err := e.g.snapshot(context.Background(), e.app, head)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, e.app, "show", snap+":docs/c.log"); strings.TrimSpace(got) != "resolved by hand" {
		t.Fatalf("docs/c.log: %q", got)
	}
}

// A conflicted file below a folder that a link has replaced is left out, and the snapshot has the link and what it
// holds.
func TestRelocationConflictBelowReplacedFolder(t *testing.T) {
	e := newNestedEnv(t)
	conflict(t, e, e.app)
	if err := os.Rename(filepath.Join(e.app, "docs"), filepath.Join(e.app, "docs2")); err != nil {
		if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(e.app, "docs2", "c.log"), "moved\n")
	if err := os.Symlink("docs2", filepath.Join(e.app, "docs")); err != nil {
		t.Fatal(err)
	}
	snap, err := e.g.snapshot(context.Background(), e.app, gitRun(t, e.app, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, e.app, "ls-tree", snap, "docs"); !strings.HasPrefix(got, "120000 ") {
		t.Fatalf("docs: %q", got)
	}
	if got := gitRun(t, e.app, "show", snap+":docs2/c.log"); strings.TrimSpace(got) != "moved" {
		t.Fatalf("docs2/c.log: %q", got)
	}
}

// The way out for a deleted worktree with a conflict in its index says what checkout-index leaves out, and the command it
// gives writes both files.
func TestRelocationDeletedWorktreeWithConflict(t *testing.T) {
	e := newNestedEnv(t)
	wt := filepath.Join(e.space, "worktrees", "gone")
	gitRun(t, e.app, "worktree", "add", "-q", "-b", "gone", wt)
	conflict(t, e, wt)
	adm := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
	removeAll(t, wt)
	rc, _ := e.check(t)
	for _, want := range []string{"has staged changes", "merge conflict", "checkout-index --stage=all -a"} {
		if !strings.Contains(rc.Error, want) {
			t.Fatalf("want %q: %q", want, rc.Error)
		}
	}
	writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+adm+"\n")
	if out := gitRun(t, wt, "checkout-index", "--stage=all", "-a"); !strings.Contains(out, "docs/c.log") || !strings.Contains(out, "\tm") {
		t.Fatalf("sides: %q", out)
	}
}

// An entry without its gitdir file names no folder. What it holds still blocks, on a branch too, and the reason's commands
// can be run.
func TestRelocationWorktreeEntryWithoutGitdir(t *testing.T) {
	for name, add := range map[string][]string{"branch": {"-b", "gone"}, "detached": {"--detach"}} {
		t.Run(name, func(t *testing.T) {
			e := newNestedEnv(t)
			wt := filepath.Join(e.space, "worktrees", "gone")
			gitRun(t, e.app, append(append([]string{"worktree", "add", "-q"}, add...), wt)...)
			writeFile(t, filepath.Join(wt, "staged"), "staged\n")
			gitRun(t, wt, "add", "staged")
			adm := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
			removeAll(t, wt)
			removeAll(t, filepath.Join(adm, "gitdir"))
			rc, _ := e.check(t)
			for _, want := range []string{"of git's entry " + shellQuote(adm), "has staged changes, e.g. staged", "an empty folder outside the space", "git -C <folder> checkout-index -a",
				"delete the entry's folder " + shellQuote(adm)} {
				if !strings.Contains(rc.Error, want) {
					t.Fatalf("want %q: %q", want, rc.Error)
				}
			}
			folder := t.TempDir()
			writeFile(t, filepath.Join(folder, ".git"), "gitdir: "+adm+"\n")
			gitRun(t, folder, "checkout-index", "-a")
			if got := readFile(t, filepath.Join(folder, "staged")); got != "staged\n" {
				t.Fatalf("staged file: %q", got)
			}
			removeAll(t, adm)
			e.passes(t)
		})
	}
}
