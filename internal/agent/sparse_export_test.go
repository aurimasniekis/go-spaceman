package agent

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// workFiles is what a work tree holds: its files and their contents, without Git's own.
func workFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p) //nolint:gosec // a test folder
		rel, _ := filepath.Rel(dir, p)
		got[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// indexBytes is the index of the work tree at dir as it is on disk.
func indexBytes(t *testing.T, dir string) string {
	t.Helper()
	at := strings.TrimSpace(gitRun(t, dir, "rev-parse", "--path-format=absolute", "--git-path", "index"))
	b, err := os.ReadFile(at) //nolint:gosec // a test folder
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// An export carries what a work tree with a sparse checkout holds: changed and new files outside the patterns, hidden
// edits and staged changes, while the files the checkout leaves out are not taken for deleted. The repository's own index
// stays as it was.
func TestRelocationExportsSparseCheckouts(t *testing.T) {
	for name, c := range map[string]struct {
		set    []string
		config [][2]string
	}{
		"cone":                  {set: []string{"--cone", "docs"}},
		"cone expecting":        {set: []string{"--cone", "docs"}, config: [][2]string{{"sparse.expectFilesOutsideOfPatterns", "true"}}},
		"no cone":               {set: []string{"--no-cone", "/docs/", "/README"}},
		"no cone expecting":     {set: []string{"--no-cone", "/docs/", "/README"}, config: [][2]string{{"sparse.expectFilesOutsideOfPatterns", "true"}}},
		"sparse index":          {set: []string{"--cone", "--sparse-index", "docs"}},
		"split index":           {set: []string{"--cone", "docs"}, config: [][2]string{{"core.splitIndex", "true"}}},
		"split index expecting": {set: []string{"--cone", "docs"}, config: [][2]string{{"core.splitIndex", "true"}, {"sparse.expectFilesOutsideOfPatterns", "true"}}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newNestedEnv(t)
			writeFile(t, filepath.Join(e.app, ".gitignore"), "*.log\n")
			for _, f := range []string{"README", "docs/d", "docs/assumed", "docs/skipped", "out/edited", "out/deleted", "out/untouched",
				"out/staged", "out/gone", "other/untouched"} {
				writeFile(t, filepath.Join(e.app, filepath.FromSlash(f)), f+" at the start\n")
			}
			e.commit(t, e.app)
			gitRun(t, e.app, "push", "-q")
			base := workFiles(t, e.app)
			wt := filepath.Join(e.space, "worktrees", "wt")
			gitRun(t, e.app, "worktree", "add", "-q", "-b", "wt", wt)
			for _, kv := range c.config {
				gitRun(t, e.app, "config", kv[0], kv[1])
			}
			want := map[string]map[string]string{}
			indexes := map[string]string{}
			for _, tree := range []string{e.app, wt} {
				set := c.set
				if tree == wt && set[0] == "--cone" {
					set = append(set[:len(set)-1:len(set)-1], "other") // its own patterns
				}
				gitRun(t, tree, append([]string{"sparse-checkout", "set"}, set...)...)
				w := func(f, s string) { writeFile(t, filepath.Join(tree, filepath.FromSlash(f)), s) }
				w("out/edited", "EDITED\n")
				w("out/new", "NEW\n")
				w("out/staged", "STAGED\n")
				w("out/forced.log", "FORCED\n")
				gitRun(t, tree, "add", "--sparse", "-f", "out/staged", "out/forced.log")
				gitRun(t, tree, "rm", "-q", "--sparse", "--cached", "out/gone")
				w("docs/assumed", "ASSUMED\n")
				gitRun(t, tree, "update-index", "--assume-unchanged", "docs/assumed")
				w("docs/skipped", "SKIPPED\n")
				gitRun(t, tree, "update-index", "--skip-worktree", "docs/skipped")
				// What a full checkout would hold with the same changes.
				full := maps.Clone(base)
				for f, s := range map[string]string{"out/edited": "EDITED\n", "out/new": "NEW\n", "out/staged": "STAGED\n",
					"out/forced.log": "FORCED\n", "docs/assumed": "ASSUMED\n", "docs/skipped": "SKIPPED\n"} {
					full[f] = s
				}
				delete(full, "out/gone")
				// A file written outside the patterns and deleted again is left out by the checkout, as before.
				w("out/deleted", "for a moment\n")
				removeAll(t, filepath.Join(tree, "out", "deleted"))
				if strings.Contains(gitRun(t, tree, "status", "--porcelain"), "out/deleted") {
					delete(full, "out/deleted") // git says it is deleted
				}
				// A deleted file that the checkout has.
				gone := "docs/d"
				if _, err := os.Lstat(filepath.Join(tree, "docs", "d")); err != nil {
					gone = "other/untouched"
				}
				removeAll(t, filepath.Join(tree, filepath.FromSlash(gone)))
				delete(full, gone)
				// A file that is only newer than the index says: a "git status" would write the index to record that.
				for _, f := range []string{"README", "out/untouched"} {
					if at := filepath.Join(tree, filepath.FromSlash(f)); full[f] != "" {
						_ = os.Chtimes(at, time.Unix(1, 0), time.Unix(1, 0))
					}
				}
				want[tree] = full
				indexes[tree] = indexBytes(t, tree)
			}
			g := e.g
			rc := g.relocationRepo(context.Background(), e.space, "app")
			if rc.Error != "" || len(rc.Worktrees) != 1 || rc.Worktrees[0].Error != "" || rc.Dirty == 0 || rc.Worktrees[0].Dirty == 0 {
				t.Fatalf("report %+v", rc)
			}
			bundle := filepath.Join(t.TempDir(), "app.bundle")
			ex, err := g.exportRepo(context.Background(), e.space, "app", bundle)
			if err != nil {
				t.Fatal(err)
			}
			for tree, index := range indexes {
				if indexBytes(t, tree) != index {
					t.Errorf("the index of %s changed", tree)
				}
			}
			dest := t.TempDir()
			ex.Remotes = []proto.GitRemote{}
			ex.Branches = []proto.BranchCheck{}
			if _, err := g.restoreRepo(context.Background(), dest, ex, bundle); err != nil {
				t.Fatal(err)
			}
			for tree, full := range want {
				rel, _ := filepath.Rel(e.space, tree)
				got := workFiles(t, filepath.Join(dest, rel))
				for f, s := range full {
					if got[f] != s {
						t.Errorf("%s: %s is %q, want %q", rel, f, got[f], s)
					}
				}
				for f := range got {
					if _, ok := full[f]; !ok {
						t.Errorf("%s: %s should not be there", rel, f)
					}
				}
			}
		})
	}
}
