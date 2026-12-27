package agent

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A deleted worktree's detached commit is named also when the refs are in the reftable format, where the entry's HEAD
// file says nothing.
func TestRelocationNamesDeletedWorktreeCommitsWithReftable(t *testing.T) {
	e := newNestedEnv(t)
	gitRun(t, e.app, "refs", "migrate", "--ref-format=reftable")
	wt, onBranch := filepath.Join(e.space, "worktrees", "gone"), filepath.Join(e.space, "worktrees", "onbranch")
	gitRun(t, e.app, "worktree", "add", "-q", "-b", "onbranch", onBranch)
	gitRun(t, e.app, "worktree", "add", "-q", "--detach", wt)
	writeFile(t, filepath.Join(wt, "x"), "x\n")
	head := e.commit(t, wt)
	removeAll(t, wt)
	removeAll(t, onBranch)
	rc, _ := e.check(t)
	for _, want := range []string{shellQuote(wt), "1 commit(s) that are on no branch", "branch <name> " + head} {
		if !strings.Contains(rc.Error, want) {
			t.Fatalf("want %q: %q", want, rc.Error)
		}
	}
	if strings.Contains(rc.Error, "onbranch") {
		t.Fatalf("a branch holds it: %q", rc.Error)
	}
	gitRun(t, e.app, "branch", "kept", head)
	e.passes(t)
}

// Changes that only the index of a deleted worktree has block the relocation, with a way to keep them that works.
func TestRelocationNamesDeletedWorktreeStagedChanges(t *testing.T) {
	for name, add := range map[string][]string{"branch": {"-b", "gone"}, "detached": {"--detach"}} {
		t.Run(name, func(t *testing.T) {
			e := newNestedEnv(t)
			wt := filepath.Join(e.space, "worktrees", "gone")
			gitRun(t, e.app, append(append([]string{"worktree", "add", "-q"}, add...), wt)...)
			writeFile(t, filepath.Join(wt, "staged"), "staged\n")
			gitRun(t, wt, "add", "staged")
			adm := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
			removeAll(t, wt)
			rc, _ := e.check(t)
			for _, want := range []string{shellQuote(wt), "has staged changes, e.g. staged", "gitdir: " + adm, "checkout-index -a"} {
				if !strings.Contains(rc.Error, want) {
					t.Fatalf("want %q: %q", want, rc.Error)
				}
			}
			if err := e.export(t); err == nil || !strings.Contains(err.Error(), "staged changes") {
				t.Fatalf("the export must refuse: %v", err)
			}
			// As the reason says.
			writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+adm+"\n")
			gitRun(t, wt, "checkout-index", "-a")
			if got := readFile(t, filepath.Join(wt, "staged")); got != "staged\n" {
				t.Fatalf("staged file: %q", got)
			}
			e.passes(t)
			removeAll(t, wt)
			gitRun(t, e.app, "worktree", "remove", wt)
			e.passes(t)
		})
	}
}

// A worktree of another repository inside an ignored folder is carried with its repository and is not noted, and a
// repository that is all a folder holds is named once.
func TestRelocationIgnoredRepositoriesOnce(t *testing.T) {
	e := newNestedEnv(t)
	writeFile(t, filepath.Join(e.app, ".gitignore"), "/deps/\nbuild/\n")
	e.commit(t, e.app)
	gitRun(t, e.app, "push", "-q")
	lib := filepath.Join(e.space, "lib")
	gitRun(t, lib, "worktree", "add", "-q", "-b", "inside", filepath.Join(e.app, "deps", "inside"))
	gitRun(t, e.space, "init", "-q", filepath.Join(e.app, "only", "build"))
	repos, _, _, errs := e.g.inspectSpace(context.Background(), e.space)
	for _, r := range repos {
		if r.Path == "app" && !slices.Equal(r.IgnoredRepos, []string{"app/only/build"}) {
			t.Fatalf("ignored %q", r.IgnoredRepos)
		}
	}
	if len(repos) != 2 || len(errs) != 0 {
		t.Fatalf("%+v %v", repos, errs)
	}
}
