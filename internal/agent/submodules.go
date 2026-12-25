package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The node never runs git inside a submodule (memory.NoSubmodules, safeGitOpts): a submodule is a repository of its own,
// with a configuration the node does not check. So the node can't say what a checked out submodule holds, and whatever
// decides that a work tree may be removed or carried elsewhere refuses it instead (submodules).

// submoduleError says why a work tree's submodules keep it from being judged clean.
type submoduleError struct{ reason string }

func (e *submoduleError) Error() string { return e.reason }

// submoduleUnknown ends every submoduleError: why, and the way out (the user guide, "Submodules").
const submoduleUnknown = ": SpaceMan does not look inside submodules, so their changes and unpushed commits are not known." +
	" To go on, push all of their work, run \"git submodule deinit --all\" in this checkout, move away any files still" +
	" at their paths, then delete the \"modules\" folder in this checkout's own Git folder (\"git rev-parse --git-dir\");" +
	" deinit alone is not enough"

// gitlinkMode is the mode of a submodule's entry in a tree or an index.
const gitlinkMode = "160000"

// submodules returns a *submoduleError when the work tree at dir has anything at the path of a submodule (of its index
// or of HEAD), or keeps a submodule's repository in its git folder (also after "git submodule deinit" or "git rm"):
// either can hold work that exists nowhere else. It reads only the work tree's own index, HEAD and folders.
func (g *projectGit) submodules(ctx context.Context, dir string) error {
	staged, err := strictGit(ctx, g, dir, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	var paths []string
	for e := range strings.SplitSeq(staged, "\x00") {
		if meta, p, ok := strings.Cut(e, "\t"); ok && strings.HasPrefix(meta, gitlinkMode+" ") {
			paths = append(paths, p)
		}
	}
	// A submodule taken out of the index is still one of HEAD, and its folder may still be there.
	changed, err := strictGit(ctx, g, dir, "diff-index", "--cached", "--no-renames", "-z", "HEAD", "--")
	if err != nil {
		if _, herr := strictGit(ctx, g, dir, "rev-parse", "--verify", "--quiet", "HEAD"); herr == nil {
			return err
		}
		changed = "" // no commit yet: the index is all there is
	}
	// Records are ":<mode in HEAD> <mode in the index> ..." and the path, each ended by NUL.
	fields := strings.Split(changed, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		if strings.HasPrefix(fields[i], ":"+gitlinkMode+" ") {
			paths = append(paths, fields[i+1])
		}
	}
	for _, p := range paths {
		if !nothingAt(filepath.Join(dir, filepath.FromSlash(p))) {
			return &submoduleError{"submodule " + truncateStr(p, 100) + " is checked out or has files" + submoduleUnknown}
		}
	}
	gitDir, err := strictGit(ctx, g, dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	if !nothingAt(filepath.Join(strings.TrimRight(gitDir, "\n"), "modules")) {
		return &submoduleError{"the git folder keeps a submodule's repository (modules)" + submoduleUnknown}
	}
	return nil
}

// goneSubmodules refuses a repository whose worktree folder is gone but whose git folder still keeps a submodule's
// repository: it can hold commits that exist nowhere else. git lists such a worktree as prunable, and the listing skips
// it, so submodules() never sees it. A worktree whose folder is there is judged by submodules() when it is checked. The
// way out differs from submoduleUnknown's, which needs the folder.
func (g *projectGit) goneSubmodules(ctx context.Context, dir string) error {
	common, err := strictGit(ctx, g, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	adms := filepath.Join(strings.TrimRight(common, "\n"), "worktrees")
	entries, err := os.ReadDir(adms)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &submoduleError{"the repository's worktree folders can't be read, so SpaceMan can't tell whether they keep a submodule's repository"}
	}
	for _, e := range entries {
		adm := filepath.Join(adms, e.Name())
		kept := filepath.Join(adm, "modules")
		if nothingAt(kept) {
			continue
		}
		// The entry's gitdir file names the .git file in the worktree's folder.
		link, err := readGitLink(filepath.Join(adm, "gitdir"))
		if err == nil {
			if !filepath.IsAbs(link) {
				link = filepath.Join(adm, link)
			}
			_, err = os.Lstat(link)
		}
		switch {
		case err == nil:
			continue // its folder is there: submodules() judges it
		case !errors.Is(err, fs.ErrNotExist):
			return &submoduleError{"git's entry " + adm + " keeps a submodule's repository (modules), and SpaceMan can't tell whether its worktree folder is there"}
		}
		// Without a gitdir file there is no folder to name, and "git worktree remove" has nothing to go by.
		folder, remove := "of git's entry "+adm, "delete that entry's folder"
		if link != "" {
			folder = filepath.Dir(link)
			remove = "run \"git worktree remove " + folder + "\" in the repository (\"git worktree unlock\" first if it is locked)"
		}
		return &submoduleError{"the worktree folder " + folder + " is gone, but git keeps a submodule's repository for it in " + kept +
			", which may hold commits that exist nowhere else. Move the folder back if it was only moved. Otherwise copy what you need" +
			" from there (\"git --git-dir=<that submodule's folder under modules> --work-tree=. bundle create <file> --all\"), then " + remove}
	}
	return nil
}
