package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/memory"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// kbAccept merges a KB proposal on the node (ADR-0026): the commit must be on the session's branch; the target moves by
// fast-forward or a clean merge built without touching any checkout, after the KB's validator passed on the result, and
// only if the target still points where it did. A conflict or a failed check leaves everything as it was.
func (a *Agent) kbAccept(ctx context.Context, c proto.Command, p proto.KBAcceptPayload) proto.KBResult {
	res := proto.KBResult{CommandID: c.CommandID, ProposalID: p.ProposalID, Result: proto.KBFailed}
	fail := func(format string, args ...any) proto.KBResult {
		res.Detail = fmt.Sprintf(format, args...)
		return res
	}
	g, err := memory.NewGit()
	if err != nil {
		return fail("git is not installed on this node")
	}
	l, ok := a.lease(c.SpaceID, c.Generation)
	if !ok {
		return fail("no valid lease for this space")
	}
	if !memory.ValidCommit(p.Commit) || !validRef(p.Branch) || !validRef(p.Target) || p.Repo == "" {
		return fail("invalid acceptance request")
	}
	space := a.spaceDir(l.Workdir)
	repo := filepath.Join(space, filepath.Clean("/"+p.Repo))
	if _, err := g.Run(ctx, repo, nil, "rev-parse", "--git-dir"); err != nil {
		return fail("%s is not a git repository", p.Repo)
	}
	if !g.IsAncestor(ctx, repo, p.Commit, "refs/heads/"+p.Branch) {
		return fail("commit %s is not on the session's branch %s", p.Commit, p.Branch)
	}
	// A checkout that has the target (the repository's own, or a linked worktree) is advanced together with the ref,
	// so it never ends up behind its branch; see checkedOutAt.
	holders, err := checkedOutAt(ctx, g, repo, p.Target)
	if err != nil {
		return fail("cannot list the worktrees of %s: %v", p.Repo, err)
	}
	// Only the repository's own checkout is advanced. A linked worktree is written by agents and its .git is a pointer
	// file, which the node's Git guard refuses to run in; a target held by one is left alone and the proposal fails.
	for _, h := range holders {
		if filepath.Clean(h) != filepath.Clean(repo) && !sameDir(h, repo) {
			return fail("the base branch %s is checked out in the linked worktree %s; SpaceMan does not move it there. Check out another branch or remove that worktree, then accept the proposal again", p.Target, h)
		}
	}
	old := g.RevParse(ctx, repo, "refs/heads/"+p.Target)
	if old == "" {
		return fail("the base branch %s does not exist", p.Target)
	}
	// A rebase of the target in any worktree makes its checkout look detached, so the ref would move under it.
	if msg := rebaseOnTarget(ctx, g, repo, p.Target); msg != "" {
		return fail("%s", msg)
	}
	next := p.Commit
	id := &memory.Identity{Name: "SpaceMan KB acceptance", Email: "kb@spaceman.invalid"}
	if !g.IsAncestor(ctx, repo, old, p.Commit) {
		tree, err := g.Run(ctx, repo, nil, "merge-tree", "--write-tree", "--name-only", "--messages", old, p.Commit)
		if err != nil {
			res.Result = proto.KBConflict
			return fail("the proposal conflicts with %s: %s", p.Target, conflictFiles(tree))
		}
		t := strings.TrimSpace(strings.SplitN(tree, "\n", 2)[0])
		out, err := g.Run(ctx, repo, id, "commit-tree", t, "-p", old, "-p", p.Commit, "-m", p.Message)
		if err != nil {
			return fail("merge commit: %v", err)
		}
		next = strings.TrimSpace(out)
	}
	held := ""
	if len(holders) == 1 {
		held = holders[0]
		if msg := checkoutReady(ctx, g, held, p.Target, old); msg != "" {
			return fail("%s", msg)
		}
	}
	if len(p.Validator) > 0 {
		if msg, err := a.kbValidate(ctx, g, repo, next, p); err != nil {
			return fail("the KB's check failed: %v\n%s", err, msg)
		}
	}
	if msg := rebaseOnTarget(ctx, g, repo, p.Target); msg != "" {
		return fail("%s", msg)
	}
	if held != "" {
		// The checkout is checked again right before the move: it may have changed while the validator ran.
		if msg := checkoutReady(ctx, g, held, p.Target, old); msg != "" {
			return fail("%s", msg)
		}
		// next descends from old, so this only moves the branch (compare-and-swap through the index lock) and brings
		// the files and the index along. --no-overwrite-ignore keeps an ignored local file the new tree adds (git
		// otherwise replaces it silently); an untracked file in the way fails the merge and moves nothing.
		// --no-verify-signatures: merge.verifySignatures in the repository's config would make git refuse the merge
		// commit SpaceMan builds (it is unsigned) with a reason that has nothing to do with the checkout. The proposal
		// was already vetted (session branch, validator, compare-and-swap), and the setting is only ever disabled for
		// this one fast-forward, never changed. Surfacing git's reason instead would make every acceptance fail in
		// such a repository.
		if _, err := g.Run(ctx, held, nil, "merge", "--ff-only", "--quiet", "--no-overwrite-ignore", "--no-verify-signatures", next); err != nil {
			if g.RevParse(ctx, repo, "refs/heads/"+p.Target) == old {
				return fail("cannot advance the checkout %s of %s; files there would be overwritten or the checkout changed, nothing was moved: %v", held, p.Target, err)
			}
			return fail("%s moved while the proposal was checked, or its checkout %s changed; accept it again", p.Target, held)
		}
		// Both must now be the new tip; anything else means another writer moved them. Nothing is reset or forced.
		// The merge has landed by now, so a difference is only reported: the proposal is accepted, with the tips
		// that were observed, and nothing is undone.
		if a.kbAfterMerge != nil {
			a.kbAfterMerge()
		}
		head, tip := g.RevParse(ctx, held, "HEAD"), g.RevParse(ctx, repo, "refs/heads/"+p.Target)
		if head != next || tip != next {
			res.Result, res.Merged = proto.KBMerged, next
			res.Detail = fmt.Sprintf("the proposal was merged as %s, but %s and the checkout's HEAD were seen at %s and %s afterwards: another writer moved them. Nothing was reset; check the branch", next, p.Target, orUnknown(tip), orUnknown(head))
			return res
		}
	} else if _, err := g.Run(ctx, repo, nil, "update-ref", "refs/heads/"+p.Target, next, old); err != nil {
		return fail("%s moved while the proposal was checked; accept it again", p.Target)
	}
	res.Result, res.Merged = proto.KBMerged, next
	return res
}

// orUnknown names a commit that could not be resolved, so a note never shows an empty value.
func orUnknown(sha string) string {
	if sha == "" {
		return "unknown"
	}
	return sha
}

// checkedOutAt returns the work trees (the repository's own checkout or linked worktrees) that have the branch checked out.
func checkedOutAt(ctx context.Context, g *memory.Git, repo, branch string) ([]string, error) {
	list, err := g.Run(ctx, repo, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, block := range strings.Split(list, "\n\n") {
		var path string
		match := false
		for _, l := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(l, "worktree "):
				path = strings.TrimPrefix(l, "worktree ")
			case l == "branch refs/heads/"+branch:
				match = true
			}
		}
		if match && path != "" {
			out = append(out, path)
		}
	}
	return out, nil
}

func sameDir(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// rebaseOnTarget reports a rebase of the branch in progress in the repository or any linked worktree ("" when none).
// The state files are read directly: a linked worktree is not a place the Git guard runs in.
func rebaseOnTarget(ctx context.Context, g *memory.Git, repo, branch string) string {
	out, err := g.Run(ctx, repo, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return fmt.Sprintf("cannot find the git directory of the repository: %v", err)
	}
	common := strings.TrimSpace(out)
	dirs := []string{common}
	if ents, err := os.ReadDir(filepath.Join(common, "worktrees")); err == nil {
		for _, e := range ents {
			dirs = append(dirs, filepath.Join(common, "worktrees", e.Name()))
		}
	}
	for _, d := range dirs {
		for _, sub := range []string{"rebase-merge", "rebase-apply"} {
			b, err := os.ReadFile(filepath.Join(d, sub, "head-name")) //nolint:gosec // git's own state file under the repository's git dir
			if err == nil && strings.TrimSpace(string(b)) == "refs/heads/"+branch {
				where := filepath.Dir(d)                                           // the repository's own checkout
				if b, err := os.ReadFile(filepath.Join(d, "gitdir")); err == nil { //nolint:gosec // git's own pointer file under the repository's git dir
					where = filepath.Dir(strings.TrimSpace(string(b))) // a linked worktree's .git file
				}
				return fmt.Sprintf("a rebase of %s is in progress in %s; finish or abort it, then accept the proposal again", branch, where)
			}
		}
	}
	return ""
}

// checkoutReady reports why a checkout cannot be advanced from old ("" when it can): HEAD and the branch must both
// still be at old, no merge, cherry-pick or revert may be in progress, and there must be no uncommitted or staged
// change to tracked files. Untracked files alone do not block; the merge itself refuses to overwrite one. Nothing is changed.
func checkoutReady(ctx context.Context, g *memory.Git, dir, branch, old string) string {
	if head := g.RevParse(ctx, dir, "HEAD"); head != old || g.RevParse(ctx, dir, "refs/heads/"+branch) != old {
		return fmt.Sprintf("%s moved while the proposal was checked; accept it again", branch)
	}
	for _, state := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		if g.RevParse(ctx, dir, state) != "" {
			return fmt.Sprintf("a %s is in progress in the checkout %s of %s; finish or abort it, then accept the proposal again", state, dir, branch)
		}
	}
	st, err := g.Run(ctx, dir, nil, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return fmt.Sprintf("cannot read the state of the checkout %s of %s: %v", dir, branch, err)
	}
	if strings.TrimSpace(st) != "" {
		return fmt.Sprintf("the checkout %s has %s checked out and has uncommitted changes; commit, stash or discard them, then accept the proposal again", dir, branch)
	}
	return ""
}

// conflictFiles extracts the conflicting paths from merge-tree output (the tree line, then file names, then messages).
func conflictFiles(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var files []string
	for _, l := range lines[min(1, len(lines)):] {
		if l == "" {
			break
		}
		files = append(files, l)
	}
	if len(files) == 0 {
		return "see the session's branch"
	}
	return strings.Join(files, ", ")
}

func validRef(s string) bool {
	return s != "" && len(s) <= 200 && !strings.Contains(s, "..") && !strings.HasPrefix(s, "-") && !strings.ContainsAny(s, " ~^:?*[\\\x00")
}

// kbValidate runs the KB's validator in a temporary worktree of the candidate commit, with a bounded time and a
// minimal environment, and removes the worktree afterwards.
func (a *Agent) kbValidate(ctx context.Context, g *memory.Git, repo, commit string, p proto.KBAcceptPayload) (string, error) {
	tmp, err := os.MkdirTemp(filepath.Join(a.o.DataDir), kbCheckPrefix)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	dir := filepath.Join(tmp, "tree")
	if _, err := g.Run(ctx, repo, nil, "worktree", "add", "--quiet", "--detach", dir, commit); err != nil {
		return "", err
	}
	defer func() {
		ctx := context.WithoutCancel(ctx)
		if _, err := g.Run(ctx, repo, nil, "worktree", "remove", "--force", dir); err != nil {
			// The validator may have broken its checkout; without the folder git drops the entry. Never a prune: it would
			// drop the entries of other worktrees that are away.
			_ = os.RemoveAll(dir)
			_, _ = g.Run(ctx, repo, nil, "worktree", "remove", "--force", dir)
		}
	}()
	timeout := time.Duration(p.Timeout) * time.Second
	if timeout <= 0 || timeout > 10*time.Minute {
		timeout = 2 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, p.Validator[0], p.Validator[1:]...) //nolint:gosec // the KB's validator, configured by its administrators (ADR-0026)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "LANG=C.UTF-8", "SPACEMAN_KB_CHECK=1"}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	msg := memory.RedactText(out.String()) // before the cut, which could remove the "@" that ends a password
	if len(msg) > 1500 {
		msg = "…" + msg[len(msg)-1500:]
	}
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return msg, fmt.Errorf("timed out after %s", timeout)
	}
	return msg, err
}

// kbCheckPrefix starts the name of a validation's temporary folder in the data folder; its checkout is "tree" below it.
const kbCheckPrefix = "kb-check-"

// sweepKBChecks removes what a validation left behind when the agent stopped during it: its temporary folder and git's
// entry for the checkout in it, which would otherwise stay for good and, as a worktree outside the space, block a
// relocation. Both are the agent's own. Run before central is connected, so that no validation is running.
func (a *Agent) sweepKBChecks(ctx context.Context) {
	found, err := filepath.Glob(filepath.Join(a.o.DataDir, kbCheckPrefix+"*"))
	if err != nil {
		return
	}
	g, err := newProjectGit()
	for _, tmp := range found {
		tree := filepath.Join(tmp, "tree")
		var repo string
		if adm, lerr := gitLinkTarget(tree); lerr == nil && filepath.Base(filepath.Dir(adm)) == "worktrees" {
			// Only an entry that names this checkout back, of a repository in a space folder.
			common := filepath.Dir(filepath.Dir(adm))
			if at, there := entryWorktree(adm); there && realPath(at) == realPath(tree) && inSpace(filepath.Join(a.o.DataDir, "spaces"), common) {
				repo = filepath.Dir(common)
			}
		}
		if rerr := os.RemoveAll(tmp); rerr != nil {
			a.log.Warn("remove a left KB check folder", obs.Err(rerr))
			continue
		}
		if repo != "" && err == nil {
			if _, werr := g.run(ctx, repo, "worktree", "remove", "--force", tree); werr != nil {
				a.log.Warn("drop a left KB check worktree", obs.Err(werr))
			}
		}
	}
}

// handleKBAccept runs an acceptance in the background and reports its result; the result is journaled so it can be
// reported again after a reconnect.
func (a *Agent) handleKBAccept(ctx context.Context, c proto.Command) {
	var p proto.KBAcceptPayload
	if err := json.Unmarshal(c.Payload, &p); err != nil {
		a.ack(ctx, c, proto.AckRejected, "bad kb.accept payload")
		return
	}
	a.ack(ctx, c, proto.AckAccepted, "")
	a.goTrack(func() {
		ctx := context.WithoutCancel(ctx)
		res := a.kbAccept(ctx, c, p)
		b, _ := json.Marshal(res)
		a.j.commandDone(ctx, c.CommandID, "done", string(b))
		_ = a.send(ctx, proto.TypeKBResult, res)
	})
}

// resendKBResults reports recent acceptance results again (central ignores those it already has).
func (a *Agent) resendKBResults(ctx context.Context) {
	rows, err := a.j.s.ReadDB().QueryContext(ctx, `SELECT reason FROM commands WHERE kind = ? AND state = 'done' AND updated_at > ?`,
		proto.CmdKBAccept, a.now().Add(-24*time.Hour).UnixMicro())
	if err != nil {
		return
	}
	defer rows.Close()
	var results []proto.KBResult
	for rows.Next() {
		var reason string
		var r proto.KBResult
		if rows.Scan(&reason) == nil && json.Unmarshal([]byte(reason), &r) == nil && r.ProposalID != "" {
			results = append(results, r)
		}
	}
	if rows.Err() != nil {
		return
	}
	for _, r := range results {
		_ = a.send(ctx, proto.TypeKBResult, r)
	}
}
