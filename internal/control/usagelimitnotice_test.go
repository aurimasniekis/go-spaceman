package control

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// What control hears when a run parked at its usage limit resumes: a first resume says whether the conversation came
// back and why not; a later one is told only when the space moved.
func TestUsageLimitResumedNotice(t *testing.T) {
	e := newPeopleEnv(t)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	for _, c := range []struct {
		id   string
		ev   fleet.LimitWaitEvent
		want string // "": not told
	}{
		{"w1", fleet.LimitWaitEvent{FirstResume: true}, "with its session."},
		{"w2", fleet.LimitWaitEvent{FirstResume: true, Fresh: true}, "in a fresh session: SpaceMan had no session of it to resume, or resuming it failed."},
		{"w3", fleet.LimitWaitEvent{FirstResume: true, Fresh: true, Relocated: true}, "in a fresh session: the space moved to another node since"},
		{"w4", fleet.LimitWaitEvent{Fresh: true}, ""},
		{"w5", fleet.LimitWaitEvent{Fresh: true, Relocated: true}, "moved to another node"},
	} {
		c.ev.Change, c.ev.NewRunID = fleet.LimitWaitResumed, "run_new_"+c.id
		c.ev.Wait = fleet.LimitWait{ID: c.id, SpaceID: "spc_a", RunID: "run_" + c.id, RunKind: "worker", Role: "implementor", Harness: "claude-code",
			ResumeAt: e.clk.Now(), CreatedAt: e.clk.Now()}
		before := len(e.controlBodies("spc_a"))
		if err := e.s.W().TxNamed(e.ctx, "usage-limit-notice", func(tx *store.Tx) error { return e.sv.OnLimitWaitTx(e.ctx, tx, c.ev) }); err != nil {
			t.Fatal(err)
		}
		got := e.controlBodies("spc_a")
		switch {
		case c.want == "" && len(got) != before:
			t.Fatalf("%s: told %q", c.id, got)
		case c.want != "" && (len(got) != before+1 || !strings.Contains(strings.Join(got, "\n"), c.want)):
			t.Fatalf("%s: want %q in %q", c.id, c.want, got)
		}
	}
}
