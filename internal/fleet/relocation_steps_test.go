package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// relocDrive plays both nodes of a relocation of spc_a from nod_1 to nod_2 against the service.
type relocDrive struct {
	*holdEnv
	t        *testing.T
	export   bool
	recovery string
	exports  int // exports made so far; each has other contents
}

func newRelocDrive(t *testing.T, recovery string, export bool) *relocDrive {
	t.Helper()
	d := &relocDrive{holdEnv: newHoldEnv(t), t: t, export: export, recovery: recovery}
	d.svc.opts.RelocationsDir = t.TempDir()
	d.exec(`UPDATE runs SET observed = 'exited', desired = 'stopped' WHERE space_id = 'spc_a'`)
	d.exec(`INSERT OR IGNORE INTO nodes (id, name, state, protocol_minor, created_at, created_by, updated_at) VALUES ('nod_2', 'n2', 'active', 7, 0, 't', 0)`)
	d.exec(`UPDATE spaces SET state = 'paused', desired_node_id = 'nod_2' WHERE id = 'spc_a'`)
	policy := "refuse"
	if export {
		policy = "export"
	}
	d.exec(`INSERT INTO relocations (id, space_id, source_node_id, dest_node_id, mode, state, dirty_policy, recovery, generation_before, created_at, created_by, updated_at)
		VALUES ('rel_1', 'spc_a', 'nod_1', 'nod_2', 'clean', 'draining', ?, ?, 1, 0, 't', 0)`, policy, recovery)
	return d
}

func (d *relocDrive) get() db.Relocation {
	d.t.Helper()
	r, err := d.s.R().GetRelocation(d.ctx, "rel_1")
	if err != nil {
		d.t.Fatal(err)
	}
	return r
}

func (d *relocDrive) node(r db.Relocation) string {
	if r.State == RelocPreparing {
		return "nod_2"
	}
	return "nod_1"
}

// accept is what the node's ack of a command leaves on central.
func (d *relocDrive) accept(cmd string) {
	d.exec(`UPDATE node_commands SET state = 'accepted' WHERE id = ? AND state IN ('pending', 'sent')`, cmd)
}

func (d *relocDrive) report(node, cmd string, rep proto.RelocationReport) {
	d.t.Helper()
	c, err := d.s.R().GetNodeCommand(d.ctx, cmd)
	if err != nil {
		d.t.Fatal(err)
	}
	d.accept(cmd)
	rep.RelocationID, rep.CommandID, rep.Kind = "rel_1", cmd, c.Kind
	d.svc.relocationReport(d.ctx, node, rep)
}

func (d *relocDrive) upload(data string) proto.RelocateBlob {
	d.t.Helper()
	sum := sha256.Sum256([]byte(data))
	b := proto.RelocateBlob{Name: "repo-0.bundle", Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	if ack := d.svc.relocationUpload(d.ctx, "nod_1", proto.RelocationUpload{RelocationID: "rel_1", Name: b.Name, Data: []byte(data), Final: true, Size: b.Size,
		SHA256: b.SHA256}); !ack.Done || ack.Error != "" {
		d.t.Fatalf("upload %+v", ack)
	}
	return b
}

// succeed reports that the current step went well.
func (d *relocDrive) succeed() {
	d.t.Helper()
	r := d.get()
	d.report(d.node(r), r.StepCommandID, d.outcome(r))
}

// outcome is the report of a step that went well; an export is uploaded.
func (d *relocDrive) outcome(r db.Relocation) proto.RelocationReport {
	d.t.Helper()
	rep := proto.RelocationReport{OK: true}
	switch r.State {
	case RelocChecking:
		repo := proto.RepoCheck{Path: "app", Head: "h1", Remotes: []proto.GitRemote{{Name: "origin", URL: "https://example.com/app.git"}}}
		if d.export {
			repo.Dirty = 1
		}
		rep.Check = &proto.SpaceCheck{NestedSearched: true, IgnoredSearched: true, Repositories: []proto.RepoCheck{repo}}
	case RelocExporting:
		d.exports++
		b := d.upload(fmt.Sprintf("export %d", d.exports))
		rep.Export = &proto.RelocateExport{Repos: []proto.ExportedRepo{{Path: "app", Head: "h1", Blob: b.Name}}, Blobs: []proto.RelocateBlob{b}}
	case RelocPreparing:
		rep.Prepare = &proto.PrepareResult{Repos: []proto.PreparedRepo{{Path: "app", Head: "h1"}}}
	default:
		d.t.Fatalf("no step to answer in %s: %s", r.State, r.Error)
	}
	return rep
}

func (d *relocDrive) until(state string) db.Relocation {
	d.t.Helper()
	d.svc.advanceRelocation(d.ctx, "rel_1")
	for range 8 {
		if r := d.get(); r.State == state {
			return r
		}
		d.succeed()
	}
	d.t.Fatalf("never %s", state)
	return db.Relocation{}
}

// commands lists the kinds of a node's commands of the relocation, with a release's action; deliverable ones only on request.
func (d *relocDrive) commands(node string, deliverable bool) []string {
	d.t.Helper()
	q := `SELECT kind || coalesce(' ' || json_extract(payload_json, '$.action'), '') FROM node_commands WHERE node_id = ? AND kind LIKE 'space.relocate.%'`
	if deliverable {
		q += ` AND state IN ('pending', 'sent')`
	}
	rows, err := d.s.ReadDB().QueryContext(d.ctx, q+` ORDER BY created_at, id`, node)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

func (d *relocDrive) files() []string {
	ents, _ := os.ReadDir(filepath.Join(d.svc.opts.RelocationsDir, "rel_1"))
	out := []string{}
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// finished checks a move that went through: the source is released once, as asked, and what was carried is the last export.
func (d *relocDrive) finished() {
	d.t.Helper()
	d.until(RelocDone)
	sp, err := d.s.R().GetSpace(d.ctx, "spc_a")
	if err != nil || sp.NodeID != "nod_2" || sp.DesiredNodeID.Valid {
		d.t.Fatalf("space on %s, desired %v %v", sp.NodeID, sp.DesiredNodeID, err)
	}
	if got, want := d.commands("nod_1", true), []string{proto.CmdRelocateRelease + " " + d.recovery + "_source"}; !slices.Equal(got, want) {
		d.t.Fatalf("source gets %v, want %v", got, want)
	}
	if got := d.commands("nod_2", true); len(got) != 0 {
		d.t.Fatalf("destination still gets %v", got)
	}
	if d.export {
		b, err := os.ReadFile(filepath.Join(d.svc.opts.RelocationsDir, "rel_1", "repo-0.bundle"))
		if want := fmt.Sprintf("export %d", d.exports); err != nil || string(b) != want {
			d.t.Fatalf("carried %q, want %q %v", b, want, err)
		}
	}
}

// cancelled checks that a cancel leaves the space on its source with nothing to delete there, nothing on central, and a
// discard for the destination when a prepare may have reached it.
func (d *relocDrive) cancelled(prepared bool) {
	d.t.Helper()
	if _, err := d.svc.CancelRelocation(d.ctx, holdActor, "spc_a"); err != nil {
		d.t.Fatal(err)
	}
	sp, err := d.s.R().GetSpace(d.ctx, "spc_a")
	if err != nil || sp.NodeID != "nod_1" || sp.DesiredNodeID.Valid || d.get().State != RelocCancelled {
		d.t.Fatalf("space on %s, desired %v, %s %v", sp.NodeID, sp.DesiredNodeID, d.get().State, err)
	}
	if got := d.commands("nod_1", true); len(got) != 0 || slices.ContainsFunc(d.commands("nod_1", false), func(c string) bool { return strings.HasPrefix(c, proto.CmdRelocateRelease) }) {
		d.t.Fatalf("source gets %v", d.commands("nod_1", false))
	}
	want := []string{}
	if prepared {
		want = append(want, proto.CmdRelocateRelease+" "+proto.ReleaseDiscardPrepared)
	}
	if got := d.commands("nod_2", true); !slices.Equal(got, want) {
		d.t.Fatalf("destination gets %v, want %v", got, want)
	}
	if got := d.files(); len(got) != 0 {
		d.t.Fatalf("central keeps %v", got)
	}
}

// The table of ADR-0037: at every step, whatever happens, with either recovery and dirty_state, nothing is lost, nothing
// is left over and there is a way on.
func TestRelocationStepTable(t *testing.T) {
	for _, recovery := range []string{"retain", "delete"} {
		for _, export := range []bool{false, true} {
			for _, step := range []string{RelocChecking, RelocExporting, RelocPreparing} {
				if step == RelocExporting && !export {
					continue
				}
				for name, event := range map[string]func(t *testing.T, d *relocDrive, r db.Relocation){
					"cancelled": func(_ *testing.T, d *relocDrive, _ db.Relocation) { d.cancelled(step == RelocPreparing) },
					"blocked, cancelled": func(_ *testing.T, d *relocDrive, r db.Relocation) {
						d.report(d.node(r), r.StepCommandID, proto.RelocationReport{Error: "no"})
						d.cancelled(step == RelocPreparing)
					},
					"blocked, retried": func(t *testing.T, d *relocDrive, r db.Relocation) {
						if step == RelocExporting {
							d.upload("half an export")
						}
						d.report(d.node(r), r.StepCommandID, proto.RelocationReport{Error: "no"})
						b := d.get()
						if b.State != RelocBlocked {
							t.Fatalf("%s after a failure", b.State)
						}
						if _, err := d.svc.RetryRelocation(d.ctx, holdActor, "spc_a", RetryRelocationInput{Version: b.Version}); err != nil {
							t.Fatal(err)
						}
						d.svc.reloc.work.Wait()
						want := step
						if recovery == "delete" {
							want = RelocChecking // nothing is deleted that the last check did not see
						}
						if got := d.get(); got.State != want || got.StepCommandID == "" || got.StepCommandID == r.StepCommandID {
							t.Fatalf("a retry goes on at %s, want %s", got.State, want)
						}
						d.finished()
					},
					"prepared, blocked, cancelled at an earlier step": func(t *testing.T, d *relocDrive, r db.Relocation) {
						if step != RelocPreparing || recovery != "delete" {
							t.Skip("no retry goes back")
						}
						d.report("nod_2", r.StepCommandID, proto.RelocationReport{Error: "no"})
						if _, err := d.svc.RetryRelocation(d.ctx, holdActor, "spc_a", RetryRelocationInput{Version: d.get().Version}); err != nil {
							t.Fatal(err)
						}
						d.svc.reloc.work.Wait()
						d.cancelled(true)
					},
					"central restarted": func(t *testing.T, d *relocDrive, r db.Relocation) {
						d.svc.sweepRelocationFiles(d.ctx)
						d.svc.advanceRelocation(d.ctx, "rel_1")
						if got := d.get(); got.State != step || got.StepCommandID != r.StepCommandID {
							t.Fatalf("%s with %s", got.State, got.StepCommandID)
						}
						d.finished()
					},
					"node restarted during the step": func(t *testing.T, d *relocDrive, r db.Relocation) {
						d.accept(r.StepCommandID)
						if step == RelocExporting {
							d.upload("the export before the restart")
						}
						if got := d.commands(d.node(r), true); len(got) != 0 {
							t.Fatalf("setup: %v", got)
						}
						if err := d.svc.resendRelocationSteps(d.ctx, d.node(r)); err != nil {
							t.Fatal(err)
						}
						if got := d.commands(d.node(r), true); len(got) != 1 {
							t.Fatalf("the node is sent %v again", got)
						}
						d.finished()
					},
				} {
					t.Run(fmt.Sprintf("%s/%s/export=%v/%s", step, recovery, export, name), func(t *testing.T) {
						d := newRelocDrive(t, recovery, export)
						event(t, d, d.until(step))
					})
				}
			}
		}
	}
}

// Draining sends nothing yet and can be cancelled; it goes on after a restart. Finalizing can't be cancelled and finishes.
func TestRelocationDrainingAndFinalizing(t *testing.T) {
	for _, recovery := range []string{"retain", "delete"} {
		d := newRelocDrive(t, recovery, false)
		d.cancelled(false)

		d = newRelocDrive(t, recovery, false)
		d.svc.advanceRelocation(d.ctx, "rel_1") // as at central's start
		if got := d.get().State; got != RelocChecking {
			t.Fatalf("draining went on to %s", got)
		}
		d.until(RelocPreparing)
		d.exec(`UPDATE relocations SET state = 'finalizing', step_command_id = '' WHERE id = 'rel_1'`)
		if _, err := d.svc.CancelRelocation(d.ctx, holdActor, "spc_a"); err == nil {
			t.Fatal("cancelled while finalizing")
		}
		d.exec(`UPDATE node_commands SET state = 'accepted' WHERE node_id = 'nod_2'`)
		d.svc.advanceRelocation(d.ctx, "rel_1")
		d.finished()
	}
}

// With dirty_state refuse, state that is not pushed blocks the check; the retry with export carries it.
func TestRelocationRefusedThenExported(t *testing.T) {
	for _, recovery := range []string{"retain", "delete"} {
		d := newRelocDrive(t, recovery, true)
		d.exec(`UPDATE relocations SET dirty_policy = 'refuse' WHERE id = 'rel_1'`)
		d.until(RelocChecking)
		d.succeed()
		r := d.get()
		if r.State != RelocBlocked || r.BlockedStep != "check" || len(d.commands("nod_2", false)) != 0 {
			t.Fatalf("%s/%s: %s", r.State, r.BlockedStep, r.Error)
		}
		if _, err := d.svc.RetryRelocation(d.ctx, holdActor, "spc_a", RetryRelocationInput{Version: r.Version, DirtyState: "export"}); err != nil {
			t.Fatal(err)
		}
		d.svc.reloc.work.Wait()
		d.finished()
		if d.exports != 1 {
			t.Fatalf("%d exports", d.exports)
		}
	}
}

// The release of the source and the discard on the destination are sent again to a node that restarted during them, until
// it reported; a release that failed can be asked for again.
func TestRelocationReleaseAfterRestart(t *testing.T) {
	d := newRelocDrive(t, "retain", false)
	d.finished()
	cmd := d.get().ReleaseCommandID
	again := func(node string, want int) {
		t.Helper()
		if err := d.svc.resendRelocationSteps(d.ctx, node); err != nil {
			t.Fatal(err)
		}
		if got := d.commands(node, true); len(got) != want {
			t.Fatalf("%s is sent %v, want %d", node, got, want)
		}
	}
	d.accept(cmd)
	again("nod_1", 1)
	d.report("nod_1", cmd, proto.RelocationReport{Error: "disk error"})
	if got := d.get().SourceState; got != "unreachable" {
		t.Fatalf("source %q", got)
	}
	again("nod_1", 0)
	if _, err := d.svc.ReleaseRelocationSource(d.ctx, holdActor, "spc_a", ""); err != nil {
		t.Fatalf("no way to delete the source folder after a failure: %v", err)
	}
	d.report("nod_1", d.get().ReleaseCommandID, proto.RelocationReport{OK: true, Release: &proto.ReleaseResult{Action: proto.ReleaseDeleteSource}})
	if got := d.get().SourceState; got != "deleted" {
		t.Fatalf("source %q", got)
	}

	d = newRelocDrive(t, "retain", false)
	d.until(RelocPreparing)
	d.cancelled(true)
	if err := d.s.ReadDB().QueryRowContext(d.ctx, `SELECT id FROM node_commands WHERE node_id = 'nod_2' AND kind = ?`, proto.CmdRelocateRelease).Scan(&cmd); err != nil {
		t.Fatal(err)
	}
	d.accept(cmd)
	again("nod_2", 1)
	d.report("nod_2", cmd, proto.RelocationReport{OK: true, Release: &proto.ReleaseResult{Action: proto.ReleaseDiscardPrepared}})
	again("nod_2", 0)
}

// Files that a stop of central kept from being deleted go at the next start; those of a move in progress, or whose source
// folder still exists, stay.
func TestSweepRelocationFiles(t *testing.T) {
	for _, tc := range []struct {
		state, source string
		kept          bool
	}{
		{state: RelocExporting, kept: true}, {state: RelocBlocked, kept: true}, {state: RelocDone, source: "retained", kept: true},
		{state: RelocDone, source: "deleted"}, {state: RelocCancelled}, {state: RelocFailed},
	} {
		d := newRelocDrive(t, "retain", true)
		d.until(RelocExporting)
		d.upload("export")
		d.exec(`UPDATE relocations SET state = ?, source_state = ? WHERE id = 'rel_1'`, tc.state, tc.source)
		d.svc.sweepRelocationFiles(d.ctx)
		if got := len(d.files()) > 0; got != tc.kept {
			t.Fatalf("%s/%s: kept %v", tc.state, tc.source, got)
		}
	}
}
