package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Worktree removal (ADR-0107). Every removal of a worktree goes through removeWorktreeSafely, whatever asks for it (an
// agent tool, the scheduled cleanup or the auto-prune of a finished task). It removes only what can be rebuilt from the
// remote: a worktree of a configured repository, inside the space's worktrees folder, that no live or launching run
// uses, with nothing changed or untracked, whose HEAD the remote has (checked after a fetch), on a branch or as the head
// of a merged pull request. Anything it can't be sure of is refused: a failed fetch, a git error, a run whose work folder
// is not known. It never forces: git's own "worktree remove" (which refuses an unclean or locked worktree by itself).
// The branch is kept: removing a worktree deletes a checkout, never a ref.

// workdirFile holds a run's work folder (the space folder's real path joined with the folder the run works in), written
// at launch under the space's worktree lock, so a removal knows which runs use which worktree. It survives an agent
// restart in the run's directory.
const workdirFile = "workdir"

// Refusal codes of a worktree removal (WorktreeRefusal.Code).
const (
	RefuseInvalid     = "invalid"      // a malformed request: repository folder or worktree name
	RefuseOutside     = "outside"      // not a folder directly inside the space's worktrees folder, or reached through a symlink
	RefuseNotWorktree = "not_worktree" // not a linked worktree of that repository (or its main folder)
	RefuseLocked      = "locked"       // git has the worktree locked
	RefuseNoRemote    = "no_remote"    // the repository has no configured URL to check the HEAD against
	RefuseFetch       = "fetch_failed" // the fetch that refreshes the remote-tracking refs failed
	RefuseLiveRun     = "live_run"     // a live or launching run works in it, or a live run's work folder is not known
	RefuseDirty       = "dirty"        // changed tracked files
	RefuseUntracked   = "untracked"    // untracked files that are not ignored
	RefuseUnpushed    = "unpushed"     // HEAD is on no branch of the remote and not a merged pull request's head, or there is no HEAD
	RefuseGit         = "git_error"    // a git command failed, so the state is not known
)

// WorktreeRefusal is why a worktree was not removed.
type WorktreeRefusal struct {
	Code   string
	Reason string
}

func (e *WorktreeRefusal) Error() string { return "worktree not removed: " + e.Reason }

func refuse(code, format string, args ...any) error {
	return &WorktreeRefusal{Code: code, Reason: fmt.Sprintf(format, args...)}
}

// RefusalCode is the refusal code of a removal error, or "" when err is not a refusal.
func RefusalCode(err error) string {
	var r *WorktreeRefusal
	if errors.As(err, &r) {
		return r.Code
	}
	return ""
}

// worktreeRemoval asks for one worktree to be removed.
type worktreeRemoval struct {
	Space string // the space folder
	Repo  string // the repository folder, relative to the space folder
	Name  string // the worktree's folder name in the space's worktrees folder
}

// removalHooks are the parts of a removal that need the agent.
type removalHooks struct {
	// fetch fetches the remote's branches from the configured URL (so their commits are in the repository) and returns
	// the commits the remote's branches point at, as the remote itself lists them (git ls-remote), never as refs in the
	// repository, which agents can write. An error refuses the removal.
	fetch func(ctx context.Context, repoDir string) (tips []string, err error)
	// claim takes the space's worktree lock for a moment, checks that no live or launching run uses dir, and marks dir as
	// being removed, so a launch onto it (or onto a folder in or around it) fails clearly instead of starting. It
	// returns the release of the mark. A refusal says why (a run uses it, or another removal has it). The lock is held
	// only for the check and the mark, never across the slow checks or the removal: launches wait on it inside the
	// space's guard lock, and must not wait for a big tree to be read.
	claim func(ctx context.Context, dir string) (release func(), err error)
	// merged, when set, is asked about a head that is on none of the remote's branches: it returns the number of the
	// merged pull request whose head commit it is, by central's record and by the remote's own word, or an error that says
	// why there is no such proof (errNoMergedPull: central named none). Any error refuses the removal as unpushed.
	merged func(ctx context.Context, repoDir, head string) (number int64, err error)
	// serial, when set, serializes the last re-check and the git worktree remove with the repository's other
	// removals (removals of one repository share a fetch, so they reach this step together); the result unlocks.
	serial func(repoDir string) (unlock func())
}

// removedWorktree is what a removal removed.
type removedWorktree struct {
	Path   string // relative to the space folder
	Branch string // kept
	Head   string
	// Allowed says why HEAD counted as pushed when no branch of the remote has it; empty for the usual rule.
	Allowed string
}

// removeWorktreeSafely removes one worktree, or refuses with a *WorktreeRefusal and leaves everything as it was.
func removeWorktreeSafely(ctx context.Context, g *projectGit, req worktreeRemoval, h removalHooks) (removedWorktree, error) {
	var out removedWorktree
	if !validRepoPath(req.Repo) {
		return out, refuse(RefuseInvalid, "invalid repository folder")
	}
	if req.Name == "" || req.Name == "." || req.Name == ".." || strings.ContainsAny(req.Name, "/\\\x00") {
		return out, refuse(RefuseInvalid, "invalid worktree name")
	}
	repoRel := filepath.FromSlash(req.Repo)
	repo := filepath.Join(req.Space, repoRel)
	if err := noSymlinkParents(req.Space, repoRel); err != nil {
		return out, refuse(RefuseOutside, "the repository folder %s", err)
	}
	if fi, err := os.Lstat(repo); err != nil || fi.Mode()&fs.ModeSymlink != 0 || !isRepoDir(repo) {
		return out, refuse(RefuseNotWorktree, "%s is not a repository's main folder", req.Repo)
	}
	// The worktree must be a real folder directly inside a real worktrees folder of the space: no symlink anywhere on
	// the way, and its resolved path must still be there (the space folder itself may sit behind a symlink).
	root := filepath.Join(req.Space, "worktrees")
	dir := filepath.Join(root, req.Name)
	for _, p := range []string{root, dir} {
		fi, err := os.Lstat(p)
		if err != nil {
			return out, refuse(RefuseOutside, "worktrees/%s is not there", req.Name)
		}
		if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
			return out, refuse(RefuseOutside, "%s is a symlink or not a folder", p[len(req.Space)+1:])
		}
	}
	realSpace, err1 := filepath.EvalSymlinks(req.Space)
	realDir, err2 := filepath.EvalSymlinks(dir)
	if err1 != nil || err2 != nil || filepath.Dir(realDir) != filepath.Join(realSpace, "worktrees") {
		return out, refuse(RefuseOutside, "worktrees/%s resolves outside the space's worktrees folder", req.Name)
	}
	out.Path = filepath.ToSlash(filepath.Join("worktrees", req.Name))
	// It must be one of this repository's linked worktrees (never the main one) and not locked.
	wt, err := listedWorktree(ctx, g, repo, dir, realDir)
	if err != nil {
		return out, err
	}
	if wt.locked {
		return out, refuse(RefuseLocked, "git has %s locked", out.Path)
	}
	out.Branch = wt.branch
	// Files without a .git file: no checkout any more, and nothing git could judge.
	if _, err := os.Lstat(filepath.Join(dir, ".git")); errors.Is(err, fs.ErrNotExist) && !nothingAt(dir) {
		return out, refuse(RefuseUntracked, "%s has files but no .git file, so it is no checkout any more and SpaceMan can't tell what they are. "+
			"Move what is needed out of it and delete the folder, then remove the worktree again", out.Path)
	}

	// The fetch runs before the lock: it can take minutes, and launches must not wait for it. What it gives (fresher
	// remote-tracking refs) only makes the check below stricter, whatever happens to the worktree meanwhile.
	if h.fetch == nil {
		return out, refuse(RefuseNoRemote, "no remote to check against")
	}
	tips, err := h.fetch(ctx, repo)
	if err != nil {
		var r *WorktreeRefusal
		if errors.As(err, &r) {
			return out, err
		}
		var le *listingError
		if errors.As(err, &le) {
			return out, refuse(RefuseFetch, "whether the remote has the work is not known: %s", truncateStr(err.Error(), 500))
		}
		return out, refuse(RefuseFetch, "fetch failed, so whether the remote has the work is not known: %s", truncateStr(err.Error(), 300))
	}
	for _, t := range tips {
		if !proto.IsObjectID(t) {
			return out, refuse(RefuseFetch, "the remote listed an invalid commit")
		}
	}

	// From here on no launch uses this worktree until the removal is done: the claim saw every run that records a
	// work folder, and from then on launches onto it fail. The long checks below run without the space's worktree lock.
	release, err := h.claim(ctx, realDir)
	if err != nil {
		return out, err
	}
	defer release()
	if err := cleanTree(ctx, g, realDir); err != nil {
		return out, err
	}
	head, err := strictGit(ctx, g, realDir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if head = strings.TrimSpace(head); err != nil || head == "" {
		return out, refuse(RefuseUnpushed, "the worktree has no commit checked out")
	}
	out.Head = head
	if len(tips) == 0 {
		return out, refuse(RefuseUnpushed, "the remote has no branches")
	}
	seen := map[string]bool{}
	args := []string{"rev-list", "-n", "1", head, "--not"}
	for _, t := range tips {
		if !seen[t] {
			seen[t] = true
			args = append(args, t)
		}
	}
	// Grafts rewrite history for every reader like replace refs do; a repository with them is refused.
	common, err := g.run(ctx, repo, "rev-parse", "--git-common-dir")
	if common = strings.TrimSpace(common); err != nil || common == "" {
		return out, refuse(RefuseGit, "git rev-parse: the repository's git folder is not known")
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(repo, common)
	}
	if _, err := os.Lstat(filepath.Join(common, "info", "grafts")); !errors.Is(err, fs.ErrNotExist) {
		return out, refuse(RefuseUnpushed, "the repository has grafts (info/grafts), so its history can't be trusted")
	}
	ahead, err := strictGit(ctx, g, repo, args...)
	if err != nil {
		return out, refuse(RefuseGit, "git rev-list: %s", truncateStr(err.Error(), 300))
	}
	if strings.TrimSpace(ahead) != "" {
		number, err := int64(0), errNoMergedPull
		if h.merged != nil {
			number, err = h.merged(ctx, repo, head)
		}
		switch {
		case errors.Is(err, errNoMergedPull):
			return out, refuse(RefuseUnpushed, "HEAD %s has commits the remote's branches do not have", short(head))
		case err != nil:
			return out, refuse(RefuseUnpushed, "HEAD %s has commits the remote's branches do not have, and it could not be confirmed as the head of a merged pull request: %s",
				short(head), truncateStr(err.Error(), 300))
		}
		out.Allowed = fmt.Sprintf("no branch of the remote has HEAD %s, but it is exactly the head commit of the merged pull request #%d, which the remote keeps as %s",
			short(head), number, pullHeadRef(number))
	}
	if h.serial != nil {
		defer h.serial(repo)()
	}
	// Right before the removal: the folder is still the one checked and HEAD has not moved (a process SpaceMan did not
	// start could commit or swap the folder meanwhile). Only this re-check and the removal depend on each other.
	if fi, err := os.Lstat(dir); err != nil || fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return out, refuse(RefuseOutside, "worktrees/%s changed during the removal", req.Name)
	}
	if again, err := filepath.EvalSymlinks(dir); err != nil || again != realDir {
		return out, refuse(RefuseOutside, "worktrees/%s changed during the removal", req.Name)
	}
	if again, err := strictGit(ctx, g, realDir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil || strings.TrimSpace(again) != head {
		return out, refuse(RefuseUnpushed, "HEAD moved during the removal")
	}
	// Never --force: git refuses by itself an unclean or locked worktree, a second check of what is above.
	if _, err := g.run(ctx, repo, "worktree", "remove", realDir); err != nil {
		return out, refuse(RefuseGit, "git worktree remove: %s", truncateStr(err.Error(), 300))
	}
	// No "git worktree prune": it would also drop the entries (index, detached HEAD) of worktrees that are only away,
	// such as one moved by hand. git worktree remove deleted this worktree's own entry.
	return out, nil
}

// cleanTree refuses a worktree with anything of its own that removing the folder would lose:
//   - staged changes, and tracked files whose content differs from HEAD (hashed, never judged by stat data);
//   - tracked files git was told not to look at (assume-unchanged, skip-worktree, sparse checkout): their edits are hidden
//     from git status and from git worktree remove;
//   - untracked files, judged by the tree's .gitignore files only: the repository's info/exclude and core.excludesFile
//     are ignored here, because agents can write them to hide any file;
//   - a git repository anywhere below the top (ignored or not), which may hold its own unpushed work;
//   - anything of a submodule (projectGit.submodules), which SpaceMan does not look into.
func cleanTree(ctx context.Context, g *projectGit, dir string) error {
	if err := g.submodules(ctx, dir); err != nil {
		var sub *submoduleError
		if errors.As(err, &sub) {
			return refuse(RefuseUntracked, "%s", sub.reason)
		}
		return refuse(RefuseGit, "git: %s", truncateStr(err.Error(), 300))
	}
	// Staged changes: the index against HEAD (no stat data involved).
	staged, err := strictGit(ctx, g, dir, "diff-index", "--cached", "--name-only", "-z", "HEAD", "--")
	if err != nil {
		return refuse(RefuseGit, "git diff-index: %s", truncateStr(err.Error(), 300))
	}
	if p := firstPath(staged); p != "" {
		return refuse(RefuseDirty, "staged changes, e.g. %s", p)
	}
	// Changed files: every tracked file's content against HEAD, through a fresh index read from HEAD, which holds no
	// stat data, so git hashes each file instead of trusting the index's cached stat data (which edits within the same
	// second, or repository configuration, can make match).
	tmp, err := os.MkdirTemp("", "smwt-")
	if err != nil {
		return refuse(RefuseGit, "a temporary index: %s", err.Error())
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	env := []string{"GIT_NO_REPLACE_OBJECTS=1", "GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	opts := strictOpts
	for _, args := range [][]string{{"read-tree", "HEAD"}, {"update-index", "-q", "--refresh"}} {
		if _, err := g.runEnv(ctx, dir, 10*time.Minute, env, append(append([]string{}, opts...), args...)...); err != nil {
			return refuse(RefuseGit, "git %s: %s", args[0], truncateStr(err.Error(), 300))
		}
	}
	changed, err := g.runEnv(ctx, dir, 10*time.Minute, env, append(append([]string{}, opts...), "diff-files", "--name-only", "-z", "--")...)
	if err != nil {
		return refuse(RefuseGit, "git diff-files: %s", truncateStr(err.Error(), 300))
	}
	if p := firstPath(changed); p != "" {
		return refuse(RefuseDirty, "changed files, e.g. %s", p)
	}
	tagged, err := strictGit(ctx, g, dir, "ls-files", "-v", "-z")
	if err != nil {
		return refuse(RefuseGit, "git ls-files: %s", truncateStr(err.Error(), 300))
	}
	for e := range strings.SplitSeq(tagged, "\x00") {
		if len(e) > 2 && (e[0] == 'S' || (e[0] >= 'a' && e[0] <= 'z')) {
			return refuse(RefuseDirty, "%s is hidden from git status (assume-unchanged, skip-worktree or sparse checkout)", e[2:])
		}
	}
	others, err := strictGit(ctx, g, dir, "ls-files", "-z", "--others", "--exclude-per-directory=.gitignore")
	if err != nil {
		return refuse(RefuseGit, "git ls-files: %s", truncateStr(err.Error(), 300))
	}
	var untracked []string
	for p := range strings.SplitSeq(others, "\x00") {
		if p != "" {
			untracked = append(untracked, p)
		}
	}
	// An untracked .gitignore can ignore itself and everything beside it: only committed ones may hide files.
	ignored, err := strictGit(ctx, g, dir, "ls-files", "-z", "--others", "--ignored", "--exclude-per-directory=.gitignore")
	if err != nil {
		return refuse(RefuseGit, "git ls-files: %s", truncateStr(err.Error(), 300))
	}
	for p := range strings.SplitSeq(ignored, "\x00") {
		if p != "" && filepath.Base(p) == ".gitignore" {
			untracked = append(untracked, p)
		}
	}
	if len(untracked) > 0 {
		return refuse(RefuseUntracked, "%d untracked file(s), e.g. %s", len(untracked), strings.Join(untracked[:min(len(untracked), 5)], ", "))
	}
	var nested string
	werr := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" && p != filepath.Join(dir, ".git") {
			nested = p[len(dir)+1:]
			return fs.SkipAll
		}
		return nil
	})
	if werr != nil {
		return refuse(RefuseGit, "reading the worktree: %s", truncateStr(werr.Error(), 300))
	}
	if nested != "" {
		return refuse(RefuseUntracked, "a git repository inside the worktree (%s) may hold work of its own", nested)
	}
	return nil
}

// firstPath is the first path of a NUL-separated git list, or "".
func firstPath(out string) string {
	for p := range strings.SplitSeq(out, "\x00") {
		if p != "" {
			return p
		}
	}
	return ""
}

// strictGit runs git for the removal's checks with what the repository's configuration must not change (strictOpts),
// and history is read as it is, without replace
// refs (GIT_NO_REPLACE_OBJECTS), which agents can write to make any commit look like an ancestor of another.
func strictGit(ctx context.Context, g *projectGit, dir string, args ...string) (string, error) {
	return g.runEnv(ctx, dir, 2*time.Minute, []string{"GIT_NO_REPLACE_OBJECTS=1"},
		append(append([]string{}, strictOpts...), args...)...)
}

// strictOpts are the configuration values the removal's checks never take from the repository: full stat comparison,
// case-sensitive names (core.ignoreCase would let an untracked WORK.TXT pass as the tracked work.txt) and file modes.
// The commit-graph file is off too: it can make a commit look like an ancestor of the remote's branches (or hide a
// commit's parents) without reading the commits, and agents can write it.
var strictOpts = []string{"-c", "core.trustctime=true", "-c", "core.checkStat=default", "-c", "core.ignoreCase=false", "-c", "core.fileMode=true",
	"-c", "core.commitGraph=false"}

type listedTree struct {
	branch string
	locked bool
}

// listedWorktree finds dir among repo's linked worktrees (git worktree list), never the main worktree.
func listedWorktree(ctx context.Context, g *projectGit, repo, dir, realDir string) (listedTree, error) {
	list, err := g.run(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return listedTree{}, refuse(RefuseGit, "git worktree list: %s", truncateStr(err.Error(), 300))
	}
	var cur *listedTree
	found, first := false, true
	sc := bufio.NewScanner(strings.NewReader(list))
	for sc.Scan() {
		ln := sc.Text()
		if p, ok := strings.CutPrefix(ln, "worktree "); ok {
			if found {
				break
			}
			if !first && (p == dir || p == realDir || realPath(p) == realDir) {
				found, cur = true, &listedTree{}
			}
			first = false
			continue
		}
		if !found {
			continue
		}
		switch {
		case strings.HasPrefix(ln, "branch "):
			cur.branch = strings.TrimPrefix(strings.TrimPrefix(ln, "branch "), "refs/heads/")
		case ln == "locked" || strings.HasPrefix(ln, "locked "):
			cur.locked = true
		}
	}
	if !found {
		return listedTree{}, refuse(RefuseNotWorktree, "worktrees/%s is not a linked worktree of this repository", filepath.Base(dir))
	}
	return *cur, nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// worktreeLock is the space's worktree lock: a launch holds it while it prepares its worktree and records its work
// folder, a removal only while it checks for runs and marks the worktree (claimWorktree).
func (a *Agent) worktreeLock(spaceID string) func() { return a.runLock("worktrees/" + spaceID) }

// recordWorkdir writes a launch's work folder into the run's directory (workdirFile), as the space folder's real path
// joined with the folder relative to it, so it compares with a removal's resolved worktree path.
func (a *Agent) recordWorkdir(runID, space, work string) error {
	p, err := resolvedWork(space, work)
	if err != nil {
		return err
	}
	rd := a.runDir(runID)
	if err := os.MkdirAll(rd, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(rd, workdirFile+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // a fixed name in the run's own directory
	if err != nil {
		return err
	}
	_, err = f.WriteString(p)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(rd, workdirFile)); err != nil {
		return err
	}
	if d, err := os.Open(rd); err == nil { //nolint:gosec // the run's own directory
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// worktreeInUse names the space's live or launching run that works in dir, in a folder inside it, or in a folder that
// contains it; a live run whose work folder is not recorded (launched by an older agent, or still launching) counts as
// using it. Called under the space's worktree lock.
func (a *Agent) worktreeInUse(ctx context.Context, spaceID, dir string) (string, error) {
	runs, err := a.j.runs(ctx, true)
	if err != nil {
		return "", err
	}
	for _, r := range runs {
		if r.SpaceID != spaceID {
			continue
		}
		b, err := os.ReadFile(filepath.Join(a.runDir(r.RunID), workdirFile)) //nolint:gosec // a fixed name in the run's own directory
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Sprintf("live run %s has no recorded work folder (still launching, or started by an older agent)", r.RunID), nil
		}
		if err != nil {
			return "", err
		}
		w := strings.TrimSpace(string(b))
		if w == "" || !filepath.IsAbs(w) {
			return fmt.Sprintf("live run %s has an unreadable work folder record", r.RunID), nil
		}
		if w = filepath.Clean(w); pathsOverlap(w, dir) {
			return fmt.Sprintf("live run %s works in it", r.RunID), nil
		}
	}
	return "", nil
}

// claimWorktree is a removal's claim (removalHooks.claim): under the space's worktree lock it refuses when a live or
// launching run uses dir, or another removal has it, and otherwise marks dir so launches onto it fail until released.
func (a *Agent) claimWorktree(ctx context.Context, spaceID, dir string) (func(), error) {
	unlock := a.worktreeLock(spaceID)
	a.setHolder(worktreeKey(spaceID), "worktree removal")
	defer func() {
		a.setHolder(worktreeKey(spaceID), "")
		unlock()
	}()
	if who, err := a.worktreeInUse(ctx, spaceID, dir); err != nil {
		return nil, refuse(RefuseLiveRun, "the runs using the worktree are not known: %s", truncateStr(err.Error(), 300))
	} else if who != "" {
		return nil, refuse(RefuseLiveRun, "%s", who)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.removing[dir] {
		return nil, refuse(RefuseLocked, "another removal has the worktree")
	}
	a.removing[dir] = true
	return sync.OnceFunc(func() {
		a.mu.Lock()
		delete(a.removing, dir)
		a.mu.Unlock()
	}), nil
}

// workBeingRemoved reports whether work (a launch's work folder, as the space folder's real path joined with the folder
// relative to it, like recordWorkdir) is, is in, or contains a worktree being removed. Called under the worktree lock.
func (a *Agent) workBeingRemoved(space, work string) bool {
	p, err := resolvedWork(space, work)
	if err != nil {
		return false
	}
	// The marks are copied under a.mu and compared after it is released: pathsOverlap stats the folders.
	a.mu.Lock()
	marks := make([]string, 0, len(a.removing))
	for d := range a.removing {
		marks = append(marks, d)
	}
	a.mu.Unlock()
	for _, d := range marks {
		if pathsOverlap(p, d) {
			return true
		}
	}
	return false
}

// resolvedWork is the one canonical form of a launch's work folder, used by the removal mark check and the record, so
// the two cannot disagree: work resolved through symlinks, or, when it does not exist yet, its deepest existing parent
// resolved with the missing rest joined on (the space folder itself when nothing under it exists).
func resolvedWork(space, work string) (string, error) {
	rel, err := filepath.Rel(space, work)
	if err != nil {
		return "", err
	}
	p := filepath.Clean(work)
	rest := ""
	for {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(r, rest), nil
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(realPath(space), rel), nil
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// pathsOverlap reports whether a and b are the same folder or one is inside the other. Besides comparing the names it
// compares the folders themselves (os.SameFile) at each existing level, so on a case-insensitive filesystem a path that
// differs only by case is still recognised.
func pathsOverlap(a, b string) bool {
	if within(a, b) || within(b, a) {
		return true
	}
	return insideByFile(a, b) || insideByFile(b, a)
}

// insideByFile reports whether p, or one of its parents, is the same folder as base.
func insideByFile(p, base string) bool {
	bi, err := os.Stat(base) //nolint:gosec // only compares the folders' identities
	if err != nil {
		return false
	}
	for {
		pi, err := os.Stat(p) //nolint:gosec // only compares the folders' identities
		if err == nil && os.SameFile(pi, bi) {
			return true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

// within reports whether p is base or inside it.
func within(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// removeWorktree removes a worktree of a configured repository of the space (ADR-0107), through removeWorktreeSafely.
// The fetch uses the repository's configured URL and SpaceMan key, never the URL in the repository's own
// configuration, which agents can change.
// merged are the merged pull requests central knows with the worktree's HEAD (mergedPull checks them against the remote).
func (a *Agent) removeWorktree(ctx context.Context, spaceID, space string, src proto.RepoSource, name string, merged []proto.MergedPull) (removedWorktree, error) {
	g, err := newProjectGit()
	if err != nil {
		return removedWorktree{}, refuse(RefuseGit, "%s", err.Error())
	}
	fetch := func(ctx context.Context, repoDir string) ([]string, error) {
		if src.URL == "" {
			return nil, refuse(RefuseNoRemote, "repository %s has no configured URL to check the work against", src.Path)
		}
		if err := proto.ValidateRepoURL(src.URL, true); err != nil {
			return nil, refuse(RefuseNoRemote, "repository %s: url %s", src.Path, err.Error())
		}
		// A branch pushed after the fetch names a commit the repository lacks: the removal fetches again, and the
		// check fails closed on a commit still missing (removalTips).
		return a.removalTips(ctx, g, spaceID, repoDir, src)
	}
	serial := func(repoDir string) func() { return a.runLock("worktree-remove/" + spaceID + "/" + repoDir) }
	out, err := removeWorktreeSafely(ctx, g, worktreeRemoval{Space: space, Repo: src.Path, Name: name}, removalHooks{
		fetch: fetch,
		merged: func(ctx context.Context, _, head string) (int64, error) {
			return mergedPull(ctx, g, src, merged, head)
		},
		claim:  func(ctx context.Context, dir string) (func(), error) { return a.claimWorktree(ctx, spaceID, dir) },
		serial: serial,
	})
	// A worktree that is gone, before this removal or while it ran (another removal of it finished), counts as removed once
	// git has no entry for it either. Only a refusal is looked at again.
	if code := RefusalCode(err); code == "" || code == RefuseInvalid {
		return out, err
	}
	gone, locked, entry, _ := worktreeGone(space, src.Path, name)
	dir := filepath.Join(space, "worktrees", name)
	switch {
	case locked:
		return out, refuse(RefuseLocked, "git has worktrees/%s locked", name)
	case !gone:
		return out, err
	case entry == "":
		if _, lerr := os.Lstat(dir); !errors.Is(lerr, fs.ErrNotExist) {
			return out, err // an empty folder this repository knows nothing about
		}
		out.Path = "worktrees/" + name
		return out, nil
	}
	// The entry goes too, so that its branch is free again, or the refusal says what it holds.
	release, err := a.claimWorktree(ctx, spaceID, filepath.Join(realPath(filepath.Dir(dir)), name))
	if err != nil {
		return out, err
	}
	defer release()
	e, err := dropGoneWorktree(ctx, g, space, src.Path, name)
	if err != nil {
		return out, err
	}
	out.Path, out.Branch, out.Head = "worktrees/"+name, e.branch, e.head // Allowed stays: why the removal had begun
	return out, nil
}

// worktreeGone reports whether nothing (or only an empty folder) is at worktrees/<name> of the space and nothing says
// the worktree is elsewhere or only away for a while. gone needs all of: the repository's main folder reached without a
// symbolic link; a real, readable worktrees folder of the space; nothing at the name in it (nothingAt); and no entry of
// the repository for it that records another folder (git worktree move), that another folder of the worktrees folder
// still uses (renamed), or that git has locked. locked reports the last case. Whatever can't be read gives neither, so
// the caller keeps its refusal. entry is the folder of git's entry for a gone worktree in the repository's
// .git/worktrees, or "" when git has none. why names what keeps it from being certain, or is "".
//
// A folder moved by hand to outside the worktrees folder can't be told from a deleted one (dropGoneWorktree).
func worktreeGone(space, repo, name string) (gone, locked bool, entry, why string) {
	unknown := func(format string, args ...any) (bool, bool, string, string) {
		return false, false, "", fmt.Sprintf(format, args...)
	}
	rel := filepath.FromSlash(repo)
	repoDir := filepath.Join(space, rel)
	if noSymlinkParents(space, rel) != nil {
		return unknown("the repository folder %s goes through a symbolic link", repo)
	}
	if fi, err := os.Lstat(repoDir); err != nil || !fi.IsDir() || !isRepoDir(repoDir) {
		return unknown("%s is not a repository's main folder", repo)
	}
	root := filepath.Join(space, "worktrees")
	if fi, err := os.Lstat(root); err != nil || !fi.IsDir() {
		return unknown("worktrees is not a folder of the space")
	}
	// Listing the folder also shows that it can be read.
	folders, err := os.ReadDir(root)
	if err != nil {
		return unknown("the worktrees folder can't be read")
	}
	dir := filepath.Join(root, name)
	if !nothingAt(dir) {
		return unknown("something is at worktrees/%s", name)
	}
	// The entries the folders of the worktrees folder use, by their .git files.
	var used []fs.FileInfo
	for _, f := range folders {
		if !f.IsDir() {
			continue
		}
		folder := filepath.Join(root, f.Name())
		git := filepath.Join(folder, ".git")
		if fi, err := os.Lstat(git); errors.Is(err, fs.ErrNotExist) || (err == nil && fi.IsDir()) {
			continue // no linked worktree
		}
		line, err := readGitLink(git)
		p, ok := strings.CutPrefix(line, "gitdir: ")
		if err != nil || !ok {
			return unknown("%s is not a link to a worktree's entry that SpaceMan can read, so it may be this worktree renamed (fix or remove that file)",
				shownPath("worktrees/"+f.Name()+"/.git"))
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(folder, p)
		}
		if fi, err := os.Stat(p); err == nil {
			used = append(used, fi)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return unknown("what %s names can't be read", shownPath("worktrees/"+f.Name()+"/.git"))
		}
	}
	admin := filepath.Join(repoDir, ".git", "worktrees")
	entries, err := os.ReadDir(admin)
	if errors.Is(err, fs.ErrNotExist) {
		return true, false, "", "" // git has no linked worktree at all
	}
	if err != nil {
		return unknown("git's worktree entries can't be read")
	}
	elsewhere := false
	for _, e := range entries {
		ent := filepath.Join(admin, e.Name())
		// git names an entry after the folder it was added at, with a number when the name was taken, and keeps the name
		// when the worktree is moved.
		named := e.Name() == name
		line, err := readGitLink(filepath.Join(ent, "gitdir"))
		if errors.Is(err, fs.ErrNotExist) && !named {
			continue
		}
		if err != nil {
			return unknown("the gitdir file of git's entry %s can't be read", shownPath(e.Name()))
		}
		if !filepath.IsAbs(line) {
			line = filepath.Join(ent, line)
		}
		at := filepath.Dir(line)
		here := filepath.Base(at) == name && (filepath.Clean(filepath.Dir(at)) == root || realPath(filepath.Dir(at)) == realPath(root))
		if !here {
			suffix, numbered := strings.CutPrefix(e.Name(), name)
			numbered = numbered && suffix != "" && strings.Trim(suffix, "0123456789") == "" && filepath.Base(at) != e.Name()
			if named || numbered || filepath.Base(at) == name {
				elsewhere = true
			}
			continue
		}
		if _, err := os.Lstat(filepath.Join(ent, "locked")); err == nil {
			return false, true, "", ""
		} else if !errors.Is(err, fs.ErrNotExist) {
			return unknown("whether git has it locked can't be told")
		}
		fi, err := os.Stat(ent)
		if err != nil {
			return unknown("git's entry %s can't be read", shownPath(e.Name()))
		}
		if slices.ContainsFunc(used, func(u fs.FileInfo) bool { return os.SameFile(u, fi) }) {
			return unknown("a folder of worktrees uses git's entry %s: it was renamed there", shownPath(e.Name()))
		}
		if entry != "" {
			return unknown("git has two entries for this folder")
		}
		entry = ent
	}
	if elsewhere {
		return unknown("git has an entry of that name for another folder")
	}
	return true, false, entry, ""
}

// readGitLink reads the one line of a worktree's .git file or of an entry's gitdir file. Agents can write both, so only
// a small regular file is read (opening a pipe there would block).
func readGitLink(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 4096 {
		return "", fmt.Errorf("%s is not a git link file", filepath.Base(path))
	}
	b, err := os.ReadFile(path) //nolint:gosec // a small regular file inside the space
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}
