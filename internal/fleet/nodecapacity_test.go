package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// SM-LIMIT-001: an admin's capacity override is the node's effective capacity; a hello updates only what the node
// reported, and clearing the override restores that value.
func TestNodeCapacityOverrideSurvivesHello(t *testing.T) {
	e := newNodeEnv(t)
	// A hello that reports a capacity of 4, waiting until central stored it.
	hello := func() *websocket.Conn {
		t.Helper()
		e.exec(`UPDATE nodes SET capacity = 1 WHERE id = ?`, e.id) // so the hello's write is visible
		conn := dialNode(t, e.url, e.cred)
		b, err := proto.Encode("msg_hello", proto.TypeHello, time.Now(), proto.Hello{AgentVersion: "test", MinMinor: proto.MinMinor,
			MaxMinor: proto.MaxMinor, Capacity: 4, Runs: []proto.RunReport{}, Leases: []proto.LeaseState{}})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(e.ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				if _, _, err := conn.Read(context.Background()); err != nil {
					return
				}
			}
		}()
		waitUntil(t, "hello stored", func() bool {
			return e.svc.hub.Connected(e.id) && e.count(`SELECT count(*) FROM nodes WHERE id = ? AND capacity = 4`, e.id) == 1
		})
		return conn
	}
	conn := hello()
	n, err := e.svc.GetNode(e.ctx, e.id)
	if err != nil || n.CapacityOverride != nil || n.Capacity != n.ReportedCapacity || n.ReportedCapacity == 0 {
		t.Fatalf("before an override: %+v %v", n, err)
	}
	reported, override := n.ReportedCapacity, n.ReportedCapacity+5
	stale := n.Version
	n, err = e.svc.SetNodeCapacity(e.ctx, audit.System, e.id, n.Version, &override)
	if err != nil || n.Capacity != override || n.ReportedCapacity != reported || n.CapacityOverride == nil || *n.CapacityOverride != override {
		t.Fatalf("with an override: %+v %v", n, err)
	}
	if _, err := e.svc.SetNodeCapacity(e.ctx, audit.System, e.id, stale, nil); apperr.CodeOf(err) != apperr.CodeConflict {
		t.Fatalf("stale version: %v", err)
	}
	for _, bad := range []int64{0, 257} {
		if _, err := e.svc.SetNodeCapacity(e.ctx, audit.System, e.id, n.Version, &bad); apperr.CodeOf(err) != apperr.CodeInvalid {
			t.Fatalf("capacity %d: %v", bad, err)
		}
	}
	e.drop(conn)
	hello()
	n, err = e.svc.GetNode(e.ctx, e.id)
	if err != nil || n.Capacity != override || n.ReportedCapacity != reported {
		t.Fatalf("after a hello: %+v %v", n, err)
	}
	n, err = e.svc.SetNodeCapacity(e.ctx, audit.System, e.id, n.Version, nil)
	if err != nil || n.Capacity != reported || n.CapacityOverride != nil {
		t.Fatalf("cleared: %+v %v", n, err)
	}
	if got := e.count(`SELECT count(*) FROM audit_events WHERE action = 'node.capacity_set' AND target_id = ?`, e.id); got != 2 {
		t.Fatalf("%d audit events, want 2", got)
	}
}
