package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A Git repository inside a work tree is a commit pointer to git: a relocation would carry none of its files. The check
// names it and the export refuses, and git never runs anything its configuration names.
func TestRelocationRefusesNestedRepositories(t *testing.T) {
	ctx := context.Background()
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	space, origin := relocationFixture(t)
	app, wt := filepath.Join(space, "app"), filepath.Join(space, "worktrees", "wt-branch")

	// Unpushed and uncommitted work, and configuration that would run a program.
	tool := filepath.Join(app, "tool")
	gitRun(t, space, "clone", "-q", filepath.Join(origin, "lib.git"), tool)
	writeFile(t, filepath.Join(tool, "work.txt"), "unpushed\n")
	gitRun(t, tool, "add", "work.txt")
	gitRun(t, tool, "commit", "-q", "-m", "unpushed")
	writeFile(t, filepath.Join(tool, "README.md"), "uncommitted\n")
	ran := filepath.Join(t.TempDir(), "ran")
	writeFile(t, filepath.Join(tool, ".git", "info", "attributes"), "* filter=x\n")
	for _, k := range []string{"filter.x.clean", "filter.x.smudge", "core.fsmonitor"} {
		gitRun(t, tool, "config", k, "touch '"+ran+"'; cat")
	}
	// No commit yet, deeper in an untracked folder.
	gitRun(t, space, "init", "-q", filepath.Join(app, "scratch", "deep", "new"))
	writeFile(t, filepath.Join(app, "scratch", "deep", "new", "a"), "a\n")
	// In a folder with tracked files: the files are carried, the history is not.
	writeFile(t, filepath.Join(app, "docs", "d.md"), "d\n")
	gitRun(t, app, "add", "docs/d.md")
	gitRun(t, space, "init", "-q", filepath.Join(app, "docs"))
	// In a linked worktree, with its Git folder elsewhere (a .git file).
	gitRun(t, space, "init", "-q", "--separate-git-dir", filepath.Join(t.TempDir(), "sep"), filepath.Join(wt, "sep"))
	writeFile(t, filepath.Join(wt, "sep", "s"), "s\n")
	// Ignored folders stay behind like every ignored file.
	writeFile(t, filepath.Join(app, ".gitignore"), "/ignored/\n")
	gitRun(t, space, "init", "-q", filepath.Join(app, "ignored"))
	// The repository's own worktree inside its folder is carried as a worktree, not named here.
	gitRun(t, app, "worktree", "add", "-q", "-b", "inside", filepath.Join(app, "inside"), "main")

	want := []string{"app/docs", "app/scratch/deep/new", "app/tool", "worktrees/wt-branch/sep"}
	repos, _, _, errs := g.inspectSpace(ctx, space)
	if len(errs) > 0 || repos[0].Error != "" {
		t.Fatalf("inspect: %v %q", errs, repos[0].Error)
	}
	if !slices.Equal(repos[0].Nested, want) || len(repos[1].Nested) != 0 {
		t.Fatalf("nested %q, %q; want %q", repos[0].Nested, repos[1].Nested, want)
	}

	out := filepath.Join(t.TempDir(), "repo.bundle")
	_, err = g.exportRepo(ctx, space, "app", out)
	if err == nil || !strings.Contains(err.Error(), "app/tool") {
		t.Fatalf("the export must refuse and name the repository: %v", err)
	}
	if _, serr := os.Lstat(out); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("a bundle was written: %v", serr)
	}
	if _, serr := os.Lstat(ran); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("the nested repository's program ran (%v)", serr)
	}

	// Moved out, each is a repository of the space folder (or gone), and the export goes through.
	if err := os.Rename(tool, filepath.Join(space, "tool")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(app, "scratch"), filepath.Join(app, "docs", ".git"), filepath.Join(wt, "sep")} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.exportRepo(ctx, space, "app", out); err != nil {
		t.Fatal(err)
	}
}
