package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// Removing the scratch folders of runs that ended for good (ADR-0126).

const (
	spSession      = "aaaaaaaa-1111-2222-3333-444444444444"
	spOtherSession = "bbbbbbbb-1111-2222-3333-444444444444"
)

type spEnv struct {
	*ipEnv
	tmp   string // the temporary folder
	space string // the space folder's real path
}

// newSPEnv is an ipEnv whose central says the work of every instance is over, unless a test says otherwise.
func newSPEnv(t *testing.T, minor int) *spEnv {
	t.Helper()
	return newSPEnvWith(t, minor, &InstancePruneOptions{Retention: day, FirstDelay: time.Hour})
}

// newSPEnvWith is newSPEnv with other prune options.
func newSPEnvWith(t *testing.T, minor int, o *InstancePruneOptions) *spEnv {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &spEnv{ipEnv: newIPEnvWith(t, minor, o), tmp: tmp}
	if e.space, err = filepath.EvalSymlinks(e.ipEnv.space); err != nil {
		t.Fatal(err)
	}
	e.say(true, true)
	return e
}

func (e *spEnv) say(prune, final bool) {
	e.setVerdict(func(id string) *proto.InstanceVerdict {
		if !prune {
			return &proto.InstanceVerdict{InstanceID: id, Reason: proto.PruneKeepTask}
		}
		return &proto.InstanceVerdict{InstanceID: id, Prune: true, Final: final}
	})
}

// keyDir is the project folder of the work folder.
func (e *spEnv) keyDir(work string) string {
	return filepath.Join(e.tmp, claudeScratchRoot(), ClaudeProjectKey(work))
}

// scratch creates a session's folder with a file in it.
func (e *spEnv) scratch(work, session string) string {
	e.Helper()
	dir := filepath.Join(e.keyDir(work), session)
	write(e.T, dir, "scratchpad/f", "123")
	return dir
}

// journal records an ended run of instance n with the session and the work folder.
func (e *spEnv) journal(run string, n int, session, work, state string) {
	e.Helper()
	e.exec(`INSERT INTO runs (run_id, space_id, generation, kind, role, harness, instance_id, terminal_name, desired, state,
		session_id, created_at, updated_at, scratch_dir, work_dir) VALUES (?, ?, 1, 'worker', 'implementor', ?, ?, ?, 'stopped', ?, ?, 0, ?, ?, ?)`,
		run, ipSpace, harness.KindClaude, ipID(n), "t_"+run, state, session, e.a.now().Add(-time.Minute).UnixMicro(), e.keyDir(work), work)
}

func (e *spEnv) prune() instancePass {
	removed := 0
	return e.a.pruneScratch(context.Background(), &removed)
}

func (e *spEnv) work() string { return filepath.Join(e.space, "work") }

func (e *spEnv) worktree(name string) string { return filepath.Join(e.space, "worktrees", name) }

// What central and the worktrees say decides: a run that may be resumed keeps its folder, one that ended for good loses
// it at the next pass, however short ago it ended.
func TestScratchPruneEndedForGood(t *testing.T) {
	for _, c := range []struct {
		name         string
		state        string
		prune, final bool
		worktree     string // "": the run was in work/; "there" or "gone"
		kept         string // "": removed
	}{
		{"running", proto.RunRunning, true, true, "", proto.PruneKeepActive},
		{"stopping", proto.RunStopping, true, true, "", proto.PruneKeepActive},
		{"parked or resumable", proto.RunExited, false, false, "gone", proto.PruneKeepTask},
		{"task done", proto.RunExited, true, true, "", ""},
		{"task done, worktree there", proto.RunExited, true, true, "there", ""},
		{"worktree gone", proto.RunExited, true, false, "gone", ""},
		{"worktree there, work not over", proto.RunExited, true, false, "there", proto.PruneKeepRecent},
		{"no worktree, work not over", proto.RunExited, true, false, "", proto.PruneKeepRecent},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newSPEnv(t, proto.MinorScratchPrune)
			e.say(c.prune, c.final)
			work := e.work()
			if c.worktree != "" {
				work = e.worktree("feat")
				if c.worktree == "there" {
					write(t, work, "f", "x")
				}
			}
			dir := e.scratch(work, spSession)
			e.journal("run_1", 1, spSession, work, c.state)
			p := e.prune()
			if c.kept == "" {
				e.want(p, 1, nil)
				if !gone(dir) || !gone(filepath.Join(e.keyDir(work), prunedPrefix+spSession)) || gone(e.keyDir(work)) || p.bytes != 3 {
					t.Fatalf("folder left, or its project folder gone: %+v", p)
				}
				return
			}
			e.want(p, 0, map[string]int{c.kept: 1})
			if gone(filepath.Join(dir, "scratchpad", "f")) {
				t.Fatal("the folder was touched")
			}
		})
	}
}

// Only a session SpaceMan recorded, of one instance, in a real folder, is removed.
func TestScratchPruneRefuses(t *testing.T) {
	t.Parallel()
	e := newSPEnv(t, proto.MinorScratchPrune)
	work := e.work()
	outside := filepath.Join(e.tmp, "outside")
	write(t, outside, "f", "x")
	own := e.scratch(work, spOtherSession) // a person's own session in the same project folder
	link := filepath.Join(e.keyDir(work), spSession)
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	e.journal("run_1", 1, spSession, work, proto.RunExited)
	// A session of two instances.
	const shared = "cccccccc-1111-2222-3333-444444444444"
	both := e.scratch(work, shared)
	e.journal("run_2", 2, shared, work, proto.RunExited)
	e.journal("run_3", 3, shared, work, proto.RunExited)
	// A resumed session whose later run still runs.
	const resumed = "dddddddd-1111-2222-3333-444444444444"
	again := e.scratch(work, resumed)
	e.journal("run_4", 4, resumed, work, proto.RunExited)
	e.journal("run_5", 4, resumed, work, proto.RunRunning)
	p := e.prune()
	e.want(p, 0, map[string]int{keepOther: 2, proto.PruneKeepActive: 1})
	for _, f := range []string{filepath.Join(outside, "f"), own, link, both, again} {
		if gone(f) {
			t.Errorf("%s was deleted", f)
		}
	}
	if e.asked.Load() != 0 {
		t.Error("central was asked about what the node keeps")
	}
}

// Neither a linked claude-<uid> or project folder nor a journaled path that is not Claude Code's shape is followed.
func TestScratchPruneRefusesPaths(t *testing.T) {
	t.Parallel()
	for name, prep := range map[string]func(e *spEnv) (victim string){
		"linked project folder": func(e *spEnv) string {
			write(e.T, filepath.Join(e.tmp, "elsewhere", spSession), "f", "x")
			if err := os.MkdirAll(filepath.Join(e.tmp, claudeScratchRoot()), 0o700); err != nil {
				e.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(e.tmp, "elsewhere"), e.keyDir(e.work())); err != nil {
				e.Fatal(err)
			}
			return filepath.Join(e.tmp, "elsewhere", spSession, "f")
		},
		"linked claude folder": func(e *spEnv) string {
			key := ClaudeProjectKey(e.work())
			write(e.T, filepath.Join(e.tmp, "elsewhere", key, spSession), "f", "x")
			if err := os.Symlink(filepath.Join(e.tmp, "elsewhere"), filepath.Join(e.tmp, claudeScratchRoot())); err != nil {
				e.Fatal(err)
			}
			return filepath.Join(e.tmp, "elsewhere", key, spSession, "f")
		},
		"not a claude folder": func(e *spEnv) string {
			dir := filepath.Join(e.tmp, "other", "key")
			write(e.T, filepath.Join(dir, spSession), "f", "x")
			e.exec(`UPDATE runs SET scratch_dir = ?`, dir)
			return filepath.Join(dir, spSession, "f")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newSPEnv(t, proto.MinorScratchPrune)
			e.journal("run_1", 1, spSession, e.work(), proto.RunExited)
			victim := prep(e)
			p := e.prune()
			e.want(p, 0, map[string]int{keepOther: 1})
			if gone(victim) {
				t.Fatal("deleted through it")
			}
		})
	}
}

// A folder the node's own clean-up removed is no error and is not asked about; an emptied one is removed.
func TestScratchPruneAlreadyCleared(t *testing.T) {
	t.Parallel()
	e := newSPEnv(t, proto.MinorScratchPrune)
	e.journal("run_1", 1, spSession, e.work(), proto.RunExited)
	e.want(e.prune(), 0, nil) // nothing under tmp at all
	if err := os.MkdirAll(e.keyDir(e.work()), 0o700); err != nil {
		t.Fatal(err)
	}
	e.want(e.prune(), 0, nil)
	if e.asked.Load() != 0 {
		t.Fatal("asked about a folder that is not there")
	}
	if err := os.Mkdir(filepath.Join(e.keyDir(e.work()), spSession), 0o700); err != nil {
		t.Fatal(err)
	}
	e.want(e.prune(), 1, nil)
}

// An interrupted deletion is finished without asking again, but not while a program of the instance is live.
func TestScratchPruneFinishesLater(t *testing.T) {
	t.Parallel()
	e := newSPEnv(t, proto.MinorScratchPrune)
	e.journal("run_"+strings.TrimPrefix(ipID(1), "ins_"), 1, spSession, e.work(), proto.RunExited)
	aside := filepath.Join(e.keyDir(e.work()), prunedPrefix+spSession)
	write(t, aside, "f", "x")
	p := e.program(ipID(1), true)
	e.want(e.prune(), 0, map[string]int{keepLive: 1})
	if gone(aside) {
		t.Fatal("deleted under a live program")
	}
	e.a.o.Runner.(*runnertest.Fake).Exit(p.ID, 0, "exited")
	e.want(e.prune(), 1, nil)
	if !gone(aside) || e.asked.Load() != 0 {
		t.Fatal("not finished, or central asked")
	}
}

// A run that starts while central is asked, a resume say, keeps the folder.
func TestScratchPruneResumeWins(t *testing.T) {
	t.Parallel()
	e := newSPEnv(t, proto.MinorScratchPrune)
	dir := e.scratch(e.work(), spSession)
	e.journal("run_1", 1, spSession, e.work(), proto.RunExited)
	e.verdict = func(id string) *proto.InstanceVerdict {
		e.journal("run_2", 1, spSession, e.work(), proto.RunPending)
		return &proto.InstanceVerdict{InstanceID: id, Prune: true, Final: true}
	}
	e.want(e.prune(), 0, map[string]int{proto.PruneKeepActive: 1})
	if gone(dir) {
		t.Fatal("deleted")
	}
}

// A central that does not know the scratch check, or none, means nothing is removed.
func TestScratchPruneOlderCentral(t *testing.T) {
	t.Parallel()
	for name, minor := range map[string]int{"older": proto.MinorScratchPrune - 1, "not connected": 0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newSPEnv(t, minor)
			dir := e.scratch(e.work(), spSession)
			e.journal("run_1", 1, spSession, e.work(), proto.RunExited)
			p := e.prune()
			e.want(p, 0, map[string]int{keepNoAnswer: 1})
			if gone(dir) || e.asked.Load() != 0 || p.skipped == "" {
				t.Fatalf("pass %+v", p)
			}
		})
	}
}

// The setting that turns the prune off turns this off. The running agent reads it, so it is set before the start.
func TestScratchPruneOff(t *testing.T) {
	t.Parallel()
	e := newSPEnvWith(t, proto.MinorScratchPrune, &InstancePruneOptions{})
	dir := e.scratch(e.work(), spSession)
	e.journal("run_1", 1, spSession, e.work(), proto.RunExited)
	e.want(e.prune(), 0, nil)
	if gone(dir) || e.asked.Load() != 0 {
		t.Fatal("removed, or central asked")
	}
}

// The passes between two timed ones share the cap.
func TestScratchPruneCap(t *testing.T) {
	prev := instancePruneFolders
	instancePruneFolders = 1
	defer func() { instancePruneFolders = prev }()
	e := newSPEnv(t, proto.MinorScratchPrune)
	a, b := e.scratch(e.work(), spSession), e.scratch(e.work(), spOtherSession)
	e.journal("run_1", 1, spSession, e.work(), proto.RunExited)
	e.journal("run_2", 2, spOtherSession, e.work(), proto.RunExited)
	ctx, removed := context.Background(), 0
	p := e.a.pruneScratch(ctx, &removed)
	e.want(p, 1, nil)
	if !p.capped || !gone(a) || gone(b) {
		t.Fatalf("pass %+v", p)
	}
	if p := e.a.pruneScratch(ctx, &removed); !p.capped || gone(b) {
		t.Fatalf("over the cap: %+v", p)
	}
}

// The timed loop removes it, and a removed worktree starts a pass before the next one is due.
func TestScratchPruneLoop(t *testing.T) {
	for name, o := range map[string]*InstancePruneOptions{
		"timer":            {Retention: day, FirstDelay: 10 * time.Millisecond, Interval: 50 * time.Millisecond},
		"removed worktree": {Retention: day, FirstDelay: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			e := &spEnv{ipEnv: newIPEnvWith(t, proto.MinorScratchPrune, o), tmp: tmp}
			e.space = e.ipEnv.space
			dir := e.scratch(e.work(), spSession)
			e.journal("run_1", 1, spSession, e.work(), proto.RunExited)
			e.say(true, true)
			if name == "removed worktree" {
				e.a.kickPrune() // the agent's own loop runs already
			}
			waitUntil(t, "removed", func() bool { return gone(dir) })
		})
	}
}

// The launch records where Claude Code will put the session's folder.
func TestScratchDirRecorded(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_TMPDIR", tmp)
	a, f := ccAgent(t, t.TempDir(), nil, func(o *Options) {
		o.Claude = ClaudeOptions{}
		o.EnvPassthrough = []string{"CLAUDE_CODE_TMPDIR"}
	})
	ccLaunch(a, "run_scratch")
	spec, _ := runSpec(t, f, "run_scratch")
	runs, err := a.j.scratchRuns(context.Background(), "")
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs %+v %v", runs, err)
	}
	r := runs[0]
	if r.work != spec.Cwd || r.dir != filepath.Join(tmp, claudeScratchRoot(), ClaudeProjectKey(spec.Cwd)) || !reScratchSession.MatchString(r.session) {
		t.Fatalf("run %+v, cwd %s", r, spec.Cwd)
	}
	if key, err := openScratch(r.dir); err == nil || !os.IsNotExist(err) {
		t.Fatalf("open %v %v", key, err)
	}
	// A profile's own setting wins, and without any the folder is in /tmp, as Claude Code has it.
	p := proto.LaunchPayload{ClaudeSettings: proto.ClaudeSettings{"env": map[string]any{"CLAUDE_CODE_TMPDIR": "/nowhere/own"}}}
	b := harness.Launch{SecretEnv: map[string]string{"CLAUDE_CODE_TMPDIR": tmp}}
	if got := scratchDir(p, b, "/w"); got != filepath.Join("/nowhere/own", claudeScratchRoot(), "-w") {
		t.Fatal(got)
	}
	if got := scratchDir(proto.LaunchPayload{}, harness.Launch{}, "/w"); !strings.HasSuffix(got, filepath.Join("tmp", claudeScratchRoot(), "-w")) {
		t.Fatal(got)
	}
}
