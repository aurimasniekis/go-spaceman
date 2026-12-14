package fleet

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// mayEndCalls records OnInstanceMayEnd calls as "space/instance" (instance "" stands for every instance of the space).
type mayEndCalls struct {
	mu    sync.Mutex
	calls []string
}

func (m *mayEndCalls) record(space, instance string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, space+"/"+instance)
}

func (m *mayEndCalls) take() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.calls
	m.calls = nil
	return out
}

func (m *mayEndCalls) expect(t *testing.T, what string, want ...string) {
	t.Helper()
	got := m.take()
	if len(got) != len(want) {
		t.Fatalf("%s: OnInstanceMayEnd calls %v, want %v", what, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: OnInstanceMayEnd calls %v, want %v", what, got, want)
		}
	}
}

// ADR-0123 §9.3: whatever kept an agent instance from having ended for good (a limit wait, an account switch, a
// relocation) calls OnInstanceMayEnd after its commit when it ends, and only then. The instance is checked again at
// each of these transitions, because the end check cannot see them coming.
func TestAccountSwitchEndCallsInstanceMayEnd(t *testing.T) {
	e := newSwitchEnv(t)
	calls := &mayEndCalls{}
	e.svc.opts.OnInstanceMayEnd = calls.record
	e.running("run_w", "worker", 2)
	e.report("run_w", "working", 2, e.limit(proto.LimitFiveHour, dur(3*time.Hour)))
	sw := e.switchOf("run_w")
	calls.take()
	move := func(state string) {
		t.Helper()
		if err := e.s.W().TxNamed(e.ctx, "test.switch", func(tx *store.Tx) error {
			_, _, err := e.svc.moveSwitchTx(e.ctx, tx, sw, state, "test", nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		sw = e.switchOf("run_w")
	}
	move(SwitchParked) // still going on: the instance's run is resumed on the other account
	calls.expect(t, "parked switch")
	for _, state := range []string{SwitchSucceeded, SwitchFailed, SwitchFellBack, SwitchCancelled} {
		move(state)
		calls.expect(t, "switch "+state, "spc_a/"+e.instance("run_w"))
	}
}

// A limit wait given up (cancelled or released) tells the instance may have ended; the same for a relocation that ended.
func TestLimitWaitEndCallsInstanceMayEnd(t *testing.T) {
	e := newParkEnv(t)
	calls := &mayEndCalls{}
	e.svc.opts.OnInstanceMayEnd = calls.record
	e.hold("ulm_a", "spc_a", "acc_1", "", proto.LimitFiveHour, dur(3*time.Hour), nil)
	e.limited("run_w", "worker", proto.LimitFiveHour, dur(3*time.Hour), 0, 2)
	e.task("tsk_1", "run_w", "running")
	e.end("run_w", proto.RunExited, "exited")
	calls.take()
	w := e.waitOf("run_w")
	if err := e.s.W().TxNamed(e.ctx, "test.settle_wait", func(tx *store.Tx) error {
		return e.svc.settleWaitTx(e.ctx, tx, w, "cancelled", "test", audit.System)
	}); err != nil {
		t.Fatal(err)
	}
	calls.expect(t, "cancelled limit wait", "spc_a/"+e.instance("run_w"))
}

func TestRelocationEndCallsInstanceMayEnd(t *testing.T) {
	e := newHoldEnv(t)
	calls := &mayEndCalls{}
	e.svc.opts.OnInstanceMayEnd = calls.record
	seed := func(id, state string) {
		e.exec(`INSERT INTO relocations (id, space_id, source_node_id, dest_node_id, mode, state, generation_before, created_at, created_by, updated_at)
			VALUES (?, 'spc_a', 'nod_1', 'nod_1', 'clean', ?, 1, 0, 't', 0)`, id, state)
	}
	inTx := func(f func(ctx context.Context, tx *store.Tx) error) {
		t.Helper()
		if err := e.s.W().TxNamed(e.ctx, "test.relocation", func(tx *store.Tx) error { return f(e.ctx, tx) }); err != nil {
			t.Fatal(err)
		}
	}
	// The engine's step (relocMove): every ended state calls the hook for the whole space, a state in progress does not.
	seed("rel_1", RelocPreparing)
	for _, c := range []struct {
		state string
		ended bool
	}{{RelocChecking, false}, {RelocDone, true}, {RelocChecked, true}, {RelocFailed, true}, {RelocCancelled, true}} {
		r, err := e.s.R().GetRelocation(e.ctx, "rel_1")
		if err != nil {
			t.Fatal(err)
		}
		inTx(func(ctx context.Context, tx *store.Tx) error { return e.svc.relocMove(ctx, tx, r, c.state, "", "", "") })
		if c.ended {
			calls.expect(t, "relocMove to "+c.state, "spc_a/")
		} else {
			calls.expect(t, "relocMove to "+c.state)
		}
	}
	// A cancelled or failed relocation (endRelocationTx).
	seed("rel_2", RelocPreparing)
	r, err := e.s.R().GetRelocation(e.ctx, "rel_2")
	if err != nil {
		t.Fatal(err)
	}
	inTx(func(ctx context.Context, tx *store.Tx) error {
		return e.svc.endRelocationTx(ctx, tx, r, RelocCancelled, "test", audit.System)
	})
	calls.expect(t, "endRelocationTx", "spc_a/")
}
