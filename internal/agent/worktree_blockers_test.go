package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// goneEntry makes a repository with the worktree worktrees/wt of a branch, whose folder is then deleted, and returns
// git's entry for it. arrange runs in the worktree before that.
func goneEntry(t *testing.T, arrange func(wt string)) (e *nestedEnv, wt, adm string) {
	t.Helper()
	e = newNestedEnv(t)
	wt = filepath.Join(e.space, "worktrees", "wt")
	gitRun(t, e.app, "worktree", "add", "-q", "-b", "wt", wt)
	adm = gitRun(t, wt, "rev-parse", "--absolute-git-dir")
	if arrange != nil {
		arrange(wt)
	}
	removeAll(t, wt)
	return e, wt, adm
}

// Each thing that keeps the entry of a gone worktree is named, and the settings of a sparse checkout keep nothing.
func TestGoneWorktreeEntryBlockers(t *testing.T) {
	for name, tc := range map[string]struct {
		arrange func(t *testing.T, wt, adm string)
		want    string // "": the entry is dropped
	}{
		"index.lock": {arrange: func(t *testing.T, _, adm string) { writeFile(t, filepath.Join(adm, "index.lock"), "") },
			want: "delete '"},
		"split index": {arrange: func(t *testing.T, wt, _ string) { gitRun(t, wt, "update-index", "--split-index") },
			want: "split index"},
		"sparse checkout": {arrange: func(t *testing.T, wt, _ string) { gitRun(t, wt, "sparse-checkout", "set", "docs") }},
		"other worktree settings": {arrange: func(t *testing.T, wt, _ string) {
			gitRun(t, wt, "config", "extensions.worktreeConfig", "true")
			gitRun(t, wt, "config", "--worktree", "core.hooksPath", "x")
		}, want: "config.worktree sets core.hookspath"},
		"more in info": {arrange: func(t *testing.T, _, adm string) { writeFile(t, filepath.Join(adm, "info", "notes"), "n") },
			want: "info folder holds more"},
	} {
		t.Run(name, func(t *testing.T) {
			e, _, adm := goneEntry(t, func(wt string) {
				tc.arrange(t, wt, gitRun(t, wt, "rev-parse", "--absolute-git-dir"))
			})
			_, err := dropGoneWorktree(context.Background(), e.g, e.space, "app", "wt")
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if _, serr := os.Lstat(adm); serr == nil {
					t.Fatal("the entry is still there")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q: %v", tc.want, err)
			}
			if _, serr := os.Lstat(adm); serr != nil {
				t.Fatal("the entry is gone")
			}
		})
	}
}

// One odd .git file in worktrees makes a gone worktree uncertain; the refusal names it.
func TestGoneWorktreeNamesTheOddFolder(t *testing.T) {
	e, _, _ := goneEntry(t, nil)
	writeFile(t, filepath.Join(e.space, "worktrees", "odd", ".git"), "nonsense\n")
	_, err := dropGoneWorktree(context.Background(), e.g, e.space, "app", "wt")
	if err == nil || !strings.Contains(err.Error(), "'worktrees/odd/.git'") {
		t.Fatalf("want the folder named: %v", err)
	}
}

// A worktree's folder with files but no .git file is said to be that, by the launch that wants its branch and by the
// removal, and the files stay.
func TestWorktreeFilesWithoutGitFile(t *testing.T) {
	e := newNestedEnv(t)
	wt := filepath.Join(e.space, "worktrees", "wt")
	gitRun(t, e.app, "worktree", "add", "-q", "-b", "wt", wt)
	removeAll(t, filepath.Join(wt, ".git"))
	_, err := removeWorktreeSafely(context.Background(), e.g, worktreeRemoval{Space: e.space, Repo: "app", Name: "wt"}, removalHooks{})
	if RefusalCode(err) != RefuseUntracked || !strings.Contains(err.Error(), "files but no .git file") {
		t.Fatalf("removal: %v", err)
	}
	if _, serr := os.Lstat(filepath.Join(wt, "README.md")); serr != nil {
		t.Fatal(serr)
	}
}

// What a validation left when the agent stopped during it is removed at the next start, with git's entry for it, and
// nothing else is.
func TestSweepKBChecks(t *testing.T) {
	e := newNestedEnv(t)
	data := filepath.Dir(e.space)
	repo := filepath.Join(data, "spaces", "s", "kb")
	gitRun(t, data, "clone", "-q", filepath.Join(e.origin, "app.git"), repo)
	tree := filepath.Join(data, kbCheckPrefix+"1", "tree")
	gitRun(t, repo, "worktree", "add", "-q", "--detach", tree)
	away := filepath.Join(data, "away")
	gitRun(t, repo, "worktree", "add", "-q", "--detach", away)
	removeAll(t, away)
	New(nil, Options{DataDir: data}).sweepKBChecks(context.Background())
	if _, err := os.Lstat(filepath.Dir(tree)); err == nil {
		t.Fatal("the folder is still there")
	}
	list := gitRun(t, repo, "worktree", "list", "--porcelain")
	if strings.Contains(list, kbCheckPrefix) || !strings.Contains(list, away) {
		t.Fatalf("entries: %s", list)
	}
}
