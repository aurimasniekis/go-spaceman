package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// A Git repository inside a work tree is not carried by a relocation: "git add" records it as a commit pointer, and no
// export holds a .git folder. So the check names it with a way out, and the export refuses (ADR-0037). One that was
// added to the index or committed (a gitlink) is refused as a submodule, with or without a .gitmodules (submodules). Git
// never runs for this inside a nested repository: its configuration is not checked.

// relocationRepo is inspectRepo for a relocation. It also refuses a worktree whose folder holds something else by now, and
// names the nested repositories of the main folder and of the worktrees.
func (g *projectGit) relocationRepo(ctx context.Context, space, rel string) proto.RepoCheck {
	rc := g.inspectRepo(ctx, space, rel)
	own, trees, err := g.ownWorktrees(ctx, space, rel, rc.Worktrees)
	if err == nil {
		rc.Nested, err = g.nestedIn(ctx, space, rel, &rc, own, trees)
	}
	if err != nil && rc.Error == "" {
		rc.Error = "look for nested repositories: " + err.Error()
	}
	return rc
}

// ownWorktrees returns the folders of the repository's own worktrees and their indexes in wts: those git lists (wts) with
// an entry in .git/worktrees whose folder points back at it (entryWorktree). Each entry vouches for one listing, because
// two entries can name one folder. Git also lists a worktree when a clone, or a worktree of another repository, is at
// its folder; it and every other listing without an entry gets an error, which blocks the relocation.
func (g *projectGit) ownWorktrees(ctx context.Context, space, rel string, wts []proto.WorktreeCheck) (own []os.FileInfo, trees []int, err error) {
	if len(wts) == 0 {
		return nil, nil, nil
	}
	repo := filepath.Join(space, filepath.FromSlash(rel))
	common, err := strictGit(ctx, g, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, nil, err
	}
	adms := filepath.Join(strings.TrimRight(common, "\n"), "worktrees")
	entries, err := os.ReadDir(adms)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, errors.New("the repository's worktree entries can't be read")
	}
	type entry struct {
		adm, folder string
		at          os.FileInfo // the folder of a worktree that is there; nil once it vouched for a listing
	}
	var known []entry
	for _, d := range entries {
		e := entry{adm: filepath.Join(adms, d.Name())}
		folder, there := entryWorktree(e.adm)
		if e.folder = folder; there {
			if e.at, err = os.Stat(folder); err != nil {
				e.at = nil
			}
		}
		known = append(known, e)
	}
	var unknown []int
	for i, w := range wts {
		if filepath.IsAbs(w.Path) {
			continue // outside the space folder, which blocks already
		}
		fi, err := os.Stat(filepath.Join(space, filepath.FromSlash(w.Path)))
		k := slices.IndexFunc(known, func(e entry) bool { return err == nil && e.at != nil && os.SameFile(e.at, fi) })
		if k < 0 {
			unknown = append(unknown, i)
			continue
		}
		known[k].at = nil
		known[k].folder = ""
		own, trees = append(own, fi), append(trees, i)
	}
	for _, i := range unknown {
		w := &wts[i]
		abs := filepath.Join(space, filepath.FromSlash(w.Path))
		stale := ""
		for _, e := range known {
			if e.folder != "" && realPath(e.folder) == realPath(abs) {
				stale = e.adm
			}
		}
		w.Dirty, w.Untracked, w.Error = 0, 0, takenWorktree(space, repo, adms, abs, stale, isOwn(own, abs))
	}
	return own, trees, nil
}

// isOwn reports whether the folder at abs is one of own.
func isOwn(own []os.FileInfo, abs string) bool {
	fi, err := os.Stat(abs)
	return err == nil && slices.ContainsFunc(own, func(o os.FileInfo) bool { return os.SameFile(o, fi) })
}

// takenWorktree says why the worktree that git lists at abs can't be carried, and how to go on. stale is git's entry for
// it, if known; other says that another worktree of the repository is at the folder.
func takenWorktree(space, repo, adms, abs, stale string, other bool) string {
	const lost = " A relocation does not carry the old worktree's own staged changes, or a commit of it that is on no branch."
	_, err := os.Lstat(filepath.Join(abs, ".git"))
	if notThere(err) {
		return "git's entry for this worktree is locked, but its folder is gone or is no checkout. If it was moved, move it back." +
			" Otherwise run \"git -C " + shownPath(repo) + " worktree unlock " + shownPath(abs) + "\"." + lost
	}
	if other && stale != "" {
		return "git has two entries for this folder, and it belongs to the other one. Move the old entry out of the space (\"mv " +
			shownPath(stale) + " " + newOutside + "\"); nothing is deleted." + lost
	}
	if other {
		return "git has two entries for this folder, and it belongs to the other one. The old entry is a folder in " + shownPath(adms) +
			" whose gitdir file names this folder; move it out of the space. Nothing is deleted." + lost
	}
	target, err := gitLinkTarget(abs)
	inRepo := err == nil && realPath(filepath.Dir(target)) == realPath(adms)
	if fi, lerr := os.Lstat(filepath.Join(abs, ".git")); lerr == nil && fi.Mode().IsRegular() && (inRepo || errors.Is(err, fs.ErrNotExist)) {
		cmd := "git -C " + shownPath(repo) + " worktree repair"
		if inRepo { // the folder's link is right, so git finds the entry from the folder
			cmd += " " + shownPath(abs)
		}
		return "git's entry for this worktree and the folder's .git file do not name each other, so SpaceMan can't tell what is there." +
			" If it is this worktree, run \"" + cmd + "\". Otherwise move the folder out of the space (\"mv " +
			shownPath(abs) + " " + newOutside + "\"); nothing is deleted." + lost
	}
	return "git has a worktree of " + shownPath(filepath.Base(repo)) + " at this folder, but something else is there now, such as another Git repository. " +
		wayOut(space, abs) + lost
}

// notThere reports an error for a path that does not exist, also because a parent is a file.
func notThere(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

type nestedFound struct {
	path    string // slash path below the work tree
	tracked bool   // the folder has files that the outer repository tracks
}

// nestedRepos returns the folders below the work tree at dir that are Git repositories among what a snapshot reads
// (ignored folders are not), except the repository's own worktrees, which are carried on their own.
func (g *projectGit) nestedRepos(ctx context.Context, dir string, own []os.FileInfo) ([]nestedFound, error) {
	staged, err := g.run(ctx, dir, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, err
	}
	untracked, err := g.run(ctx, dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	var found []nestedFound
	seen := map[string]bool{".": true} // whether the path is a real folder, for every path looked at
	// look reports whether p is a real folder, and records the repositories at it and its parents. The index can name
	// folders that are gone, or are a file or a symbolic link now: nothing below those belongs to the work tree.
	var look func(p string, tracked bool) (bool, error)
	look = func(p string, tracked bool) (bool, error) {
		if isDir, ok := seen[p]; ok {
			return isDir, nil
		}
		seen[p] = false
		if isDir, err := look(path.Dir(p), tracked); err != nil || !isDir {
			return false, err
		}
		abs := filepath.Join(dir, filepath.FromSlash(p))
		fi, err := os.Lstat(abs)
		if notThere(err) || err == nil && !fi.IsDir() {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		seen[p] = true
		_, err = os.Lstat(filepath.Join(abs, ".git"))
		if err == nil && !isOwn(own, abs) {
			found = append(found, nestedFound{p, tracked})
		}
		if err != nil && !notThere(err) {
			return false, err
		}
		return true, nil
	}
	for e := range strings.SplitSeq(staged, "\x00") {
		// The folders of a gitlink too; what is at the gitlink itself is refused by submodules.
		if _, p, ok := strings.Cut(e, "\t"); ok {
			if _, err := look(path.Dir(p), true); err != nil {
				return nil, err
			}
		}
	}
	for e := range strings.SplitSeq(untracked, "\x00") {
		// git lists an untracked repository as its folder, with a trailing slash.
		p, isDir := strings.CutSuffix(e, "/")
		if !isDir {
			p = path.Dir(e)
		}
		if _, err := look(p, false); err != nil {
			return nil, err
		}
	}
	return found, nil
}

// nestedIn lists the nested repositories of the repository at rel and of its own worktrees (trees, indexes in rc's). One
// that can't be searched gets an error, unless it has one.
func (g *projectGit) nestedIn(ctx context.Context, space, rel string, rc *proto.RepoCheck, own []os.FileInfo, trees []int) ([]proto.NestedRepo, error) {
	var all []proto.NestedRepo
	search := func(tree string) error {
		found, err := g.nestedRepos(ctx, filepath.Join(space, filepath.FromSlash(tree)), own)
		for _, f := range found {
			p := path.Join(tree, f.path)
			if slices.ContainsFunc(rc.Worktrees, func(w proto.WorktreeCheck) bool { return w.Path == p }) {
				continue // named by the worktree's own error
			}
			out := wayOut(space, filepath.Join(space, filepath.FromSlash(p)))
			if f.tracked {
				out += " Files in it that " + shownPath(tree) + " tracks then count as deleted there."
			}
			all = append(all, proto.NestedRepo{Path: p, WayOut: out})
		}
		return err
	}
	err := search(rel)
	for _, i := range trees {
		w := &rc.Worktrees[i]
		if werr := search(w.Path); werr != nil && w.Error == "" {
			w.Error = "look for nested repositories: " + werr.Error()
		}
	}
	slices.SortFunc(all, func(a, b proto.NestedRepo) int { return strings.Compare(a.Path, b.Path) })
	return slices.CompactFunc(all, func(a, b proto.NestedRepo) bool { return a.Path == b.Path }), err
}

// The folder a person puts into a printed command.
const (
	newInside  = "<a new folder in the space folder>"
	newOutside = "<a new folder outside the space>"
)

// gitLinkTarget is the Git folder that the .git file or symbolic link in the folder at abs names, with every link resolved.
func gitLinkTarget(abs string) (string, error) {
	git := filepath.Join(abs, ".git")
	fi, err := os.Lstat(git)
	if err != nil {
		return "", err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return filepath.EvalSymlinks(git)
	}
	line, err := readGitLink(git)
	if err != nil {
		return "", err
	}
	target, ok := strings.CutPrefix(line, "gitdir: ")
	if !ok {
		return "", errors.New("not a git link")
	}
	if !filepath.IsAbs(target) {
		target = abs + "/" + target
	}
	return filepath.EvalSymlinks(target)
}

var reCoreWorktree = regexp.MustCompile(`(?i)\bworktree\s*=`)

// wayOut says how a person gets the Git repository at abs out of the way of a relocation without losing anything of it.
// Where its Git folder is decides that: moving only the folder leaves a repository that can't be carried when .git is a file.
// Agents can write that file, so no command touches a Git folder outside the space folder. Nothing is run or changed here.
func wayOut(space, abs string) string {
	const (
		end     = " Or delete it, once nothing in it is needed: uncommitted files, stashes and unpushed commits go with it."
		carried = " That folder must not exist yet nor be inside a repository; the next check covers it as a repository of its own."
	)
	from := shownPath(abs)
	outside := "Move it out of the space (\"mv " + from + " " + newOutside + "\"): it then stays on this node and is not carried." +
		" If its .git is a relative link, correct the link there." + end
	fi, err := os.Lstat(filepath.Join(abs, ".git"))
	if err != nil {
		return outside
	}
	repair := func(gitDir string) string {
		if entries, err := os.ReadDir(filepath.Join(gitDir, "worktrees")); err == nil && len(entries) > 0 {
			return " && git -C " + newInside + " worktree repair"
		}
		return ""
	}
	if fi.IsDir() {
		return "Move it to a folder of its own (\"mv " + from + " " + newInside + repair(filepath.Join(abs, ".git")) + "\")." + carried + end
	}
	target, err := gitLinkTarget(abs)
	if err != nil {
		return outside
	}
	if folder, there := entryWorktree(target); there && realPath(folder) == realPath(abs) {
		// A repository in the space folder carries its worktrees there. Any other one's worktree would block again.
		common := filepath.Dir(filepath.Dir(target))
		to, then := newInside, " The next check covers it as a worktree of that repository; the new folder must not exist yet nor be inside a repository."
		if filepath.Base(common) != ".git" || !inSpace(space, common) {
			to, then = newOutside, " It then stays on this node and is not carried."
		}
		return "It is a worktree of another repository (Git folder " + shownPath(common) + "), so move it with git (\"git -C " + from +
			" worktree move " + from + " " + to + "\")." + then + end
	}
	if filepath.Base(target) == ".git" || !inSpace(space, target) || !ownGitFolder(target) {
		return outside
	}
	cmd := "mv " + from + " " + newInside + " && rm " + newInside + "/.git && mv " + shownPath(target) + " " + newInside + "/.git"
	// The setting names the old folder, and SpaceMan refuses a repository that has it.
	if b, err := os.ReadFile(filepath.Join(target, "config")); err != nil || reCoreWorktree.Match(b) { //nolint:gosec // a git folder in the space folder
		cmd += " && git --git-dir=" + newInside + "/.git config --unset-all core.worktree"
	}
	return "Its Git folder is somewhere else, so move both to a folder of its own (\"" + cmd + repair(target) + "\")." + carried + end
}

// inSpace reports whether the path at p, with every link resolved, is below the folder at dir.
func inSpace(dir, p string) bool {
	rel, err := filepath.Rel(realPath(dir), realPath(p))
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

// ownGitFolder reports whether dir is a complete Git folder, not one that shares another's.
func ownGitFolder(dir string) bool {
	for _, name := range []string{"HEAD", "config", "objects", "refs"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	_, err := os.Lstat(filepath.Join(dir, "commondir"))
	return errors.Is(err, fs.ErrNotExist)
}
