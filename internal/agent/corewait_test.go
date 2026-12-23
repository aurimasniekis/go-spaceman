package agent

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist/disttest"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/recording"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

func quickCore(t *testing.T) {
	t.Helper()
	oldRetry, oldHold := coreRetry, holdRetry
	coreRetry, holdRetry = 5*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { coreRetry, holdRetry = oldRetry, oldHold })
}

// coreAgent is an agent with its monitor running (no central) on the in-memory runner. The retry intervals are shortened
// before anything starts, and the monitor ends before they are restored.
func coreAgent(t *testing.T) (*Agent, *runnertest.Fake) {
	t.Helper()
	return coreAgentDist(t, t.TempDir(), nil)
}

// coreAgentDist is coreAgent with Claude Code managed by m when it is not nil.
func coreAgentDist(t *testing.T, dir string, m *dist.Manager) (*Agent, *runnertest.Fake) {
	t.Helper()
	quickCore(t)
	a, f := ccAgent(t, dir, m, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.monitor(ctx) }()
	t.Cleanup(func() { a.stopHolds(); a.stopTakeovers(); a.stopRecorders(); cancel(); <-done })
	return a, f
}

// starts counts the programs started for a run.
func starts(f *runnertest.Fake, runID string) int {
	ps, _ := f.List(context.Background(), map[string]string{"spaceman.run": runID}, true)
	return len(ps)
}

func recordKinds(t *testing.T, a *Agent, runID string) string {
	t.Helper()
	res, err := recording.Read(a.RecordingDir(runID), 0)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range res.Records {
		b.WriteString(r.Kind)
		if r.Why != "" {
			b.WriteString("(" + r.Why + ")")
		}
		b.WriteString(" ")
	}
	return b.String()
}

// ADR-0127, SM-NODE-009, SM-REC-002: herdr-core goes away under a live agent and comes back, several times. The runs keep
// running on their terminals, nothing is started again, the monitor follows them again, and their recordings go on after a
// marked gap. A run whose program ended meanwhile is found ended.
func TestCoreRestartKeepsRuns(t *testing.T) {
	a, f := coreAgent(t)
	ccLaunch(a, "run_core1")
	ccLaunch(a, "run_core2")
	one, two := getRun(t, a, "run_core1"), getRun(t, a, "run_core2")
	waitFor(t, "recorders attached", func() bool { return f.Observed(one.TerminalID) == 1 && f.Observed(two.TerminalID) == 1 })
	started := f.StartCount()

	for round := 2; round <= 4; round++ {
		f.Away()
		time.Sleep(10 * coreRetry) // more retries than the recorder's attempts would allow over the rounds
		if r := getRun(t, a, "run_core1"); r.State != proto.RunRunning {
			t.Fatalf("run %s (%s) while the core is away, want running", r.State, r.Reason)
		}
		f.Back()
		waitFor(t, "recorder attached again", func() bool { return f.Observed(one.TerminalID) == round })
	}
	f.SetStatusReport(one.TerminalID, runner.Status{State: "idle", App: "claude-code"})
	waitFor(t, "status followed again", func() bool { return getRun(t, a, "run_core1").Status == "idle" })

	f.Away()
	f.Exit(two.TerminalID, 0, "exited")
	f.Back()
	waitFor(t, "the end during the outage found", func() bool { return getRun(t, a, "run_core2").State == proto.RunExited })

	if r := getRun(t, a, "run_core1"); r.State != proto.RunRunning || r.TerminalID != one.TerminalID || r.Identity != one.Identity {
		t.Fatalf("run %s on %s, want running on %s", r.State, r.TerminalID, one.TerminalID)
	}
	if n := f.StartCount(); n != started {
		t.Fatalf("%d programs started, want %d: nothing is started again", n, started)
	}
	f.Output(one.TerminalID, "after the restart\r\n")
	f.Exit(one.TerminalID, 0, "exited")
	waitFor(t, "recordings closed", func() bool {
		return strings.Contains(recordKinds(t, a, "run_core1"), string(recording.KindClose)) &&
			strings.Contains(recordKinds(t, a, "run_core2"), string(recording.KindClose))
	})
	if k := recordKinds(t, a, "run_core1"); strings.Count(k, "(reattach)") != 4 {
		t.Fatalf("records %s, want a gap for each of the 4 outages", k)
	}
	if k := recordKinds(t, a, "run_core2"); !strings.Contains(k, "(finished)") {
		t.Fatalf("records %s, want the gap before the close", k)
	}
}

// A longer outage than the recorder's 20 attempts does not end the recording of a live program.
func TestRecorderOutlastsALongOutage(t *testing.T) {
	a, f := coreAgent(t)
	tries := make(chan struct{}, 1024)
	a.beforeRecordAttach = func(string) { tries <- struct{}{} }
	ccLaunch(a, "run_long")
	term := getRun(t, a, "run_long").TerminalID
	waitFor(t, "recorder attached", func() bool { return f.Observed(term) == 1 })
	a.mu.Lock()
	rec := a.recorders["run_long"]
	a.mu.Unlock()
	f.Away()
	for range 40 {
		<-tries
	}
	f.Back()
	waitFor(t, "recorder attached again", func() bool { return f.Observed(term) == 2 })
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.recorders["run_long"] != rec {
		t.Fatal("the recorder gave up during the outage and another one took over")
	}
}

// SM-NODE-007: a stop that finds the core away is not forgotten: the program is ended as soon as the core is back.
func TestStopWaitsForTheCore(t *testing.T) {
	for _, mode := range []string{"interrupt", "kill"} {
		t.Run(mode, func(t *testing.T) {
			a, f := coreAgent(t)
			ccLaunch(a, "run_stop")
			term := getRun(t, a, "run_stop").TerminalID
			f.Away()
			done := make(chan struct{})
			go func() { defer close(done); a.stop(context.Background(), "run_stop", mode, time.Second, "test") }()
			waitFor(t, "stop recorded", func() bool { return getRun(t, a, "run_stop").State == proto.RunStopping })
			select {
			case <-done:
				t.Fatal("the stop gave up while the core was away")
			case <-time.After(10 * coreRetry):
			}
			f.Back()
			<-done
			if p, err := f.Get(context.Background(), term); err != nil || p.State != runner.StateFinished {
				t.Fatalf("program %+v (%v), want ended", p, err)
			}
			if r := getRun(t, a, "run_stop"); !ended(r.State) {
				t.Fatalf("run %s, want ended", r.State)
			}
		})
	}
}

// A stop that waits for the core does not hold up the agent's own shutdown.
func TestStopWaitingForTheCoreEndsWithTheAgent(t *testing.T) {
	a, f := coreAgent(t)
	ccLaunch(a, "run_drain")
	f.Away()
	a.goTrack(func() { a.stop(context.Background(), "run_drain", "kill", 0, "test") })
	waitFor(t, "stop recorded", func() bool { return getRun(t, a, "run_drain").State == proto.RunStopping })
	began := time.Now()
	a.drain(10 * time.Second)
	if d := time.Since(began); d > 5*time.Second {
		t.Fatalf("the drain took %s", d)
	}
	if r := getRun(t, a, "run_drain"); r.State != proto.RunStopping || r.Desired != "stopped" {
		t.Fatalf("run %s, desired %s: the next agent must still see an unfinished stop", r.State, r.Desired)
	}
}

// SM-NODE-007: a stop that waits behind a launch whose start got no answer, with the agent shutting down meanwhile, does
// not end the run: its program may be live, and the next agent's reconcile has to find it.
func TestStopOfAnUnansweredStartLeavesTheRunUnended(t *testing.T) {
	t.Run("unmanaged", func(t *testing.T) {
		a, f := coreAgent(t)
		stopAnUnansweredStart(t, a, f)
	})
	// A managed launch is marked as not yet started while its version is resolved: the mark must be gone by the time the
	// start is made, or a stop takes the unanswered start for one that was never tried.
	t.Run("managed", func(t *testing.T) {
		srv := disttest.New(t)
		srv.Add("2.1.7", disttest.StubBinary("2.1.7"))
		srv.SetPointer(dist.ChannelLatest, "2.1.7")
		dir := t.TempDir()
		a, f := coreAgentDist(t, dir, srv.Manager(t, filepath.Join(dir, "cc"), nil))
		stopAnUnansweredStart(t, a, f)
	})
}

func stopAnUnansweredStart(t *testing.T, a *Agent, f *runnertest.Fake) {
	t.Helper()
	ccLaunch(a, "run_first") // the space's guard runs, so the next Start is the run's
	f.LoseNextStart()
	a.goTrack(func() { ccLaunch(a, "run_unanswered") })
	waitFor(t, "the start lost", f.IsAway)
	// The deferred delete runs only after the run's lock is released, where a waiting stop could get in first.
	if _, waiting := a.preStart.Load("run_unanswered"); waiting {
		t.Fatal("the run still counts as not started while its start is unanswered")
	}
	a.goTrack(func() { a.stop(context.Background(), "run_unanswered", "kill", 0, "test") })
	a.drain(10 * time.Second)
	if r := getRun(t, a, "run_unanswered"); r.State != proto.RunStarting || r.Desired != "stopped" {
		t.Fatalf("run %s (%s), desired %s; want starting with a stop recorded", r.State, r.Reason, r.Desired)
	}
	f.Back()
	if err := a.reconcileRunner(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := getRun(t, a, "run_unanswered"); r.State != proto.RunStopping || r.TerminalID == "" {
		t.Fatalf("run %s on %q after the reconcile, want stopping on its program", r.State, r.TerminalID)
	}
}

// SM-NODE-004: the connection is lost after the core started the program and before it said so. The run adopts that
// program by its label; it is neither failed (the program would run unseen) nor started twice.
func TestLaunchAdoptsAStartWithoutAnAnswer(t *testing.T) {
	a, f := coreAgent(t)
	ccLaunch(a, "run_first") // the space's guard runs, so the next Start is the run's
	f.LoseNextStart()
	done := make(chan struct{})
	go func() { defer close(done); ccLaunch(a, "run_lost") }()
	waitFor(t, "the start lost", f.IsAway) // Back before that would do nothing, and the launch would wait for ever
	select {
	case <-done:
		t.Fatal("the launch ended although nobody could say whether its program runs")
	case <-time.After(20 * coreRetry):
	}
	f.Back()
	<-done
	if r := getRun(t, a, "run_lost"); r.State != proto.RunRunning || r.TerminalID == "" {
		t.Fatalf("run %s (%s) on %q, want running", r.State, r.Error, r.TerminalID)
	}
	if n := starts(f, "run_lost"); n != 1 {
		t.Fatalf("%d programs for the run, want 1", n)
	}
}

// The same for the space's lease guard: the one started without an answer is used, not a second one.
func TestLaunchReusesAGuardStartedWithoutAnAnswer(t *testing.T) {
	a, f := coreAgent(t)
	f.LoseNextStart()
	done := make(chan struct{})
	go func() { defer close(done); ccLaunch(a, "run_guard") }()
	waitFor(t, "the guard's start lost", f.IsAway)
	time.Sleep(20 * coreRetry)
	f.Back()
	<-done
	guards, err := f.List(context.Background(), map[string]string{"spaceman.guard": ccSpace}, true)
	if err != nil || len(guards) != 1 {
		t.Fatalf("%d guards (%v), want 1", len(guards), err)
	}
	p, err := f.Get(context.Background(), getRun(t, a, "run_guard").TerminalID)
	if err != nil || p.Parent != guards[0].ID {
		t.Fatalf("program %+v (%v), want a child of guard %s", p, err, guards[0].ID)
	}
}

// A launch that finds the core away waits for it, and fails with the reason when it stays away.
func TestLaunchWhileTheCoreIsAway(t *testing.T) {
	a, f := coreAgent(t)
	f.Away()
	done := make(chan struct{})
	go func() { defer close(done); ccLaunch(a, "run_wait") }()
	time.Sleep(20 * coreRetry)
	f.Back()
	<-done
	if r := getRun(t, a, "run_wait"); r.State != proto.RunRunning || starts(f, "run_wait") != 1 {
		t.Fatalf("run %s (%s), %d programs; want running once", r.State, r.Error, starts(f, "run_wait"))
	}

	old := launchCoreWait
	launchCoreWait = 10 * coreRetry
	t.Cleanup(func() { launchCoreWait = old })
	f.Away()
	ccLaunch(a, "run_fail")
	f.Back()
	if r := getRun(t, a, "run_fail"); r.State != proto.RunFailed || !strings.Contains(r.Error, "herdr-core is not reachable") {
		t.Fatalf("run %s (%q), want failed with the reason", r.State, r.Error)
	}
	if n := starts(f, "run_fail"); n != 0 {
		t.Fatalf("%d programs for the failed run", n)
	}
}

// Input and interrupts are handled on the session's reader, which also takes the lease grants: they are refused at once,
// with the reason, and are not delivered later.
func TestInputAndInterruptWhileTheCoreIsAway(t *testing.T) {
	quickCore(t)
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	fc := newWSCentral(t, proto.MinorDialog)
	startAgent(t, a, fc, clock.System{})
	fc.next(t, proto.TypeHello)
	run, space := ids.New(ids.Run), ids.New(ids.Space)
	a.mu.Lock()
	a.leases[space] = leaseRow{SpaceID: space, Generation: 1, ExpiresAt: time.Now().Add(time.Hour), Workdir: "cc"}
	a.mu.Unlock()
	p := seedProgram(t, a, f, run, space, "")
	input, _ := json.Marshal(proto.InputPayload{Text: "hello", Force: true})
	f.Away()
	for _, c := range []struct {
		kind    string
		payload json.RawMessage
		reason  string
	}{
		{proto.CmdInput, input, "herdr-core is not reachable; input not delivered"},
		{proto.CmdInterrupt, nil, "herdr-core is not reachable; interrupt not delivered"},
	} {
		id := ids.New(ids.Command)
		a.command(context.Background(), proto.Command{CommandID: id, IdempotencyKey: "test:" + id, Kind: c.kind, SpaceID: space, RunID: run, Generation: 1, Payload: c.payload})
		deadline := time.After(5 * time.Second)
		for acked := false; !acked; {
			select {
			case env := <-fc.msgs:
				var ack proto.Ack
				if env.Type != proto.TypeAck || env.Decode(&ack) != nil || ack.CommandID != id {
					continue
				}
				if acked = true; ack.Result != proto.AckRejected || ack.Reason != c.reason {
					t.Fatalf("%s: %s (%q), want rejected (%q)", c.kind, ack.Result, ack.Reason, c.reason)
				}
			case <-deadline:
				t.Fatalf("%s: not acknowledged", c.kind)
			}
		}
	}
	f.Back()
	time.Sleep(10 * coreRetry)
	if in := f.Inputs(p.ID); len(in) != 0 {
		t.Fatalf("input typed: %q", in)
	}
	if now, err := f.Get(context.Background(), p.ID); err != nil || now.State != runner.StateLive {
		t.Fatalf("program %+v (%v), want not interrupted", now, err)
	}
}

// seedProgram starts a program for a run under parent and journals the run as running on it.
func seedProgram(t *testing.T, a *Agent, f *runnertest.Fake, run, space, parent string) *runner.Process {
	t.Helper()
	ctx := context.Background()
	p, err := f.Start(ctx, runner.Spec{Name: RunName(run), Argv: []string{"/bin/true"}, Parent: parent,
		Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": run, "spaceman.space": space}})
	if err != nil {
		t.Fatal(err)
	}
	row := runRow{RunID: run, SpaceID: space, Generation: 1, Harness: "claude-code", TerminalName: RunName(run), InstanceID: "ins_cc"}
	if err := a.j.insertRun(ctx, row); err != nil {
		t.Fatal(err)
	}
	row.TerminalID, row.State, row.Desired = p.ID, proto.RunRunning, "running"
	if err := a.j.updateRun(ctx, row); err != nil {
		t.Fatal(err)
	}
	return p
}

// hookRunner runs a test's code right before a run's program is started, and can fail the lookups of runs by label.
type hookRunner struct {
	*runnertest.Fake
	beforeRun func() // once, before the first start of a run's program
	badLists  atomic.Int32
}

func (r *hookRunner) Start(ctx context.Context, s runner.Spec) (*runner.Process, error) {
	if h := r.beforeRun; h != nil && s.Labels["spaceman.run"] != "" {
		r.beforeRun = nil
		h()
	}
	return r.Fake.Start(ctx, s)
}

func (r *hookRunner) List(ctx context.Context, labels map[string]string, all bool) ([]runner.Process, error) {
	if labels["spaceman.run"] != "" && r.StartCount() > 1 && r.badLists.Add(-1) >= 0 {
		return nil, errors.New("internal error")
	}
	return r.Fake.List(ctx, labels, all)
}

func hookAgent(t *testing.T) (*Agent, *hookRunner) {
	t.Helper()
	quickCore(t)
	r := &hookRunner{}
	a, f := ccAgent(t, t.TempDir(), nil, func(o *Options) {
		r.Fake = o.Runner.(*runnertest.Fake)
		o.Runner = r
	})
	r.Fake = f
	return a, r
}

func endGuard(t *testing.T, f *runnertest.Fake) {
	t.Helper()
	guards := f.LiveByLabel("spaceman.guard", ccSpace)
	if len(guards) != 1 {
		t.Errorf("%d live guards, want 1", len(guards))
		return
	}
	f.Exit(guards[0].ID, 0, "exited")
}

// SM-NODE-008: a launch never starts its run under a guard that ended after the launch looked for it, be it while the
// folders were prepared or during an outage. herdr-core would accept that guard as the parent, and nothing would end the
// run if the agent died.
func TestLaunchResolvesTheGuardBeforeEachStart(t *testing.T) {
	for name, arrange := range map[string]func(*testing.T, *Agent, *hookRunner){
		"gone before the first start": func(t *testing.T, a *Agent, r *hookRunner) {
			a.afterRecordWorkdir = func(string) { endGuard(t, r.Fake) }
		},
		"gone during a retry": func(t *testing.T, _ *Agent, r *hookRunner) {
			r.beforeRun = func() {
				endGuard(t, r.Fake)
				r.Away()
				time.AfterFunc(10*coreRetry, r.Back)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, r := hookAgent(t)
			arrange(t, a, r)
			ccLaunch(a, "run_guarded")
			row := getRun(t, a, "run_guarded")
			if row.State != proto.RunRunning || starts(r.Fake, "run_guarded") != 1 {
				t.Fatalf("run %s (%s), %d programs; want running once", row.State, row.Error, starts(r.Fake, "run_guarded"))
			}
			p, err := r.Get(context.Background(), row.TerminalID)
			if err != nil {
				t.Fatal(err)
			}
			if g, err := r.Get(context.Background(), p.Parent); err != nil || g.State != runner.StateLive || g.Labels["spaceman.guard"] != ccSpace {
				t.Fatalf("the run's parent is %+v (%v), want the space's live guard", g, err)
			}
		})
	}
}

// SM-NODE-008: a program that runs under a guard that is gone is stopped, whichever way the agent came to it.
func TestUnguardedRunIsStopped(t *testing.T) {
	wantStopped := func(t *testing.T, a *Agent, f *runnertest.Fake, run string) {
		t.Helper()
		waitFor(t, "the unguarded run stopped", func() bool { return ended(getRun(t, a, run).State) })
		row := getRun(t, a, run)
		if p, err := f.Get(context.Background(), row.TerminalID); err != nil || p.State != runner.StateFinished {
			t.Fatalf("program %+v (%v), want ended", p, err)
		}
		if n := starts(f, run); n != 1 {
			t.Fatalf("%d programs, want 1", n)
		}
	}
	deadGuard := func(t *testing.T, a *Agent, f *runnertest.Fake) string {
		t.Helper()
		id, err := a.ensureGuard(context.Background(), ccSpace)
		if err != nil {
			t.Fatal(err)
		}
		f.Exit(id, 0, "exited")
		return id
	}
	t.Run("guard gone as the program starts", func(t *testing.T) {
		a, r := hookAgent(t)
		r.beforeRun = func() { endGuard(t, r.Fake) }
		ccLaunch(a, "run_late")
		wantStopped(t, a, r.Fake, "run_late")
	})
	t.Run("guard gone before a start without an answer", func(t *testing.T) {
		a, r := hookAgent(t) // no monitor, so no reconcile checks the guard in the launch's place
		r.beforeRun = func() {
			endGuard(t, r.Fake)
			r.LoseNextStart()
		}
		done := make(chan struct{})
		go func() { defer close(done); ccLaunch(a, "run_unsure") }()
		waitFor(t, "the start lost", r.IsAway)
		r.Back()
		<-done
		wantStopped(t, a, r.Fake, "run_unsure")
	})
	t.Run("adopted by a launch", func(t *testing.T) {
		a, r := hookAgent(t)
		if _, err := r.Fake.Start(context.Background(), runner.Spec{Name: RunName("run_found"), Argv: []string{"/bin/true"}, Parent: deadGuard(t, a, r.Fake),
			Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": "run_found", "spaceman.space": ccSpace}}); err != nil {
			t.Fatal(err)
		}
		ccLaunch(a, "run_found")
		wantStopped(t, a, r.Fake, "run_found")
	})
	t.Run("found by a reconcile", func(t *testing.T) {
		a, r := hookAgent(t)
		ccLaunch(a, "run_kept") // under a live guard of its own
		kept := getRun(t, a, "run_kept")
		g, err := r.Fake.Start(context.Background(), runner.Spec{Name: "other-guard", Argv: []string{"/bin/true"}})
		if err != nil {
			t.Fatal(err)
		}
		r.Exit(g.ID, 0, "exited")
		seedProgram(t, a, r.Fake, "run_seen", ccSpace, g.ID)
		if err := a.reconcileRunner(context.Background()); err != nil {
			t.Fatal(err)
		}
		wantStopped(t, a, r.Fake, "run_seen")
		if p, err := r.Get(context.Background(), kept.TerminalID); err != nil || p.State != runner.StateLive {
			t.Fatalf("the guarded run's program is %+v (%v), want live", p, err)
		}
	})
}

// SM-NODE-004: after a start without an answer, a core that is back but fails the lookup has not said that the program
// does not run: the launch asks again instead of failing the run while its program goes on.
func TestLaunchAsksAgainWhenTheLookupFails(t *testing.T) {
	a, r := hookAgent(t)
	r.badLists.Store(3)
	r.beforeRun = func() {
		r.LoseNextStart()
	}
	done := make(chan struct{})
	go func() { defer close(done); ccLaunch(a, "run_asked") }()
	waitFor(t, "the start lost", r.IsAway)
	r.Back()
	<-done
	if n := r.badLists.Load(); n >= 0 {
		t.Fatalf("%d lookups left to fail: the launch did not ask", n)
	}
	if row := getRun(t, a, "run_asked"); row.State != proto.RunRunning || row.TerminalID == "" || starts(r.Fake, "run_asked") != 1 {
		t.Fatalf("run %s (%s) on %q, %d programs; want running once", row.State, row.Error, row.TerminalID, starts(r.Fake, "run_asked"))
	}
}

// Across a core restart a held terminal size is held again; an operator's takeover ends (typing on after a hole could send
// the program a different line) and can be opened again.
func TestCoreRestartHoldsAndTakeovers(t *testing.T) {
	quickCore(t)
	a, f, row := sizeAgent(t)
	ctx := context.Background()
	t.Cleanup(a.stopTakeovers)
	a.applyTerminalSizes(ctx, sizes(proto.TerminalSize{SpaceID: row.SpaceID, RunID: row.RunID, Generation: row.Generation, Cols: 100, Rows: 30}))
	waitFor(t, "held", func() bool { c, r, _ := f.Size(row.TerminalID); return c == 100 && r == 30 })
	take := func(id string) {
		a.applyTakeovers(ctx, proto.TakeoverState{Takeovers: []proto.Takeover{{TakeoverID: id, SpaceID: row.SpaceID, RunID: row.RunID, Generation: row.Generation}}})
	}
	take("tko_1")
	waitFor(t, "taken over", func() bool { return f.TakeoverAttached(row.TerminalID) == 2 })
	f.Away()
	waitFor(t, "takeover ended", func() bool { return !a.takenOver(row.RunID) })
	f.Back()
	waitFor(t, "held again", func() bool {
		c, r, _ := f.Size(row.TerminalID)
		return c == 100 && r == 30 && f.TakeoverAttached(row.TerminalID) == 1
	})
	take("tko_2")
	waitFor(t, "taken over again", func() bool { return f.TakeoverAttached(row.TerminalID) == 2 })
	waitFor(t, "typing works again", func() bool {
		a.takeoverInput(proto.TakeoverInput{TakeoverID: "tko_2", RunID: row.RunID, Data: []byte("x")})
		return strings.Contains(f.Typed(row.TerminalID), "x")
	})
}

// A run whose terminal the returned core does not know is lost, and central hears it at once: the node stayed connected,
// so no hello follows that would tell it.
func TestRunMissingAfterACoreRestartIsReported(t *testing.T) {
	quickCore(t)
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	fc := newWSCentral(t, proto.MinorDialog)
	startAgent(t, a, fc, clock.System{})
	fc.next(t, proto.TypeHello)
	ccLaunch(a, "run_gone")
	term := getRun(t, a, "run_gone").TerminalID
	if err := f.Remove(context.Background(), term); err != nil {
		t.Fatal(err)
	}
	f.Away()
	f.Back()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case env := <-fc.msgs:
			var rep proto.RunReport
			if env.Type == proto.TypeRunReport && env.Decode(&rep) == nil && rep.RunID == "run_gone" && rep.State == proto.RunLost {
				return
			}
		case <-deadline:
			t.Fatalf("central was not told; the journal says %s", getRun(t, a, "run_gone").State)
		}
	}
}
