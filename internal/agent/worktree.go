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
// that repository at that folder is reused while it is a checkout. When the folder is gone or empty, git's entry for that
// one folder is dropped, if that loses nothing (dropGoneWorktree), and the worktree is checked out again. No file or
// branch is ever reset, deleted, forced or pushed (SM-REPO-006), and git runs with the node's own environment, so the
// node's git configuration and credentials are used, never replaced (SM-REPO-005), with hooks and fsmonitor disabled. It
// returns the worktree folder.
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
		cmd := exec.CommandContext(ctx, git, append(append(append([]string{}, safeGitOpts...), "-C", repo), memory.NoSubmodules(args)...)...) //nolint:gosec // fixed git subcommands; validated names
		cmd.Env = gitEnv()
		memory.TermFirst(cmd)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			msg := memory.RedactText(strings.TrimSpace(errb.String()))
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
	name := filepath.Base(dir)
	repoRel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+w.Repo)), "/")
	if _, ok := findWorktreeEntry(list, dir, realDir); ok {
		_, err := os.Lstat(filepath.Join(dir, ".git"))
		switch {
		case err == nil:
			return dir, nil // already this repository's worktree: reuse it as it is
		case !errors.Is(err, fs.ErrNotExist):
			return "", fmt.Errorf("worktrees/%s can't be read, so whether it is a checkout is not known", name)
		case !nothingAt(dir):
			return "", fmt.Errorf("worktrees/%s has no .git file, so it is no checkout, and it is not an empty folder; SpaceMan does not overwrite it. Move what is needed out of it and delete it, then launch again", name)
		}
		if _, err := dropGoneWorktree(ctx, &projectGit{bin: git}, space, repoRel, name); err != nil {
			var r *WorktreeRefusal
			if errors.As(err, &r) {
				err = errors.New(r.Reason)
			}
			return "", err
		}
	} else if !nothingAt(dir) {
		return "", fmt.Errorf("worktrees/%s exists but is not a worktree of %s; SpaceMan does not overwrite it", name, w.Repo)
	}
	if at := goneHolder(repo, w.Branch); at != "" {
		if _, err := os.Lstat(filepath.Join(at, ".git")); errors.Is(err, fs.ErrNotExist) && !nothingAt(at) {
			where := "a folder outside worktrees/ (\"git worktree list\" in " + repoRel + " shows it)"
			if filepath.Dir(at) == filepath.Dir(realDir) || filepath.Dir(at) == filepath.Dir(dir) {
				where = "worktrees/" + filepath.Base(at)
			}
			return "", fmt.Errorf("git still has branch %s in %s, which has files but no .git file, so it is no checkout any more. "+
				"SpaceMan does not overwrite or delete them: move what is needed out of that folder and delete it, then launch again",
				w.Branch, where)
		}
		if filepath.Dir(at) == filepath.Dir(realDir) || filepath.Dir(at) == filepath.Dir(dir) {
			return "", fmt.Errorf("git still has branch %s in worktrees/%s, but that folder is gone or is no checkout any more. If it was deleted, remove that worktree (spaceman_worktree_remove with repo %s and name %s; the branch is kept), then launch again. If it was moved, move it back",
				w.Branch, filepath.Base(at), repoRel, filepath.Base(at))
		}
		return "", fmt.Errorf("git still has branch %s in a folder outside worktrees/ that is gone or is no checkout any more: \"git worktree list\" in %s shows it. If it was deleted, run \"git worktree remove <folder>\" there, then launch again. If it was moved, move it back",
			w.Branch, repoRel)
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
	branch     string // without refs/heads/; empty when detached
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
			case "branch":
				e.branch = strings.TrimPrefix(value, "refs/heads/")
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
