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

// Each space's control hears only its own runs, and a wait woken again later (a new version of it) is a new episode that
// is announced again, while the same one is not announced twice.
func TestPoolWidenedNoticeIsolationAndEpisodes(t *testing.T) {
	e := newPeopleEnv(t)
	e.sv.msgs = messages.New(e.s, e.aw, e.ch)
	evA := fleet.PoolWidened{SpaceID: "spc_a", Cause: fleet.PoolChangeLimits,
		Woken: []fleet.LimitWait{{ID: "lwt_1", RunID: "run_of_a", Role: "implementor", Version: 2}}}
	evC := fleet.PoolWidened{SpaceID: "spc_c", Cause: fleet.PoolChangeBindings,
		Armed: []fleet.AccountSwitch{{ID: "asw_9", FromRunID: "run_of_c", Role: "reviewer", ToAccountID: "acc_2"}}}
	e.poolWidened(evA)
	e.poolWidened(evC)
	a, c := e.controlBodies("spc_a"), e.controlBodies("spc_c")
	if len(a) != 1 || len(c) != 1 {
		t.Fatalf("messages a=%q c=%q", a, c)
	}
	if !strings.Contains(a[0], "run_of_a") || strings.Contains(a[0], "run_of_c") || !strings.Contains(a[0], "failover or switch limits changed") {
		t.Fatalf("space A's message %q", a[0])
	}
	if !strings.Contains(c[0], "run_of_c") || strings.Contains(c[0], "run_of_a") {
		t.Fatalf("space C's message %q", c[0])
	}

	e.poolWidened(evA) // the same episode again
	if got := e.controlBodies("spc_a"); len(got) != 1 {
		t.Fatalf("the same episode announced twice: %q", got)
	}
	evA.Woken[0].Version = 4 // woken again later
	e.poolWidened(evA)
	if got := e.controlBodies("spc_a"); len(got) != 2 {
		t.Fatalf("a wait woken again got no new message: %q", got)
	}
}
