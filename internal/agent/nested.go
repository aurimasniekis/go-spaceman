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
		then := "nothing is deleted."
		if inRepo {
			then = "its files are then kept, but its Git folder stays in the repository and is deleted with the source folder."
		}
		return "git's entry for this worktree and the folder's .git file do not name each other, so SpaceMan can't tell what is there." +
			" If it is this worktree, run \"" + cmd + "\". Otherwise move the folder out of the space (\"mv " +
			shownPath(abs) + " " + newOutside + "\"); " + then + lost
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
// A command is printed only for a state that is positively recognised here; every other state gets advice without one,
// which names what would be lost. Agents can write that file, so no command touches a Git folder outside the space folder.
// Nothing is run or changed here.
func wayOut(space, abs string) string {
	const (
		end     = " Or delete it, once nothing in it is needed: uncommitted files, stashes and unpushed commits go with it."
		carried = " That folder must not exist yet nor be inside a repository; the next check covers it as a repository of its own."
		unknown = "SpaceMan can't tell where its Git data is or what a move would keep, so it prints no command." +
			" Commit and push what you need from it and copy out any other files you need, then delete this folder:" +
			" uncommitted files, staged changes, stashes and unpushed commits left in it can be lost."
	)
	from := shownPath(abs)
	outside := "Move it out of the space (\"mv " + from + " " + newOutside + "\"): it then stays on this node and is not carried." +
		" If its .git is a relative link, correct the link there." + end
	fi, err := os.Lstat(filepath.Join(abs, ".git"))
	if err != nil {
		return unknown
	}
	if fi.IsDir() {
		git := filepath.Join(abs, ".git")
		below, stray := worktreesBelow(git, abs)
		if stray != "" {
			return strayWorktree(git, stray)
		}
		return "Move it to a folder of its own (\"mv " + from + " " + newInside + repair(git, below) + "\")." + carried + end
	}
	target, err := gitLinkTarget(abs)
	if err != nil {
		return unknown
	}
	kept := inSpace(space, target) // the Git folder is deleted with the source folder unless it is carried
	entries := filepath.Dir(target)
	common := filepath.Dir(entries)
	ownRepo := filepath.Base(common) == ".git" // not a bare repository, which a relocation does not carry
	if filepath.Base(entries) == "worktrees" {
		folder, there := entryWorktree(target)
		switch {
		case there && realPath(folder) == realPath(abs):
			// A repository in the space folder carries its worktrees there. Any other one's worktree would block again.
			what := "It is a worktree of another repository (Git folder " + shownPath(common) + ")"
			if kept && !ownRepo {
				return what + ", a bare repository in the space folder, which a relocation does not carry. That Git folder is deleted with the source folder," +
					" and with it this worktree's staged changes and every commit and stash that is not pushed, even if you move this folder out of the space." +
					" Commit and push what you need, copy out any other files you need, then delete this folder."
			}
			to, then, more := newInside, " The next check covers it as a worktree of that repository; the new folder must not exist yet nor be inside a repository.", ""
			if !kept {
				to, then = newOutside, " It then stays on this node and is not carried."
			} else {
				// git moves only this worktree's own link: those of worktrees inside it need a repair.
				below, _ := worktreesBelow(common, abs)
				more = repair(common, below)
				if len(below) == 0 {
					more = ""
				}
			}
			return what + ", so move it with git (\"git -C " + from + " worktree move " + from + " " + to + more + "\")." + then + end
		case !there && folder != "" && kept && ownRepo && fi.Mode().IsRegular():
			// The worktree was moved without git: its entry still names the old folder.
			if _, err := os.Lstat(filepath.Join(folder, ".git")); notThere(err) {
				return "It is a worktree that was moved without git (Git folder " + shownPath(common) + "), so tell git where it is (\"git -C " +
					shownPath(filepath.Dir(common)) + " worktree repair " + from + "\"). The next check then covers it as a worktree." +
					" Moving it out of the space instead would not keep its staged changes, stashes or commits: those are in that Git folder," +
					" which is deleted with the source folder."
			}
		}
	}
	if !kept {
		return outside
	}
	lost := "Its Git folder " + shownPath(target) + " is in the space folder and is deleted with the source folder, even if you move this folder out of the space. "
	if filepath.Base(target) == ".git" || !ownGitFolder(target) {
		return lost + unknown
	}
	source := shownPath(target)
	if inSpace(abs, target) { // it moves along with the folder
		rel, err := filepath.Rel(realPath(abs), realPath(target))
		if err != nil || !printable(rel) {
			return unknown
		}
		source = newInside + "/" + shownPath(rel)
	}
	below, stray := worktreesBelow(target, abs)
	if stray != "" {
		return strayWorktree(target, stray)
	}
	cmd := "mv " + from + " " + newInside + " && rm " + newInside + "/.git && mv " + source + " " + newInside + "/.git"
	// The setting names the old folder, and SpaceMan refuses a repository that has it.
	if b, err := os.ReadFile(filepath.Join(target, "config")); err != nil || reCoreWorktree.Match(b) { //nolint:gosec // a git folder in the space folder
		cmd += " && git --git-dir=" + newInside + "/.git config --unset-all core.worktree"
	}
	return "Its Git folder is somewhere else, so move both to a folder of its own (\"" + cmd + repair(target, below) + "\")." + carried + end
}

// worktreesBelow looks at the worktrees of the Git folder at gitDir: below are the folders of those inside abs, relative
// to it. stray is set when one of them is not where git has it, or can't be named in a command: it can be anywhere, so a
// move could cut it off unnoticed.
func worktreesBelow(gitDir, abs string) (below []string, stray string) {
	dir := filepath.Join(gitDir, "worktrees")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if notThere(err) {
			return nil, ""
		}
		return nil, dir
	}
	for _, d := range entries {
		adm := filepath.Join(dir, d.Name())
		if fi, err := os.Stat(adm); err == nil && !fi.IsDir() {
			continue // a stray file, which git ignores too
		}
		folder, there := entryWorktree(adm)
		if !there {
			stray = adm
			continue
		}
		if !inSpace(abs, folder) {
			continue
		}
		rel, err := filepath.Rel(realPath(abs), realPath(folder))
		if err != nil || !printable(rel) {
			stray = adm
			continue
		}
		below = append(below, rel)
	}
	return below, stray
}

// repair is the end of a command that moves a repository to newInside: git finds the worktrees that moved along with it,
// those in below, only by their new paths.
func repair(gitDir string, below []string) string {
	if entries, err := os.ReadDir(filepath.Join(gitDir, "worktrees")); err != nil || len(entries) == 0 {
		return ""
	}
	cmd := " && git -C " + newInside + " worktree repair"
	for _, rel := range below {
		cmd += " " + shownPath("./"+rel)
	}
	return cmd
}

// strayWorktree is the advice for a repository that has a worktree entry, adm, whose worktree is not where it says.
func strayWorktree(gitDir, adm string) string {
	return "git has a worktree entry in " + shownPath(gitDir) + " that does not match a folder (" + shownPath(adm) + "), so SpaceMan prints no command:" +
		" moving this repository could cut that worktree off, and its uncommitted files would stay behind without being named." +
		" If the worktree was moved, move it back. If it is gone, remove that entry: its staged changes and commits on no branch go with it." +
		" Then check again."
}

// printable reports whether shownPath shows p as it is.
func printable(p string) bool { return shownPath(p) == shellQuote(p) }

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
