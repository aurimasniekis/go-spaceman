package worktrees

import (
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

func (f *fx) candidateNames(limit int) []string {
	f.t.Helper()
	c, err := f.svc.Candidates(f.ctx, "spc_a", "", 7, limit)
	if err != nil {
		f.t.Fatal(err)
	}
	names := []string{}
	for _, e := range c {
		names = append(names, e.Name)
	}
	return names
}

// lastCommand is the newest queued removal of name.
func (f *fx) lastCommand(name string) string {
	f.t.Helper()
	ids, pl := f.commands()
	cmd := ""
	for i, id := range ids {
		if pl[i].Name == name {
			cmd = id
		}
	}
	if cmd == "" {
		f.t.Fatalf("no removal of %s queued", name)
	}
	return cmd
}

// A call that answered with removals pending does not have the next call pick the same worktrees: it takes the ones
// behind them.
func TestPruneDoesNotPickPendingRemovals(t *testing.T) {
	f := newFx(t, proto.MinorWorktreeRemove)
	f.svc.Wait = 20 * time.Millisecond
	a, b := f.addFinished(3, "done", 30), f.addFinished(4, "done", 20)
	f.reportWith(a, b) // and spaceman-tsk_1 (10 days)
	prune := func() (names []string) {
		t.Helper()
		var res PruneResult
		if err := f.call("control", "spaceman_worktrees_prune", map[string]any{"apply": true, "limit": 2}, &res); err != nil {
			t.Fatal(err)
		}
		for _, r := range res.Results {
			names = append(names, r.Name)
		}
		return names
	}
	if got := prune(); !slices.Equal(got, []string{a, b}) {
		t.Fatalf("first call: %v", got)
	}
	if got := prune(); !slices.Equal(got, []string{"spaceman-tsk_1"}) {
		t.Fatalf("second call: %v", got)
	}
	if got := prune(); len(got) != 0 {
		t.Fatalf("third call: %v", got)
	}
}

// A removal is pending while its command waits for the node, and for pendingRemovalWindow after the node accepted it;
// a command the node rejected and an answer that never came do not keep the worktree out.
func TestPrunePendingEnds(t *testing.T) {
	f := newFx(t, proto.MinorWorktreeRemove)
	if _, err := f.svc.Request(f.ctx, admin, "spc_a", "api", "spaceman-tsk_1"); err != nil {
		t.Fatal(err)
	}
	cmd := f.lastCommand("spaceman-tsk_1")
	state := func(s string) { f.exec(`UPDATE node_commands SET state = ? WHERE id = ?`, s, cmd) }
	for _, s := range []string{"pending", "sent", "accepted", "duplicate"} {
		state(s)
		if got := f.candidateNames(0); len(got) != 0 {
			t.Fatalf("command %s: %v", s, got)
		}
	}
	for _, s := range []string{"rejected", "cancelled"} {
		state(s)
		if got := f.candidateNames(0); len(got) != 1 {
			t.Fatalf("command %s: %v", s, got)
		}
	}
	// The window is 30 minutes long (written out, so that a change of the constant shows).
	state("accepted")
	f.clk.Advance(29 * time.Minute)
	f.reportWith()
	if got := f.candidateNames(0); len(got) != 0 {
		t.Fatalf("accepted 29 minutes ago: %v", got)
	}
	f.clk.Advance(time.Minute + time.Second)
	f.reportWith()
	if got := f.candidateNames(0); len(got) != 1 {
		t.Fatalf("accepted and never answered: %v", got)
	}
	// The window starts when the node accepted the command, however long it waited before.
	f.exec(`UPDATE node_commands SET acked_at = ? WHERE id = ?`, f.clk.Now().UnixMicro(), cmd)
	if got := f.candidateNames(0); len(got) != 0 {
		t.Fatalf("queued long ago, accepted just now: %v", got)
	}
	f.exec(`UPDATE node_commands SET acked_at = NULL WHERE id = ?`, cmd)
	state("sent")
	if got := f.candidateNames(0); len(got) != 0 {
		t.Fatalf("still to be delivered: %v", got)
	}
}

// A removed worktree an older report still lists is not picked again; a later report that lists it means it is there
// again.
func TestPruneDoesNotPickRemovedBeforeTheReport(t *testing.T) {
	f := newFx(t, proto.MinorWorktreeRemove)
	f.reportWith()
	if _, err := f.svc.Request(f.ctx, admin, "spc_a", "api", "spaceman-tsk_1"); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(time.Second)
	f.answer(f.lastCommand("spaceman-tsk_1"), "spaceman-tsk_1", proto.WorktreeRemovedOK, "", "")
	if got := f.candidateNames(0); len(got) != 0 {
		t.Fatalf("removed, the report is older: %v", got)
	}
	f.clk.Advance(time.Minute)
	f.reportWith()
	if got := f.candidateNames(0); len(got) != 1 {
		t.Fatalf("listed again: %v", got)
	}
}

// Refused worktrees are tried the longest since their refusal first, so repeated calls with a small limit reach each.
func TestPruneRotatesRefused(t *testing.T) {
	f := newFx(t, proto.MinorWorktreeRemove)
	a := f.addFinished(3, "done", 30)
	f.reportWith(a) // and spaceman-tsk_1 (10 days)
	var got []string
	for range 4 {
		name := f.candidateNames(1)[0]
		got = append(got, name)
		if _, err := f.svc.Request(f.ctx, admin, "spc_a", "api", name); err != nil {
			t.Fatal(err)
		}
		f.clk.Advance(time.Second)
		f.answer(f.lastCommand(name), name, proto.WorktreeRefused, "dirty", "changed files")
		f.reportWith(a)
	}
	// f.heads has no entry, so both are reported at bbbb, the HEAD of the refusals.
	if want := []string{a, "spaceman-tsk_1", a, "spaceman-tsk_1"}; !slices.Equal(got, want) {
		t.Fatalf("picked %v, want %v", got, want)
	}
}
