package agent

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/recording"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// Pruning ended instances' folders on the node (ADR-0126).

const (
	ipSpace = "spc_0000000000000000000000000p"
	// ipOtherSpace is a space the node holds no lease of.
	ipOtherSpace = "spc_0000000000000000000000000q"
	ipSession    = "11111111-2222-3333-4444-555555555555"
	ipLog        = "{\"type\":\"user\"}\n"
)

func ipID(n int) string { return fmt.Sprintf("ins_%026d", n) }

type ipEnv struct {
	*testing.T
	a     *Agent
	space string // the space folder
	log   *syncBuffer
	// verdict answers one instance (nil: prune, with ipSession stored whole); asked counts the checks central got.
	// A test whose agent asks on its own changes it with setVerdict.
	verdict func(id string) *proto.InstanceVerdict
	mu      sync.Mutex // guards verdict against the fake central's goroutine
	silent  atomic.Bool
	asked   atomic.Int64
}

// newIPEnv is an agent with a 24 h retention connected to a central of the given minor (0: not connected).
func newIPEnv(t *testing.T, minor int) *ipEnv {
	t.Helper()
	return newIPEnvWith(t, minor, &InstancePruneOptions{Retention: day, FirstDelay: time.Hour})
}

// newIPEnvWith is newIPEnv with other prune options: the running agent reads them, so a test can't change them later.
func newIPEnvWith(t *testing.T, minor int, o *InstancePruneOptions) *ipEnv {
	t.Helper()
	a := memAgent(t)
	e := &ipEnv{T: t, a: a, space: filepath.Join(a.o.DataDir, "spaces", "alpha"), log: &syncBuffer{}}
	a.log = slog.New(slog.NewTextHandler(e.log, nil))
	a.mem.base = context.Background()
	fake := runnertest.New()
	a.o.Runner = fake
	a.o.RunnerInfo.CoreID = fake.CoreID
	a.o.InstancePrune = o
	a.leases[ipSpace] = leaseRow{SpaceID: ipSpace, Generation: 1, ExpiresAt: a.now().Add(time.Hour), Workdir: "alpha"}
	if err := os.MkdirAll(filepath.Join(e.space, "instances"), 0o700); err != nil {
		t.Fatal(err)
	}
	if minor > 0 {
		fc := newRNCentral(t, minor)
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })
		go func() {
			for {
				select {
				case env := <-fc.msgs:
					if env.Type == proto.TypeInstancePruneCheck {
						e.answer(fc, env)
					}
				case <-stop:
					return
				}
			}
		}()
		// The monitor reconciles the journal on the runner's first snapshot, beside the connect. A run a test seeds before
		// that has no process, so the reconcile would end it (a starting run becomes lost and ended just now).
		reconciled := make(chan struct{})
		a.snapshotReconciled = sync.OnceFunc(func() { close(reconciled) })
		runAgent2(t, a, fc.srv.URL)
		waitUntil(t, "connected", func() bool { c, _ := a.connMinor(); return c })
		select {
		case <-reconciled:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for the first runner snapshot's reconcile")
		}
	}
	return e
}

func (e *ipEnv) setVerdict(f func(id string) *proto.InstanceVerdict) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.verdict = f
}

func (e *ipEnv) answer(fc *rnCentral, env proto.Envelope) {
	var req proto.InstancePruneCheck
	if err := env.Decode(&req); err != nil {
		e.Error(err)
		return
	}
	if err := req.Validate(); err != nil {
		e.Errorf("invalid check: %v", err)
	}
	if req.RetentionNS != int64(day) || req.SpaceID != ipSpace && req.SpaceID != ipOtherSpace {
		e.Errorf("check %+v", req)
	}
	e.asked.Add(1)
	if e.silent.Load() {
		return
	}
	out := proto.InstancePruneVerdict{CheckID: req.CheckID, SpaceID: req.SpaceID}
	for _, id := range req.Instances {
		v := ipPrune(id)
		e.mu.Lock()
		verdict := e.verdict
		e.mu.Unlock()
		if verdict != nil {
			if v = verdict(id); v == nil {
				continue
			}
		}
		out.Instances = append(out.Instances, *v)
	}
	fc.send(e.T, proto.TypeInstancePruneVerdict, out)
}

func ipPrune(id string, dreams ...string) *proto.InstanceVerdict {
	return &proto.InstanceVerdict{InstanceID: id, Prune: true, Dreams: dreams,
		Transcripts: []proto.StoredTranscript{{SessionID: ipSession, Bytes: int64(len(ipLog))}}}
}

// folder creates an instance's folder with a transcript and a settings file; run also journals its ended run.
func (e *ipEnv) folder(id string) string {
	e.Helper()
	dir := filepath.Join(e.space, "instances", id)
	write(e.T, dir, "claude/projects/-w/"+ipSession+".jsonl", ipLog)
	write(e.T, dir, "claude/settings.json", "{}")
	return dir
}

func (e *ipEnv) run(id, state string, age time.Duration) string {
	e.Helper()
	run := "run_" + strings.TrimPrefix(id, "ins_")
	e.exec(`INSERT INTO runs (run_id, space_id, generation, kind, role, harness, instance_id, terminal_name, desired, state,
		session_id, created_at, updated_at) VALUES (?, ?, 1, 'worker', 'implementor', ?, ?, ?, 'stopped', ?, ?, 0, ?)`,
		run, ipSpace, harness.KindClaude, id, "t_"+run, state, ipSession, e.a.now().Add(-age).UnixMicro())
	return run
}

func (e *ipEnv) exec(q string, args ...any) {
	e.Helper()
	if err := e.a.j.s.W().TxNamed(context.Background(), "test", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(context.Background(), q, args...)
		return err
	}); err != nil {
		e.Fatal(err)
	}
}

func (e *ipEnv) want(p instancePass, folders int, kept map[string]int) {
	e.Helper()
	if kept == nil {
		kept = map[string]int{}
	}
	if p.folders != folders || p.failed != 0 || !maps.Equal(p.kept, kept) {
		e.Fatalf("pass %+v, want %d folders deleted and kept %v\n%s", p, folders, kept, e.log.String())
	}
}

func gone(path string) bool {
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}

// An ended instance past the retention goes, whether or not the journal still has its run, with its size counted and
// the pass logged; nothing beside the instance folder is touched.
func TestInstancePruneDeletesEnded(t *testing.T) {
	e := newIPEnv(t, proto.MinorInstancePrune)
	a, b := e.folder(ipID(1)), e.folder(ipID(2)) // 2 has no journal row any more
	e.run(ipID(1), proto.RunExited, 25*time.Hour)
	keep := []string{filepath.Join(e.space, "worktrees", "feat", "main.go"), filepath.Join(e.space, "repo", "a.go"),
		filepath.Join(e.space, "instances", "notes"), filepath.Join(e.space, "instances", "other", "f"),
		filepath.Join(e.a.o.DataDir, "automemory", ipSpace, ipID(1), "MEMORY.md")}
	for _, p := range keep {
		write(t, filepath.Dir(p), filepath.Base(p), "x")
	}
	// A folder its program made read-only, and one it made unreadable.
	write(t, a, "cache/ro/f", "123")
	write(t, a, "cache/none/f", "123")
	for p, m := range map[string]os.FileMode{"cache/ro": 0o500, "cache/none": 0} {
		if err := os.Chmod(filepath.Join(a, p), m); err != nil {
			t.Fatal(err)
		}
	}
	p := e.a.pruneInstances(context.Background())
	e.want(p, 2, nil)
	if want := int64(2*(len(ipLog)+2) + 6); p.bytes != want {
		t.Fatalf("bytes %d, want %d", p.bytes, want)
	}
	if !gone(a) || !gone(b) || !gone(filepath.Join(e.space, "instances", prunedPrefix+ipID(1))) {
		t.Fatal("folders left")
	}
	for _, p := range keep {
		if gone(p) {
			t.Errorf("%s was deleted", p)
		}
	}
	if s := e.log.String(); !strings.Contains(s, "instance folders pruned") || !strings.Contains(s, "folders=2") || !strings.Contains(s, fmt.Sprintf("bytes=%d", p.bytes)) {
		t.Fatalf("log %s", s)
	}
	// A pass that finds nothing is logged too.
	e.want(e.a.pruneInstances(context.Background()), 0, nil)
	if n := strings.Count(e.log.String(), "instance folders pruned"); n != 2 {
		t.Fatalf("%d passes logged", n)
	}
}

// Everything the node itself knows to be unfinished keeps the folder, although central would let it go.
func TestInstancePruneNodeKeeps(t *testing.T) {
	ctx := context.Background()
	id := ipID(1)
	old := func(e *ipEnv) string { return e.run(id, proto.RunExited, 48*time.Hour) }
	mem := func(e *ipEnv) string {
		dir, err := e.a.mem.prepare(ctx, ipSpace, "implementor", id)
		if err != nil {
			e.Fatal(err)
		}
		return dir
	}
	ackMem := func(e *ipEnv) {
		st, _ := e.a.j.memory(ctx, ipSpace, "implementor")
		st.Acked = e.a.mem.mainHead(ctx, ipSpace, "implementor")
		if err := e.a.j.putMemory(ctx, st); err != nil {
			e.Fatal(err)
		}
	}
	dream := func(e *ipEnv, size int) {
		e.exec(`INSERT INTO dream_positions (config_id, path, offset, updated_at) VALUES ('drm_1', ?, ?, 0)`,
			filepath.Join(id, "claude", "projects", "-w", ipSession+".jsonl"), size)
	}
	reads := func(e *ipEnv) { e.verdict = func(id string) *proto.InstanceVerdict { return ipPrune(id, "drm_1") } }
	for _, c := range []struct {
		name string
		prep func(e *ipEnv)
		keep string // "": deleted
	}{
		{"running", func(e *ipEnv) { e.run(id, proto.RunRunning, 48*time.Hour) }, "active"},
		{"starting", func(e *ipEnv) { e.run(id, proto.RunStarting, 48*time.Hour) }, "active"},
		{"pending", func(e *ipEnv) { e.run(id, proto.RunPending, 48*time.Hour) }, "active"},
		{"ended row, program still live", func(e *ipEnv) { e.a.endPending.Store(old(e), true) }, "active"},
		{"ended within the retention", func(e *ipEnv) { e.run(id, proto.RunExited, 23*time.Hour) }, "recent"},
		{"transcript upload unfinished", func(e *ipEnv) {
			e.exec(`INSERT INTO transcript_uploads (run_id, path, size, sha256, updated_at) VALUES (?, 'p', 9, '', 0)`, old(e))
		}, keepPending},
		{"final usage report not acknowledged", func(e *ipEnv) {
			e.exec(`INSERT INTO usage_finals (run_id, report_json, next_at, created_at, updated_at) VALUES (?, '{}', 9999999999999999, 0, 0)`, old(e))
		}, keepPending},
		{"dream positions not committed", func(e *ipEnv) {
			e.exec(`INSERT INTO dream_pending (run_id, config_id, path, offset) VALUES (?, 'drm_1', 'p', 1)`, old(e))
		}, keepPending},
		{"recording not shipped", func(e *ipEnv) {
			// On disk, not only marked in memory: the catch-up after the connect clears the mark of a run without records.
			w, err := recording.Open(recording.Options{Dir: e.a.RecordingDir(old(e))})
			if err != nil {
				e.Fatal(err)
			}
			if _, err := w.Append(recording.Record{Seq: 1, Kind: recording.KindOut, Data: []byte("hi")}); err != nil {
				e.Fatal(err)
			}
			if err := w.Close(); err != nil {
				e.Fatal(err)
			}
		}, keepRecording},
		{"memory not checkpointed", func(e *ipEnv) {
			old(e)
			dir := mem(e)
			ackMem(e)
			write(e.T, dir, "note.md", "new")
		}, keepMemory},
		{"memory not acknowledged", func(e *ipEnv) { old(e); mem(e) }, keepMemory},
		{"memory unreadable", func(e *ipEnv) {
			old(e)
			ackMem(e)
			write(e.T, filepath.Join(e.a.o.DataDir, "memory", ipSpace, "implementor", "instances", id), "note.md", "no checkout")
		}, keepMemory},
		{"memory acknowledged", func(e *ipEnv) { old(e); mem(e); ackMem(e) }, ""},
		{"a session central does not have", func(e *ipEnv) {
			old(e)
			write(e.T, filepath.Join(e.space, "instances", id), "claude/projects/-w/other.jsonl", ipLog)
		}, "transcript"},
		// Central names a session and a size, not a file: a second transcript of it may never have been uploaded.
		{"the same session in a second project folder", func(e *ipEnv) {
			old(e)
			write(e.T, filepath.Join(e.space, "instances", id), "claude/projects/-other/"+ipSession+".jsonl", ipLog)
		}, "transcript"},
		{"a transcript that grew after the upload", func(e *ipEnv) {
			old(e)
			write(e.T, filepath.Join(e.space, "instances", id), "claude/projects/-w/"+ipSession+".jsonl", ipLog+ipLog)
		}, "transcript"},
		{"a Codex session", func(e *ipEnv) {
			old(e)
			write(e.T, filepath.Join(e.space, "instances", id), "codex/sessions/2026/11/rollout.jsonl", ipLog)
		}, "no_upload"},
		// Unread ones: TestInstancePruneReduces.
		{"read by a scheduled dream", func(e *ipEnv) { old(e); reads(e); dream(e, len(ipLog)) }, ""},
		// Without a journaled run a dream cannot find the instance's role, so it never reads the transcripts.
		{"unread, but no dream finds it any more", func(e *ipEnv) { reads(e) }, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newIPEnv(t, proto.MinorInstancePrune)
			dir := e.folder(id)
			c.prep(e)
			p := e.a.pruneInstances(ctx)
			if c.keep == "" {
				e.want(p, 1, nil)
				return
			}
			e.want(p, 0, map[string]int{c.keep: 1})
			if gone(dir) || gone(filepath.Join(dir, "claude", "settings.json")) {
				t.Fatal("the folder was touched")
			}
		})
		if c.keep == "" {
			continue
		}
		// A transcript no dream has read, found before anything else, hides no other reason: nothing is reduced.
		t.Run(c.name+", and unread by a dream", func(t *testing.T) {
			t.Parallel()
			e := newIPEnv(t, proto.MinorInstancePrune)
			dir := e.folder(id)
			write(t, dir, "claude/projects/-a/s/subagents/agent-1.jsonl", ipLog)
			reads(e)
			c.prep(e)
			before := folderTree(t, dir)
			e.want(e.a.pruneInstances(ctx), 0, map[string]int{c.keep: 1})
			if after := folderTree(t, dir); !maps.Equal(before, after) {
				t.Fatalf("the folder was touched: %v, before %v", after, before)
			}
		})
	}
}

// Central's word: a refusal keeps the folder (an unknown reason too), and so do an instance it leaves out, no answer, an
// older central (which is never asked) and no connection.
func TestInstancePruneNeedsCentral(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, minor int) (*ipEnv, string) {
		e := newIPEnv(t, minor)
		dir := e.folder(ipID(1))
		e.run(ipID(1), proto.RunExited, 48*time.Hour)
		return e, dir
	}
	for _, c := range []struct {
		name, keep string
		verdict    func(string) *proto.InstanceVerdict
	}{
		{"refused", "control", func(id string) *proto.InstanceVerdict {
			return &proto.InstanceVerdict{InstanceID: id, Reason: "control"}
		}},
		{"unknown reason", "other", func(id string) *proto.InstanceVerdict {
			return &proto.InstanceVerdict{InstanceID: id, Reason: "a new one"}
		}},
		{"left out", "no_answer", func(string) *proto.InstanceVerdict { return nil }},
		{"another instance", "no_answer", func(string) *proto.InstanceVerdict { return ipPrune(ipID(9)) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, dir := setup(t, proto.MinorInstancePrune)
			e.verdict = c.verdict
			e.want(e.a.pruneInstances(ctx), 0, map[string]int{c.keep: 1})
			if gone(dir) {
				t.Fatal("deleted")
			}
		})
	}
	t.Run("no answer", func(t *testing.T) {
		prev := instancePruneAnswer
		instancePruneAnswer = 100 * time.Millisecond
		defer func() { instancePruneAnswer = prev }()
		e, dir := setup(t, proto.MinorInstancePrune)
		e.silent.Store(true)
		p := e.a.pruneInstances(ctx)
		e.want(p, 0, map[string]int{"no_answer": 1})
		if gone(dir) || p.skipped == "" || e.asked.Load() != 1 {
			t.Fatalf("pass %+v, asked %d", p, e.asked.Load())
		}
	})
	t.Run("older central", func(t *testing.T) {
		e, dir := setup(t, proto.MinorInstancePrune-1)
		p := e.a.pruneInstances(ctx)
		e.want(p, 0, map[string]int{"no_answer": 1})
		if gone(dir) || !strings.Contains(p.skipped, "older") {
			t.Fatalf("pass %+v", p)
		}
		time.Sleep(50 * time.Millisecond)
		if e.asked.Load() != 0 {
			t.Fatal("an older central was asked")
		}
	})
	t.Run("not connected", func(t *testing.T) {
		e, dir := setup(t, 0)
		e.want(e.a.pruneInstances(ctx), 0, map[string]int{"no_answer": 1})
		if gone(dir) {
			t.Fatal("deleted")
		}
	})
	t.Run("no lease", func(t *testing.T) {
		e, dir := setup(t, 0)
		e.a.leases[ipSpace] = leaseRow{SpaceID: ipSpace, Generation: 1, ExpiresAt: e.a.now().Add(-time.Hour), Workdir: "alpha"}
		e.want(e.a.pruneInstances(ctx), 0, nil)
		if gone(dir) {
			t.Fatal("deleted")
		}
	})
}

// program starts a live terminal of the instance's run on the fake runner, as this agent launches it when own.
func (e *ipEnv) program(id string, own bool) *runner.Process {
	e.Helper()
	return e.programOf(id, ipSpace, own)
}

// programOf is program with the given space label, none when space is empty.
func (e *ipEnv) programOf(id, space string, own bool) *runner.Process {
	e.Helper()
	run := "run_" + strings.TrimPrefix(id, "ins_")
	dir := e.a.runDir(run)
	if !own {
		dir = filepath.Join(e.TempDir(), run)
	}
	labels := map[string]string{"spaceman.managed": "1", "spaceman.run": run}
	if space != "" {
		labels["spaceman.space"] = space
	}
	p, err := e.a.o.Runner.Start(context.Background(), runner.Spec{Name: RunName(run),
		Argv:   []string{"spaceman-agent", "--secrets-file", filepath.Join(dir, SecretsFile), "--", "claude"},
		Labels: labels})
	if err != nil {
		e.Error(err)
	}
	return p
}

// A run the journal ended long ago, wrongly, keeps its folder while the runner has its program live; one whose program
// ended goes. So does a folder an interrupted pass set aside.
func TestInstancePruneLiveProgram(t *testing.T) {
	ctx := context.Background()
	e := newIPEnv(t, proto.MinorInstancePrune)
	live, dead, aside := e.folder(ipID(1)), e.folder(ipID(2)), e.folder(ipID(3))
	for _, n := range []int{1, 2, 3} {
		e.run(ipID(n), proto.RunLost, 48*time.Hour)
	}
	p1 := e.program(ipID(1), true)
	e.a.o.Runner.(*runnertest.Fake).Exit(e.program(ipID(2), true).ID, 0, "exited")
	e.program(ipID(3), true)
	aside3 := filepath.Join(e.space, "instances", prunedPrefix+ipID(3))
	if err := os.Rename(aside, aside3); err != nil {
		t.Fatal(err)
	}
	e.want(e.a.pruneInstances(ctx), 1, map[string]int{keepLive: 2})
	if gone(live) || gone(aside3) || !gone(dead) {
		t.Fatal("wrong folders deleted")
	}
	if s := e.log.String(); !strings.Contains(s, "program is still live") {
		t.Fatalf("log %s", s)
	}
	e.a.o.Runner.(*runnertest.Fake).Exit(p1.ID, 0, "exited")
	e.want(e.a.pruneInstances(ctx), 1, map[string]int{keepLive: 1})
	if !gone(live) || gone(aside3) {
		t.Fatal("wrong folders deleted")
	}
}

// A program that is live only when central has already agreed keeps the folder too, and so does a runner that stops
// answering then.
func TestInstancePruneAsksRunnerUnderLock(t *testing.T) {
	for _, c := range []struct {
		keep string
		then func(e *ipEnv, id string)
	}{
		{keepLive, func(e *ipEnv, id string) { e.program(id, true) }},
		{keepUnmatched, func(e *ipEnv, _ string) { e.program(ipID(9), true) }},
		{keepNoRunner, func(e *ipEnv, _ string) { e.a.o.Runner.(*runnertest.Fake).Away() }},
	} {
		t.Run(c.keep, func(t *testing.T) {
			e := newIPEnv(t, proto.MinorInstancePrune)
			dir := e.folder(ipID(1))
			e.run(ipID(1), proto.RunLost, 48*time.Hour)
			e.verdict = func(id string) *proto.InstanceVerdict { return ipPrune(id, "drm_1") } // it would be reduced
			e.a.beforeStage = func(id string) { c.then(e, id) }
			e.want(e.a.pruneInstances(context.Background()), 0, map[string]int{c.keep: 1})
			if gone(filepath.Join(dir, "claude", "settings.json")) {
				t.Fatal("deleted")
			}
		})
	}
}

// A runner or a journal that can't answer keeps every folder, what was set aside too, and central is not asked.
func TestInstancePruneLiveProgramsUnknown(t *testing.T) {
	for name, hide := range map[string]func(e *ipEnv){
		"runner unreachable": func(e *ipEnv) { e.a.o.Runner.(*runnertest.Fake).Away() },
		"runner hangs":       func(e *ipEnv) { e.a.o.Runner.(*runnertest.Fake).HangList() },
		// The program is of another space, so only the read error holds this space's folders.
		"journal unreadable": func(e *ipEnv) {
			e.programOf(ipID(9), ipOtherSpace, true)
			e.exec(`ALTER TABLE runs RENAME TO runs_gone`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "runner hangs" {
				prev := instancePruneRunnerWait
				instancePruneRunnerWait = 100 * time.Millisecond
				defer func() { instancePruneRunnerWait = prev }()
			}
			e := newIPEnv(t, proto.MinorInstancePrune)
			dir := e.folder(ipID(1))
			e.run(ipID(1), proto.RunExited, 48*time.Hour)
			aside := filepath.Join(e.space, "instances", prunedPrefix+ipID(2))
			write(t, aside, "f", "x")
			hide(e)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			e.want(e.a.pruneInstances(ctx), 0, map[string]int{keepNoRunner: 2})
			if ctx.Err() != nil {
				t.Fatal("the pass waited for the runner without a limit of its own")
			}
			if gone(dir) || gone(filepath.Join(aside, "f")) || e.asked.Load() != 0 {
				t.Fatal("something was deleted or asked")
			}
		})
	}
}

// A live program of this agent that the journal ties to no instance keeps the folders of every space: its space label can
// be changed while it lives, so nothing says which space it is in. Another agent's program holds nothing back.
func TestInstancePruneUnmatchedProgram(t *testing.T) {
	for _, c := range []struct {
		name, space string
		own, held   bool
	}{
		{"this space", ipSpace, true, true},
		{"no space label", "", true, true},
		{"unreadable space label", "nonsense", true, true},
		{"another space's label", ipOtherSpace, true, true},
		{"another agent's", ipSpace, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newIPEnv(t, proto.MinorInstancePrune)
			dir := e.folder(ipID(1))
			e.run(ipID(1), proto.RunExited, 48*time.Hour)
			aside := filepath.Join(e.space, "instances", prunedPrefix+ipID(2))
			write(t, aside, "f", "x")
			p := e.programOf(ipID(9), c.space, c.own)
			if !c.held {
				e.want(e.a.pruneInstances(context.Background()), 2, nil)
				return
			}
			e.want(e.a.pruneInstances(context.Background()), 0, map[string]int{keepUnmatched: 2})
			if gone(dir) || gone(filepath.Join(aside, "f")) || e.asked.Load() != 0 {
				t.Fatal("something was deleted or asked")
			}
			if s := e.log.String(); !strings.Contains(s, p.Labels["spaceman.run"]) || !strings.Contains(s, p.ID) {
				t.Fatalf("the log does not name the run and terminal: %s", s)
			}
		})
	}
}

// ranOn records the core, reason and exit code the journal has of an instance's run.
func (e *ipEnv) ranOn(run, coreID, reason string, exit any) {
	e.Helper()
	e.exec(`UPDATE runs SET core_id = ?, terminal_id = 't1', reason = ?, exit_code = ? WHERE run_id = ?`, coreID, reason, exit, run)
}

// A core with another ID doesn't list the programs of the one before it. The reconcile marks their runs lost, and their
// folders stay although the runner shows nothing live.
func TestInstancePruneProgramOnOtherCore(t *testing.T) {
	ctx := context.Background()
	e := newIPEnv(t, proto.MinorInstancePrune)
	dir := e.folder(ipID(1))
	run := e.run(ipID(1), proto.RunRunning, 0)
	old := runnertest.New()
	old.CoreID = "oldcore"
	p, err := old.Start(ctx, runner.Spec{Name: RunName(run), Argv: []string{"claude"},
		Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": run, "spaceman.space": ipSpace}})
	if err != nil {
		t.Fatal(err)
	}
	e.ranOn(run, p.CoreID, "", nil)
	if err := e.a.reconcileRunner(ctx); err != nil {
		t.Fatal(err)
	}
	if r, err := e.a.j.getRun(ctx, run); err != nil || r.State != proto.RunLost || r.CoreID != "oldcore" {
		t.Fatalf("run %+v %v", r, err)
	}
	if now, err := old.Get(ctx, p.ID); err != nil || now.State != runner.StateLive {
		t.Fatalf("old program %+v %v", now, err)
	}
	e.exec(`UPDATE runs SET updated_at = ? WHERE run_id = ?`, e.a.now().Add(-48*time.Hour).UnixMicro(), run)
	e.want(e.a.pruneInstances(ctx), 0, map[string]int{keepOtherCore: 1})
	if gone(dir) || e.asked.Load() != 0 {
		t.Fatal("the folder of a program on another core was deleted or asked about")
	}
	if !strings.Contains(e.log.String(), "another herdr-core") {
		t.Fatalf("log %s", e.log.String())
	}
}

// Only a run of another core whose end that core never reported is held, and no longer than the journal keeps it.
func TestInstancePruneOtherCoreEnds(t *testing.T) {
	const lost = "process not found in the runner"
	for _, c := range []struct {
		name, core, state, reason string
		exit                      any
		age                       time.Duration
		held                      bool
	}{
		{"not found", "oldcore", proto.RunLost, lost, nil, 48 * time.Hour, true},
		{"stopped while its program was still starting", "oldcore", proto.RunExited, "stopped before start", nil, 48 * time.Hour, true},
		{"no reason", "oldcore", proto.RunFailed, "", nil, 48 * time.Hour, true},
		{"the current core", "fakecore", proto.RunLost, lost, nil, 48 * time.Hour, false},
		{"no program", "", proto.RunLost, lost, nil, 48 * time.Hour, false},
		{"exit code", "oldcore", proto.RunExited, "", 0, 48 * time.Hour, false},
		{"holder lost", "oldcore", proto.RunLost, "holder_lost", nil, 48 * time.Hour, false},
		{"stopped by a restart", "oldcore", proto.RunExited, orphanReason, nil, 48 * time.Hour, false},
		{"ended by the lease guard", "oldcore", proto.RunExited, endReasonLeaseExpired, nil, 48 * time.Hour, false},
		{"older than the journal keeps runs", "oldcore", proto.RunLost, lost, nil, 400 * day, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newIPEnv(t, proto.MinorInstancePrune)
			dir := e.folder(ipID(1))
			e.ranOn(e.run(ipID(1), c.state, c.age), c.core, c.reason, c.exit)
			aside := filepath.Join(e.space, "instances", prunedPrefix+ipID(2))
			write(t, aside, "f", "x")
			e.ranOn(e.run(ipID(2), c.state, c.age), c.core, c.reason, c.exit)
			p := e.a.pruneInstances(context.Background())
			if !c.held {
				e.want(p, 2, nil)
				return
			}
			e.want(p, 0, map[string]int{keepOtherCore: 2})
			if gone(dir) || gone(filepath.Join(aside, "f")) {
				t.Fatal("deleted")
			}
		})
	}
}

// The check under the instance's lock holds a run of another core too.
func TestInstancePruneOtherCoreUnderLock(t *testing.T) {
	e := newIPEnv(t, proto.MinorInstancePrune)
	dir := e.folder(ipID(1))
	run := e.run(ipID(1), proto.RunLost, 48*time.Hour)
	e.verdict = func(id string) *proto.InstanceVerdict { return ipPrune(id, "drm_1") } // it would be reduced
	e.a.beforeStage = func(string) { e.ranOn(run, "oldcore", "", nil) }
	e.want(e.a.pruneInstances(context.Background()), 0, map[string]int{keepOtherCore: 1})
	if gone(filepath.Join(dir, "claude", "settings.json")) {
		t.Fatal("deleted")
	}
}

// Without a current core ID the node can't tell a run of another core from its own, so the check is off and the folder
// is pruned as before. The guard is pinned here: removing it would hold this folder.
func TestInstancePruneOtherCoreNoCurrentCore(t *testing.T) {
	e := newIPEnv(t, proto.MinorInstancePrune)
	e.a.o.RunnerInfo.CoreID = ""
	dir := e.folder(ipID(1))
	e.ranOn(e.run(ipID(1), proto.RunLost, 48*time.Hour), "oldcore", "process not found in the runner", nil)
	e.want(e.a.pruneInstances(context.Background()), 1, nil)
	if !gone(dir) {
		t.Fatal("the folder of a run on another core was kept although the node has no current core ID")
	}
}

// A launch of the instance that lands after central's verdict keeps the folder.
func TestInstancePruneLaunchWins(t *testing.T) {
	e := newIPEnv(t, proto.MinorInstancePrune)
	dir := e.folder(ipID(1))
	e.a.beforeStage = func(id string) { e.run(id, proto.RunPending, 0) }
	e.want(e.a.pruneInstances(context.Background()), 0, map[string]int{"active": 1})
	if gone(dir) {
		t.Fatal("deleted under a launch")
	}
}

// lockRefs is the number of holders and waiters of an instance's lock.
func (e *ipEnv) lockRefs(id string) int {
	e.a.mu.Lock()
	defer e.a.mu.Unlock()
	if l := e.a.runLocks["instance/"+id]; l != nil {
		return l.refs
	}
	return 0
}

// The prune checks an instance and sets its folder aside only under the instance's lock: while a launch holds it, the
// pass waits, and then sees the run the launch journaled.
func TestInstancePruneWaitsForInstanceLock(t *testing.T) {
	e := newIPEnv(t, proto.MinorInstancePrune)
	dir := e.folder(ipID(1))
	unlock := e.a.instanceLock(ipID(1))
	defer unlock()
	done := make(chan instancePass, 1)
	go func() { done <- e.a.pruneInstances(context.Background()) }()
	waitUntil(t, "the pass to wait for the instance's lock", func() bool { return e.lockRefs(ipID(1)) == 2 })
	if gone(dir) {
		t.Fatal("set aside without the instance's lock")
	}
	e.run(ipID(1), proto.RunPending, 0)
	unlock()
	e.want(<-done, 0, map[string]int{"active": 1})
	if gone(dir) {
		t.Fatal("deleted under a launch")
	}
}

// A launch journals its run only under the instance's lock, so it cannot land between the prune's check and its rename.
func TestInstanceLaunchWaitsForInstanceLock(t *testing.T) {
	e := newIPEnv(t, 0)
	id := ipID(1)
	run := "run_" + strings.TrimPrefix(id, "ins_")
	unlock := e.a.instanceLock(id)
	defer unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.a.launch(context.Background(), proto.Command{CommandID: "cmd_1", Kind: proto.CmdLaunch, SpaceID: ipSpace, RunID: run, Generation: 1},
			proto.LaunchPayload{Kind: "worker", Role: "implementor", Harness: harness.KindClaude, InstanceID: id})
	}()
	waitUntil(t, "the launch to wait for the instance's lock", func() bool { return e.lockRefs(id) == 2 })
	if _, err := e.a.j.getRun(context.Background(), run); err == nil {
		t.Fatal("the run was journaled without the instance's lock")
	}
	// Marked in flight before the row exists: whoever sees the row (a reconcile, the prune) sees the mark too.
	if !e.a.launchRunning(run) {
		t.Fatal("the run is not marked in flight before its row is inserted")
	}
	unlock()
	<-done
	if _, err := e.a.j.getRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
}

// Links are never followed: a link in an instance folder goes, not what it points at; a link in place of an instance
// folder, of the session folder or of the instances folder itself keeps everything.
func TestInstancePruneSymlinks(t *testing.T) {
	ctx := context.Background()
	link := func(t *testing.T, to, at string) {
		t.Helper()
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T) (e *ipEnv, outside string) {
		e = newIPEnv(t, proto.MinorInstancePrune)
		outside = t.TempDir()
		write(t, outside, "keep/f", "x")
		return e, outside
	}
	intact := func(t *testing.T, outside string) {
		t.Helper()
		if gone(filepath.Join(outside, "keep", "f")) {
			t.Fatal("a link was followed")
		}
	}
	t.Run("inside", func(t *testing.T) {
		e, outside := setup(t)
		dir := e.folder(ipID(1))
		write(t, e.space, "worktrees/w/f", "x")
		link(t, filepath.Join(outside, "keep"), filepath.Join(dir, "abs"))
		link(t, filepath.Join(outside, "keep", "f"), filepath.Join(dir, "file"))
		link(t, "../../worktrees/w", filepath.Join(dir, "claude", "rel"))
		e.want(e.a.pruneInstances(ctx), 1, nil)
		intact(t, outside)
		if !gone(dir) || gone(filepath.Join(e.space, "worktrees", "w", "f")) {
			t.Fatal("wrong things deleted")
		}
	})
	t.Run("in place of the instance", func(t *testing.T) {
		e, outside := setup(t)
		at := filepath.Join(e.space, "instances", ipID(1))
		link(t, filepath.Join(outside, "keep"), at)
		link(t, filepath.Join(outside, "keep"), filepath.Join(e.space, "instances", prunedPrefix+ipID(2)))
		e.want(e.a.pruneInstances(ctx), 0, nil)
		intact(t, outside)
		if gone(at) {
			t.Fatal("the link was removed")
		}
	})
	t.Run("in place of the session folder", func(t *testing.T) {
		e, outside := setup(t)
		dir := filepath.Join(e.space, "instances", ipID(1))
		write(t, dir, "claude/settings.json", "{}")
		link(t, filepath.Join(outside, "keep"), filepath.Join(dir, "claude", "projects"))
		if p := e.a.pruneInstances(ctx); p.folders != 0 || p.failed != 1 || gone(dir) {
			t.Fatalf("pass %+v", p)
		}
		intact(t, outside)
	})
	t.Run("in place of instances", func(t *testing.T) {
		e, outside := setup(t)
		write(t, filepath.Join(outside, ipID(1)), "f", "x")
		if err := os.Remove(filepath.Join(e.space, "instances")); err != nil {
			t.Fatal(err)
		}
		link(t, outside, filepath.Join(e.space, "instances"))
		if p := e.a.pruneInstances(ctx); p.folders != 0 || p.failed != 1 || gone(filepath.Join(outside, ipID(1), "f")) {
			t.Fatalf("pass %+v", p)
		}
	})
}

// A folder on another mount is left alone (simulated: the remover believes the instances folder is on another device).
func TestInstancePruneOtherMount(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a/b/f", "x")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dev, mnt, err := folderMount(root)
	if err != nil {
		t.Fatal(err)
	}
	r := treeRemover{ctx: context.Background(), start: time.Now(), dev: dev + 1, mnt: mnt}
	if err := r.remove(root, "a"); err == nil || gone(filepath.Join(dir, "a", "b", "f")) {
		t.Fatalf("crossed a mount: %v", err)
	}
	r.dev = dev
	if err := r.remove(root, "a"); err != nil || !gone(filepath.Join(dir, "a")) {
		t.Fatalf("not removed: %v", err)
	}
}

// A backlog clears over several passes, oldest first; what an interrupted pass set aside is finished without asking.
func TestInstancePruneCapAndLeftovers(t *testing.T) {
	prev := instancePruneFolders
	instancePruneFolders = 2
	defer func() { instancePruneFolders = prev }()
	e := newIPEnv(t, proto.MinorInstancePrune)
	for i := range 5 {
		e.folder(ipID(i))
	}
	// 0 would be kept; the cap counts deletions only.
	e.verdict = func(id string) *proto.InstanceVerdict {
		if id == ipID(0) {
			return &proto.InstanceVerdict{InstanceID: id, Reason: "task"}
		}
		return ipPrune(id)
	}
	ctx := context.Background()
	p := e.a.pruneInstances(ctx)
	e.want(p, 2, map[string]int{"task": 1})
	if !p.capped || !gone(filepath.Join(e.space, "instances", ipID(2))) || gone(filepath.Join(e.space, "instances", ipID(3))) {
		t.Fatalf("pass %+v", p)
	}
	// An interrupted pass: 3 was set aside.
	if err := os.Rename(filepath.Join(e.space, "instances", ipID(3)), filepath.Join(e.space, "instances", prunedPrefix+ipID(3))); err != nil {
		t.Fatal(err)
	}
	if got := spaceInstances(e.space); len(got) != 2 {
		t.Fatalf("instances %v: a folder set aside still counts", got)
	}
	e.want(e.a.pruneInstances(ctx), 2, map[string]int{"task": 1})
	if left, _ := os.ReadDir(filepath.Join(e.space, "instances")); len(left) != 1 || left[0].Name() != ipID(0) {
		t.Fatalf("left %v", left)
	}
}

// Retention 0, and an agent without the option, delete nothing: not even what an earlier pass set aside.
func TestInstancePruneOff(t *testing.T) {
	for _, o := range []*InstancePruneOptions{nil, {FirstDelay: time.Millisecond}} {
		e := newIPEnvWith(t, proto.MinorInstancePrune, o)
		dir := e.folder(ipID(1))
		write(t, filepath.Join(e.space, "instances", prunedPrefix+ipID(2)), "f", "x")
		done := make(chan struct{})
		go func() { e.a.instancePruneLoop(context.Background()); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the loop runs with the prune off")
		}
		e.want(e.a.pruneInstances(context.Background()), 0, nil)
		if gone(dir) || gone(filepath.Join(e.space, "instances", prunedPrefix+ipID(2), "f")) || e.asked.Load() != 0 {
			t.Fatal("the prune is off, yet something happened")
		}
	}
}
