package agent

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0107: the repository's own configuration, which agents can write, has no say in where the node asks whether work
// is pushed. The URL is a file:// one, as git reads no remote section for a name that starts with "/".
func TestRepositoryConfigurationCannotRedirectTheRemote(t *testing.T) {
	// Each plants "remote.<url>.url = other" for the repository in one of the places git reads.
	section := func(t *testing.T, file, url, other string) {
		gitRun(t, filepath.Dir(file), "config", "--file", file, "remote."+url+".url", other)
	}
	for name, plant := range map[string]func(t *testing.T, e *rmEnv, dir, other string){
		"config": func(t *testing.T, e *rmEnv, _, other string) {
			section(t, filepath.Join(e.repo, ".git", "config"), e.src.URL, other)
		},
		"config.worktree": func(t *testing.T, e *rmEnv, _, other string) {
			gitRun(t, e.repo, "config", "extensions.worktreeConfig", "true")
			section(t, filepath.Join(e.repo, ".git", "config.worktree"), e.src.URL, other)
		},
		"a linked worktree's config.worktree": func(t *testing.T, e *rmEnv, dir, other string) {
			gitRun(t, e.repo, "config", "extensions.worktreeConfig", "true")
			gitRun(t, dir, "config", "--worktree", "remote."+e.src.URL+".url", other)
		},
		"an included file": func(t *testing.T, e *rmEnv, _, other string) {
			inc := filepath.Join(e.repo, ".git", "extra")
			section(t, inc, e.src.URL, other)
			gitRun(t, e.repo, "config", "include.path", inc)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			e := newRmEnv(t)
			e.src.URL = "file://" + e.bare
			g, err := newProjectGit()
			if err != nil {
				t.Fatal(err)
			}
			main := gitRun(t, e.bare, "rev-parse", "main")
			// Work that is only in another repository, also as the head of a pull request there.
			dir := e.worktree(t, "spaceman/local", false)
			ownCommit(t, dir)
			head := gitRun(t, dir, "rev-parse", "HEAD")
			other := filepath.Join(t.TempDir(), "other.git")
			gitRun(t, e.space, "clone", "-q", "--bare", e.bare, other)
			gitRun(t, dir, "push", "-q", other, "HEAD:refs/heads/main", "HEAD:"+pullHeadRef(5))
			merged := []proto.MergedPull{{Number: 5, Head: head}}

			plant(t, e, dir, "file://"+other)

			if rs := g.remoteState(ctx, e.src.URL, "main", nil); rs.Head != main {
				t.Fatalf("remote state %+v, want %s", rs, main)
			}
			if n, err := mergedPull(ctx, g, e.src, merged, head); err == nil {
				t.Fatalf("the other repository's pull request #%d counted", n)
			}
			e.merged = merged
			if _, err := e.remove("spaceman-local"); err == nil {
				t.Fatal("unpushed work was removed")
			}
			mustExist(t, dir)
		})
	}
}

// Pushed work at a file:// URL counts as before.
func TestRemoveWorktreePushedToFileURL(t *testing.T) {
	e := newRmEnv(t)
	e.src.URL = "file://" + e.bare
	dir := e.worktree(t, "spaceman/pushed", true)
	if _, err := e.remove("spaceman-pushed"); err != nil {
		t.Fatal(err)
	}
	wantRemoved(t, dir)
}
