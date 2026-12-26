package worktrees

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

func TestForgeRepo(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/Acme/Tool.git":           "github.com acme/tool",
		"https://github.com/acme/tool/":              "github.com acme/tool",
		"https://GitHub.com:443/acme/tool":           "github.com acme/tool",
		"https://git.example.com:8443/acme/tool.git": "git.example.com:8443 acme/tool",
		"git@github.com:acme/tool.git":               "github.com acme/tool",
		"github.com:acme/tool":                       "github.com acme/tool",
		"ssh://git@github.com/acme/tool.git":         "github.com acme/tool",
		"ssh://git@ssh.github.com:443/acme/tool.git": "github.com acme/tool",
		"https://git.example.com/group/sub/tool":     " ",
		"https://git.example.com/tool.git":           " ",
		"/srv/git/acme/tool.git":                     " ",
		"file:///acme/tool":                          " ",
		"":                                           " ",
	} {
		if host, repo := forgeRepo(raw); host+" "+repo != want {
			t.Errorf("%q: %q %q, want %q", raw, host, repo, want)
		}
	}
}

var mergedHead = strings.Repeat("ab", 20)

// mergedFx is newFx with the repository on a forge and spaceman-tsk_1 at mergedHead.
func mergedFx(t *testing.T) *fx {
	f := newFx(t, proto.MinorWorktreeRemove)
	f.svc.PruneWait = 20 * time.Millisecond
	f.exec(`UPDATE space_repositories SET url = 'git@github.com:Acme/API.git'`)
	f.exec(`UPDATE space_repository_reports SET report_json = replace(report_json, '"head":"bbbb"', '"head":"` + mergedHead + `"')`)
	return f
}

func (f *fx) merged(space, host, repo, head string, number int) {
	f.t.Helper()
	f.exec(`INSERT INTO merged_pull_requests (space_id, host, repository, head_sha, number, recorded_at) VALUES (?, ?, ?, ?, ?, ?)`,
		space, host, repo, head, number, f.clk.Now().UnixMicro())
}

// ADR-0107 decision 10: a removal names the merged pull requests of that repository with the worktree's HEAD, and no
// others: not one of another repository, forge or space, nor one with another head.
func TestRequestNamesMergedPullRequests(t *testing.T) {
	f := mergedFx(t)
	f.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_b', 'bbb', 'B', 'nod_1', 'active', 'b', 0, 't', 0)`)
	f.merged("spc_a", "github.com", "fork/api", mergedHead, 1)
	f.merged("spc_a", "git.example.com", "acme/api", mergedHead, 2)
	f.merged("spc_b", "github.com", "acme/api", mergedHead, 3)
	f.merged("spc_a", "github.com", "acme/api", strings.Repeat("cd", 20), 4)
	request := func() []proto.MergedPull {
		t.Helper()
		if _, err := f.svc.Request(f.ctx, admin, "spc_a", "api", "spaceman-tsk_1"); err != nil {
			t.Fatal(err)
		}
		_, pl := f.commands()
		return pl[len(pl)-1].MergedPulls
	}
	if got := request(); len(got) != 0 {
		t.Fatalf("named %+v", got)
	}
	f.clk.Advance(time.Second)
	f.merged("spc_a", "github.com", "acme/api", mergedHead, 5)
	if got := request(); !slices.Equal(got, []proto.MergedPull{{Number: 5, Head: mergedHead}}) {
		t.Fatalf("named %+v", got)
	}
}

// A head that many pull requests were merged with names only as many as a request may carry.
func TestRequestBoundsMergedPullRequests(t *testing.T) {
	f := mergedFx(t)
	for n := range proto.MaxMergedPulls + 2 {
		f.merged("spc_a", "github.com", "acme/api", mergedHead, n+1)
	}
	if _, err := f.svc.Request(f.ctx, admin, "spc_a", "api", "spaceman-tsk_1"); err != nil {
		t.Fatal(err)
	}
	if _, pl := f.commands(); len(pl[len(pl)-1].MergedPulls) != proto.MaxMergedPulls {
		t.Fatalf("named %+v", pl[len(pl)-1].MergedPulls)
	}
}

// The reason a merged pull request allowed the removal reaches the caller and the audit record.
func TestRemovedOutcomeSaysWhyAllowed(t *testing.T) {
	f := mergedFx(t)
	o, err := f.svc.Request(f.ctx, admin, "spc_a", "api", "spaceman-tsk_1")
	if err != nil {
		t.Fatal(err)
	}
	const why = "the head commit of the merged pull request #5"
	f.answerHead(o.CommandID, "spaceman-tsk_1", proto.WorktreeRemovedOK, "", why, mergedHead)
	var got Outcome
	if err := f.call(agenttools.KindControl, "spaceman_worktree_remove", map[string]any{"command_id": o.CommandID}, &got); err != nil || got.Status != StatusRemoved || got.Reason != why {
		t.Fatalf("%v %+v", err, got)
	}
}

// A worktree refused at its HEAD is tried last and left out of the cleanup message, until its pull request is recorded as
// merged; refused again after that (dirty, say), it is last again.
func TestMergeAfterARefusalMakesItACandidateAgain(t *testing.T) {
	f := mergedFx(t)
	stuck := f.addFinished(0, "done", 30) // the oldest: first in line unless it was refused
	f.heads[stuck] = mergedHead
	f.reportWith(stuck)
	check := func(when, first string, finished int) {
		t.Helper()
		c, err := f.svc.Candidates(f.ctx, "spc_a", "", 7, 1)
		if err != nil || len(c) != 1 || c[0].Name != first {
			t.Fatalf("%s: %v %+v, want %s first", when, err, c, first)
		}
		if sum, err := f.svc.CleanupSummary(f.ctx, "spc_a"); err != nil || sum.Finished != finished {
			t.Fatalf("%s: %v %+v, want %d finished", when, err, sum, finished)
		}
	}
	refuse := func(code string) {
		t.Helper()
		f.clk.Advance(time.Minute)
		o, err := f.svc.Request(f.ctx, admin, "spc_a", "api", stuck)
		if err != nil {
			t.Fatal(err)
		}
		f.answerHead(o.CommandID, stuck, proto.WorktreeRefused, code, "no", mergedHead)
		f.clk.Advance(time.Minute)
	}
	check("at first", stuck, 2)
	refuse("unpushed")
	check("refused", "spaceman-tsk_1", 1)
	f.merged("spc_a", "github.com", "acme/api", mergedHead, 5)
	check("merged since", stuck, 2)
	refuse("dirty")
	check("refused after the merge", "spaceman-tsk_1", 1)
}

// Refused, refused but merged since, and pending together: the pending one is left out, the merged one goes with the
// never refused ones (oldest first), and the still refused ones come last, the longest since its refusal first.
func TestCandidatesOrderWithMergesRefusalsAndPending(t *testing.T) {
	f := mergedFx(t)
	early, late, merged, pending := f.addFinished(3, "done", 20), f.addFinished(4, "done", 40), f.addFinished(5, "done", 30), f.addFinished(6, "done", 50)
	names := []string{early, late, merged, pending}
	for i, n := range names {
		f.heads[n] = strings.Repeat(string("cdef"[i]), 40)
	}
	f.reportWith(names...)
	for _, n := range []string{early, merged, late} {
		f.clk.Advance(time.Minute)
		o, err := f.svc.Request(f.ctx, admin, "spc_a", "api", n)
		if err != nil {
			t.Fatal(err)
		}
		f.answerHead(o.CommandID, n, proto.WorktreeRefused, "unpushed", "no", f.heads[n])
	}
	f.clk.Advance(time.Minute)
	f.merged("spc_a", "github.com", "acme/api", f.heads[merged], 5)
	if _, err := f.svc.Request(f.ctx, admin, "spc_a", "api", pending); err != nil {
		t.Fatal(err)
	}
	c, err := f.svc.Candidates(f.ctx, "spc_a", "", 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range c {
		got = append(got, e.Name)
	}
	if want := []string{merged, "spaceman-tsk_1", early, late}; !slices.Equal(got, want) {
		t.Fatalf("candidates %q, want %q", got, want)
	}
	// The cleanup message counts what is not refused: tsk_1, the merged one and the pending one.
	if sum, err := f.svc.CleanupSummary(f.ctx, "spc_a"); err != nil || sum.Finished != 3 {
		t.Fatalf("%v %+v, want 3 finished", err, sum)
	}
}
