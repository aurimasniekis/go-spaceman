package fleet

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// back moves the space from nod_2 back to nod_1 with a later relocation, and archives it.
func (d *relocDrive) back() {
	d.t.Helper()
	d.exec(`INSERT INTO relocations (id, space_id, source_node_id, dest_node_id, mode, state, dirty_policy, recovery, source_state, generation_before,
		generation_after, created_at, created_by, updated_at) VALUES ('rel_2', 'spc_a', 'nod_2', 'nod_1', 'clean', 'done', 'refuse', 'retain', 'retained', ?, ?, 1, 't', 1)`,
		d.get().GenerationAfter, d.get().GenerationAfter+1)
	d.exec(`UPDATE spaces SET node_id = 'nod_1', state = 'archived' WHERE id = 'spc_a'`)
}

func (d *relocDrive) connect(node string) {
	d.t.Helper()
	if err := d.svc.resendRelocationSteps(d.ctx, node); err != nil {
		d.t.Fatal(err)
	}
}

func (d *relocDrive) state(want string) db.Relocation {
	d.t.Helper()
	r := d.get()
	if r.SourceState != want {
		d.t.Fatalf("source %q, want %q", r.SourceState, want)
	}
	return r
}

func (d *relocDrive) audited(state, outcome string, want int) {
	d.t.Helper()
	if n := d.count(`SELECT count(*) FROM audit_events WHERE action = 'relocation.source_released' AND outcome = ? AND json_extract(details_json, '$.source_state') = ?`,
		outcome, state); n != want {
		d.t.Fatalf("recorded %q as %s %d times, want %d", state, outcome, n, want)
	}
}

func (d *relocDrive) payload(cmd string) proto.RelocateReleasePayload {
	d.t.Helper()
	c, err := d.s.R().GetNodeCommand(d.ctx, cmd)
	if err != nil {
		d.t.Fatal(err)
	}
	var p proto.RelocateReleasePayload
	if err := json.Unmarshal([]byte(c.PayloadJson), &p); err != nil {
		d.t.Fatal(err)
	}
	return p
}

func (d *relocDrive) retained() {
	d.t.Helper()
	d.report("nod_1", d.get().ReleaseCommandID, proto.RelocationReport{OK: true, Release: &proto.ReleaseResult{Action: proto.ReleaseRetainSource, RetainedAs: "x"}})
	d.state("retained")
}

// The rows of the ADR-0037 table for a space that came back to the source of an earlier relocation: a release that works on
// the folder in place is not sent again but recorded as not done, whether this central queued it or one before v0.1.34.
func TestReleaseNotSentAgainAfterSpaceCameBack(t *testing.T) {
	for _, recovery := range []string{"retain", "delete"} {
		for _, legacy := range []bool{false, true} {
			for _, state := range []string{"sent", "accepted"} {
				t.Run(fmt.Sprintf("%s/legacy=%v/%s", recovery, legacy, state), func(t *testing.T) {
					d := newRelocDrive(t, recovery, true)
					d.exec(`UPDATE relocations SET retain_days = ? WHERE id = 'rel_1'`, map[string]int{"retain": 3}[recovery])
					d.finished()
					cmd := d.get().ReleaseCommandID
					if p := d.payload(cmd); p.GenerationAfter != d.get().GenerationAfter || p.GenerationAfter == 0 {
						t.Fatalf("the node can't tell the old copy: %+v", p)
					}
					if legacy {
						d.exec(`UPDATE node_commands SET payload_json = json_remove(json_set(payload_json, '$.action', ?), '$.generation_after') WHERE id = ?`, recovery, cmd)
					}
					d.exec(`UPDATE node_commands SET state = ? WHERE id = ?`, state, cmd)
					d.back()
					d.connect("nod_1")
					if got := d.commands("nod_1", true); len(got) != 0 {
						t.Fatalf("the node is sent %v", got)
					}
					d.state("kept")
					d.audited("kept", "failure", 1)
					d.connect("nod_1")
					d.audited("kept", "failure", 1)
					if d.svc.sweepRelocationFiles(d.ctx); len(d.files()) != 0 {
						t.Fatalf("central keeps %v", d.files())
					}
					// The node had done it long ago and its report arrives only now.
					if recovery == "retain" {
						d.retained()
						if r := d.get(); !r.RetainUntil.Valid || r.RetainUntil.Int64 != r.FinishedAt.Int64+(3*24*time.Hour).Microseconds() {
							t.Fatalf("retained until %v, finished %v", r.RetainUntil, r.FinishedAt)
						}
					}
				})
			}
		}
	}
}

// A release queued by central before v0.1.34 is sent with the action that an agent which can't tell the old copy refuses.
func TestOlderReleaseIsRenewed(t *testing.T) {
	for _, tc := range []struct{ source, was, want string }{
		{"pending", proto.ReleaseRetain, proto.ReleaseRetainSource},
		{"pending", proto.ReleaseDelete, proto.ReleaseDeleteSource},
		{"unreachable", proto.ReleaseDelete, proto.ReleaseDeleteSource},
		{"retained", proto.ReleaseDelete, proto.ReleaseDeleteRetained},
	} {
		d := newRelocDrive(t, "retain", false)
		d.finished()
		cmd := d.get().ReleaseCommandID
		d.exec(`UPDATE relocations SET source_state = ? WHERE id = 'rel_1'`, tc.source)
		d.exec(`UPDATE node_commands SET state = 'accepted', payload_json = json_remove(json_set(payload_json, '$.action', ?), '$.generation_after') WHERE id = ?`, tc.was, cmd)
		d.connect("nod_1")
		if p := d.payload(cmd); p.Action != tc.want || p.GenerationAfter != d.get().GenerationAfter || p.Workdir == "" {
			t.Fatalf("%s/%s became %+v", tc.source, tc.was, p)
		}
		if got := d.commands("nod_1", true); len(got) != 1 {
			t.Fatalf("the node is sent %v", got)
		}
	}
}

// The end of the retention deletes only the retained copy, also when the space came back, and is sent again until its
// outcome is known. An agent before v0.1.34 refuses it: the copy is recorded as still there and can be released later.
func TestRetentionDeletesOnlyTheCopy(t *testing.T) {
	d := newRelocDrive(t, "retain", false)
	d.finished()
	d.retained()
	d.back()
	d.exec(`UPDATE relocations SET retain_until = 1 WHERE id = 'rel_1'`)
	d.svc.expireRetention(d.ctx)
	want := []string{proto.CmdRelocateRelease + " " + proto.ReleaseDeleteRetained}
	if got := d.commands("nod_1", true); !slices.Equal(got, want) {
		t.Fatalf("the node is sent %v, want %v", got, want)
	}
	cmd := d.get().ReleaseCommandID
	d.accept(cmd)
	d.connect("nod_1")
	if got := d.commands("nod_1", true); !slices.Equal(got, want) {
		t.Fatalf("the node is sent %v again, want %v", got, want)
	}
	d.report("nod_1", cmd, proto.RelocationReport{Error: "unknown release action \"delete_retained\""})
	d.state("unreachable")
	if _, err := d.svc.ReleaseRelocationSource(d.ctx, holdActor, "spc_a", "rel_1"); err != nil {
		t.Fatal(err)
	}
	d.report("nod_1", d.get().ReleaseCommandID, proto.RelocationReport{OK: true, Release: &proto.ReleaseResult{Action: proto.ReleaseDeleteSource}})
	d.state("deleted")
}

// An agent before v0.1.34 would work on the folder in place whatever it is: it knows none of the actions a source is sent.
func TestReleaseIsSafeForOldAgents(t *testing.T) {
	old := []string{proto.ReleaseRetain, proto.ReleaseDelete, proto.ReleaseDiscard}
	for _, recovery := range []string{"retain", "delete"} {
		for _, source := range []string{"", "pending", "retained", "unreachable", "kept"} {
			d := newRelocDrive(t, recovery, false)
			d.finished()
			if source != "" {
				d.exec(`UPDATE relocations SET source_state = ? WHERE id = 'rel_1'`, source)
				if _, err := d.svc.ReleaseRelocationSource(d.ctx, holdActor, "spc_a", ""); err != nil {
					t.Fatal(err)
				}
			}
			cmd := d.get().ReleaseCommandID
			if p := d.payload(cmd); slices.Contains(old, p.Action) {
				t.Fatalf("%s/%s: an old agent would act on %q", recovery, source, p.Action)
			}
			d.report("nod_1", cmd, proto.RelocationReport{Error: "unknown release action"})
			d.state("unreachable")
		}
	}
}

// The node left the folder in place: recorded as kept, not as retained or deleted.
func TestReleaseKept(t *testing.T) {
	for _, recovery := range []string{"retain", "delete"} {
		d := newRelocDrive(t, recovery, false)
		d.finished()
		d.report("nod_1", d.get().ReleaseCommandID, proto.RelocationReport{OK: true,
			Release: &proto.ReleaseResult{Action: recovery + "_source", Kept: []string{"spaces/x"}, Reason: "no record"}})
		if r := d.state("kept"); r.RetainUntil.Valid || r.ReleaseCommandID != "" {
			t.Fatalf("%+v", r)
		}
		d.audited("kept", "success", 1)
	}
}

// A failed release can be asked for again although later relocations or prechecks exist.
func TestReleaseOfEarlierRelocation(t *testing.T) {
	d := newRelocDrive(t, "retain", false)
	d.finished()
	d.report("nod_1", d.get().ReleaseCommandID, proto.RelocationReport{Error: "disk error"})
	d.exec(`INSERT INTO relocations (id, space_id, source_node_id, dest_node_id, mode, state, dirty_policy, recovery, created_at, created_by, updated_at)
		VALUES ('rel_9', 'spc_a', 'nod_2', 'nod_1', 'precheck', 'checked', 'refuse', 'retain', 9, 't', 9)`)
	r, err := d.svc.ReleaseRelocationSource(d.ctx, holdActor, "spc_a", "")
	if err != nil || r.ID != "rel_1" {
		t.Fatalf("%+v %v", r, err)
	}
	d.back() // its source folder on nod_2 is retained: the latest is taken unless one is named
	if r, err = d.svc.ReleaseRelocationSource(d.ctx, holdActor, "spc_a", ""); err != nil || r.ID != "rel_2" {
		t.Fatalf("%+v %v", r, err)
	}
	if r, err = d.svc.ReleaseRelocationSource(d.ctx, holdActor, "spc_a", "rel_1"); err != nil || r.ID != "rel_1" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := d.svc.ReleaseRelocationSource(d.ctx, holdActor, "spc_b", "rel_1"); err == nil {
		t.Fatal("released through another space")
	}
	if _, err := d.svc.ReleaseRelocationSource(d.ctx, holdActor, "spc_a", "rel_9"); err == nil {
		t.Fatal("released a precheck")
	}
}

// Finalizing blocks at the check after an export was made. The retry checks again and must not carry that export, whose
// files are gone, when the work was pushed in the meantime.
func TestRetryAfterFinalizeBlockDropsTheExport(t *testing.T) {
	for _, recovery := range []string{"retain", "delete"} {
		d := newRelocDrive(t, recovery, true)
		d.until(RelocPreparing)
		if d.get().ExportJson == "" {
			t.Fatal("setup: no export")
		}
		d.exec(`UPDATE relocations SET state = 'blocked', blocked_step = 'check', step_command_id = '' WHERE id = 'rel_1'`)
		d.export = false
		if _, err := d.svc.RetryRelocation(d.ctx, holdActor, "spc_a", RetryRelocationInput{Version: d.get().Version}); err != nil {
			t.Fatal(err)
		}
		d.svc.reloc.work.Wait()
		d.exec(`DELETE FROM node_commands WHERE node_id = 'nod_2'`)
		r := d.until(RelocPreparing)
		c, err := d.s.R().GetNodeCommand(d.ctx, r.StepCommandID)
		if err != nil {
			t.Fatal(err)
		}
		var p proto.RelocatePreparePayload
		if err := json.Unmarshal([]byte(c.PayloadJson), &p); err != nil || p.Export != nil || len(p.Blobs) != 0 {
			t.Fatalf("%s: the destination is told to fetch %+v %v", recovery, p.Blobs, err)
		}
	}
}
