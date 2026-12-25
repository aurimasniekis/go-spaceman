package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// A Git repository inside a work tree (not a registered submodule) is not carried by a relocation: "git add" records an
// untracked one as a commit pointer, and no export holds a .git folder. So the check names it and the export refuses
// (ADR-0037). Git never runs inside it: its configuration is not checked.

// nestedRepos returns the folders below the work tree at dir, as slash paths relative to it, that are Git repositories
// among what a snapshot reads (ignored folders are not). skip holds the real paths of the repository's own linked
// worktrees, which are carried on their own.
func (g *projectGit) nestedRepos(ctx context.Context, dir string, skip map[string]bool) ([]string, error) {
	untracked, err := g.run(ctx, dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	staged, err := g.run(ctx, dir, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{".": true}
	var found []string
	check := func(p string) error {
		for ; !seen[p]; p = path.Dir(p) {
			seen[p] = true
			abs := filepath.Join(dir, filepath.FromSlash(p))
			switch _, err := os.Lstat(filepath.Join(abs, ".git")); {
			case err == nil:
				if !skip[realPath(abs)] {
					found = append(found, p)
				}
			case !errors.Is(err, fs.ErrNotExist):
				return err
			}
		}
		return nil
	}
	for e := range strings.SplitSeq(untracked, "\x00") {
		// git lists an untracked repository as its folder, with a trailing slash.
		if p, isDir := strings.CutSuffix(e, "/"); isDir {
			err = check(p)
		} else if e != "" {
			err = check(path.Dir(e))
		}
		if err != nil {
			return nil, err
		}
	}
	for e := range strings.SplitSeq(staged, "\x00") {
		// A tracked file's folders only: what is at a gitlink is a submodule's.
		if meta, p, ok := strings.Cut(e, "\t"); ok && !strings.HasPrefix(meta, "160000 ") {
			if err := check(path.Dir(p)); err != nil {
				return nil, err
			}
		}
	}
	return found, nil
}

// nestedIn lists, relative to the space folder, the nested repositories of the repository at rel and of its worktrees
// inside the space folder (one outside it blocks a relocation anyway).
func (g *projectGit) nestedIn(ctx context.Context, space, rel string, wts []proto.WorktreeCheck) ([]string, error) {
	trees := []string{rel}
	for _, w := range wts {
		if !filepath.IsAbs(w.Path) {
			trees = append(trees, w.Path)
		}
	}
	skip := map[string]bool{}
	for _, t := range trees[1:] {
		skip[realPath(filepath.Join(space, filepath.FromSlash(t)))] = true
	}
	var all []string
	for _, t := range trees {
		found, err := g.nestedRepos(ctx, filepath.Join(space, filepath.FromSlash(t)), skip)
		if err != nil {
			return nil, err
		}
		for _, p := range found {
			all = append(all, path.Join(t, p))
		}
	}
	slices.Sort(all)
	return slices.Compact(all), nil
}
