package fleet

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// restored records that central was restored from a backup, applied that long after (or before) the relocation was started.
func (d *relocDrive) restored(after time.Duration) {
	d.t.Helper()
	d.exec(`UPDATE relocations SET created_at = finished_at WHERE id = 'rel_1'`)
	at := time.UnixMicro(d.get().FinishedAt.Int64).Add(after).UTC().Format(time.RFC3339Nano)
	d.exec(`INSERT INTO settings (key, value, updated_at, updated_by) VALUES (?, ?, 1, 'restore')`, settingRestored, `{"applied_at":"`+at+`"}`)
}

func (d *relocDrive) release() {
	d.t.Helper()
	if _, err := d.svc.ReleaseRelocationSource(d.ctx, holdActor, "spc_a", "rel_1"); err != nil {
		d.t.Fatal(err)
	}
}

func (d *relocDrive) reportRelease() {
	d.t.Helper()
	cmd := d.get().ReleaseCommandID
	d.report("nod_1", cmd, proto.RelocationReport{OK: true, Release: &proto.ReleaseResult{Action: d.payload(cmd).Action}})
}

// After a restore of central, which may have forgotten a later move back, a requested deletion asks only for the retained
// copy. A folder that was never moved aside is then recorded as kept, and asking again clears the entry.
func TestReleaseAfterRestoreDeletesOnlyTheCopy(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		after        time.Duration
		action, want string
	}{
		{"restored since, never moved aside", "unreachable", time.Hour, proto.ReleaseDeleteRetained, "kept"},
		{"restored since, retained", "retained", time.Hour, proto.ReleaseDeleteRetained, "deleted"},
		{"restored before the move", "unreachable", -time.Hour, proto.ReleaseDeleteSource, "deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newRelocDrive(t, "retain", false)
			d.finished()
			d.exec(`UPDATE relocations SET source_state = ? WHERE id = 'rel_1'`, tc.source)
			d.restored(tc.after)
			got, err := d.svc.GetRelocation(d.ctx, "spc_a")
			if err != nil || got.RestoredSince != (tc.after > 0) {
				t.Fatalf("restored since %v: %v", got.RestoredSince, err)
			}
			list, err := d.svc.ListRelocations(d.ctx, "spc_a", 10)
			if err != nil || list[0].RestoredSince != (tc.after > 0) {
				t.Fatalf("listed as restored since %v: %v", list[0].RestoredSince, err)
			}
			d.release()
			if p := d.payload(d.get().ReleaseCommandID); p.Action != tc.action {
				t.Fatalf("asked to %s, want %s", p.Action, tc.action)
			}
			d.reportRelease()
			d.state(tc.want)
			if tc.want == "kept" {
				d.release()
				d.reportRelease()
				d.state("deleted")
			}
		})
	}
}

// A release from before the restore that the node accepted is not sent again when it works on the folder in place.
func TestReleaseNotSentAgainAfterRestore(t *testing.T) {
	for _, recovery := range []string{"retain", "delete"} {
		t.Run(recovery, func(t *testing.T) {
			d := newRelocDrive(t, recovery, false)
			d.finished()
			d.exec(`UPDATE node_commands SET state = 'accepted' WHERE id = ?`, d.get().ReleaseCommandID)
			d.restored(time.Hour)
			d.connect("nod_1")
			if got := d.commands("nod_1", true); !slices.Equal(got, []string{}) {
				t.Fatalf("the node is sent %v", got)
			}
			d.state("kept")
		})
	}
}

// applyRestore does to the relocation what backup.ApplyPendingRestore does (fleet can't import backup).
func (d *relocDrive) applyRestore() {
	d.t.Helper()
	d.exec(`INSERT INTO execution_leases (space_id, node_id, generation, state, granted_at, renewed_at, expires_at) VALUES ('spc_a', 'nod_1', 5, 'revoked', 0, 0, 0)
		ON CONFLICT (space_id) DO UPDATE SET generation = 5, state = 'revoked'`)
	d.exec(`UPDATE execution_leases SET generation = generation + ?`, RestoreGenerationStep)
	d.exec(`UPDATE node_commands SET state = 'cancelled' WHERE state IN ('pending', 'sent')`)
	d.exec(`INSERT INTO settings (key, value, updated_at, updated_by) VALUES (?, ?, 1, 'restore')`, settingRestored,
		`{"applied_at":"`+time.Now().UTC().Format(time.RFC3339Nano)+`"}`)
	if err := d.s.W().TxNamed(d.ctx, "test.restore", func(tx *store.Tx) error {
		_, err := RestoreTx(d.ctx, tx, d.svc.audit, d.svc.changes)
		return err
	}); err != nil {
		d.t.Fatal(err)
	}
}

// The restore row of the ADR-0037 table: a relocation in progress at the backup is ended whatever step it was in. The late
// report of that step, a restart and the nodes' reconnects move nothing and send nothing, and a new relocation can start.
func TestRestoreEndsRelocationInProgress(t *testing.T) {
	for _, recovery := range []string{"retain", "delete"} {
		for _, step := range []string{RelocDraining, RelocChecking, RelocBlocked, RelocExporting, RelocPreparing, RelocFinal} {
			t.Run(recovery+"/"+step, func(t *testing.T) {
				d := newRelocDrive(t, recovery, true)
				var late func()
				switch step {
				case RelocDraining:
				case RelocBlocked:
					r := d.until(RelocPreparing)
					d.report("nod_2", r.StepCommandID, proto.RelocationReport{Error: "no"})
				case RelocFinal:
					d.until(RelocPreparing)
					d.exec(`UPDATE relocations SET state = 'finalizing', step_command_id = '' WHERE id = 'rel_1'`)
				default:
					r := d.until(step)
					rep := d.outcome(r)
					d.accept(r.StepCommandID)
					late = func() { d.report(d.node(r), r.StepCommandID, rep) }
				}
				if got := d.get().State; got != step {
					t.Fatalf("setup: %s", got)
				}
				before := d.commands("nod_1", false)
				d.applyRestore()
				if late != nil {
					late()
				}
				d.svc.sweepRelocationFiles(d.ctx)
				d.svc.advanceRelocation(d.ctx, "rel_1")
				for _, n := range []string{"nod_1", "nod_2"} {
					d.connect(n)
					if got := d.commands(n, true); len(got) != 0 {
						t.Fatalf("%s is sent %v", n, got)
					}
				}
				if got := d.commands("nod_1", false); !slices.Equal(got, before) {
					t.Fatalf("the source has %v, had %v", got, before)
				}
				r := d.state("kept")
				if r.State != RelocCancelled || !strings.HasPrefix(r.Error, "ended by a restore") || !r.FinishedAt.Valid || len(d.files()) != 0 {
					t.Fatalf("%+v, files %v", r, d.files())
				}
				if sp, err := d.s.R().GetSpace(d.ctx, "spc_a"); err != nil || sp.NodeID != "nod_1" || sp.DesiredNodeID.Valid {
					t.Fatalf("space on %s, desired %v %v", sp.NodeID, sp.DesiredNodeID, err)
				}
				if v, err := d.svc.GetRelocation(d.ctx, "spc_a"); err != nil || !v.RestoredSince {
					t.Fatalf("%+v %v", v, err)
				}
				// Someone looked into the folders: the entry goes, and no node is asked anything.
				d.release()
				d.state("")
				if got := d.commands("nod_1", false); !slices.Equal(got, before) {
					t.Fatalf("clearing the entry sent %v", got)
				}
				if _, err := d.svc.StartRelocation(d.ctx, holdActor, "spc_a", StartRelocationInput{DestinationNodeID: "nod_2", SourceUnavailable: true,
					AcknowledgeLoss: true, Acknowledgement: "the source is offline here"}); err != nil {
					t.Fatalf("no new relocation after the restore: %v", err)
				}
				d.svc.reloc.work.Wait()
			})
		}
	}
}

// A precheck moves nothing, so a restore ends it without listing folders.
func TestRestoreEndsPrecheck(t *testing.T) {
	d := newRelocDrive(t, "retain", false)
	d.until(RelocChecking)
	d.exec(`UPDATE relocations SET mode = 'precheck' WHERE id = 'rel_1'`)
	d.exec(`UPDATE spaces SET desired_node_id = NULL WHERE id = 'spc_a'`)
	d.applyRestore()
	if r := d.state(""); r.State != RelocCancelled {
		t.Fatalf("%+v", r)
	}
}

// The guard behind RestoreTx: a relocation from before the restore that goes on all the same (an older central applied the
// restore) never has its source folder moved or deleted.
func TestFinalizeAfterRestoreKeepsTheSource(t *testing.T) {
	for _, recovery := range []string{"retain", "delete"} {
		d := newRelocDrive(t, recovery, false)
		d.until(RelocPreparing)
		d.exec(`INSERT INTO settings (key, value, updated_at, updated_by) VALUES (?, ?, 1, 'restore')`, settingRestored, `{"applied_at":"2026-01-01T00:00:00Z"}`)
		d.until(RelocDone)
		if got, want := d.commands("nod_1", true), []string{proto.CmdRelocateRelease + " " + proto.ReleaseDeleteRetained}; !slices.Equal(got, want) {
			t.Fatalf("%s: the source gets %v, want %v", recovery, got, want)
		}
		d.reportRelease()
		d.state("kept")
	}
}

// A relocation that carried the newer folder, or put it aside at its destination, ends the note about it.
func TestNewerNodeGoneAfterRelocation(t *testing.T) {
	for _, tc := range []struct{ newer, mode, want string }{
		{"nod_2", RelocClean, ""},
		{"nod_1", RelocClean, ""},
		{"nod_1", RelocSourceUnavailable, "nod_1"}, // its folder was not carried
	} {
		d := newRelocDrive(t, "retain", false)
		r := d.until(RelocPreparing)
		d.exec(`UPDATE relocations SET mode = ? WHERE id = 'rel_1'`, tc.mode)
		d.exec(`INSERT INTO restored_spaces VALUES ('spc_a', 5)`)
		d.exec(`INSERT INTO restored_space_nodes VALUES ('spc_a', ?, 6, 0)`, tc.newer)
		d.report("nod_2", r.StepCommandID, d.outcome(r))
		d.until(RelocDone)
		if sp, err := d.svc.GetSpace(d.ctx, "spc_a"); err != nil || strings.Join(sp.NewerNodeIDs, ",") != tc.want {
			t.Fatalf("%+v: newer on %q %v", tc, sp.NewerNodeIDs, err)
		}
	}
}

// A person who has copied the work ends the note; only a later lease of that node brings it back.
func TestDismissNewerWork(t *testing.T) {
	d := newRelocDrive(t, "retain", false)
	d.applyRestore()
	hello := func(node string, gen int64) {
		t.Helper()
		if err := d.s.W().TxNamed(d.ctx, "test.hello", func(tx *store.Tx) error {
			return d.svc.nodeLastLeasesTx(d.ctx, tx, node, []proto.LastLease{{SpaceID: "spc_a", Generation: gen}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	newer := func() string {
		t.Helper()
		sp, err := d.svc.GetSpace(d.ctx, "spc_a")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(sp.NewerNodeIDs, ",")
	}
	hello("nod_2", 6)
	sp, err := d.svc.DismissNewerWork(d.ctx, holdActor, "spc_a", DismissNewerWorkInput{NodeIDs: []string{"nod_2"}})
	if err != nil || len(sp.NewerNodeIDs) != 0 {
		t.Fatalf("after dismissing: %+v %v", sp, err)
	}
	// A node's name, or a node with no note, matches nothing and is said to.
	if _, err := d.svc.DismissNewerWork(d.ctx, holdActor, "spc_a", DismissNewerWorkInput{NodeIDs: []string{"nod_2"}}); apperr.CodeOf(err) != apperr.CodeNotFound {
		t.Fatalf("dismissing again: %v", err)
	}
	hello("nod_2", 6) // the node reports the same again on every connect
	if got := newer(); got != "" {
		t.Fatalf("named again for the same lease: %q", got)
	}
	hello("nod_2", 7)
	if got := newer(); got != "nod_2" {
		t.Fatalf("a later lease is not named: %q", got)
	}
}

// After a restore the space names the node that had it last, from what the nodes report of their leases.
func TestNewerNodeAfterRestore(t *testing.T) {
	type report struct {
		node string
		gen  int64 // 0: the node has no folder of the space
	}
	const step = RestoreGenerationStep
	for i, tc := range []struct {
		reports []report
		want    string
	}{
		{[]report{{"nod_1", 5}}, ""},
		{[]report{{"nod_2", 4}}, ""}, // from before the backup
		{[]report{{"nod_1", 5}, {"nod_2", 6}}, "nod_2"},
		{[]report{{"nod_2", 6}, {"nod_1", 7}}, ""}, // it came back
		{[]report{{"nod_1", 7}, {"nod_2", 6}}, ""},
		{[]report{{"nod_2", 6}, {"nod_1", step + 6}, {"nod_2", 6}}, "nod_2"}, // granted after the restore
		{[]report{{"nod_1", 7}, {"nod_1", step + 6}, {"nod_2", 6}}, ""},
		{[]report{{"nod_2", 6}, {"nod_2", 0}}, ""},
		{[]report{{"nod_2", 6}, {"nod_1", 0}}, "nod_2"},
		// A wrong high generation from one node doesn't hide what another reports.
		{[]report{{"nod_3", step}, {"nod_2", 6}}, "nod_3,nod_2"},
		{[]report{{"nod_3", step}, {"nod_2", 6}, {"nod_3", 0}}, "nod_2"},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			d := newRelocDrive(t, "retain", false)
			d.applyRestore()
			for _, r := range tc.reports {
				var last []proto.LastLease
				if r.gen > 0 {
					last = []proto.LastLease{{SpaceID: "spc_a", Generation: r.gen}, {SpaceID: "spc_unknown", Generation: 9}}
				}
				if err := d.s.W().TxNamed(d.ctx, "test.hello", func(tx *store.Tx) error {
					return d.svc.nodeLastLeasesTx(d.ctx, tx, r.node, last)
				}); err != nil {
					t.Fatal(err)
				}
			}
			sp, err := d.svc.GetSpace(context.Background(), "spc_a")
			if err != nil || strings.Join(sp.NewerNodeIDs, ",") != tc.want {
				t.Fatalf("newer on %q, want %q %v", sp.NewerNodeIDs, tc.want, err)
			}
			d.exec(`UPDATE spaces SET node_id = 'nod_2' WHERE id = 'spc_a'`)
			if sp, _ := d.svc.GetSpace(context.Background(), "spc_a"); tc.want == "nod_2" && len(sp.NewerNodeIDs) != 0 {
				t.Fatalf("still newer on %q after the space moved there", sp.NewerNodeIDs)
			}
		})
	}
}
