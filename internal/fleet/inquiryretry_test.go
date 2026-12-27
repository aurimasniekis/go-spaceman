package fleet

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// SM-INQ-020: the pause before a failed discard goes again grows to an hour, and nothing else that wakes the node's
// dispatch sends it sooner.
func TestFailedInquiryDiscardPauses(t *testing.T) {
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		if got := discardPause(i); got != w {
			t.Errorf("pause %d: %v, want %v", i, got, w)
		}
	}
	if got := discardPause(1000); got != time.Hour {
		t.Errorf("a late pause: %v", got)
	}

	e := newGWEnv(t)
	e.exec(`INSERT INTO node_commands (id, node_id, space_id, generation, kind, idempotency_key, state, attempts, created_at)
		VALUES ('cmd_d', 'nod_1', 'spc_a', 1, 'inquiry.discard', 'inquiry-discard:run_q1', 'sent', 1, 0)`)
	s := &session{nodeID: "nod_1", seq: 1, minor: proto.MinorInquiry, log: slog.New(slog.DiscardHandler), kick: make(chan struct{}, 1),
		out: make(chan []byte, 8), done: make(chan struct{})}
	sent := func() (n int) { // the commands a pass sends; it sends leases too
		t.Helper()
		e.svc.hub.dispatch(context.Background(), s)
		for len(s.out) > 0 {
			env, err := proto.Decode(<-s.out)
			if err != nil {
				t.Fatal(err)
			}
			if env.Type == proto.TypeCommand {
				n++
			}
		}
		return n
	}
	s.discardRetry.Store(true)
	if n := sent(); n != 0 {
		t.Fatalf("%d commands during the pause", n)
	}
	s.discardRetry.Store(false)
	if n := sent(); n != 1 {
		t.Fatalf("%d commands after the pause, want 1", n)
	}
}
