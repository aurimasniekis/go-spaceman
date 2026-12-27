package fleet

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// A connection that ends while it is still being set up, with a command kick already pending, is still recorded as
// ended: its dispatch loop may be gone without having taken the kick, and the setup must not wait for it (SM-NODE-005).
func TestHubConnectionClosedDuringSetupIsUnregistered(t *testing.T) {
	e := newNodeEnv(t)
	h := e.svc.hub
	var armed atomic.Bool
	// The hub calls WakeDeadlines on the connection's own goroutine, after registering it and before starting its
	// dispatch loop: kick it (as a new space does) and close it there.
	e.svc.opts.WakeDeadlines = func() {
		if armed.CompareAndSwap(true, false) {
			h.Kick(e.id)
			h.Disconnect(e.id, "test")
		}
	}
	// The dispatch loop takes either the kick or the close first, at random: one connection in two leaves the kick
	// pending, so 30 of them all missing it is out of the question.
	for range 30 {
		armed.Store(true)
		// An old protocol minor: central sends such a node nothing between the close and the end of the setup.
		conn := dialNode(t, e.url, e.cred)
		if err := sendHelloMax(t, conn, proto.MinorTakeover-1); err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				if _, _, err := conn.Read(context.Background()); err != nil {
					return
				}
			}
		}()
		waitUntil(t, "closed during setup", func() bool { return !armed.Load() })
		seq := e.newestSeq()
		// Wait for all of the connection's work: its last WakeDeadlines must not take the next one's arming.
		waitUntil(t, "connection's work finished", func() bool { return h.working.Load() == 0 })
		if !e.endedConn(seq) || h.Connected(e.id) {
			t.Fatal("central still lists the closed connection")
		}
	}
}
