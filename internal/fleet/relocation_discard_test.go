package fleet

import (
	"encoding/json"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// A cancel tells the destination to remove what this relocation prepared, with an action that an agent before v0.1.34
// refuses: that agent would delete an older folder of the space as well. Its refusal is recorded, once.
func TestCancelDiscardIsSafeForOldAgents(t *testing.T) {
	e := newHoldEnv(t)
	r := relocationAt(t, e, RelocPreparing, "", "")
	if err := e.s.W().TxNamed(e.ctx, "test.prepare", func(tx *store.Tx) error {
		cmd, err := e.svc.queueRelocationCommand(e.ctx, tx, "nod_2", "spc_a", 2, r.ID, proto.CmdRelocatePrepare, proto.RelocatePreparePayload{RelocationID: r.ID})
		if err != nil {
			return err
		}
		return e.svc.relocMove(e.ctx, tx, r, RelocPreparing, "", cmd, "")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.CancelRelocation(e.ctx, holdActor, "spc_a"); err != nil {
		t.Fatal(err)
	}
	var id, body string
	if err := e.s.ReadDB().QueryRowContext(e.ctx, `SELECT id, payload_json FROM node_commands WHERE node_id = 'nod_2' AND kind = ?`, proto.CmdRelocateRelease).
		Scan(&id, &body); err != nil {
		t.Fatal(err)
	}
	var p proto.RelocateReleasePayload
	if err := json.Unmarshal([]byte(body), &p); err != nil || p.RelocationID != r.ID {
		t.Fatalf("payload %s %v", body, err)
	}
	// The actions that agents before v0.1.34 carry out.
	for _, known := range []string{proto.ReleaseRetain, proto.ReleaseDelete, proto.ReleaseDiscard} {
		if p.Action == known {
			t.Fatalf("an old agent would act on %q", p.Action)
		}
	}
	for range 2 {
		e.svc.relocationReport(e.ctx, "nod_2", proto.RelocationReport{RelocationID: r.ID, CommandID: id, Kind: proto.CmdRelocateRelease,
			Error: "unknown release action \"" + p.Action + "\""})
	}
	var n int
	if err := e.s.ReadDB().QueryRowContext(e.ctx, `SELECT count(*) FROM audit_events WHERE action = 'relocation.destination_discarded' AND outcome = 'failure'`).
		Scan(&n); err != nil || n != 1 {
		t.Fatalf("recorded %d times %v", n, err)
	}
}
