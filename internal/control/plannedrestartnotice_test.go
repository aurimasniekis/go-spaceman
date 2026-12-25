package control

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// A planned restart tells control once, when the run continues or when SpaceMan could not bring it back (ADR-0127);
// the park is not announced, and control's own restart never is.
func TestPlannedRestartNotices(t *testing.T) {
	e := newPeopleEnv(t)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	send := func(id, kind string, ev fleet.LimitWaitEvent) {
		t.Helper()
		ev.Wait = fleet.LimitWait{ID: id, SpaceID: "spc_a", RunID: "run_" + id, RunKind: kind, Role: "implementor", Harness: "claude-code",
			Cause: fleet.WaitCausePlannedRestart, ResumeAt: e.clk.Now(), CreatedAt: e.clk.Now(), LastError: fleet.WaitMaxWait}
		if err := e.s.W().TxNamed(e.ctx, "planned-restart-notice", func(tx *store.Tx) error { return e.sv.OnLimitWaitTx(e.ctx, tx, ev) }); err != nil {
			t.Fatal(err)
		}
	}
	send("w1", "worker", fleet.LimitWaitEvent{Change: fleet.LimitWaitParked})
	send("c1", "control", fleet.LimitWaitEvent{Change: fleet.LimitWaitResumed, NewRunID: "run_new"})
	if got := e.controlBodies("spc_a"); len(got) != 0 {
		t.Fatalf("announced %q", got)
	}
	for i, c := range []struct {
		ev   fleet.LimitWaitEvent
		want string
	}{
		{fleet.LimitWaitEvent{Change: fleet.LimitWaitResumed, NewRunID: "run_new"}, "continues as run run_new"},
		{fleet.LimitWaitEvent{Change: fleet.LimitWaitResumed, NewRunID: "run_new", Fresh: true}, "WITHOUT its earlier conversation (there was no conversation"},
		{fleet.LimitWaitEvent{Change: fleet.LimitWaitResumed, NewRunID: "run_new", Fresh: true, Relocated: true}, "moved to another node"},
		{fleet.LimitWaitEvent{Change: fleet.LimitWaitReleased, TaskStatus: "ready"}, "ready and unassigned"},
		{fleet.LimitWaitEvent{Change: fleet.LimitWaitReleased, TaskStatus: "review"}, "stays in review"},
		{fleet.LimitWaitEvent{Change: fleet.LimitWaitResumeFailed}, "in a fresh session"},
	} {
		send("n"+string(rune('a'+i)), "worker", c.ev)
		got := e.controlBodies("spc_a")
		if len(got) != i+1 || !strings.Contains(strings.Join(got, "\n"), c.want) {
			t.Fatalf("want %q in %q", c.want, got)
		}
	}
}
