package fleet

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// A nested repository is named and blocks the relocation in every dirty-state policy: it is never exportable.
func TestCheckIssuesNamesNestedRepositories(t *testing.T) {
	issues := checkIssues(&proto.SpaceCheck{Repositories: []proto.RepoCheck{{Path: "app", Untracked: 1, Nested: []proto.NestedRepo{{Path: "app/tool", WayOut: "Move it."}},
		Remotes: []proto.GitRemote{{Name: "origin"}}}}})
	if got := summarize(issues, false); got != "nested_repository (app/tool)" {
		t.Fatalf("blocking %q", got)
	}
	if !strings.Contains(issues[0].Detail, "would stay behind. Move it.") {
		t.Fatalf("detail %q", issues[0].Detail)
	}
}
