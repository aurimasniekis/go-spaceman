package fleet

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Notes are named and block nothing; hidden edits are named and need an export.
func TestCheckIssuesLeftBehind(t *testing.T) {
	issues := checkIssues(&proto.SpaceCheck{Repositories: []proto.RepoCheck{{Path: "app", Remotes: []proto.GitRemote{{Name: "origin"}},
		Dirty: 1, Hidden: []string{"conf.yml"}, IgnoredRepos: []string{"app/deps/a", "app/deps/b"}, IgnoredUnsearched: true}}})
	if got := summarize(issues, false); got != "" {
		t.Fatalf("blocking %q", got)
	}
	if got := summarize(issues, true); got != "dirty (app)" {
		t.Fatalf("exportable %q", got)
	}
	var notes []string
	for _, i := range issues {
		if i.Note {
			notes = append(notes, i.Code+" "+i.Path)
		} else if !strings.Contains(i.Detail, "skip-worktree hide from git status: conf.yml") {
			t.Fatalf("detail %q", i.Detail)
		}
	}
	if got := strings.Join(notes, ", "); got != "ignored_repository app/deps/a, ignored_repository app/deps/b, ignored_repository app" {
		t.Fatalf("notes %q", got)
	}
}

// Only an agent that neither says it looked nor is a release that does gets the note.
func TestOldAgentNote(t *testing.T) {
	repos := []proto.RepoCheck{{Path: "app"}}
	// "nested" is an agent that does not look for nested repositories, "ignored" one that does but not in ignored folders.
	for _, tc := range []struct {
		version  string
		searched bool
		repos    []proto.RepoCheck
		old      string
	}{
		{version: "v0.1.32", repos: repos, old: "inside repositories"},
		{version: "0.1.9", repos: repos, old: "inside repositories"},
		{version: "dev", repos: repos, old: "inside repositories"},
		{version: "v0.1.33", repos: repos, old: "ignored folders"},
		{version: "v0.1.34-3-gabc", repos: repos, old: "ignored folders"},
		{version: "v0.2.0", repos: repos, old: "ignored folders"},
		{version: "dev", searched: true, repos: repos, old: "ignored folders"},
		{version: "v0.1.32"},
	} {
		got := oldAgentNote(&proto.SpaceCheck{NestedSearched: tc.searched, Repositories: tc.repos}, tc.version)
		if (len(got) == 1) != (tc.old != "") || tc.old != "" && (!got[0].Note || got[0].Code != "old_agent" || !strings.Contains(got[0].Detail, tc.old)) {
			t.Fatalf("%+v: %+v", tc, got)
		}
		if got := oldAgentNote(&proto.SpaceCheck{IgnoredSearched: true, NestedSearched: true, Repositories: tc.repos}, tc.version); got != nil {
			t.Fatalf("%+v: an agent that looked: %+v", tc, got)
		}
	}
}
