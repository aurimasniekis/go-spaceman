package fleet

import (
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// restored records that central was restored from a backup, applied that long after (or before) the relocation finished.
func (d *relocDrive) restored(after time.Duration) {
	d.t.Helper()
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
