package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// A refusal that names a per-URL setting shows no credentials of that URL, on any path that reports it.
func TestRefusalsShowNoCredentials(t *testing.T) {
	ctx := context.Background()
	e := newRmEnv(t)
	e.worktree(t, "spaceman/pushed", true)
	gitRun(t, e.repo, "config", "http.https://madeupuser:made'up@pass@git.example.invalid/o.sslVerify", "false")
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	src := proto.RepoSource{ID: "rep_api", Name: "api", Path: "repos/api", URL: e.bare, DefaultBranch: "main"}
	for name, report := range map[string]func() string{
		"worktree removal": func() string {
			_, err := e.remove("spaceman-pushed")
			return errText(err)
		},
		"launch preparation": func() string {
			_, err := prepareWorktree(ctx, e.space, proto.Worktree{Repo: "repos/api", Branch: "spaceman/new", Base: "main"})
			return errText(err)
		},
		"fetch": func() string { return errText(g.fetchSource(ctx, e.repo, src, nil)) },
		"repository report": func() string {
			rep := e.a.syncRepos(ctx, e.spaceID, e.space, proto.ReposSyncPayload{Repositories: []proto.RepoSource{src}, Fetch: []string{src.ID}})
			return rep.Repositories[0].Error
		},
	} {
		t.Run(name, func(t *testing.T) {
			msg := report()
			if !strings.Contains(msg, "http.https://git.example.invalid/o.sslverify") || strings.Contains(msg, "madeup") ||
				strings.Contains(msg, "up@pass") {
				t.Fatalf("got %q", msg)
			}
		})
	}
}

// The same whichever characters the password holds.
func TestLaunchRefusalHidesPasswordCharacters(t *testing.T) {
	for name, space := range map[string]string{"no-break space": "\xc2\xa0", "em space": "\xe2\x80\x83", "next line": "\xc2\x85", "vertical tab": "\v"} {
		t.Run(name, func(t *testing.T) {
			e := newRmEnv(t)
			gitRun(t, e.repo, "config", "http.https://madeupuser:made"+space+"up@git.example.invalid/o.sslVerify", "false")
			_, err := prepareWorktree(context.Background(), e.space, proto.Worktree{Repo: "repos/api", Branch: "spaceman/new", Base: "main"})
			if msg := errText(err); !strings.Contains(msg, "sslverify") || strings.Contains(msg, "made") {
				t.Fatalf("got %q", msg)
			}
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
