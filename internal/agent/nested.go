package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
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
	if err == nil {
		g.leftBehind(ctx, space, rel, &rc, own, trees)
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
		w.Dirty, w.Untracked, w.Error = 0, 0, takenWorktree(ctx, space, repo, adms, abs, stale, isOwn(own, abs))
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
func takenWorktree(ctx context.Context, space, repo, adms, abs, stale string, other bool) string {
	const lost = " A relocation does not carry the old worktree's own staged changes, or a commit of it that is on no branch."
	_, err := os.Lstat(filepath.Join(abs, ".git"))
	if notThere(err) {
		return "git's entry for this worktree is locked, but its folder is gone or is no checkout. If it was moved, move it back." +
			" Otherwise run \"git -C " + shownPath(repo) + " worktree unlock " + shownPath(abs) + "\"." + lost
	}
	if other {
		entry := "a folder in " + shownPath(adms) + " whose gitdir file names this folder"
		if stale != "" {
			entry = shownPath(stale)
		}
		return "git has two entries for this folder, and it belongs to the other one. The old entry is " + entry +
			"; move it out of the space, unless a worktree that was moved still needs it. Nothing is deleted." + lost
	}
	target, err := gitLinkTarget(abs)
	inRepo := err == nil && realPath(filepath.Dir(target)) == realPath(adms)
	if fi, lerr := os.Lstat(filepath.Join(abs, ".git")); lerr == nil && fi.Mode().IsRegular() && (inRepo || errors.Is(err, fs.ErrNotExist)) {
		cmd := ""
		if inRepo { // the folder's link is right, so git finds the entry from the folder
			cmd = repairCommand(repo, target, abs)
		} else if stale != "" {
			cmd = repairCommand(repo, stale, "")
		}
		if cmd != "" {
			cmd = " If it is this worktree, run \"" + cmd + "\" and check again; go on as follows only if it is not."
		}
		return "git's entry for this worktree and the folder's .git file do not name each other, so SpaceMan can't tell what is there." +
			cmd + saveFirst(false) + lost
	}
	return "git has a worktree of " + shownPath(filepath.Base(repo)) + " at this folder, but something else is there now, such as another Git repository. " +
		wayOut(ctx, space, abs) + lost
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
// (ignored folders are not), except the repository's own worktrees, which are carried on their own. unread are the
// folders among them that can't be read: git only warns about those and leaves them out.
func (g *projectGit) nestedRepos(ctx context.Context, dir string, own []os.FileInfo) (found []nestedFound, unread []string, err error) {
	staged, err := g.run(ctx, dir, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, nil, err
	}
	untracked, warnings, err := g.runWarn(ctx, dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, nil, err
	}
	for _, m := range reUnopened.FindAllStringSubmatch(warnings, -1) {
		unread = append(unread, m[1])
	}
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
		if errors.Is(err, fs.ErrPermission) {
			unread = append(unread, p)
			return false, nil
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
				return nil, nil, err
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
			return nil, nil, err
		}
	}
	return found, unread, nil
}

// nestedIn lists the nested repositories of the repository at rel and of its own worktrees (trees, indexes in rc's). One
// that can't be searched gets an error, unless it has one.
func (g *projectGit) nestedIn(ctx context.Context, space, rel string, rc *proto.RepoCheck, own []os.FileInfo, trees []int) ([]proto.NestedRepo, error) {
	var all []proto.NestedRepo
	search := func(tree string, msg *string) error {
		dir := filepath.Join(space, filepath.FromSlash(tree))
		found, unread, err := g.nestedRepos(ctx, dir, own)
		if len(unread) > 0 {
			why := unreadable(dir, unread)
			if *msg != "" {
				why = *msg + "; " + why
			}
			*msg = why
		}
		for _, f := range found {
			p := path.Join(tree, f.path)
			if slices.ContainsFunc(rc.Worktrees, func(w proto.WorktreeCheck) bool { return w.Path == p }) {
				continue // named by the worktree's own error
			}
			out := wayOut(ctx, space, filepath.Join(space, filepath.FromSlash(p)))
			if f.tracked {
				out += " Files in it that " + shownPath(tree) + " tracks then count as deleted there."
			}
			all = append(all, proto.NestedRepo{Path: p, WayOut: out})
		}
		return err
	}
	err := search(rel, &rc.Error)
	for _, i := range trees {
		w := &rc.Worktrees[i]
		if werr := search(w.Path, &w.Error); werr != nil && w.Error == "" {
			w.Error = "look for nested repositories: " + werr.Error()
		}
	}
	slices.SortFunc(all, func(a, b proto.NestedRepo) int { return strings.Compare(a.Path, b.Path) })
	return slices.CompactFunc(all, func(a, b proto.NestedRepo) bool { return a.Path == b.Path }), err
}

// newInside is the folder a person puts into the printed command.
const newInside = "<a new folder in the space folder>"

// saveFirst is the advice where no command is printed. unnamed says that there may be worktrees or repositories that the
// reason does not name.
func saveFirst(unnamed bool) string {
	others := " and in each one named here"
	if unnamed {
		others = ", in each one named here and in every other one linked to it (those are not all named here, so look for them first)"
	}
	return " Save the work first, in this folder, in every repository and worktree inside it" + others + ": commit and push it," +
		" or copy it out of the space. That means commits, also those on no branch (give them a branch first), stashes, staged" +
		" changes, uncommitted files, and ignored files that you still need. A copy of a worktree's folder does not have its" +
		" commits, stashes or staged changes: those are in its repository's Git folder. Then remove each worktree with" +
		" \"git worktree remove\", without --force. Even without --force, this command drops commits that are on no branch" +
		" and deletes ignored files without asking. Then delete what is left of this folder, and check again."
}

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

// wayOut says how a person gets the Git repository at abs out of the way of a relocation without losing anything of it.
// Moving a folder can cut a worktree off from its repository, and the next check would not see that one. So there is one
// command that moves something, a plain mv, and it is printed only when all of this is established: the repository has a
// complete .git folder of its own and no linked worktree, nothing below it is a repository or a worktree, and its name can
// be printed. In every other state the text names what was found. Nothing is run or changed here.
func wayOut(ctx context.Context, space, abs string) string {
	return wayOutWithin(ctx, space, abs, maxLooked)
}

// wayOutWithin is wayOut with the bound of the look into the folder.
func wayOutWithin(ctx context.Context, space, abs string, limit int) string {
	if cmd := repairRenamed(space, abs); cmd != "" {
		return "It is a worktree that was moved without git, so tell git where it is (\"" + cmd + "\")." +
			" The next check then covers it as a worktree."
	}
	why := ""
	gitDir := filepath.Join(abs, ".git")
	if fi, err := os.Lstat(gitDir); err != nil || !fi.IsDir() {
		target, err := gitLinkTarget(abs)
		switch {
		case err != nil:
			why = " SpaceMan can't tell where its Git folder is."
		case filepath.Base(filepath.Dir(target)) == "worktrees":
			why = " It is a worktree of the repository with the Git folder " + shownPath(filepath.Dir(filepath.Dir(target))) + "."
			if at, there := entryWorktree(target); !there && at != "" {
				why += " Git has it at " + shownPath(at) + "."
			}
		default:
			why = " Its Git folder is somewhere else: " + shownPath(target) + "."
		}
		if err == nil && inSpace(space, target) { // agents can write the link, so nothing outside the space is read
			gitDir = target
		}
	} else if !ownGitFolder(gitDir) {
		why = " Its .git folder is not a complete Git folder."
	}
	found, all, tooMany := cutOff(ctx, gitDir, abs, limit)
	if why == "" && len(found) == 0 && all && printable(abs) {
		return "Move it to a folder of its own (\"mv " + shownPath(abs) + " " + newInside + "\")." +
			" That folder must not exist yet nor be inside a repository; the next check covers it as a repository of its own." +
			" Or delete it, once nothing in it is needed: uncommitted files, stashes and unpushed commits go with it."
	}
	const shown = 5
	if len(found) > 0 {
		var names []string
		for _, p := range found[:min(shown, len(found))] {
			names = append(names, shownPath(p))
		}
		why += " It has linked worktrees, or there are worktrees or repositories inside it: " + strings.Join(names, ", ")
		if more := len(found) - shown; more > 0 {
			why += " and " + strconv.Itoa(more) + " more"
		}
		why += "."
	}
	if !all {
		why += " SpaceMan could not look at everything in it, so there may be worktrees or repositories that are not named here."
	}
	if tooMany {
		why += " It holds more than " + strconv.Itoa(limit) + " files and folders, which is as many as SpaceMan looks through." +
			" Deleting folders that can be rebuilt, such as installed packages or build output, and checking again may be enough;" +
			" first make sure that they hold no repository and no work of yours."
	}
	if !printable(abs) {
		why += " Its path has characters that can't be shown."
	}
	return "Don't move this folder: that can cut a worktree off from its repository, and the next check would not notice." + why + saveFirst(!all || len(found) > shown)
}

// othersInPlace reports whether every worktree of the repository except the one of git's entry adm is at its folder. "git
// worktree repair" is advised only then: it also rewrites the .git file at the folder of every other entry, even one that
// another repository's worktree has taken, which cuts that one off.
func othersInPlace(adm string) bool {
	entries, err := os.ReadDir(filepath.Dir(adm))
	return err == nil && !slices.ContainsFunc(entries, func(d os.DirEntry) bool {
		other := filepath.Join(filepath.Dir(adm), d.Name())
		_, there := entryWorktree(other)
		return !there && realPath(other) != realPath(adm)
	})
}

// repairCommand tells git where the worktree of git's entry adm is: at abs, or, when abs is "", where the entry says. It
// moves nothing. It is "" where it could do harm (othersInPlace).
func repairCommand(repo, adm, abs string) string {
	if !othersInPlace(adm) || !printable(repo) || !printable(abs) {
		return ""
	}
	cmd := "git -C " + shownPath(repo) + " worktree repair"
	if abs != "" {
		cmd += " " + shownPath(abs)
	}
	return cmd
}

// repairRenamed is the repairCommand for a worktree at abs that was renamed without git, of a repository in the space
// folder: its entry still names the old folder, and no checkout is there. It is "" for anything else.
func repairRenamed(space, abs string) string {
	fi, err := os.Lstat(filepath.Join(abs, ".git"))
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	adm, err := gitLinkTarget(abs)
	if err != nil {
		return ""
	}
	common := filepath.Dir(filepath.Dir(adm))
	if filepath.Base(filepath.Dir(adm)) != "worktrees" || filepath.Base(common) != ".git" || !inSpace(space, common) {
		return ""
	}
	old, there := entryWorktree(adm)
	if _, err := os.Lstat(filepath.Join(old, ".git")); there || old == "" || !notThere(err) {
		return ""
	}
	return repairCommand(filepath.Dir(common), adm, abs)
}

// maxLooked bounds how many files and folders cutOff looks at.
const maxLooked = 200_000

// cutOff returns what a move of the repository at abs could cut off: the worktrees that its Git folder gitDir has an
// entry for, wherever they are, and every worktree and repository below abs, of whatever repository, also in ignored
// folders and in its .git. all is false when it could not look at everything: something can't be read, or there is more
// than limit (tooMany).
func cutOff(ctx context.Context, gitDir, abs string, limit int) (found []string, all, tooMany bool) {
	all = true
	seen := map[string]bool{}
	add := func(p string) {
		if real := realPath(p); !seen[real] {
			seen[real] = true
			found = append(found, p)
		}
	}
	entries, err := os.ReadDir(filepath.Join(gitDir, "worktrees"))
	if err != nil && !notThere(err) {
		all = false
	}
	for _, d := range entries {
		adm := filepath.Join(gitDir, "worktrees", d.Name())
		folder, _ := entryWorktree(adm)
		if folder == "" {
			folder = adm
		}
		add(folder)
	}
	looked := 0
	_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			all = false
			return nil //nolint:nilerr // go on with the rest, to name what is there
		}
		if looked++; looked > limit || ctx.Err() != nil {
			all, tooMany = false, looked > limit
			return fs.SkipAll
		}
		switch {
		case p == abs || p == filepath.Join(abs, ".git"):
		case d.Name() == ".git":
			add(filepath.Dir(p))
		case d.IsDir():
			bare, err := bareRepository(p)
			if err != nil {
				all = false
			}
			if bare {
				add(p)
			}
		}
		return nil
	})
	return found, all, tooMany
}

// bareRepository reports whether the folder at dir looks like a Git folder: a bare repository, or the Git folder of a
// repository that is somewhere else.
func bareRepository(dir string) (bool, error) {
	for _, name := range []string{"HEAD", "objects"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			if notThere(err) {
				err = nil
			}
			return false, err
		}
	}
	return true, nil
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
