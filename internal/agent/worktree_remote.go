package agent

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Batched removals share the remote check (ADR-0107 decision 9). A removal needs the remote's commits in the
// repository (a fetch of every branch, slow, under the space's repository lock) and the remote's own list of its
// branches (git ls-remote, quick). Removals of one repository share the fetch: one that ran or started within
// removalFetchFresh counts for them all. Each removal still gets a listing that started after it asked, so the
// commits that vouch for its work are exactly as current as before: a branch deleted or rewritten on the remote stops
// counting at once. A listing naming a commit the shared fetch did not bring (pushed after it) gets a fetch that
// started after the listing; if that fails the removal is refused, and if the commit is still missing the history
// check fails closed on it as before. Which fetch brought the objects never matters for safety: an object proves
// nothing by being there, only the listing's commits vouch.

// removalFetchFresh is how long a successful fetch counts for later removals of the same repository.
var removalFetchFresh = 60 * time.Second

// remoteCall is one fetch or listing that removals share.
type remoteCall struct {
	stamp uint64    // the order of starts across all removal calls of the agent
	start time.Time // when it started (a.now())
	done  chan struct{}
	tips  []string // a listing's commits
	err   error
}

// remoteFlight runs one call of its kind at a time and lets removals share it.
type remoteFlight struct {
	mu      sync.Mutex
	running *remoteCall
	last    *remoteCall // the last call that succeeded
}

// removalRemote is the shared remote state of one repository of a space: its fetch and its listing.
type removalRemote struct {
	fetch, list remoteFlight
}

// do returns a call ok accepts: the last successful one, one in flight (waited for), or a new one it runs itself. A
// call in flight that ok does not accept is waited for and then not used. A joined call's error is returned: the
// removal fails closed, and a later one starts a call of its own, since a failure is never kept as the last call.
func (f *remoteFlight) do(ctx context.Context, a *Agent, ok func(*remoteCall) bool, run func(context.Context) ([]string, error)) (*remoteCall, error) {
	for {
		f.mu.Lock()
		if c := f.last; c != nil && ok(c) {
			f.mu.Unlock()
			return c, nil
		}
		if c := f.running; c != nil {
			f.mu.Unlock()
			select {
			case <-c.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if ok(c) {
				return c, c.err
			}
			continue
		}
		c := &remoteCall{stamp: a.rmStamp.Add(1), start: a.now(), done: make(chan struct{})}
		f.running = c
		f.mu.Unlock()
		// The call runs to its end even when this removal's context ends: others may be waiting for it (git's own
		// timeouts bound it).
		c.tips, c.err = run(context.WithoutCancel(ctx))
		f.mu.Lock()
		f.running = nil
		if c.err == nil {
			f.last = c
		}
		f.mu.Unlock()
		close(c.done)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return c, c.err
	}
}

// removalRemoteFor is the shared remote state of a space's repository folder and configured URL.
func (a *Agent) removalRemoteFor(spaceID, repoDir, url string) *removalRemote {
	key := spaceID + "\x00" + repoDir + "\x00" + url
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.rmRemotes == nil {
		a.rmRemotes = map[string]*removalRemote{}
	}
	r := a.rmRemotes[key]
	if r == nil {
		r = &removalRemote{}
		a.rmRemotes[key] = r
	}
	return r
}

// removalTips is a removal's fetch hook (removalHooks.fetch): the remote's commits in the repository, through a fetch
// shared with the repository's other removals, and the commits the remote lists, from a listing that started after
// this removal asked.
func (a *Agent) removalTips(ctx context.Context, g *projectGit, spaceID, repoDir string, src proto.RepoSource) ([]string, error) {
	asked, now := a.rmStamp.Load(), a.now()
	r := a.removalRemoteFor(spaceID, repoDir, src.URL)
	fetch := func(ctx context.Context) ([]string, error) {
		auth, err := newRepoAuth(ctx, src)
		if err != nil {
			return nil, err
		}
		defer auth.Close()
		defer a.lockHeld(a.repoLock(spaceID), repoKey(spaceID), "worktree removal")()
		name := g.remoteName(ctx, repoDir, src.URL)
		// The fetch brings the remote's commits into the repository (as fetchSource does: tracking refs only, nothing
		// pruned).
		if _, err := g.runEnv(ctx, repoDir, fetchTimeout, auth.Env(), "fetch", "--quiet", "--no-tags", "--", src.URL,
			"+refs/heads/*:refs/remotes/"+name+"/*"); err != nil {
			return nil, sshError(err, src.SSHKey != "")
		}
		return nil, nil
	}
	f, err := r.fetch.do(ctx, a, func(c *remoteCall) bool { return !c.start.Before(now.Add(-removalFetchFresh)) }, fetch)
	if err != nil {
		return nil, err
	}
	// The remote's own list of its branches says what it has, never the repository's refs, which agents can write.
	l, err := r.list.do(ctx, a, func(c *remoteCall) bool { return c.stamp > asked }, func(ctx context.Context) ([]string, error) {
		auth, err := newRepoAuth(ctx, src)
		if err != nil {
			return nil, err
		}
		defer auth.Close()
		ls, err := g.runEnv(ctx, repoDir, lsRemoteBudget, auth.Env(), "ls-remote", "--heads", "--", src.URL)
		if err != nil {
			return nil, sshError(err, src.SSHKey != "")
		}
		var tips []string
		for ln := range strings.SplitSeq(strings.TrimSpace(ls), "\n") {
			if sha, _, ok := strings.Cut(ln, "\t"); ok {
				tips = append(tips, sha)
			}
		}
		return tips, nil
	})
	if err != nil {
		return nil, err
	}
	tips := append([]string(nil), l.tips...)
	// A commit pushed after the shared fetch: fetch again, with a fetch that started after the listing did.
	if f.stamp < l.stamp && a.missingTips(ctx, g, repoDir, tips) {
		if _, err := r.fetch.do(ctx, a, func(c *remoteCall) bool { return c.stamp > l.stamp }, fetch); err != nil {
			return nil, err
		}
	}
	return tips, nil
}

// missingTips reports whether the repository lacks one of the listed commits, or whether that is not known. It only
// decides whether to fetch again; the removal's history check reads the commits itself and fails on a missing one.
func (a *Agent) missingTips(ctx context.Context, g *projectGit, repoDir string, tips []string) bool {
	want := map[string]bool{}
	for _, t := range tips {
		if !proto.IsObjectID(t) {
			return false // refused by the removal anyway
		}
		want[t] = true
	}
	if len(want) == 0 {
		return false
	}
	args := []string{"rev-list", "--no-walk", "--ignore-missing"}
	for t := range want {
		args = append(args, t)
	}
	out, err := strictGit(ctx, g, repoDir, args...)
	if err != nil {
		return true
	}
	for ln := range strings.SplitSeq(out, "\n") {
		delete(want, strings.TrimSpace(ln))
	}
	return len(want) > 0
}
