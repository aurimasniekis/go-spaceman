package agent

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/memory"
)

// gitContext is ctx without its cancellation but with its deadline, at most max from now: the context for git that
// writes a memory checkout (its index or refs). A cancellation (a shutdown, a dropped connection, a flush that is no
// longer wanted) must not signal git in the middle of a write: a git stopped there can leave .git/index.lock behind,
// and every later git in the checkout then fails with "File exists". The caller checks the original context between
// commands instead, so a cancellation stops the work at the next command; only the deadline (a hung git) still ends
// git itself.
func gitContext(ctx context.Context, maxWait time.Duration) (context.Context, context.CancelFunc) {
	limit := time.Now().Add(maxWait)
	if d, ok := ctx.Deadline(); ok && d.Before(limit) {
		limit = d
	}
	return context.WithDeadline(context.WithoutCancel(ctx), limit)
}

// staleLockAge is how old an instance checkout's index.lock must be before a checkpoint treats it as left behind by a
// killed git. It is longer than any git SpaceMan itself runs there (checkpointDeadline, then KillDelay until SIGKILL),
// so age alone already rules out SpaceMan's own gits; the other conditions are in clearStaleIndexLock.
var staleLockAge = 2*checkpointDeadline + memory.KillDelay

// clearStaleIndexLock is the backstop for a git that was killed mid-write anyway (its deadline passed and it ignored
// SIGTERM for KillDelay): it removes the instance checkout's .git/index.lock when nothing can still hold it, so the
// checkout does not stay uncheckpointed for ever. The collection lock is held and the guard has accepted the
// checkout. A lock is removed only when all of these hold:
//
//   - No git of SpaceMan's own runs in the checkout: every git that takes index.lock there runs under the collection
//     lock, and the status reads outside it run with GIT_OPTIONAL_LOCKS=0 (RunCheckoutNoLocks).
//   - The agent cannot be running git there: the instance has no live run on the node, or its run is between turns
//     (idleReason), not taken over by an operator.
//   - The lock is a regular file older than staleLockAge.
//
// The files are reached through an os.Root on the checkout and on its .git, and every component is looked at without
// following links (as guard does), so a symlinked .git can never make the daemon remove another repository's lock.
func (m *memManager) clearStaleIndexLock(ctx context.Context, inst, instance string) {
	top, err := os.OpenRoot(inst)
	if err != nil {
		return
	}
	defer func() { _ = top.Close() }()
	if fi, err := top.Lstat(".git"); err != nil || !fi.IsDir() {
		return
	}
	root, err := top.OpenRoot(".git")
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	fi, err := root.Lstat("index.lock")
	if err != nil || !fi.Mode().IsRegular() || time.Since(fi.ModTime()) < staleLockAge {
		return
	}
	if r := m.idleReason(ctx, instance); r != "" && r != ffNoLiveRun {
		return // the agent may be running git in its checkout right now
	}
	if err := root.Remove("index.lock"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
	m.a.log.Warn("removed a stale index.lock from a memory checkout", slog.String("memory.instance", instance),
		slog.Duration("age", time.Since(fi.ModTime()).Round(time.Second)))
}
