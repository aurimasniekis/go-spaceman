package agent

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// A central that lost records while the agent stayed up (restored from a backup) is noticed at the reconnect, for ended
// runs too, which send nothing more: the node asks what central holds, and takes a lower answer than the earlier
// connection's as a loss to re-ship.
func TestReconnectReshipsWhatCentralLost(t *testing.T) {
	old := reprobeEvery
	reprobeEvery = 0
	t.Cleanup(func() { reprobeEvery = old })
	e := newShipEnv(t)
	for _, id := range []string{"run_0", "run_1"} {
		e.run(id)
		e.add(id, 600)
		e.endRun(id)
	}
	var cut atomic.Bool
	e.drop = func(proto.Envelope) bool { return cut.CompareAndSwap(true, false) }
	e.base = map[string]uint64{}
	e.connect()
	e.whole("run_0", 1, 600)
	e.whole("run_1", 1, 600)
	e.idle()

	// Central comes back with less of run_0.
	e.stored["run_0"], e.base["run_0"] = nil, 300
	cut.Store(true)
	_ = e.a.send(context.Background(), proto.TypeHeartbeat, proto.Heartbeat{})
	e.drain("run_0", 300)
	if s := e.stored["run_0"]; s[0] != 301 || s[len(s)-1] != 600 {
		t.Fatalf("run_0 re-shipped %d..%d, want 301..600", s[0], s[len(s)-1])
	}
	e.idle()
	if n := len(e.stored["run_1"]); n != 600 {
		t.Fatalf("central holds %d records of run_1", n)
	}
}
