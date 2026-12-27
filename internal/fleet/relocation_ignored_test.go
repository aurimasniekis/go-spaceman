package fleet

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// With the source folder to be deleted, a move goes on only when the operator was asked about everything in ignored
// folders that the check in hand says will be deleted. Each step is a check report and, after a block, a retry.
func TestRelocationAsksBeforeDeletingIgnoredRepositories(t *testing.T) {
	repo := func(more int, unsearched bool, ignored ...string) proto.RepoCheck {
		return proto.RepoCheck{Path: "app", Remotes: []proto.GitRemote{{Name: "origin"}}, IgnoredRepos: ignored, IgnoredMore: more, IgnoredUnsearched: unsearched}
	}
	blocked := repo(0, false, "app/deps/a")
	blocked.Nested = []proto.NestedRepo{{Path: "app/tool", WayOut: "Move it."}}
	old := func(r proto.RepoCheck) *proto.SpaceCheck {
		return &proto.SpaceCheck{Repositories: []proto.RepoCheck{r}}
	}
	now := func(r proto.RepoCheck) *proto.SpaceCheck {
		return &proto.SpaceCheck{Repositories: []proto.RepoCheck{r}, IgnoredSearched: true}
	}
	type step struct {
		check *proto.SpaceCheck
		asks  []string // what the block's message must say; nil: the move goes on
		other bool     // blocked for another reason
	}
	for name, steps := range map[string][]step{
		"nothing ignored": {{check: now(repo(0, false))}},
		"a block for another reason confirms nothing": {
			{check: now(blocked), other: true},
			{check: now(repo(0, false, "app/deps/a")), asks: []string{"app/deps/a"}},
			{check: now(repo(0, false, "app/deps/a"))},
		},
		"a repository that appears later is asked about": {
			{check: now(repo(0, false, "app/deps/a")), asks: []string{"app/deps/a"}},
			{check: now(repo(0, false, "app/deps/a", "app/deps/b")), asks: []string{"app/deps/a, app/deps/b"}},
			{check: now(repo(0, false, "app/deps/a", "app/deps/b"))},
		},
		"an incomplete search": {
			{check: now(repo(0, true)), asks: []string{"not all ignored folders of app"}},
			{check: now(repo(0, true))},
		},
		"a search that became incomplete": {
			{check: now(repo(0, false, "app/deps/a")), asks: []string{"app/deps/a"}},
			{check: now(repo(0, true, "app/deps/a")), asks: []string{"not all ignored folders of app"}},
		},
		"more than are named": {
			{check: now(repo(7, false, "app/deps/a")), asks: []string{"app/deps/a", "7 further repositories"}},
			{check: now(repo(8, false, "app/deps/a")), asks: []string{"8 further repositories"}},
			{check: now(repo(8, false, "app/deps/a"))},
		},
		"an older agent": {
			{check: old(repo(0, false)), asks: []string{"too old to look inside ignored folders"}},
			{check: old(repo(0, false))},
		},
		"an agent replaced by an older one": {
			{check: now(repo(0, false, "app/deps/a")), asks: []string{"app/deps/a"}},
			{check: old(repo(0, false)), asks: []string{"too old to look inside ignored folders"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newHoldEnv(t)
			e.exec(`INSERT OR IGNORE INTO nodes (id, name, state, protocol_minor, created_at, created_by, updated_at) VALUES ('nod_2', 'n2', 'active', 7, 0, 't', 0)`)
			e.exec(`INSERT INTO relocations (id, space_id, source_node_id, dest_node_id, mode, state, recovery, generation_before, created_at, created_by, updated_at)
				VALUES ('rel_1', 'spc_a', 'nod_1', 'nod_2', 'clean', 'checking', 'delete', 1, 0, 't', 0)`)
			for i, s := range steps {
				r, err := e.s.R().GetRelocation(e.ctx, "rel_1")
				if err != nil {
					t.Fatal(err)
				}
				if err := e.svc.applyCheck(e.ctx, r, proto.RelocationReport{OK: true, Check: s.check}); err != nil {
					t.Fatal(err)
				}
				if r, err = e.s.R().GetRelocation(e.ctx, "rel_1"); err != nil {
					t.Fatal(err)
				}
				switch {
				case s.asks == nil && !s.other:
					if r.State != RelocPreparing {
						t.Fatalf("step %d: %s: %s", i, r.State, r.Error)
					}
					return
				case r.State != RelocBlocked:
					t.Fatalf("step %d: %s", i, r.State)
				case s.other && strings.Contains(r.Error, "confirm before"):
					t.Fatalf("step %d asked: %s", i, r.Error)
				}
				for _, want := range s.asks {
					if !strings.Contains(r.Error, want) {
						t.Fatalf("step %d: %q lacks %q", i, r.Error, want)
					}
				}
				if _, err := e.svc.RetryRelocation(e.ctx, holdActor, "spc_a", RetryRelocationInput{}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
