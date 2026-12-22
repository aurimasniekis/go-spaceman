package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0127: a node change is recorded when a node's harnesses differ from the stored ones, from a hello or a
// node.capabilities report, so a run's restart_needed is refetched. A reconnect or report repeating them records none.
func TestNodeChangeOnNewHarnesses(t *testing.T) {
	e := newNodeEnv(t)
	changes := func() int {
		t.Helper()
		return e.count(`SELECT count(*) FROM changes WHERE resource_type = 'node' AND resource_id = ?`, e.id)
	}
	send := func(conn *websocket.Conn, typ string, payload any) {
		t.Helper()
		b, err := proto.Encode("msg_"+typ, typ, time.Now(), payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(e.ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	// hello connects with the version's harnesses and waits until central registered the connection.
	hello := func(version string) *websocket.Conn {
		t.Helper()
		before := e.newestSeq()
		conn := dialNode(t, e.url, e.cred)
		send(conn, proto.TypeHello, proto.Hello{AgentVersion: "test", MinMinor: proto.MinMinor, MaxMinor: proto.MaxMinor,
			Capabilities: managedCaps(version, version), Runs: []proto.RunReport{}, Leases: []proto.LeaseState{}})
		go func() {
			for {
				if _, _, err := conn.Read(context.Background()); err != nil {
					return
				}
			}
		}()
		waitUntil(t, "node registered", func() bool {
			h := e.svc.hub
			h.mu.Lock()
			defer h.mu.Unlock()
			s := h.sessions[e.id]
			return s != nil && s.seq > before && s.seq == h.newest[e.id]
		})
		return conn
	}
	check := func(what string, want int) {
		t.Helper()
		if got := changes(); got != want {
			t.Fatalf("%s: %d node changes, want %d", what, got, want)
		}
	}

	base := changes() // the node's creation
	e.drop(hello("2.1.1"))
	check("first hello", base+1)
	e.drop(hello("2.1.1"))
	check("reconnect with the same harnesses", base+1)
	conn := hello("2.1.2")
	check("reconnect with a new version", base+2)

	// A report is handled on the connection's reader: the clock tells when it was stored.
	reportCaps := func(c proto.Capabilities) {
		t.Helper()
		e.clk.Advance(time.Second)
		at := e.clk.Now().UnixMicro()
		send(conn, proto.TypeNodeCapabilities, proto.NodeCapabilities{Capabilities: c})
		waitUntil(t, "report stored", func() bool {
			return e.count(`SELECT count(*) FROM nodes WHERE id = ? AND capabilities_updated_at = ?`, e.id, at) == 1
		})
	}
	report := func(version string) {
		t.Helper()
		reportCaps(managedCaps(version, version))
	}
	report("2.1.2")
	check("report with the same harnesses", base+2)
	report("2.1.3")
	check("report with a new version", base+3)

	// A managed harness re-resolves its channels every 15 minutes: when only resolved_at moves, nothing changed and no
	// change is recorded, but the report's resolved_at is still stored.
	moved := managedCaps("2.1.3", "2.1.3")
	resolvedAt := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	moved.Harnesses[0].Resolved["latest"] = proto.HarnessResolved{Version: "2.1.3", ResolvedAt: resolvedAt}
	reportCaps(moved)
	check("report with only resolved_at moved", base+3)
	if got := e.count(`SELECT count(*) FROM nodes WHERE id = ? AND capabilities_json LIKE ?`, e.id, "%"+resolvedAt.Format(time.RFC3339)+"%"); got != 1 {
		t.Fatalf("resolved_at not stored with the report: %d rows", got)
	}
}
