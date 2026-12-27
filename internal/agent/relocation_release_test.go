package agent

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

func (e *discardEnv) leased(t *testing.T, generation int64) {
	t.Helper()
	if err := e.a.j.putLeasedWorkdir(context.Background(), discardSpace, discardDir, generation); err != nil {
		t.Fatal(err)
	}
}

func (e *discardEnv) inPlace() int {
	n := 0
	for _, d := range []string{e.space, e.mem, e.autoMem} {
		if has(filepath.Join(d, "old", "work.txt")) {
			n++
		}
	}
	return n
}

func (e *discardEnv) copyDir() string {
	return filepath.Join(e.a.o.DataDir, "retained", discardDir+"-"+shortID(discardReloc))
}

// The release of a source works on the space's folders in place only when they are the copy that this relocation left: the
// node's last lease of the space is from before it (generation 5 here), and no relocation put anything there since. Nothing
// here holds a lease: an archived space and one that is moving away have none either.
func TestReleaseTouchesOnlyTheOldCopy(t *testing.T) {
	for _, action := range []string{proto.ReleaseRetainSource, proto.ReleaseDeleteSource} {
		for name, tc := range map[string]struct {
			setup func(t *testing.T, e *discardEnv)
			acts  bool
		}{
			"the old copy": {setup: func(t *testing.T, e *discardEnv) { e.leased(t, 4) }, acts: true},
			"the space came back": {setup: func(t *testing.T, e *discardEnv) {
				e.leased(t, 4)
				e.leased(t, 6)
			}},
			"came back, then a lower generation": {setup: func(t *testing.T, e *discardEnv) {
				e.leased(t, 6)
				e.leased(t, 4)
			}},
			"no record of a lease": {setup: func(t *testing.T, e *discardEnv) {
				if err := e.a.j.putWorkdir(context.Background(), discardSpace, discardDir); err != nil {
					t.Fatal(err)
				}
			}},
			"nothing in the journal": {setup: func(*testing.T, *discardEnv) {}},
			"another relocation prepares there": {setup: func(t *testing.T, e *discardEnv) {
				e.leased(t, 4)
				writeFile(t, filepath.Join(e.space, markerFile), otherReloc)
			}},
			"came back and leased, then archived": {setup: func(t *testing.T, e *discardEnv) {
				ctx := context.Background()
				e.leased(t, 4)
				writeFile(t, filepath.Join(e.space, markerFile), otherReloc)
				e.a.grant(ctx, proto.LeaseGrant{SpaceID: discardSpace, Generation: 6, Workdir: discardDir, ExpiresAt: e.a.now().Add(time.Minute)})
				e.a.revoke(ctx, proto.LeaseRevoke{SpaceID: discardSpace, Generation: 6})
				if has(filepath.Join(e.space, markerFile)) {
					t.Fatal("setup: the lease left the marker")
				}
			}},
		} {
			t.Run(action+"/"+name, func(t *testing.T) {
				e := newDiscardEnv(t)
				e.older(t)
				tc.setup(t, e)
				res := e.release(t, discardReloc, action)
				switch {
				case tc.acts && (e.inPlace() != 0 || len(res.Kept) != 0 || has(e.copyDir()) != (action == proto.ReleaseRetainSource)):
					t.Fatalf("not released: %+v", res)
				case !tc.acts && (e.inPlace() != 3 || len(res.Kept) != 3 || res.Reason == "" || res.RetainedAs != "" || has(e.copyDir())):
					t.Fatalf("%d of 3 folders left: %+v", e.inPlace(), res)
				}
			})
		}
	}
}

// Central before v0.1.34 does not say which lease the space left with, so nothing in place is touched, and it is told that
// the release failed. A copy that was moved aside is still deleted.
func TestReleaseFromOlderCentral(t *testing.T) {
	for _, action := range []string{proto.ReleaseRetain, proto.ReleaseDelete} {
		e := newDiscardEnv(t)
		e.older(t)
		e.leased(t, 4)
		p := proto.RelocateReleasePayload{RelocationID: discardReloc, Workdir: discardDir, Action: action}
		if res, err := e.a.relocRelease(context.Background(), discardSpace, p); err == nil || e.inPlace() != 3 {
			t.Fatalf("%s: %+v, %d folders left", action, res, e.inPlace())
		}
	}
	e := newDiscardEnv(t)
	e.older(t)
	e.leased(t, 4)
	e.release(t, discardReloc, proto.ReleaseRetainSource)
	e.older(t)
	if _, err := e.a.relocRelease(context.Background(), discardSpace, proto.RelocateReleasePayload{RelocationID: discardReloc, Workdir: discardDir,
		Action: proto.ReleaseDelete}); err != nil || has(e.copyDir()) || e.inPlace() != 3 {
		t.Fatalf("copy %v, %d in place: %v", has(e.copyDir()), e.inPlace(), err)
	}
}

// Deleting the retained copy touches nothing else, whether the copy is still there or was removed by hand, and even with
// folders that could be taken for the old copy.
func TestDeleteRetainedTouchesOnlyTheCopy(t *testing.T) {
	for _, byHand := range []bool{false, true} {
		e := newDiscardEnv(t)
		e.older(t)
		e.leased(t, 4)
		if res := e.release(t, discardReloc, proto.ReleaseRetainSource); res.RetainedAs != filepath.Base(e.copyDir()) || e.inPlace() != 0 {
			t.Fatalf("setup: %+v", res)
		}
		if byHand {
			if err := os.RemoveAll(e.copyDir()); err != nil {
				t.Fatal(err)
			}
		}
		e.older(t)
		for range 2 {
			if res := e.release(t, discardReloc, proto.ReleaseDeleteRetained); len(res.Kept) != 0 || has(e.copyDir()) || e.inPlace() != 3 {
				t.Fatalf("by hand %v: %+v, copy %v, %d in place", byHand, res, has(e.copyDir()), e.inPlace())
			}
		}
	}
}

// A retain that is sent again leaves the folders of a space that came back alone when it was done, and finishes when it
// stopped halfway.
func TestRetainAgain(t *testing.T) {
	e := newDiscardEnv(t)
	e.older(t)
	e.leased(t, 4)
	e.release(t, discardReloc, proto.ReleaseRetainSource)
	if err := os.RemoveAll(filepath.Join(e.copyDir(), "automemory")); err != nil {
		t.Fatal(err)
	}
	e.older(t)
	if res := e.release(t, discardReloc, proto.ReleaseRetainSource); res.RetainedAs == "" || e.inPlace() != 3 {
		t.Fatalf("done twice: %+v, %d in place", res, e.inPlace())
	}

	e = newDiscardEnv(t)
	e.older(t)
	e.leased(t, 4)
	if err := os.MkdirAll(e.copyDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(e.space, filepath.Join(e.copyDir(), "space")); err != nil {
		t.Fatal(err)
	}
	if res := e.release(t, discardReloc, proto.ReleaseRetainSource); res.RetainedAs == "" || e.inPlace() != 0 ||
		!has(filepath.Join(e.copyDir(), "memory", "old", "work.txt")) || !has(filepath.Join(e.copyDir(), retainedNote)) {
		t.Fatalf("not finished: %+v, %d in place", res, e.inPlace())
	}
}

// Journal migration 0016: only a lease held now says at which generation the node last had a space.
func TestSpaceGenerationMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "journal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	sub, err := fs.Sub(migrationFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, d, sub, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, 15); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO space_workdirs (space_id, workdir, updated_at) VALUES ('spc_held', 'h', 0), ('spc_gone', 'g', 0);
		INSERT INTO leases (space_id, generation, expires_at, workdir, updated_at) VALUES ('spc_held', 3, 5, 'h', 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, 16); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int64{"spc_held": 3, "spc_gone": 0} {
		var g int64
		if err := d.QueryRowContext(ctx, `SELECT generation FROM space_workdirs WHERE space_id = ?`, id).Scan(&g); err != nil || g != want {
			t.Fatalf("%s: generation %d, want %d %v", id, g, want, err)
		}
	}
}

// The spaces folder may be on another filesystem than the rest of the data directory.
func TestPrepareOnAnotherFilesystem(t *testing.T) {
	other, err := os.MkdirTemp("/dev/shm", "sm-reloc-")
	if err != nil {
		t.Skip("no other filesystem to test with")
	}
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	e := newDiscardEnv(t)
	probe := filepath.Join(e.a.o.DataDir, "probe")
	writeFile(t, probe, "x")
	if err := os.Rename(probe, filepath.Join(other, "probe")); err == nil || !strings.Contains(err.Error(), "cross-device") {
		t.Skipf("the same filesystem: %v", err)
	}
	spaces := filepath.Dir(e.space)
	if err := os.RemoveAll(spaces); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, spaces); err != nil {
		t.Fatal(err)
	}
	e.prepare(t, discardReloc)
	if preparedBy(e.space) != discardReloc {
		t.Fatal("the space folder has no marker")
	}
	e.release(t, discardReloc, proto.ReleaseDiscardPrepared)
	if ents, _ := os.ReadDir(other); len(ents) != 0 {
		t.Fatalf("left over: %v", ents)
	}
}

// What a stop during the creation of the marked folder leaves is used up by the next attempt, or removed by the discard.
func TestPrepareStoppedBeforeItsFolder(t *testing.T) {
	for _, again := range []bool{true, false} {
		e := newDiscardEnv(t)
		half := newMarkedDir(e.space, discardReloc)
		writeFile(t, filepath.Join(half, "x"), "x")
		if again {
			e.prepare(t, discardReloc)
		} else {
			e.release(t, discardReloc, proto.ReleaseDiscardPrepared)
		}
		if has(half) || has(filepath.Join(e.space, "x")) {
			t.Fatalf("again %v: the half made folder is left", again)
		}
	}
}

// An export that a stop interrupted leaves its refs in the source repository: the next one removes them and does not
// carry them.
func TestExportRemovesLeftoverRefs(t *testing.T) {
	space, _ := relocationFixture(t)
	app := filepath.Join(space, "app")
	gitRun(t, app, "update-ref", exportRefs+"stash/9", "HEAD")
	out := filepath.Join(t.TempDir(), "app.bundle")
	g, err := newProjectGit()
	if err != nil {
		t.Skip(err)
	}
	if _, err := g.exportRepo(context.Background(), space, "app", out); err != nil {
		t.Fatal(err)
	}
	if heads := g.line(context.Background(), app, "bundle", "list-heads", out); strings.Contains(heads, exportRefs+"stash/9") ||
		!strings.Contains(heads, exportRefs+"stash/0") {
		t.Fatalf("exported refs: %s", heads)
	}
	if refs := g.line(context.Background(), app, "for-each-ref", exportRefs); refs != "" {
		t.Fatalf("left in the source: %s", refs)
	}
}

// The hello names the highest lease of each space whose folder is still on the node, also after the space moved away.
func TestLastLeases(t *testing.T) {
	e := newDiscardEnv(t)
	e.leased(t, 4)
	if got := e.a.lastLeases(context.Background()); len(got) != 0 {
		t.Fatalf("no folder, but %+v", got)
	}
	e.older(t)
	e.leased(t, 6)
	e.leased(t, 5)
	if got := e.a.lastLeases(context.Background()); len(got) != 1 || got[0] != (proto.LastLease{SpaceID: discardSpace, Generation: 6}) {
		t.Fatalf("%+v", got)
	}
}
