package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A deleted worktree's commits that are on no branch block the relocation until a branch has them.
func TestRelocationNamesDeletedWorktreeCommits(t *testing.T) {
	e := newNestedEnv(t)
	wt := filepath.Join(e.space, "worktrees", "gone")
	gitRun(t, e.app, "worktree", "add", "-q", "--detach", wt)
	writeFile(t, filepath.Join(wt, "x"), "x\n")
	head := e.commit(t, wt)
	removeAll(t, wt)
	rc, _ := e.check(t)
	for _, want := range []string{shellQuote(wt), "1 commit(s) that are on no branch", "branch <name> " + head} {
		if !strings.Contains(rc.Error, want) {
			t.Fatalf("want %q: %q", want, rc.Error)
		}
	}
	if err := e.export(t); err == nil || !strings.Contains(err.Error(), head) {
		t.Fatalf("the export must refuse and name the commit: %v", err)
	}
	gitRun(t, e.app, "branch", "kept", head)
	e.passes(t)
}

// A deleted worktree with nothing of its own does not block: on a branch, or detached at a commit a branch or tag has.
func TestRelocationDeletedWorktreeWithoutOwnCommits(t *testing.T) {
	e := newNestedEnv(t)
	gitRun(t, e.app, "checkout", "-q", "-b", "gone")
	gitRun(t, e.app, "commit", "-q", "--allow-empty", "-m", "tagged")
	gitRun(t, e.app, "tag", "v1")
	gitRun(t, e.app, "checkout", "-q", "main")
	gitRun(t, e.app, "branch", "-q", "-D", "gone")
	for name, args := range map[string][]string{
		"branch": {"-b", "onbranch"},
		"main":   {"--detach"},
		"tag":    {"--detach"},
	} {
		wt := filepath.Join(e.space, "worktrees", name)
		at := "main"
		if name == "tag" {
			at = "v1"
		}
		gitRun(t, e.app, append(append([]string{"worktree", "add", "-q"}, args...), wt, at)...)
		if name == "branch" {
			writeFile(t, filepath.Join(wt, "x"), "x\n")
			e.commit(t, wt)
		}
		removeAll(t, wt)
	}
	e.passes(t)
}

// Edits that assume-unchanged and skip-worktree hide from git status are counted, named and carried.
func TestRelocationCarriesHiddenEdits(t *testing.T) {
	e := newNestedEnv(t)
	wt := filepath.Join(e.space, "worktrees", "wt")
	gitRun(t, e.app, "worktree", "add", "-q", "-b", "wt", wt)
	for _, f := range []string{"a", "b", "c", "same", "absent"} {
		writeFile(t, filepath.Join(e.app, f), f+"\n")
	}
	e.commit(t, e.app)
	gitRun(t, e.app, "push", "-q")
	gitRun(t, e.app, "update-index", "--assume-unchanged", "a", "same")
	gitRun(t, e.app, "update-index", "--skip-worktree", "b", "c", "absent")
	gitRun(t, e.app, "update-index", "--assume-unchanged", "c")
	for _, f := range []string{"a", "b", "c"} {
		writeFile(t, filepath.Join(e.app, f), "edited "+f+"\n")
	}
	removeAll(t, filepath.Join(e.app, "absent"))
	gitRun(t, wt, "update-index", "--assume-unchanged", "README.md")
	writeFile(t, filepath.Join(wt, "README.md"), "edited in the worktree\n")
	if got := gitRun(t, e.app, "status", "--porcelain", "-uno"); got != "" {
		t.Fatalf("git status shows them: %q", got)
	}
	marks := gitRun(t, e.app, "ls-files", "-v")

	rc := e.passes(t)
	if rc.Dirty != 3 || !slices.Equal(rc.Hidden, []string{"a", "b", "c"}) {
		t.Fatalf("hidden: %d %q", rc.Dirty, rc.Hidden)
	}
	if w := rc.Worktrees[0]; w.Dirty != 1 || !slices.Equal(w.Hidden, []string{"README.md"}) {
		t.Fatalf("worktree: %+v", w)
	}
	if got := gitRun(t, e.app, "ls-files", "-v"); got != marks {
		t.Fatalf("the index was changed: %q, was %q", got, marks)
	}
	dest := e.restored(t, "app")
	for f, want := range map[string]string{"app/a": "edited a\n", "app/b": "edited b\n", "app/c": "edited c\n", "app/same": "same\n",
		"worktrees/wt/README.md": "edited in the worktree\n"} {
		if got := readFile(t, filepath.Join(dest, filepath.FromSlash(f))); got != want {
			t.Fatalf("%s: %q", f, got)
		}
	}
}

// A folder of a work tree that can't be read blocks the relocation by name; git alone only warns and leaves it out.
func TestRelocationNamesUnreadableFolders(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	for name, tc := range map[string]struct {
		tracked, worktree bool
	}{"untracked": {}, "tracked": {tracked: true}, "in a worktree": {worktree: true}} {
		t.Run(name, func(t *testing.T) {
			e := newNestedEnv(t)
			tree := e.app
			if tc.worktree {
				tree = filepath.Join(e.space, "worktrees", "wt")
				gitRun(t, e.app, "worktree", "add", "-q", "-b", "wt", tree)
			}
			dir := filepath.Join(tree, "closed")
			writeFile(t, filepath.Join(dir, "work"), "work\n")
			if tc.tracked {
				e.commit(t, tree)
				gitRun(t, tree, "push", "-q")
			}
			if err := os.Chmod(dir, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // a test folder
			rc, _ := e.check(t)
			why := rc.Error
			if tc.worktree {
				why = rc.Worktrees[0].Error
			}
			if !strings.Contains(why, "can't read "+shellQuote(dir)) {
				t.Fatalf("want the folder named: %q", why)
			}
			if err := e.export(t); err == nil || !strings.Contains(err.Error(), shellQuote(dir)) {
				t.Fatalf("the export must refuse and name it: %v", err)
			}
		})
	}
}

// Repositories inside ignored folders are listed one by one and block nothing.
func TestRelocationListsIgnoredRepositories(t *testing.T) {
	e := newNestedEnv(t)
	writeFile(t, filepath.Join(e.app, ".gitignore"), "/deps/\n/wts/\nbuild/\n")
	e.commit(t, e.app)
	gitRun(t, e.app, "push", "-q")
	e.clone(t, filepath.Join(e.app, "deps", "a"))
	gitRun(t, e.space, "init", "-q", "--bare", filepath.Join(e.app, "deps", "deeper", "bare.git"))
	gitRun(t, e.space, "init", "-q", filepath.Join(e.app, "docs", "build"))
	writeFile(t, filepath.Join(e.app, "deps", "plain", "f"), "f\n")
	gitRun(t, e.app, "worktree", "add", "-q", "-b", "own", filepath.Join(e.app, "wts", "own"))
	rc := e.passes(t)
	if want := []string{"app/deps/a", "app/deps/deeper/bare.git", "app/docs/build"}; !slices.Equal(rc.IgnoredRepos, want) || rc.IgnoredUnsearched {
		t.Fatalf("ignored %q %v; want %q", rc.IgnoredRepos, rc.IgnoredUnsearched, want)
	}
	if os.Getuid() == 0 {
		return
	}
	closed := filepath.Join(e.app, "deps", "plain")
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) }) //nolint:gosec // a test folder
	if rc := e.passes(t); !rc.IgnoredUnsearched {
		t.Fatal("an ignored folder that can't be read must be said")
	}
}

// A worktree renamed by hand inside the space is said to be that, with the command, and not to be outside the space.
func TestRelocationRenamedWorktreeWording(t *testing.T) {
	e := newNestedEnv(t)
	wt := filepath.Join(e.space, "worktrees", "wt")
	gitRun(t, e.app, "worktree", "add", "-q", "-b", "wt", wt)
	if err := os.Rename(wt, wt+"2"); err != nil {
		t.Fatal(err)
	}
	_, errs := e.check(t)
	if len(errs) != 1 || !strings.Contains(errs[0], "renamed without git") || strings.Contains(errs[0], "outside") {
		t.Fatalf("errors %q", errs)
	}
	follow(t, e.space, errs[0], "")
	e.passes(t)

	// A link that leads nowhere is not called a repository outside the space.
	writeFile(t, filepath.Join(e.space, "stray", ".git"), "gitdir: ../gone/.git/worktrees/x\n")
	_, errs = e.check(t)
	if len(errs) != 1 || !strings.Contains(errs[0], "can't follow") || strings.Contains(errs[0], "outside") {
		t.Fatalf("errors %q", errs)
	}
}

// Git may have a worktree at a path through a link to the space folder; a locked one that is gone is still inside it.
func TestRelocationGoneWorktreeThroughLink(t *testing.T) {
	e := newNestedEnv(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(e.space, link); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(link, "wt")
	gitRun(t, e.app, "worktree", "add", "-q", "-b", "wt", wt)
	gitRun(t, e.app, "worktree", "lock", wt)
	adm := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
	writeFile(t, filepath.Join(adm, "gitdir"), wt+"/.git\n")
	removeAll(t, filepath.Join(e.space, "wt"))
	rc := e.g.relocationRepo(context.Background(), link, "app")
	if len(rc.Worktrees) != 1 || rc.Worktrees[0].Path != "wt" || strings.Contains(rc.Worktrees[0].Error, "outside") {
		t.Fatalf("worktrees %+v", rc.Worktrees)
	}
}

// When the repository's status fails, its own worktrees are still its own.
func TestRelocationOwnWorktreesWhenStatusFails(t *testing.T) {
	e := newNestedEnv(t)
	gitRun(t, e.app, "worktree", "add", "-q", "-b", "wt", filepath.Join(e.space, "worktrees", "wt"))
	writeFile(t, filepath.Join(e.app, ".git", "index"), "broken")
	rc, errs := e.check(t)
	if rc.Error == "" || len(errs) != 0 || len(rc.Worktrees) != 1 {
		t.Fatalf("error %q, others %q, worktrees %+v", rc.Error, errs, rc.Worktrees)
	}
	if err := e.export(t); err == nil {
		t.Fatal("the export must refuse")
	}
}
