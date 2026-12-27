package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// nothingAt reports whether dir holds nothing: it is not there, or it is a real, empty folder (what a launch left where a
// worktree's folder had been deleted). Whatever can't be read counts as something.
func nothingAt(dir string) bool {
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil || !fi.IsDir() {
		return false
	}
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

// dropGoneWorktree drops git's entry of the space's worktree name when its folder is gone (worktreeGone), so its branch
// can be checked out again, and returns the entry it dropped. A folder moved by hand to outside the worktrees folder
// looks the same as a deleted one, so an entry with anything in it that only the entry has (entryHolds) is kept: every
// error is a *WorktreeRefusal, and then nothing was changed. Only this one entry goes: "git worktree prune" would also
// drop those of other worktrees that are away.
func dropGoneWorktree(ctx context.Context, g *projectGit, space, repo, name string) (worktreeEntry, error) {
	keep := func(code, why string) error {
		return refuse(code, "%s. SpaceMan therefore keeps git's entry for worktrees/%s in %s. If its folder was moved, move it back. If it was deleted and nothing of it is needed, delete the empty folder at worktrees/%s if one is left there (git worktree remove refuses while it is there), then run \"git worktree remove worktrees/%s\" in %s",
			why, name, repo, name, name, repo)
	}
	gone, locked, admin, unsure := worktreeGone(space, repo, name)
	switch {
	case locked:
		return worktreeEntry{}, keep(RefuseLocked, "git has it locked (\"git worktree unlock\" ends that)")
	case !gone:
		if unsure != "" {
			unsure = ": " + unsure
		}
		return worktreeEntry{}, keep(RefuseOutside, "it is not certain that the folder was deleted (it may be renamed or moved, or something can't be read)"+unsure)
	case admin == "":
		return worktreeEntry{}, nil
	}
	repoDir := filepath.Join(space, filepath.FromSlash(repo))
	dir := filepath.Join(space, "worktrees", name)
	list, err := g.run(ctx, repoDir, "worktree", "list", "--porcelain")
	if err != nil {
		return worktreeEntry{}, keep(RefuseGit, truncateStr(err.Error(), 200))
	}
	e, ok := findWorktreeEntry(list, dir, filepath.Join(realPath(filepath.Dir(dir)), name))
	if !ok {
		return worktreeEntry{}, keep(RefuseGit, "git does not list it")
	}
	if code, why := entryHolds(ctx, g, repoDir, admin, e); code != "" {
		return worktreeEntry{}, keep(code, why)
	}
	// Never a recursive delete: this fails when something is in the folder by now.
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return worktreeEntry{}, keep(RefuseOutside, "its empty folder can't be removed")
	}
	if _, err := g.run(ctx, repoDir, "worktree", "remove", e.path); err != nil {
		return worktreeEntry{}, keep(RefuseGit, truncateStr(err.Error(), 200))
	}
	return e, nil
}

// ordinaryState are the names in a worktree's entry that hold no work of their own (the index and refs are looked into).
// REBASE_HEAD (left when the last commit of a rebase stopped at a conflict or an edit, and the rebase was then finished) and
// TAG_EDITMSG (left by a tag that failed) stay after their operation has ended, so they are allowed too. A rebase still in
// progress has its rebase-merge or rebase-apply folder, which operationState refuses. Any other name keeps the entry: an operation in progress, a submodule's repository
// (modules), a lock, or something this list does not know.
var ordinaryState = []string{"HEAD", "ORIG_HEAD", "FETCH_HEAD", "AUTO_MERGE", "COMMIT_EDITMSG", "MERGE_RR", "REBASE_HEAD", "TAG_EDITMSG", "commondir", "gitdir", "index", "logs", "refs"}

// operationState names the operation a file or folder in a worktree's entry belongs to.
var operationState = []struct{ prefix, operation string }{
	{"MERGE_HEAD", "a merge"}, {"rebase-", "a rebase"}, {"CHERRY_PICK_HEAD", "a cherry-pick"}, {"REVERT_HEAD", "a revert"},
	{"BISECT_", "a bisect"}, {"sequencer", "a cherry-pick or revert"},
}

// unknownState says why a file or folder of a worktree's entry that is not in ordinaryState keeps the entry, or "" for the
// settings of a sparse checkout, which hold no work.
func unknownState(ctx context.Context, g *projectGit, repoDir, admin string, f fs.DirEntry) string {
	name := f.Name()
	at := filepath.Join(admin, name)
	switch {
	case strings.HasSuffix(name, ".lock"):
		return "the entry holds " + truncateStr(name, 60) + ", a lock that a git command left when it was stopped midway, or still holds. " +
			"If no git command is running there, delete " + shownPath(at) + " and try again"
	case strings.HasPrefix(name, "sharedindex."):
		return "it uses a split index (" + truncateStr(name, 60) + "), which SpaceMan does not read, so whether changes are staged is not known"
	case name == "info" && f.IsDir():
		kept, err := os.ReadDir(at)
		if err == nil && !slices.ContainsFunc(kept, func(k fs.DirEntry) bool { return k.Name() != "sparse-checkout" || !k.Type().IsRegular() }) {
			return ""
		}
		return "the entry's info folder holds more than the patterns of a sparse checkout"
	case name == "config.worktree" && f.Type().IsRegular():
		// Only parsed: git reads this one file and follows no include in it.
		keys, err := g.run(ctx, repoDir, "config", "--file", at, "--no-includes", "--list", "--name-only", "-z")
		if err != nil {
			return "the entry's config.worktree can't be read"
		}
		for key := range strings.SplitSeq(keys, "\x00") {
			if key != "" && key != "core.sparsecheckout" && key != "core.sparsecheckoutcone" && key != "index.sparse" {
				return "the entry's config.worktree sets " + truncateStr(key, 60) + ", more than a sparse checkout does"
			}
		}
		return ""
	}
	return "the entry holds " + truncateStr(name, 60) + ", which may be work in progress"
}

// entryHolds says what the entry (its folder admin in the repository's .git/worktrees) of a gone worktree holds that
// dropping it would lose, as a refusal code and a reason, or "" for nothing: an operation in progress, references of its
// own, staged changes, or a commit on no branch or tag. Whatever can't be read counts as held. git runs in the
// repository, never with the entry as its git folder: agents can write the entry's commondir and configuration.
func entryHolds(ctx context.Context, g *projectGit, repoDir, admin string, e worktreeEntry) (code, why string) {
	files, err := os.ReadDir(admin)
	if err != nil {
		return RefuseGit, "the entry can't be read"
	}
	for _, op := range operationState {
		if slices.ContainsFunc(files, func(f fs.DirEntry) bool { return strings.HasPrefix(f.Name(), op.prefix) }) {
			return RefuseDirty, op.operation + " is in progress in it"
		}
	}
	for _, f := range files {
		if !slices.Contains(ordinaryState, f.Name()) {
			if why := unknownState(ctx, g, repoDir, admin, f); why != "" {
				return RefuseDirty, why
			}
		}
	}
	err = filepath.WalkDir(filepath.Join(admin, "refs"), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			err = errors.New("a reference")
		}
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return RefuseUnpushed, "the entry has references of its own"
	}
	if strings.Trim(e.head, "0") == "" {
		return RefuseGit, "it has no commit checked out"
	}
	index := filepath.Join(admin, "index")
	if fi, err := os.Lstat(index); err != nil || !fi.Mode().IsRegular() {
		return RefuseGit, "its index can't be read"
	}
	args := append(append([]string{}, strictOpts...), "diff-index", "--cached", "--ignore-submodules=none", "--name-only", "-z", e.head, "--")
	staged, err := g.runEnv(ctx, repoDir, 2*time.Minute, []string{"GIT_NO_REPLACE_OBJECTS=1", "GIT_INDEX_FILE=" + index}, args...)
	if err != nil {
		return RefuseGit, "git can't compare its index with its commit"
	}
	if p := firstPath(staged); p != "" {
		return RefuseDirty, "it has staged changes, e.g. " + truncateStr(p, 100)
	}
	if e.detached {
		refs, err := strictGit(ctx, g, repoDir, "for-each-ref", "--count=1", "--contains", e.head, "refs/heads", "refs/tags", "refs/remotes")
		if err != nil {
			return RefuseGit, "git can't tell whether a branch or tag has its commit"
		}
		if strings.TrimSpace(refs) == "" {
			return RefuseUnpushed, "its commit " + e.head + " is on no branch or tag (\"git branch <name> " + e.head + "\" keeps it)"
		}
	}
	return "", ""
}

// goneHolder returns the folder of a worktree of the repository that git still has on the branch (checked out, or in a
// rebase or bisect of it) although the folder is gone or is no checkout any more, or "".
func goneHolder(repoDir, branch string) string {
	root := filepath.Join(repoDir, ".git", "worktrees")
	entries, err := os.ReadDir(root)
	if err != nil {
		return "" // git says what is wrong
	}
	for _, d := range entries {
		entry := filepath.Join(root, d.Name())
		at, err := readGitLink(filepath.Join(entry, "gitdir"))
		if err != nil {
			continue
		}
		if !filepath.IsAbs(at) {
			at = filepath.Join(entry, at)
		}
		if _, err := os.Lstat(at); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		for file, line := range map[string]string{
			"HEAD": "ref: refs/heads/" + branch, "BISECT_START": branch,
			"rebase-merge/head-name": "refs/heads/" + branch, "rebase-apply/head-name": "refs/heads/" + branch,
		} {
			if got, err := readGitLink(filepath.Join(entry, filepath.FromSlash(file))); err == nil && got == line {
				return filepath.Dir(at)
			}
		}
	}
	return ""
}
