package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/memory"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// git fetches in a populated submodule with the submodule's own configuration, which the node's check never reads. So no
// fetch of the node recurses, whatever the repository's configuration asks for.
func TestNodeFetchesLeaveSubmodulesAlone(t *testing.T) {
	ctx := context.Background()
	e := newRmEnv(t)
	root := t.TempDir()
	allow := "protocol.file.allow=always"

	// The configured remote gets a submodule, checked out in the node's repository.
	lib := filepath.Join(root, "lib")
	gitRun(t, root, "init", "-q", "-b", "main", lib)
	commit := func(dir, msg string) {
		writeFile(t, filepath.Join(dir, "f"), msg+"\n")
		gitRun(t, dir, "add", "f")
		gitRun(t, dir, "commit", "-q", "-m", msg)
	}
	commit(lib, "one")
	gitRun(t, e.seed, "-c", allow, "submodule", "add", "-q", lib, "lib")
	gitRun(t, e.seed, "commit", "-q", "-m", "submodule")
	gitRun(t, e.seed, "push", "-q", "origin", "main")
	gitRun(t, e.repo, "pull", "-q", "--ff-only")
	gitRun(t, e.repo, "-c", allow, "submodule", "update", "-q", "--init")
	before := gitRun(t, e.repo, "rev-parse", "origin/main")

	// The remote moves the submodule, which makes git want to fetch it, and the submodule's configuration names a
	// program for that fetch.
	commit(lib, "two")
	gitRun(t, filepath.Join(e.seed, "lib"), "pull", "-q")
	gitRun(t, e.seed, "commit", "-q", "-a", "-m", "bump")
	gitRun(t, e.seed, "push", "-q", "origin", "main")
	ran := filepath.Join(root, "ran")
	program := filepath.Join(root, "program")
	if err := os.WriteFile(program, []byte("#!/bin/sh\ntouch '"+ran+"'\nexec git-upload-pack \"$@\"\n"), 0o700); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	gitRun(t, filepath.Join(e.repo, "lib"), "config", "remote.origin.uploadpack", program)
	gitRun(t, e.repo, "config", "fetch.recurseSubmodules", "true")
	gitRun(t, e.repo, "config", "submodule.lib.fetchRecurseSubmodules", "true")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	bundle := filepath.Join(root, "main.bundle")
	gitRun(t, e.seed, "bundle", "create", "-q", bundle, "main")

	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	mem, err := memory.NewGit()
	if err != nil {
		t.Fatal(err)
	}
	src := proto.RepoSource{ID: "rep_api", Name: "api", Path: "repos/api", URL: e.bare, DefaultBranch: "main"}
	for name, fetch := range map[string]func() error{
		"sync": func() error { return g.fetchSource(ctx, e.repo, src, nil) },
		"removal": func() error {
			_, err := e.a.removalTips(ctx, g, e.spaceID, e.repo, src)
			return err
		},
		"bundle": func() error {
			_, err := g.runEnv(ctx, e.repo, time.Minute, nil, "fetch", "--quiet", "--no-tags", bundle, "+refs/heads/main:refs/remotes/origin/main")
			return err
		},
		"memory": func() error {
			_, err := mem.Run(ctx, e.repo, nil, "fetch", "--quiet", "--no-tags", bundle, "+refs/heads/main:refs/remotes/origin/main")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Each fetch brings the bump anew, and answers for its own marker.
			if err := os.Remove(ran); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			gitRun(t, e.repo, "update-ref", "refs/remotes/origin/main", before)
			if err := fetch(); err != nil {
				t.Fatal(err)
			}
			if gitRun(t, e.repo, "rev-parse", "origin/main") == before {
				t.Fatal("nothing was fetched")
			}
			if _, err := os.Stat(ran); err == nil {
				t.Fatal("the submodule's program ran")
			}
		})
	}
}
