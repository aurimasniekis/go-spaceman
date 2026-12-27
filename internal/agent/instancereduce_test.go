package agent

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Reducing a folder that only a scheduled dream still holds to its transcripts (ADR-0126, amended).

const (
	irMain = "claude/projects/-w/" + ipSession + ".jsonl"
	irSub  = "claude/projects/-w/" + ipSession + "/subagents/agent-1.jsonl"
)

// folderTree lists what is under dir: each path with its content, "/" for a folder, or a link's target.
func folderTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case e.IsDir():
			out[rel] = "/"
		case e.Type()&fs.ModeSymlink != 0:
			out[rel], err = os.Readlink(p)
		default:
			var b []byte
			b, err = os.ReadFile(p)
			out[rel] = string(b)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// irReduced is the whole content of a reduced folder made by full.
var irReduced = map[string]string{"claude": "/", "claude/projects": "/", "claude/projects/-w": "/", irMain: ipLog,
	"claude/projects/-w/" + ipSession: "/", "claude/projects/-w/" + ipSession + "/subagents": "/", irSub: "sub"}

// irTrash is the size of the files full makes that are not transcripts.
const irTrash = 11

// full creates an ended instance's folder as a used one looks, which a scheduled dream has not read.
func (e *ipEnv) full(id string) string {
	e.Helper()
	dir := e.folder(id)
	for _, f := range []string{"attachments/run/att/a.txt", "claude/.claude.json", "claude/settings.json.spaceman-keys", "claude/plugins/p/bin",
		"claude/projects/-w/memory/MEMORY.md", "claude/projects/-w/" + ipSession + "/subagents/agent-1.meta.json",
		"claude/projects/-w/" + ipSession + "/tool-results/r.txt", "claude/projects/-empty/notes.txt", "codex/config.toml"} {
		write(e.T, dir, f, "x")
	}
	write(e.T, dir, irSub, "sub")
	// A folder its program made read-only: it can't be moved as it is.
	if err := os.Chmod(filepath.Join(dir, "claude", "plugins"), 0o500); err != nil {
		e.Fatal(err)
	}
	e.Cleanup(func() { // or the test's folder can't be deleted
		_ = filepath.WalkDir(e.space, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				err = os.Chmod(p, 0o700) //nolint:gosec // a folder needs the execute bit
			}
			return err
		})
	})
	e.run(id, proto.RunExited, 48*time.Hour)
	return dir
}

// newIREnv is newIPEnv with a scheduled dream that reads every instance; checked counts the full checks of a folder.
func newIREnv(t *testing.T) (e *ipEnv, checked *int) {
	t.Helper()
	e = newIPEnv(t, proto.MinorInstancePrune)
	e.verdict = func(id string) *proto.InstanceVerdict { return ipPrune(id, "drm_1") }
	checked = new(int)
	e.a.beforeStage = func(string) { *checked++ }
	return e, checked
}

func (e *ipEnv) wantTree(dir string, want map[string]string) {
	e.Helper()
	if got := folderTree(e.T, dir); !maps.Equal(got, want) {
		e.Fatalf("left %v, want %v", got, want)
	}
}

// dream runs a dream over the space's transcripts and commits what it read, as a reported dream does.
func (e *ipEnv) dream(n int, maxBytes int64) (evidence map[string]string) {
	e.Helper()
	ctx := context.Background()
	run := e.run(ipID(900+n), proto.RunExited, 48*time.Hour)
	dir, _, err := e.a.prepareDream(ctx, ipSpace, e.space, run, ipID(900+n), proto.DreamSpec{ConfigID: "drm_1", TranscriptRoles: []string{"*"},
		MaxFiles: 20, MaxBytes: maxBytes})
	if err != nil {
		e.Fatal(err)
	}
	if _, err := e.a.dreamCommit(ctx, proto.Command{RunID: run, SpaceID: ipSpace, Generation: 1}); err != nil {
		e.Fatal(err)
	}
	return folderTree(e.T, filepath.Join(dir, "evidence"))
}

// A folder only a dream holds keeps its transcripts, unchanged and in place, and nothing else. The dream goes on from
// where it stopped, and once it has read them all the folder goes.
func TestInstancePruneReduces(t *testing.T) {
	ctx := context.Background()
	e, checked := newIREnv(t)
	dir := e.full(ipID(1))
	older := e.a.now().Add(-72 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, irSub), older, older); err != nil {
		t.Fatal(err)
	}
	if got := e.dream(1, 3); got["implementor/"+strings.ReplaceAll(ipID(1)+"/"+irMain, "/", "_")] != ipLog[:3] {
		t.Fatalf("first dream read %v", got)
	}

	p := e.a.pruneInstances(ctx)
	e.want(p, 0, map[string]int{keepDream: 1})
	if p.reduced != 1 || p.bytes != irTrash || p.reducedBytes != irTrash || p.capped {
		t.Fatalf("pass %+v", p)
	}
	if s := e.log.String(); !strings.Contains(s, "reduced=1") || !strings.Contains(s, fmt.Sprintf("reduced_bytes=%d", irTrash)) {
		t.Fatalf("log %s", s)
	}
	e.wantTree(dir, irReduced)
	if fi, err := os.Stat(filepath.Join(dir, irSub)); err != nil || !fi.ModTime().Equal(older) {
		t.Fatalf("a transcript's time changed: %v %v", fi, err)
	}
	if left := spaceInstances(e.space); len(left) != 1 || !gone(filepath.Join(e.space, "instances", reducedPrefix+ipID(1))) {
		t.Fatalf("instances %v", left)
	}

	// The next passes only look whether the dream got further.
	p = e.a.pruneInstances(ctx)
	e.want(p, 0, map[string]int{keepDream: 1})
	if p.reduced != 0 || p.bytes != 0 || *checked != 1 {
		t.Fatalf("pass %+v, %d full checks", p, *checked)
	}
	// A restarted agent looks once more and finds nothing to do.
	e.a.dreamHeld = nil
	for range 2 {
		p = e.a.pruneInstances(ctx)
		e.want(p, 0, map[string]int{keepDream: 1})
		if p.reduced != 0 || *checked != 2 {
			t.Fatalf("pass %+v, %d full checks", p, *checked)
		}
	}

	got := e.dream(2, int64(len(ipLog)-3)) // the rest of the newest transcript, but not the subagent's
	if len(got) != 2 || got["implementor/"+strings.ReplaceAll(ipID(1)+"/"+irMain, "/", "_")] != ipLog[3:] {
		t.Fatalf("second dream read %v", got)
	}
	e.want(e.a.pruneInstances(ctx), 0, map[string]int{keepDream: 1})
	e.wantTree(dir, irReduced)
	if got := e.dream(3, 1000); len(got) != 2 {
		t.Fatalf("third dream read %v", got)
	}
	e.want(e.a.pruneInstances(ctx), 1, nil)
	if !gone(dir) {
		t.Fatal("the folder is still there")
	}
}

// What ends the dream's hold is noticed on a folder that was reduced: a disabled dream, a journal that forgot the runs,
// and a later run that filled the folder again.
func TestInstancePruneReducedHoldEnds(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		then            func(e *ipEnv, dir string)
		folders, reduce int
	}{
		"the dream is disabled": {func(e *ipEnv, _ string) { e.verdict = nil }, 1, 0},
		"the journal forgot it": {func(e *ipEnv, _ string) { e.exec(`DELETE FROM runs`) }, 1, 0},
		"a later run": {func(e *ipEnv, dir string) {
			write(e.T, dir, "claude/x", "x")
			e.exec(`UPDATE runs SET updated_at = updated_at + 1`)
		}, 0, 1},
		"the transcript went away": {func(e *ipEnv, dir string) { _ = os.RemoveAll(filepath.Join(dir, "claude", "projects", "-w")) }, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := newIREnv(t)
			dir := e.full(ipID(1))
			if p := e.a.pruneInstances(ctx); p.reduced != 1 {
				t.Fatalf("pass %+v", p)
			}
			c.then(e, dir)
			if p := e.a.pruneInstances(ctx); p.folders != c.folders || p.reduced != c.reduce || p.failed != 0 {
				t.Fatalf("pass %+v", p)
			}
			if c.reduce > 0 {
				e.wantTree(dir, irReduced)
			}
		})
	}
}

// An agent killed after any step of a reduction leaves every transcript in its place, and the next pass finishes.
func TestInstancePruneReduceInterrupted(t *testing.T) {
	e, _ := newIREnv(t)
	for k := 1; ; k++ {
		id := ipID(k)
		dir := e.full(id)
		ctx, cancel := context.WithCancel(context.Background())
		moves := 0
		e.a.reduceMoved = func(n int) {
			if moves = n; n == k {
				cancel()
			}
		}
		p := e.a.pruneInstances(ctx)
		cancel()
		e.a.reduceMoved = nil
		if moves < k {
			if k < 5 || p.reduced != 1 {
				t.Fatalf("only %d steps, pass %+v", moves, p)
			}
			return // stopped after each of its steps
		}
		aside := filepath.Join(e.space, "instances", reducedPrefix+id)
		if p.reduced != 0 || p.bytes != 0 || gone(aside) {
			t.Fatalf("step %d: pass %+v", k, p)
		}
		left := folderTree(t, dir)
		for path, want := range irReduced {
			if left[path] != want {
				t.Fatalf("step %d: %s is %q", k, path, left[path])
			}
		}
		if _, keys := left["claude/settings.json.spaceman-keys"]; !keys && left["claude/settings.json"] != "" {
			t.Fatalf("step %d: settings.json is left without the record of its keys", k)
		}
		if slices.ContainsFunc(spaceInstances(e.space), func(n string) bool { return strings.HasPrefix(n, ".") }) {
			t.Fatalf("step %d: what was moved counts as an instance", k)
		}
		e.a.dreamHeld = nil // a new process
		p = e.a.pruneInstances(context.Background())
		if p.reduced < 1 || p.bytes != irTrash || p.failed != 0 || !gone(aside) {
			t.Fatalf("step %d: next pass %+v", k, p)
		}
		e.wantTree(dir, irReduced)
	}
}

// What is moved keeps its place, so the disk usage scan counts it for what it was.
func TestInstancePruneReduceLayout(t *testing.T) {
	e, _ := newIREnv(t)
	e.full(ipID(1))
	root, err := e.a.openInstances("alpha")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	aside, err := e.a.reduceInstance(context.Background(), root, ipID(1))
	if err != nil || aside != reducedPrefix+ipID(1) {
		t.Fatal(aside, err)
	}
	got := folderTree(t, filepath.Join(e.space, "instances", aside))
	for _, p := range []string{"attachments/run/att/a.txt", "codex/config.toml", "claude/plugins/p/bin", "claude/settings.json", "claude/projects/0"} {
		if _, ok := got[p]; !ok {
			t.Errorf("%s is not in %v", p, got)
		}
	}
}

// Links are moved and deleted as links, a link named like a transcript too. A link in place of claude keeps everything.
func TestInstancePruneReduceSymlinks(t *testing.T) {
	ctx := context.Background()
	link := func(t *testing.T, to, at string) {
		t.Helper()
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("inside", func(t *testing.T) {
		e, _ := newIREnv(t)
		dir := e.full(ipID(1))
		outside := t.TempDir()
		write(t, outside, "keep/f.jsonl", "x")
		other := filepath.Join(e.space, "instances", "other") // not an instance: only a followed link leads there
		write(t, other, "s/f.jsonl", "x")
		for _, at := range []string{"abs", "claude/abs", "claude/projects/abs", "claude/projects/-w/abs", "claude/projects/-w/dir.jsonl"} {
			link(t, filepath.Join(outside, "keep"), filepath.Join(dir, at))
		}
		link(t, filepath.Join(outside, "keep", "f.jsonl"), filepath.Join(dir, "claude/projects/-w/file.jsonl"))
		link(t, "../../../other", filepath.Join(dir, "claude/projects/other"))
		if p := e.a.pruneInstances(ctx); p.reduced != 1 || p.failed != 0 {
			t.Fatalf("pass %+v", p)
		}
		e.wantTree(dir, irReduced)
		if gone(filepath.Join(outside, "keep", "f.jsonl")) || gone(filepath.Join(other, "s", "f.jsonl")) {
			t.Fatal("a link was followed")
		}
	})
	t.Run("in place of claude", func(t *testing.T) {
		e, _ := newIREnv(t)
		dir := e.full(ipID(1))
		moved := filepath.Join(e.space, "instances", "elsewhere")
		if err := os.Rename(filepath.Join(dir, "claude"), moved); err != nil {
			t.Fatal(err)
		}
		link(t, "../elsewhere", filepath.Join(dir, "claude"))
		before := folderTree(t, moved)
		if p := e.a.pruneInstances(ctx); p.reduced != 0 || p.failed != 1 || gone(filepath.Join(dir, "attachments")) {
			t.Fatalf("pass %+v", p)
		}
		e.wantTree(moved, before)
	})
	// Even when the check before it was passed: the reduction itself opens every level without following a link.
	t.Run("swapped after the check", func(t *testing.T) {
		e, _ := newIREnv(t)
		dir, victim := e.full(ipID(1)), e.full(ipID(2))
		if err := os.RemoveAll(filepath.Join(dir, "claude", "projects")); err != nil {
			t.Fatal(err)
		}
		link(t, "../../"+ipID(2)+"/claude/projects", filepath.Join(dir, "claude", "projects"))
		root, err := e.a.openInstances("alpha")
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		before := folderTree(t, victim)
		if aside, err := e.a.reduceInstance(ctx, root, ipID(1)); err == nil || aside != "" {
			t.Fatalf("reduced through a link: %q", aside)
		}
		e.wantTree(victim, before)
	})
}

// A folder on another mount stays, with the transcripts, and the rest still goes (simulated, as in
// TestInstancePruneOtherMount).
func TestInstancePruneReduceOtherMount(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "from/d/f", "x")
	write(t, dir, "from/f", "x")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dev, mnt, err := folderMount(root)
	if err != nil {
		t.Fatal(err)
	}
	from, err := openDir(root, "from", false)
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	r := reducer{ctx: context.Background(), dev: dev + 1, mnt: mnt, stage: func() (*os.Root, error) { return openDir(root, "to", true) }}
	defer r.close()
	if err := r.moveAllBut(from, "", 0); err == nil || gone(filepath.Join(dir, "from", "d", "f")) || gone(filepath.Join(dir, "to", "f")) {
		t.Fatalf("crossed a mount: %v %v", err, folderTree(t, dir))
	}
}

// A reduction and a launch of the instance are one after the other: a launch that holds the lock first keeps the whole
// folder, and one that comes during the reduction journals its run after it.
func TestInstancePruneReduceLaunch(t *testing.T) {
	ctx := context.Background()
	t.Run("launch first", func(t *testing.T) {
		e, _ := newIREnv(t)
		dir := e.full(ipID(1))
		before := folderTree(t, dir)
		unlock := e.a.instanceLock(ipID(1))
		defer unlock()
		done := make(chan instancePass, 1)
		go func() { done <- e.a.pruneInstances(ctx) }()
		waitUntil(t, "the pass to wait for the instance's lock", func() bool { return e.lockRefs(ipID(1)) == 2 })
		e.exec(`UPDATE runs SET state = ? WHERE instance_id = ?`, proto.RunPending, ipID(1))
		unlock()
		e.want(<-done, 0, map[string]int{"active": 1})
		e.wantTree(dir, before)
	})
	t.Run("reduction first", func(t *testing.T) {
		e, _ := newIREnv(t)
		dir := e.full(ipID(1))
		launched := make(chan struct{})
		journaled := func() bool { _, err := e.a.j.getRun(ctx, "run_new"); return err == nil }
		e.a.reduceMoved = func(n int) {
			if n != 1 {
				if journaled() {
					t.Error("the launch journaled its run during the reduction")
				}
				return
			}
			go func() {
				defer close(launched)
				e.a.launch(ctx, proto.Command{CommandID: "cmd_1", Kind: proto.CmdLaunch, SpaceID: ipSpace, RunID: "run_new", Generation: 1},
					proto.LaunchPayload{Kind: "worker", Role: "implementor", Harness: "claude-code", InstanceID: ipID(1)})
			}()
			waitUntil(t, "the launch to wait for the instance's lock", func() bool { return e.lockRefs(ipID(1)) == 2 })
		}
		if p := e.a.pruneInstances(ctx); p.reduced != 1 || p.failed != 0 {
			t.Fatalf("pass %+v", p)
		}
		<-launched
		if !journaled() {
			t.Fatal("the launch did not go on")
		}
		if got := folderTree(t, dir); got[irMain] != ipLog || got[irSub] != "sub" {
			t.Fatalf("left %v", got)
		}
	})
}

// A launch into a reduced folder writes the harness's configuration again, all of it, as in a new folder.
func TestLaunchIntoReducedFolder(t *testing.T) {
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	ccLaunch(a, "run_one")
	runSpec(t, f, "run_one")
	dir := filepath.Join(a.spaceDir("cc"), "instances", "ins_cc")
	first := slices.Sorted(maps.Keys(folderTree(t, dir)))
	write(t, dir, irMain, ipLog)
	root, err := a.openInstances("cc")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := a.reduceInstance(context.Background(), root, "ins_cc"); err != nil {
		t.Fatal(err)
	}
	if left := folderTree(t, dir); len(left) != 4 || left[irMain] != ipLog {
		t.Fatalf("left %v", left)
	}
	ccLaunch(a, "run_two")
	runSpec(t, f, "run_two")
	second := folderTree(t, dir)
	for _, p := range first {
		if _, ok := second[p]; !ok {
			t.Errorf("%s was not written again", p)
		}
	}
	if second[irMain] != ipLog {
		t.Fatal("the transcript changed")
	}
}

// A resume of an old session in a reduced folder goes on from its transcript, and makes the instance active again: no pass
// reduces or deletes the folder while the run lives, however old its row, or within the retention after it ended.
func TestInstancePruneReducedFolderResumed(t *testing.T) {
	ctx := context.Background()
	a, f := ccAgent(t, t.TempDir(), nil, func(o *Options) { o.InstancePrune = &InstancePruneOptions{Retention: day, FirstDelay: time.Hour} })
	e := &ipEnv{T: t, a: a, space: a.spaceDir("cc"), log: &syncBuffer{}}
	id := ipID(1)
	dir := e.full(id)
	root, err := a.openInstances("cc")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	aside, err := a.reduceInstance(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	var p instancePass
	if a.deleteAside(ctx, a.log, root, []string{aside}, &p); p.reduced != 1 {
		t.Fatalf("pass %+v", p)
	}
	e.wantTree(dir, irReduced)

	a.launch(ctx, proto.Command{CommandID: "cmd_1", Kind: proto.CmdLaunch, SpaceID: ccSpace, RunID: "run_again", Generation: 1},
		proto.LaunchPayload{Harness: "claude-code", Kind: "worker", Role: "implementor", InstanceID: id, SessionID: ipSession, Resume: true})
	if _, argv := runSpec(t, f, "run_again"); !slices.Contains(argv, "--resume") || !slices.Contains(argv, ipSession) {
		t.Fatalf("argv %v", argv)
	}
	full := folderTree(t, dir)
	if full[irMain] != ipLog || full["claude/settings.json"] == "" {
		t.Fatalf("launched into %v", full)
	}
	// Both the pass's own look at the journal and the check under the lock, which comes after central's word, hold it.
	kept := func(reason string) {
		t.Helper()
		e.want(a.pruneInstances(ctx), 0, map[string]int{reason: 1})
		cutoff := a.now().Add(-day).UnixMicro()
		aside, got, err := a.setInstanceAside(ctx, root, ccSpace, *ipPrune(id, "drm_1"), cutoff, map[string]map[string]int64{}, func() bool { return true })
		if aside != "" || got != reason || err != nil {
			t.Fatalf("aside %q, kept for %q, %v, want %q", aside, got, err, reason)
		}
		e.wantTree(dir, full)
	}
	kept(proto.PruneKeepActive)
	e.exec(`UPDATE runs SET updated_at = ? WHERE run_id = 'run_again'`, a.now().Add(-48*time.Hour).UnixMicro())
	kept(proto.PruneKeepActive)

	ps, err := f.List(ctx, map[string]string{"spaceman.run": "run_again"}, true)
	if err != nil || len(ps) != 1 {
		t.Fatalf("%v %v", ps, err)
	}
	f.Exit(ps[0].ID, 0, "exited")
	e.exec(`UPDATE runs SET state = ?, updated_at = ? WHERE run_id = 'run_again'`, proto.RunExited, a.now().Add(-23*time.Hour).UnixMicro())
	kept(proto.PruneKeepRecent)
}

// Reductions count for the pass's cap, folders that were reduced before don't: they never keep the ones after them waiting.
func TestInstancePruneReduceCap(t *testing.T) {
	prev := instancePruneFolders
	instancePruneFolders = 4
	defer func() { instancePruneFolders = prev }()
	ctx := context.Background()
	e, checked := newIREnv(t)
	for i := range 5 {
		e.full(ipID(i))
	}
	e.folder(ipID(5)) // without a journaled run, no dream reads it: it goes
	for i, want := range []struct {
		folders, reduced, kept, checked int
		more                            bool
	}{{1, 2, 5, 6, true}, {0, 2, 5, 9, true}, {0, 1, 5, 10, false}, {0, 0, 5, 10, false}} {
		p := e.a.pruneInstances(ctx)
		e.want(p, want.folders, map[string]int{keepDream: want.kept})
		if p.reduced != want.reduced || p.capped != want.more || *checked != want.checked {
			t.Fatalf("pass %d: %+v, %d full checks", i, p, *checked)
		}
	}
	// After a restart the reduced ones are looked at once, and still don't count.
	e.a.dreamHeld = nil
	e.folder(ipID(6))
	e.want(e.a.pruneInstances(ctx), 1, map[string]int{keepDream: 5})
	// What interrupted passes moved aside is finished first, and counts.
	for i := range 4 {
		write(t, filepath.Join(e.space, "instances", reducedPrefix+ipID(i)), "f", "x")
	}
	last := e.folder(ipID(7))
	p := e.a.pruneInstances(ctx)
	e.want(p, 0, nil)
	if p.reduced != 4 || p.reducedBytes != 4 || !p.capped || gone(last) {
		t.Fatalf("pass %+v", p)
	}
}
