package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gone removes the folder of a fresh pushed worktree spaceman-gone and returns its path.
func (e *rmEnv) gone(t *testing.T) string {
	t.Helper()
	dir := e.worktree(t, "spaceman/gone", true)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func (e *rmEnv) entries(t *testing.T) string {
	t.Helper()
	return gitRun(t, e.repo, "worktree", "list", "--porcelain")
}

func rename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, to, at string) {
	t.Helper()
	if err := os.Symlink(to, at); err != nil {
		t.Fatal(err)
	}
}

// A worktree that is gone counts as removed, and git's entry for it goes. The branch and the entry of another worktree
// whose folder is away stay.
func TestRemoveGoneWorktreeDropsOnlyItsEntry(t *testing.T) {
	e := newRmEnv(t)
	other := e.worktree(t, "spaceman/other", false)
	away := filepath.Join(e.space, "away")
	rename(t, other, away)
	before := e.entries(t)
	e.gone(t)

	for i := range 2 {
		got, err := e.remove("spaceman-gone")
		if err != nil || got.Path != "worktrees/spaceman-gone" || (i == 0 && got.Branch != "spaceman/gone") {
			t.Fatalf("%+v %v", got, err)
		}
	}
	gitRun(t, e.repo, "rev-parse", "refs/heads/spaceman/gone")
	if after := e.entries(t); after != before {
		t.Fatalf("git's entries changed:\n%s\nwas:\n%s", after, before)
	}
	gitRun(t, away, "rev-parse", "HEAD")
}

// A renamed worktree is not gone: its new folder still uses git's entry.
func TestRemoveGoneWorktreeRefusesARenamedOne(t *testing.T) {
	e := newRmEnv(t)
	dir := e.worktree(t, "spaceman/renamed", false)
	gitRun(t, dir, "checkout", "-q", "--detach")
	moved := filepath.Join(e.space, "worktrees", "kept")
	rename(t, dir, moved)
	before := e.entries(t)

	_, err := e.remove("spaceman-renamed")
	wantRefused(t, err, RefuseOutside)
	if e.entries(t) != before {
		t.Fatal("git's entries changed")
	}
	gitRun(t, moved, "rev-parse", "HEAD")
}

// A worktree moved with git is not gone, wherever it went; also when git numbered its entry.
func TestRemoveGoneWorktreeRefusesAMovedOne(t *testing.T) {
	e := newRmEnv(t)
	for _, to := range []string{"elsewhere", filepath.Join("worktrees", "other-name")} {
		dir := e.worktree(t, "spaceman/moved-"+filepath.Base(to), true)
		gitRun(t, e.repo, "worktree", "move", dir, filepath.Join(e.space, to))
		_, err := e.remove(filepath.Base(dir))
		wantRefused(t, err, RefuseOutside)
	}

	// The entry name is taken, so git numbers the next one.
	gitRun(t, e.repo, "worktree", "add", "-q", "--detach", filepath.Join(e.space, "first", "twice"))
	second := filepath.Join(e.space, "worktrees", "twice")
	gitRun(t, e.repo, "worktree", "add", "-q", "--detach", second)
	gitRun(t, e.repo, "worktree", "remove", filepath.Join(e.space, "first", "twice"))
	gitRun(t, e.repo, "worktree", "move", second, filepath.Join(e.space, "third"))
	_, err := e.remove("twice")
	wantRefused(t, err, RefuseOutside)
}

// A lock says the folder may be away for a while.
func TestRemoveGoneWorktreeRefusesALockedOne(t *testing.T) {
	e := newRmEnv(t)
	dir := e.worktree(t, "spaceman/gone", true)
	gitRun(t, e.repo, "worktree", "lock", dir)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	_, err := e.remove("spaceman-gone")
	wantRefused(t, err, RefuseLocked)
}

// Whatever does not let the node see that the worktree is gone keeps the refusal.
func TestRemoveGoneWorktreeKeepsTheRefusalWhenInDoubt(t *testing.T) {
	outside := func(t *testing.T, e *rmEnv, p string) string {
		to := filepath.Join(t.TempDir(), "x")
		rename(t, p, to)
		return to
	}
	for name, tc := range map[string]struct {
		code string
		harm func(t *testing.T, e *rmEnv)
	}{
		"linked repository folder": {RefuseNotWorktree, func(t *testing.T, e *rmEnv) { symlink(t, outside(t, e, e.repo), e.repo) }},
		"linked repository parent": {RefuseOutside, func(t *testing.T, e *rmEnv) {
			p := filepath.Dir(e.repo)
			symlink(t, outside(t, e, p), p)
		}},
		"no repository": {RefuseNotWorktree, func(t *testing.T, e *rmEnv) { outside(t, e, filepath.Join(e.repo, ".git")) }},
		"linked worktrees folder": {RefuseOutside, func(t *testing.T, e *rmEnv) {
			p := filepath.Join(e.space, "worktrees")
			symlink(t, outside(t, e, p), p)
		}},
		"no worktrees folder": {RefuseOutside, func(t *testing.T, e *rmEnv) { outside(t, e, filepath.Join(e.space, "worktrees")) }},
		"dangling link at the name": {RefuseOutside, func(t *testing.T, e *rmEnv) {
			symlink(t, filepath.Join(e.space, "nowhere"), filepath.Join(e.space, "worktrees", "spaceman-gone"))
		}},
		"unreadable entry": {RefuseOutside, func(t *testing.T, e *rmEnv) {
			p := filepath.Join(e.repo, ".git", "worktrees", "spaceman-gone", "gitdir")
			outside(t, e, p)
			if err := os.Mkdir(p, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		// Reading it fails with another error than "not there", for root too.
		"unreadable .git/worktrees": {RefuseOutside, func(t *testing.T, e *rmEnv) {
			p := filepath.Join(e.repo, ".git", "worktrees")
			outside(t, e, p)
			writeFile(t, p, "")
		}},
		"a folder with a .git that is no link": {RefuseOutside, func(t *testing.T, e *rmEnv) {
			writeFile(t, filepath.Join(e.space, "worktrees", "odd", ".git"), strings.Repeat("x", 5000))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRmEnv(t)
			e.gone(t)
			tc.harm(t, e)
			_, err := e.remove("spaceman-gone")
			wantRefused(t, err, tc.code)
		})
	}
}

// A worktrees folder that can't be read says nothing about what is in it, even when a name in it can still be looked up.
func TestRemoveGoneWorktreeRefusesAnUnreadableParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	e := newRmEnv(t)
	e.gone(t)
	root := filepath.Join(e.space, "worktrees")
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) }) //nolint:gosec // a test folder
	for _, mode := range []os.FileMode{0o000, 0o300} {
		if err := os.Chmod(root, mode); err != nil {
			t.Fatal(err)
		}
		_, err := e.remove("spaceman-gone")
		wantRefused(t, err, RefuseOutside)
	}
}
