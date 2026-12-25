package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/memory"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// prepareWorktree gives a writer its own git worktree (SM-REPO-002): space/worktrees/<branch>, a worktree of the
// repository at space/<repo> on the branch (created from the base when it does not exist). An existing worktree of
// that repository at that folder is reused while the folder is there. When the folder is gone, git's entry for that one
// folder is dropped and the worktree is checked out again (dropMissingWorktree). No file or branch is ever reset,
// deleted, forced or pushed (SM-REPO-006), and git
// runs with the node's own environment, so the node's git configuration and credentials are used, never replaced
// (SM-REPO-005), with hooks and fsmonitor disabled. It returns the worktree folder.
// worktreeDir is the folder of the worktree a launch uses: the branch's name in the space's worktrees folder.
func worktreeDir(space string, w proto.Worktree) string {
	return filepath.Join(space, "worktrees", strings.ReplaceAll(w.Branch, "/", "-"))
}

func prepareWorktree(ctx context.Context, space string, w proto.Worktree) (string, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return "", errors.New("git is not installed on this node")
	}
	repo := filepath.Join(space, filepath.Clean("/"+w.Repo))
	dir := worktreeDir(space, w)
	// git runs with the node's configuration and credentials but with hooks and fsmonitor off, and not at all when
	// the repository's own configuration would run a program: agents can write the repository's .git, and the daemon
	// must not run their code (security review SR-M03).
	raw := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, git, append(append(append([]string{}, safeGitOpts...), "-C", repo), args...)...) //nolint:gosec // fixed git subcommands; validated names
		cmd.Env = gitEnv()
		memory.TermFirst(cmd)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			msg := strings.TrimSpace(errb.String())
			if len(msg) > 300 {
				msg = msg[:300]
			}
			return "", fmt.Errorf("git %s: %s", args[0], msg)
		}
		return out.String(), nil
	}
	guard := func() error {
		list, err := raw(memory.ConfigListArgs...)
		if err != nil {
			return err
		}
		return memory.UnsafeConfig(list, true)
	}
	run := func(args ...string) (string, error) {
		if err := guard(); err != nil {
			return "", err
		}
		return raw(args...)
	}
	if _, err := raw("rev-parse", "--git-dir"); err != nil {
		return "", fmt.Errorf("%s is not a git repository", w.Repo)
	}
	if err := guard(); err != nil {
		return "", fmt.Errorf("%s: %w", w.Repo, err)
	}
	// Before the listing is matched: with the worktrees folder deleted too, its real path would not be known.
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	list, err := run("worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	realDir := dir
	if r, err := filepath.EvalSymlinks(filepath.Dir(dir)); err == nil {
		realDir = filepath.Join(r, filepath.Base(dir))
	}
	if entry, ok := findWorktreeEntry(list, dir, realDir); ok {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			return dir, nil // already this repository's worktree: reuse it as it is
		}
		if err := dropMissingWorktree(run, entry); err != nil {
			return "", fmt.Errorf("worktrees/%s is gone, but git's entry for it in %s stays: %w", filepath.Base(dir), w.Repo, err)
		}
	} else if _, err := os.Stat(dir); err == nil {
		return "", fmt.Errorf("worktrees/%s exists but is not a worktree of %s; SpaceMan does not overwrite it", filepath.Base(dir), w.Repo)
	}
	if _, err := run("rev-parse", "--verify", "--quiet", "refs/heads/"+w.Branch); err == nil {
		_, err = run("worktree", "add", dir, w.Branch)
		return dir, err
	}
	base := w.Base
	if base == "" {
		base = "HEAD"
	}
	_, err = run("worktree", "add", "-b", w.Branch, dir, base)
	return dir, err
}

// worktreeEntry is one worktree as "git worktree list --porcelain" shows it.
type worktreeEntry struct {
	path, head string
	detached   bool
}

// findWorktreeEntry returns the listed worktree at one of the paths.
func findWorktreeEntry(list string, paths ...string) (worktreeEntry, bool) {
	for block := range strings.SplitSeq(list, "\n\n") {
		var e worktreeEntry
		for line := range strings.SplitSeq(block, "\n") {
			key, value, _ := strings.Cut(line, " ")
			switch key {
			case "worktree":
				e.path = value
			case "HEAD":
				e.head = value
			case "detached":
				e.detached = true
			}
		}
		if slices.Contains(paths, e.path) {
			return e, true
		}
	}
	return worktreeEntry{}, false
}

// dropMissingWorktree drops git's entry of a worktree whose folder is gone, so the folder can be checked out again. Only
// that entry goes: "git worktree prune" would also drop the entries of other worktrees that are away. A folder moved by
// hand can't be told from a deleted one, so an entry holding the only reference to a commit (a detached HEAD no ref
// contains) is kept and the launch fails. git itself refuses to remove a locked worktree.
func dropMissingWorktree(git func(args ...string) (string, error), e worktreeEntry) error {
	if e.detached {
		refs, err := git("for-each-ref", "--count=1", "--contains", e.head)
		if err != nil {
			return err
		}
		if strings.TrimSpace(refs) == "" {
			return fmt.Errorf("its detached HEAD %s is on no branch or tag; keep it with \"git branch <name> %s\", then launch again", e.head, e.head)
		}
	}
	_, err := git("worktree", "remove", e.path)
	return err
}
