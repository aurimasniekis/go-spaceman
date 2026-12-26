package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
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
	if !holdsNoFile(filepath.Join(strings.TrimRight(gitDir, "\n"), "modules")) {
		return &submoduleError{"the git folder keeps a submodule's repository (modules)" + submoduleUnknown}
	}
	return nil
}

// entryWorktree returns the worktree folder that git's entry adm (a folder in .git/worktrees) names in its gitdir file, or
// "" when it names none, and whether that worktree is really there: the folder's .git is a file that points back at this
// entry. Something else can be at the folder by now: leftover files, a clone, another worktree. Whatever can't be read
// counts as not there, so "not there" is a reason to refuse, never one to drop the entry.
func entryWorktree(adm string) (folder string, there bool) {
	link, err := readGitLink(filepath.Join(adm, "gitdir"))
	if err != nil {
		return "", false
	}
	// Only the line ending is dropped (readGitLink), so a trailing space, tab, \v or \f means "not there". A relative
	// path starts at the entry. The paths are not cleaned before they are used, because ".." after a symbolic link is
	// another folder than the cleaned path says.
	folder, ok := strings.CutSuffix(link, "/.git")
	if !ok || folder == "" || strings.Contains(folder, "\n") { // git's listing can't show a path of several lines
		return "", false
	}
	if !filepath.IsAbs(folder) {
		folder = adm + "/" + folder
	}
	line, err := readGitLink(folder + "/.git")
	back, ok := strings.CutPrefix(line, "gitdir: ")
	if err != nil || !ok {
		return filepath.Clean(folder), false
	}
	if !filepath.IsAbs(back) {
		back = folder + "/" + back
	}
	got, err := os.Stat(back)
	if err != nil {
		return filepath.Clean(folder), false
	}
	want, err := os.Stat(adm)
	return filepath.Clean(folder), err == nil && os.SameFile(got, want)
}

// holdsNoFile reports whether nothing but folders is at path, or nothing at all. Whatever can't be read counts as a file.
func holdsNoFile(path string) bool {
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			err = fs.ErrExist
		}
		return err
	})
	return err == nil || errors.Is(err, fs.ErrNotExist)
}

// shownPath quotes a path for a reason a person may copy into a shell: agents can write the names in it. A character that
// can't be shown becomes "?".
func shownPath(p string) string {
	return shellQuote(strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !strconv.IsPrint(r) {
			return '?'
		}
		return r
	}, p))
}

// goneSubmodules refuses a repository with an entry of a worktree that is not there (entryWorktree) but still keeps a
// submodule's repository: it can hold commits that exist nowhere else, and submodules() never sees it. A worktree that is
// there is judged by submodules() when it is checked. The way out differs from submoduleUnknown's, which needs the
// folder: the kept repositories are moved out of the space, so nothing is deleted.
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
		if fi, err := os.Stat(adm); err == nil && !fi.IsDir() {
			continue // a stray file, which git ignores too
		}
		kept := filepath.Join(adm, "modules")
		if holdsNoFile(kept) {
			continue
		}
		folder, there := entryWorktree(adm)
		if there {
			continue
		}
		why := "git's entry does not say where that worktree is"
		if folder != "" {
			why = "that worktree is not at its folder " + shownPath(folder) + " (it is gone, or something else is there)"
		}
		repair := ""
		if othersInPlace(adm) {
			repair = ", or run \"git worktree repair <its folder>\" in the repository"
		}
		return &submoduleError{"git keeps a submodule's repository of a worktree in " + shownPath(kept) +
			", which may hold commits that exist nowhere else, but " + why +
			". If the worktree was only moved, move it back" + repair + "." +
			" Otherwise move the modules folder out of the space (\"mv " + shownPath(kept) + " <a new folder outside the space>\")." +
			" If the worktree's folder is still there, first copy the files of its submodules elsewhere: after the move git" +
			" can't read them there (\"git submodule deinit --all\" fails), and with --force it deletes the uncommitted ones." +
			" The move deletes nothing: each submodule's repository stays readable there (\"git --git-dir=<that folder>/<submodule> --work-tree=.\")." +
			" A relocation does not carry the gone worktree's own staged changes"}
	}
	return nil
}
