package fleet

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// SM-INQ-020: deleting a space tells each node that ran its inquiries to delete what they left, and the command
// outlives the space.
func TestPurgeSpaceDiscardsInquiries(t *testing.T) {
	e := newGWEnv(t)
	e.exec(`UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'`)
	for _, r := range [][3]string{{"run_q1", "nod_1", "inquiry"}, {"run_q2", "nod_2", "inquiry"}, {"run_w", "nod_1", "worker"}} {
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at, created_by, updated_at)
			VALUES (?, 'spc_a', ?, 1, ?, 'r', 'claude-code', ?, 'stopped', 'exited', '{}', 0, 't', 0)`, r[0], r[1], r[2], "ins_"+r[0])
	}
	e.exec(`INSERT INTO node_commands (id, node_id, space_id, run_id, generation, kind, idempotency_key, state, created_at)
		VALUES ('cmd_old', 'nod_1', 'spc_a', 'run_q1', 1, 'run.stop', 'stop:run_q1', 'pending', 0)`)
	if err := e.svc.PurgeSpace(context.Background(), audit.System, "spc_a"); err != nil {
		t.Fatal(err)
	}
	cmds, err := e.s.R().ListUndeliveredCommands(context.Background(), "nod_1")
	if err != nil || len(cmds) != 1 || cmds[0].Kind != proto.CmdInquiryDiscard || cmds[0].SpaceID != "spc_a" {
		t.Fatalf("node 1: %+v, %v", cmds, err)
	}
	var p proto.InquiryDiscardPayload
	if err := json.Unmarshal([]byte(cmds[0].PayloadJson), &p); err != nil || !slices.Equal(p.RunIDs, []string{"run_q1"}) {
		t.Fatalf("node 1 runs %v, %v", p.RunIDs, err)
	}
	if n := e.count(`SELECT count(*) FROM node_commands WHERE node_id = 'nod_2' AND kind = 'inquiry.discard'`); n != 1 {
		t.Fatalf("node 2: %d commands", n)
	}
}

// SM-INQ-020: a discard the node could not complete stays queued and is sent again; one it completed ends.
func TestFailedInquiryDiscardIsSentAgain(t *testing.T) {
	old := discardRetryAfter
	discardRetryAfter = time.Millisecond
	t.Cleanup(func() { discardRetryAfter = old })
	e := newGWEnv(t)
	e.exec(`INSERT INTO node_commands (id, node_id, space_id, generation, kind, idempotency_key, state, created_at)
		VALUES ('cmd_d', 'nod_1', 'spc_a', 1, 'inquiry.discard', 'inquiry-discard:run_q1', 'sent', 0)`)
	s := &session{nodeID: "nod_1", seq: 1, log: slog.New(slog.DiscardHandler), kick: make(chan struct{}, 1)}
	ack := func(result, reason string) {
		t.Helper()
		b, err := json.Marshal(proto.Ack{CommandID: "cmd_d", Result: result, Reason: reason})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.svc.hub.handle(context.Background(), s, proto.Envelope{Type: proto.TypeAck, Body: b}); err != nil {
			t.Fatal(err)
		}
	}
	changes := func() int {
		t.Helper()
		return e.count(`SELECT count(*) FROM changes WHERE resource_type = 'node' AND resource_id = 'nod_1' AND space_id IS NULL`)
	}
	before := changes()
	ack(proto.AckRejected, proto.RefusedDiscardFailed)
	// The first failure shows in the attention summary, so an open page is told; a repeat changes nothing there.
	ack(proto.AckRejected, proto.RefusedDiscardFailed)
	if n := changes() - before; n != 1 {
		t.Fatalf("%d changes after two failures, want 1", n)
	}
	if cmds, err := e.s.R().ListUndeliveredCommands(context.Background(), "nod_1"); err != nil || len(cmds) != 1 || cmds[0].Reason != proto.RefusedDiscardFailed {
		t.Fatalf("after a failure: %+v, %v", cmds, err)
	}
	select {
	case <-s.kick:
	case <-time.After(10 * time.Second):
		t.Fatal("no re-send")
	}
	ack(proto.AckAccepted, "")
	if n := changes() - before; n != 2 {
		t.Fatalf("%d changes after the success, want 2", n)
	}
	if n := s.discardFails.Load(); n != 0 {
		t.Fatalf("%d earlier failures counted after a success", n)
	}
	if cmds, err := e.s.R().ListUndeliveredCommands(context.Background(), "nod_1"); err != nil || len(cmds) != 0 {
		t.Fatalf("after success: %+v, %v", cmds, err)
	}
}
