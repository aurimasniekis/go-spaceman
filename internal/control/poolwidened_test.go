package control

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

func (e *peopleEnv) poolWidened(ev fleet.PoolWidened) {
	e.t.Helper()
	if err := e.s.W().TxNamed(e.ctx, "pool-widened", func(tx *store.Tx) error { return e.sv.OnPoolWidenedTx(e.ctx, tx, ev) }); err != nil {
		e.t.Fatal(err)
	}
}

// A pool re-evaluation that moved something tells control once, naming the runs and why; the same work is never
// announced twice, and one that moved nothing says nothing (ADR-0090 amendment).
func TestPoolWidenedNotice(t *testing.T) {
	e := newPeopleEnv(t)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	ev := fleet.PoolWidened{SpaceID: "spc_a", Cause: fleet.PoolChangeBindings,
		Woken: []fleet.LimitWait{{ID: "lwt_1", RunID: "run_p", Role: "implementor"}},
		Armed: []fleet.AccountSwitch{{ID: "asw_1", FromRunID: "run_k", Role: "reviewer", ToAccountID: "acc_new"}}}
	e.poolWidened(fleet.PoolWidened{SpaceID: "spc_a", Cause: fleet.PoolChangeBindings})
	e.poolWidened(ev)
	e.poolWidened(ev)
	got := e.controlBodies("spc_a")
	if len(got) != 1 {
		t.Fatalf("messages %q", got)
	}
	for _, want := range []string{"accounts or their order changed", "run_p (implementor)", "resume now", "run_k (reviewer) to account acc_new",
		"Don't relaunch"} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("message %q lacks %q", got[0], want)
		}
	}
}
