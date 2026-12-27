package fleet

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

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
