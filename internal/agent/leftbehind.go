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
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// What a relocation would leave behind without Git saying so (ADR-0037). The check names each: work that would be lost
// blocks or is exported, and repositories inside ignored folders, which are never carried, are listed.

// maxNamed bounds the paths of one kind that a report names.
const maxNamed = 50

var objectName = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// leftBehind adds to rc, and to its own worktrees (trees, indexes in rc's), what the rest of the report does not show:
// edits that the index hides, repositories inside ignored folders, and commits that only a deleted worktree has.
func (g *projectGit) leftBehind(ctx context.Context, space, rel string, rc *proto.RepoCheck, own []os.FileInfo, trees []int) {
	block := func(to *string, why string) {
		if *to != "" {
			why = *to + "; " + why
		}
		*to = why
	}
	look := func(tree string, dirty *int, hidden *[]string, msg *string) {
		dir := filepath.Join(space, filepath.FromSlash(tree))
		edits, err := g.hiddenEdits(ctx, dir)
		if err != nil {
			block(msg, "look for edits that assume-unchanged or skip-worktree hide: "+err.Error())
		}
		*dirty += len(edits)
		*hidden = edits[:min(len(edits), maxNamed)]
		found, all, err := g.ignoredRepos(ctx, dir, own)
		if err != nil {
			block(msg, "look into ignored folders: "+err.Error())
		}
		for _, p := range found {
			p = path.Join(tree, p)
			if slices.Contains(rc.IgnoredRepos, p) || slices.ContainsFunc(rc.Nested, func(n proto.NestedRepo) bool { return n.Path == p }) {
				continue
			}
			if len(rc.IgnoredRepos) == maxNamed {
				rc.IgnoredMore++
				continue
			}
			rc.IgnoredRepos = append(rc.IgnoredRepos, p)
		}
		rc.IgnoredUnsearched = rc.IgnoredUnsearched || !all
	}
	look(rel, &rc.Dirty, &rc.Hidden, &rc.Error)
	for _, i := range trees {
		w := &rc.Worktrees[i]
		if w.Error == "" {
			look(w.Path, &w.Dirty, &w.Hidden, &w.Error)
		}
	}
	if why := g.goneCommits(ctx, space, rel, rc); why != "" {
		block(&rc.Error, why)
	}
}

// hiddenEdits returns the files of the work tree at dir whose content differs from what the index has although Git's
// status does not say so, because they are marked assume-unchanged or skip-worktree. A clean repository is cloned from its
// remote, so these edits would stay behind. The marks are cleared in a copy of the index only. A marked file that is not
// there holds nothing (a sparse checkout has many).
func (g *projectGit) hiddenEdits(ctx context.Context, dir string) ([]string, error) {
	out, err := g.run(ctx, dir, "ls-files", "-v", "-z")
	if err != nil {
		return nil, err
	}
	marked := map[string]bool{}
	var paths []string
	for e := range strings.SplitSeq(out, "\x00") {
		tag, p, ok := strings.Cut(e, " ")
		if !ok || len(tag) != 1 || tag != "S" && tag == strings.ToUpper(tag) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(p))); notThere(err) {
			continue
		}
		marked[p] = true
		paths = append(paths, p)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	index, err := g.run(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return nil, err
	}
	index = strings.TrimRight(index, "\n")
	b, err := os.ReadFile(index) //nolint:gosec // the index git names for a work tree of the space
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "spaceman-relocation-marks-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	copied := filepath.Join(tmp, "index")
	if err := os.WriteFile(copied, b, 0o600); err != nil { //nolint:gosec // a file in a temporary folder of this call
		return nil, err
	}
	// The copy keeps the index's time: git takes it to find files changed within the same moment as the index was written.
	fi, err := os.Stat(index)
	if err != nil {
		return nil, err
	}
	if err := os.Chtimes(copied, fi.ModTime(), fi.ModTime()); err != nil {
		return nil, err
	}
	env := []string{"GIT_INDEX_FILE=" + copied}
	// Each mark has a run of its own: update-index applies only the last of the two options to a path.
	for _, clearMark := range []string{"--no-assume-unchanged", "--no-skip-worktree"} {
		for chunk := range slices.Chunk(paths, 200) {
			if _, err := g.runEnv(ctx, dir, 2*time.Minute, env, append([]string{"update-index", clearMark, "--"}, chunk...)...); err != nil {
				return nil, err
			}
		}
	}
	status, err := g.runEnv(ctx, dir, 2*time.Minute, env, "status", "--porcelain=v1", "-z", "--untracked-files=no", "--no-renames")
	if err != nil {
		return nil, err
	}
	var edits []string
	for e := range strings.SplitSeq(status, "\x00") {
		// The second column is the work tree against the index; what is staged is already counted.
		if len(e) > 3 && e[0] == ' ' && e[1] != ' ' && e[1] != 'D' && marked[e[3:]] {
			edits = append(edits, e[3:])
		}
	}
	return edits, nil
}

// ignoredRepos returns the Git repositories inside the ignored folders of the work tree at dir, except the repository's
// own worktrees. They are not carried. all is false when it could not look through everything. No git runs in them.
func (g *projectGit) ignoredRepos(ctx context.Context, dir string, own []os.FileInfo) (found []string, all bool, err error) {
	out, err := g.run(ctx, dir, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return nil, false, err
	}
	all = true
	looked := 0
	for e := range strings.SplitSeq(out, "\x00") {
		folder, ok := strings.CutSuffix(e, "/")
		if !ok {
			continue
		}
		_ = filepath.WalkDir(filepath.Join(dir, filepath.FromSlash(folder)), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				all = false
				return nil //nolint:nilerr // go on with the rest
			}
			if looked++; looked > maxLooked || ctx.Err() != nil {
				all = false
				return fs.SkipAll
			}
			if !d.IsDir() {
				return nil
			}
			if isOwn(own, p) {
				return fs.SkipDir
			}
			_, err = os.Lstat(filepath.Join(p, ".git"))
			repo := err == nil
			if !repo {
				if !notThere(err) {
					all = false
				}
				if repo, err = bareRepository(p); err != nil {
					all = false
				}
			}
			if !repo {
				return nil
			}
			below, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			found = append(found, filepath.ToSlash(below))
			return fs.SkipDir
		})
	}
	slices.Sort(found)
	return found, all, nil
}

// goneCommits says which deleted worktrees of the repository at rel have commits that nothing else refers to: a detached
// HEAD in git's entry. Git's listing skips such a worktree, and neither a clone nor an export keeps the commits. A worktree
// that the report has (a locked one that is gone has its own error), or that was moved to another folder of the space
// (reported there, with how to tell git), is not named again.
func (g *projectGit) goneCommits(ctx context.Context, space, rel string, rc *proto.RepoCheck) string {
	repo := filepath.Join(space, filepath.FromSlash(rel))
	const unread = "git's worktree entries can't be read, so SpaceMan can't tell whether a deleted worktree has commits of its own"
	common, err := strictGit(ctx, g, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return unread + ": " + err.Error()
	}
	adms := filepath.Join(strings.TrimRight(common, "\n"), "worktrees")
	entries, err := os.ReadDir(adms)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		return unread
	}
	var moved []os.FileInfo // git's entries that a .git file elsewhere in the space names
	layout, err := walkSpace(space)
	if err != nil {
		return "look for moved worktrees: " + err.Error()
	}
	folders := layout.linked
	for _, n := range rc.Nested {
		folders = append(folders, n.Path)
	}
	for _, f := range folders {
		if adm, err := gitLinkTarget(filepath.Join(space, filepath.FromSlash(f))); err == nil {
			if fi, err := os.Stat(adm); err == nil {
				moved = append(moved, fi)
			}
		}
	}
	// Git's listing has the HEAD of every entry, whatever the format of the refs: with reftable an entry's HEAD file says
	// nothing.
	out, err := strictGit(ctx, g, repo, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return unread + ": " + err.Error()
	}
	listed := listedHeads(out)
	var why []string
	for _, e := range entries {
		adm := filepath.Join(adms, e.Name())
		folder, there := entryWorktree(adm)
		if there || folder != "" && slices.ContainsFunc(rc.Worktrees, func(w proto.WorktreeCheck) bool {
			return looseRealPath(filepath.Join(space, filepath.FromSlash(w.Path))) == looseRealPath(folder)
		}) {
			continue
		}
		if fi, err := os.Stat(adm); err == nil && slices.ContainsFunc(moved, func(m os.FileInfo) bool { return os.SameFile(m, fi) }) {
			continue
		}
		if filepath.Base(folder) == "tree" && strings.HasPrefix(filepath.Base(filepath.Dir(folder)), kbCheckPrefix) && !inSpace(space, folder) {
			continue // a KB validation's checkout: the agent's own, holding nothing
		}
		// An entry without a readable gitdir file names no folder.
		at, deleted := "<folder>", "the deleted worktree of git's entry "+shownPath(adm)
		var l listedHead
		ok := false
		if folder != "" {
			at = shownPath(folder)
			deleted = "the deleted worktree at " + at
			l, ok = listed[looseRealPath(folder)]
		}
		head, detached := l.head, l.detached
		if !ok {
			// Git does not list this entry: its HEAD file is all there is.
			file, err := readGitLink(filepath.Join(adm, "HEAD"))
			switch {
			case notThere(err) || err == nil && file == "ref: refs/heads/.invalid":
				why = append(why, "git has an entry for a deleted worktree that it does not list, "+shownPath(adm)+", so SpaceMan can't check"+
					" whether it has commits or staged changes of its own")
				continue
			case err == nil && strings.HasPrefix(file, "ref: refs/"):
				// The branch holds its commits, but not what is only staged here. A branch without commits has no name.
				head = g.line(ctx, repo, "rev-parse", "--verify", "--quiet", strings.TrimPrefix(file, "ref: ")+"^{commit}")
				if head == "" {
					head = strings.Repeat("0", 40)
				}
			case err != nil || !objectName.MatchString(file):
				why = append(why, "the HEAD of the deleted worktree's entry "+shownPath(adm)+" can't be read")
				continue
			default:
				head, detached = file, true
			}
		}
		if p, conflicted, err := g.stagedOnly(ctx, repo, adm, head); err != nil {
			why = append(why, "the index of "+deleted+" can't be compared with its commit, so SpaceMan can't tell whether it"+
				" has staged changes: "+err.Error())
		} else if p != "" {
			keep := "make the folder again with a .git file that says \"gitdir: " + adm + "\" and run \"git -C " + at + " checkout-index -a\""
			drop := "run \"git -C " + shownPath(repo) + " worktree remove " + at + "\""
			if folder == "" {
				keep = "make an empty folder outside the space with a .git file that says \"gitdir: " + adm + "\", run \"git -C " + at + " checkout-index -a\" for it" +
					" and then delete the entry's folder " + shownPath(adm)
				drop = "delete the entry's folder " + shownPath(adm)
			}
			if conflicted != "" {
				keep += ". That leaves out files with a merge conflict without a word, such as " + truncateStr(conflicted, 100) +
					": \"git -C " + at + " checkout-index --stage=all -a\" writes each side of those into a temporary file and lists them"
			}
			why = append(why, deleted+" has staged changes, e.g. "+truncateStr(p, 100)+", which a relocation would leave"+
				" behind. To keep them, "+keep+". To drop them, "+drop)
		}
		if !detached || strings.Trim(head, "0") == "" {
			continue // a branch holds what it has
		}
		n, err := strictGit(ctx, g, repo, "rev-list", "--count", head, "--not", "--branches", "--remotes", "--tags")
		count, cerr := strconv.Atoi(strings.TrimSpace(n))
		if err == nil && cerr == nil && count == 0 {
			continue
		}
		what := "commits that SpaceMan can't check"
		if err == nil && cerr == nil {
			what = strconv.Itoa(count) + " commit(s) that are on no branch, tag or remote"
		}
		gone := "git still has an entry for a worktree that is not at " + at + " any more"
		if folder == "" {
			gone = "git still has the entry " + shownPath(adm) + " of a worktree whose folder it no longer knows"
		}
		why = append(why, gone+", with "+what+", which a relocation"+
			" would leave behind. If the worktree was moved, move it back. Otherwise give the commits a branch (\"git -C "+
			shownPath(repo)+" branch <name> "+head+"\") and check again")
	}
	return strings.Join(why, "; ")
}

type listedHead struct {
	head     string
	detached bool
}

// listedHeads reads "git worktree list --porcelain -z" into the HEAD of each folder.
func listedHeads(out string) map[string]listedHead {
	m := map[string]listedHead{}
	var folder string
	for f := range strings.SplitSeq(out, "\x00") {
		k, v, _ := strings.Cut(f, " ")
		switch k {
		case "worktree":
			folder = looseRealPath(v)
			m[folder] = listedHead{}
		case "HEAD":
			m[folder] = listedHead{head: v}
		case "detached":
			m[folder] = listedHead{head: m[folder].head, detached: true}
		}
	}
	return m
}

// stagedOnly names a file that the index of the entry adm has differently from the commit head, or "" for none: a deleted
// worktree has nothing else that holds it. conflicted names one of them that has a merge conflict. An entry without an
// index has nothing staged.
func (g *projectGit) stagedOnly(ctx context.Context, repo, adm, head string) (staged, conflicted string, err error) {
	index := filepath.Join(adm, "index")
	if _, err := os.Lstat(index); notThere(err) {
		return "", "", nil
	}
	if strings.Trim(head, "0") == "" { // a branch without commits
		out, err := g.run(ctx, repo, "hash-object", "-t", "tree", "/dev/null")
		if err != nil {
			return "", "", err
		}
		head = strings.TrimSpace(out)
	}
	diff := func(filter ...string) (string, error) {
		args := append(append([]string{}, strictOpts...), "diff-index", "--cached", "--ignore-submodules=none", "--name-only", "-z")
		out, err := g.runEnv(ctx, repo, 2*time.Minute, []string{"GIT_NO_REPLACE_OBJECTS=1", "GIT_INDEX_FILE=" + index},
			append(append(args, filter...), head, "--")...)
		return firstPath(out), err
	}
	if staged, err = diff(); err != nil || staged == "" {
		return "", "", err
	}
	conflicted, err = diff("--diff-filter=U")
	return staged, conflicted, err
}

// looseRealPath is realPath for a path that may not exist: the links of its existing part are resolved.
func looseRealPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	dir := filepath.Dir(p)
	if dir == p {
		return p
	}
	return filepath.Join(looseRealPath(dir), filepath.Base(p))
}

var reUnopened = regexp.MustCompile(`(?m)^warning: could not open directory '(.*?)/?': `)

// unreadable is the reason for folders of the work tree at dir (slash paths below it) that can't be read.
func unreadable(dir string, folders []string) string {
	slices.Sort(folders)
	folders = slices.Compact(folders)
	var names []string
	for _, f := range folders[:min(len(folders), 10)] {
		names = append(names, shownPath(filepath.Join(dir, filepath.FromSlash(f))))
	}
	more := ""
	if n := len(folders) - len(names); n > 0 {
		more = " and " + strconv.Itoa(n) + " more"
	}
	return "SpaceMan can't read " + strings.Join(names, ", ") + more + ", so a relocation would not carry what is in there." +
		" Make it readable, move it out of the space, or delete it if nothing in it is needed, then check again"
}
