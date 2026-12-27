package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// orphanTerminal starts a run terminal as a would have, without journaling the run.
func orphanTerminal(t *testing.T, a *Agent, r runner.Runner, runID, space, parent string) *runner.Process {
	t.Helper()
	p, err := r.Start(context.Background(), runner.Spec{Name: RunName(runID), Argv: a.wrap(a.o.AgentBinary, a.runDir(runID), harness.Launch{Argv: []string{"claude"}}),
		Parent: parent, Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": runID, "spaceman.space": space}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func terminalLive(t *testing.T, r runner.Runner, id string) bool {
	t.Helper()
	p, err := r.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p.State == runner.StateLive
}

func (a *Agent) stoppedOrphans() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.orphans)
}

// ADR-0127 G5: a live run terminal the journal does not know (a journal restored from a snapshot) is stopped with its
// space's guard, a journaled run next to it is adopted, and the orphan is journaled with central's generation and a
// reason central resumes, whichever comes first, the kill or central's reconcile.
func TestOrphanStoppedAndReported(t *testing.T) {
	for _, connectedFirst := range []bool{false, true} {
		ctx := context.Background()
		a, f := ccAgent(t, t.TempDir(), nil, nil)
		guard, err := a.ensureGuard(ctx, "spc_restored")
		if err != nil {
			t.Fatal(err)
		}
		ccLaunch(a, "run_known")
		p := orphanTerminal(t, a, f, "run_orphan", "spc_restored", guard)
		rec := proto.Reconcile{Runs: []proto.DesiredRun{{RunID: "run_orphan", SpaceID: "spc_restored", Generation: 7, Desired: "running"},
			{RunID: "run_known", SpaceID: ccSpace, Generation: 1, Desired: "running"}}}
		if connectedFirst {
			a.reconcileDesired(ctx, rec)
		}
		if err := a.reconcileRunner(ctx); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the orphan's guard retired", func() bool {
			_, err := f.Get(ctx, guard)
			return errors.Is(err, runner.ErrNotFound)
		})
		if terminalLive(t, f, p.ID) {
			t.Fatal("the orphan is still live")
		}
		if !connectedFirst {
			waitFor(t, "the orphan remembered", func() bool { return a.stoppedOrphans() == 1 })
			if _, err := a.j.getRun(ctx, "run_orphan"); err == nil {
				t.Fatal("the orphan was journaled before central told its generation")
			}
			a.reconcileDesired(ctx, rec)
		}
		waitFor(t, "the orphan journaled", func() bool {
			r, err := a.j.getRun(ctx, "run_orphan")
			return err == nil && ended(r.State)
		})
		r := getRun(t, a, "run_orphan")
		if r.State != proto.RunExited || r.Reason != "stopped_by_restart" || r.Error == "" || r.Generation != 7 || r.SpaceID != "spc_restored" ||
			r.TerminalID != p.ID || a.stoppedOrphans() != 0 {
			t.Fatalf("connected first %v: orphan row %+v", connectedFirst, r)
		}
		hello, _, err := a.helloRuns(ctx)
		if err != nil || len(hello) != 2 {
			t.Fatalf("the next hello carries %d runs (%v), want both", len(hello), err)
		}
		if k := getRun(t, a, "run_known"); k.State != proto.RunRunning || !terminalLive(t, f, k.TerminalID) {
			t.Fatalf("the journaled run is %s", k.State)
		}
	}
}

// Central no longer lists the run: the orphan is stopped and nothing is journaled for it.
func TestOrphanCentralDoesNotListIsOnlyStopped(t *testing.T) {
	ctx := context.Background()
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	p := orphanTerminal(t, a, f, "run_orphan", ccSpace, "")
	a.reconcileDesired(ctx, proto.Reconcile{})
	if err := a.reconcileRunner(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the orphan stopped", func() bool { return a.stoppedOrphans() == 1 })
	if terminalLive(t, f, p.ID) {
		t.Fatal("the orphan is still live")
	}
	if _, err := a.j.getRun(ctx, "run_orphan"); err == nil {
		t.Fatal("a run central does not list was journaled")
	}
}

// A program that is live although its run ended here is stopped too, and the run's recorded end stays.
func TestLiveProgramOfAnEndedRunIsStopped(t *testing.T) {
	ctx := context.Background()
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	if err := a.j.insertRun(ctx, runRow{RunID: "run_ended", SpaceID: ccSpace, Generation: 1, TerminalName: RunName("run_ended")}); err != nil {
		t.Fatal(err)
	}
	if err := a.j.updateRun(ctx, runRow{RunID: "run_ended", Desired: "running", State: proto.RunLost, Reason: "process not found in the runner"}); err != nil {
		t.Fatal(err)
	}
	p := orphanTerminal(t, a, f, "run_ended", ccSpace, "")
	if err := a.reconcileRunner(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the program stopped", func() bool { return !terminalLive(t, f, p.ID) })
	if r := getRun(t, a, "run_ended"); r.State != proto.RunLost || r.Reason != "process not found in the runner" {
		t.Fatalf("run %s (%s)", r.State, r.Reason)
	}
}

// A live program's run is read from the command it was started with: one whose run label was changed is still stopped
// when its run ended, and left alone while its run is live.
func TestOrphanStopGoesByTheCommandNotTheLabel(t *testing.T) {
	ctx := context.Background()
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	if err := a.j.insertRun(ctx, runRow{RunID: "run_ended", SpaceID: ccSpace, Generation: 1, TerminalName: RunName("run_ended")}); err != nil {
		t.Fatal(err)
	}
	if err := a.j.updateRun(ctx, runRow{RunID: "run_ended", Desired: "running", State: proto.RunExited}); err != nil {
		t.Fatal(err)
	}
	ccLaunch(a, "run_known")
	relabelled := func(run, label string) *runner.Process {
		p, err := f.Start(ctx, runner.Spec{Name: "r-" + run, Argv: a.wrap(a.o.AgentBinary, a.runDir(run), harness.Launch{Argv: []string{"claude"}}),
			Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": label}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	stale := relabelled("run_ended", "run_known")
	live := getRun(t, a, "run_known")
	other := relabelled("run_known", "run_nobody")
	procs, err := f.List(ctx, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	active, err := a.j.runs(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	a.stopOrphans(ctx, procs, active)
	waitFor(t, "the ended run's program stopped", func() bool { return !terminalLive(t, f, stale.ID) })
	if !terminalLive(t, f, other.ID) || !terminalLive(t, f, live.TerminalID) {
		t.Fatal("stopped a live run's program")
	}
}

// A live run whose program's run label was changed is still found by its command, not marked lost.
func TestReconcileGoesByTheCommandNotTheLabel(t *testing.T) {
	ctx := context.Background()
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	if err := a.j.insertRun(ctx, runRow{RunID: "run_kept", SpaceID: ccSpace, Generation: 1, TerminalName: RunName("run_kept")}); err != nil {
		t.Fatal(err)
	}
	p, err := f.Start(ctx, runner.Spec{Name: RunName("run_kept"), Argv: a.wrap(a.o.AgentBinary, a.runDir("run_kept"), harness.Launch{Argv: []string{"claude"}}),
		Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": "run_nobody"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.j.updateRun(ctx, runRow{RunID: "run_kept", Desired: "running", State: proto.RunRunning, TerminalID: p.ID}); err != nil {
		t.Fatal(err)
	}
	if err := a.reconcileRunner(ctx); err != nil {
		t.Fatal(err)
	}
	if r := getRun(t, a, "run_kept"); r.State != proto.RunRunning || !terminalLive(t, f, p.ID) {
		t.Fatalf("run %+v", r)
	}
}

// The reconcile's second look, for a run the first listing did not show, goes by the command too: a program that only
// carries the run's label is not taken for it.
func TestReconcileSecondLookGoesByTheCommandNotTheLabel(t *testing.T) {
	ctx := context.Background()
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	if err := a.j.insertRun(ctx, runRow{RunID: "run_gone", SpaceID: ccSpace, Generation: 1, TerminalName: RunName("run_gone")}); err != nil {
		t.Fatal(err)
	}
	if err := a.j.updateRun(ctx, runRow{RunID: "run_gone", Desired: "running", State: proto.RunRunning, TerminalID: "term_gone"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Start(ctx, runner.Spec{Name: RunName("run_other"), Argv: a.wrap(a.o.AgentBinary, a.runDir("run_other"), harness.Launch{Argv: []string{"claude"}}),
		Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": "run_gone"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.reconcileRunner(ctx); err != nil {
		t.Fatal(err)
	}
	if r := getRun(t, a, "run_gone"); r.State != proto.RunLost || r.TerminalID != "term_gone" {
		t.Fatalf("run %+v", r)
	}
}

// slowKill is a runner whose kills, while on is set, are accepted but don't end the program.
type slowKill struct {
	*runnertest.Fake
	on atomic.Bool
}

func (s *slowKill) Kill(ctx context.Context, id string) (*runner.Process, error) {
	if s.on.Load() {
		return s.Get(ctx, id)
	}
	return s.Fake.Kill(ctx, id)
}

// Nothing is killed on a guess, and nothing is reported as stopped while it runs: a launch in flight, a run journaled as
// live since the listing, an unreadable journal, and a program that survives its kill.
func TestOrphanIsNotStoppedOrReportedOnAGuess(t *testing.T) {
	defer func(d time.Duration) { orphanKillWait = d }(orphanKillWait)
	orphanKillWait = 20 * time.Millisecond
	ctx := context.Background()
	slow := &slowKill{}
	a, f := ccAgent(t, t.TempDir(), nil, func(o *Options) {
		slow.Fake = o.Runner.(*runnertest.Fake)
		o.Runner = slow
	})
	p := orphanTerminal(t, a, f, "run_orphan", ccSpace, "")

	done := a.launchInFlight("run_orphan")
	if a.killOrphan(ctx, "run_orphan", *p) || !terminalLive(t, f, p.ID) {
		t.Fatal("stopped the program of a launch in flight")
	}
	done()

	ccLaunch(a, "run_live")
	live := getRun(t, a, "run_live").TerminalID
	lp, err := f.Get(ctx, live)
	if err != nil {
		t.Fatal(err)
	}
	if a.killOrphan(ctx, "run_live", *lp) || !terminalLive(t, f, live) {
		t.Fatal("stopped a run the journal has as live")
	}

	gone, cancel := context.WithCancel(ctx)
	cancel() // the journal read fails
	if a.killOrphan(gone, "run_orphan", *p) || !terminalLive(t, f, p.ID) {
		t.Fatal("stopped a program although the journal could not be read")
	}

	slow.on.Store(true)
	if a.killOrphan(ctx, "run_orphan", *p) || a.stoppedOrphans() != 0 {
		t.Fatal("a program that survived its kill counts as stopped")
	}
	slow.on.Store(false)
	if !a.killOrphan(ctx, "run_orphan", *p) || terminalLive(t, f, p.ID) {
		t.Fatal("the next try did not stop the program")
	}
}

// Two agents on one core, as when a second one changes data_dir but not runner.socket: the second neither kills the
// first's live runs, also one it has as ended, nor takes up its killed ones.
func TestOrphanOfAnotherAgentIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	first, f := ccAgent(t, t.TempDir(), nil, nil)
	second, _ := ccAgent(t, t.TempDir(), nil, func(o *Options) { o.Runner = f })
	ccLaunch(first, "run_a")
	ccLaunch(first, "run_b")
	if err := second.j.insertRun(ctx, runRow{RunID: "run_b", SpaceID: ccSpace, Generation: 1, TerminalName: RunName("run_b")}); err != nil {
		t.Fatal(err)
	}
	if err := second.j.updateRun(ctx, runRow{RunID: "run_b", Desired: "stopped", State: proto.RunExited}); err != nil {
		t.Fatal(err)
	}
	ccLaunch(first, "run_killed")
	if _, err := f.Kill(ctx, getRun(t, first, "run_killed").TerminalID); err != nil {
		t.Fatal(err)
	}
	if err := second.reconcileRunner(ctx); err != nil {
		t.Fatal(err)
	}
	second.drain(10 * time.Second) // waits for the background kills
	for _, id := range []string{"run_a", "run_b"} {
		if !terminalLive(t, f, getRun(t, first, id).TerminalID) {
			t.Fatalf("the second agent killed %s of the first", id)
		}
	}
	if n := second.stoppedOrphans(); n != 0 {
		t.Fatalf("the second agent took up %d of the first's killed runs", n)
	}
}

// An agent restart between the kill and central's reconcile loses nothing: the finished terminal is taken up again.
func TestKilledOrphanIsReportedAfterARestart(t *testing.T) {
	ctx := context.Background()
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	p := orphanTerminal(t, a, f, "run_orphan", ccSpace, "")
	if !a.killOrphan(ctx, "run_orphan", *p) {
		t.Fatal("the orphan was not stopped")
	}
	a.mu.Lock()
	a.orphans = nil // what a restart forgets
	a.mu.Unlock()
	a.reconcileDesired(ctx, proto.Reconcile{Runs: []proto.DesiredRun{{RunID: "run_orphan", SpaceID: ccSpace, Generation: 7, Desired: "running"}}})
	if err := a.reconcileRunner(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the orphan journaled", func() bool {
		r, err := a.j.getRun(ctx, "run_orphan")
		return err == nil && ended(r.State)
	})
	if r := getRun(t, a, "run_orphan"); r.State != proto.RunExited || r.Reason != orphanReason || r.Generation != 7 {
		t.Fatalf("orphan row %+v", r)
	}
}

// A kill takes its turn with a launch or stop of the same run: it waits for the run's lock, and judges the journal as the
// holder left it.
func TestOrphanKillTakesTheRunLock(t *testing.T) {
	ctx := context.Background()
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	p := orphanTerminal(t, a, f, "run_orphan", ccSpace, "")
	unlock := a.runLock("run_orphan")
	killed := make(chan bool, 1)
	go func() { killed <- a.killOrphan(ctx, "run_orphan", *p) }()
	select {
	case <-killed:
		unlock()
		t.Fatal("did not wait for the run's lock")
	case <-time.After(100 * time.Millisecond):
	}
	err := a.j.insertRun(ctx, runRow{RunID: "run_orphan", SpaceID: ccSpace, Generation: 1, TerminalName: RunName("run_orphan"),
		Desired: "running", State: proto.RunStarting})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if <-killed || !terminalLive(t, f, p.ID) {
		t.Fatal("stopped a run that was journaled while the kill waited")
	}
}

// A program that finished on its own (reason exited, not killed) and whose run the journal does not know is not taken up
// again: only a killed terminal is a stopped orphan waiting for its report.
func TestExitedOrphanWithoutJournalRowIsNotReported(t *testing.T) {
	ctx := context.Background()
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	p := orphanTerminal(t, a, f, "run_exited", ccSpace, "")
	f.Exit(p.ID, 0, "exited")
	if got, err := f.Get(ctx, p.ID); err != nil || got.State != runner.StateFinished || got.Reason != "exited" {
		t.Fatalf("the terminal is %+v (%v), want finished with reason exited", got, err)
	}
	if err := a.reconcileRunner(ctx); err != nil {
		t.Fatal(err)
	}
	a.drain(10 * time.Second) // waits for the background remember
	if n := a.stoppedOrphans(); n != 0 {
		t.Fatalf("an exited terminal without a journal row was taken up (%d orphans)", n)
	}
	if _, err := a.j.getRun(ctx, "run_exited"); err == nil {
		t.Fatal("an exited terminal without a journal row was journaled")
	}
}

// rememberOrphan does not take up a killed orphan while its run's launch is in flight: the launch journals the run
// before it starts the program, so the row is about to appear. Once the launch is done, the same orphan is taken up.
func TestRememberOrphanWaitsForLaunchInFlight(t *testing.T) {
	ctx := context.Background()
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	p := orphanTerminal(t, a, f, "run_orphan", ccSpace, "")
	if _, err := f.Kill(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	killed, err := f.Get(ctx, p.ID)
	if err != nil || killed.State != runner.StateFinished || killed.Reason != killedReason {
		t.Fatalf("the terminal is %+v (%v), want finished with reason %s", killed, err, killedReason)
	}

	done := a.launchInFlight("run_orphan")
	a.rememberOrphan(ctx, "run_orphan", *killed)
	if n := a.stoppedOrphans(); n != 0 {
		t.Fatalf("a launch in flight: %d orphans remembered, want none", n)
	}
	if _, err := a.j.getRun(ctx, "run_orphan"); err == nil {
		t.Fatal("a launch in flight: the orphan was journaled")
	}
	done()

	a.rememberOrphan(ctx, "run_orphan", *killed)
	if n := a.stoppedOrphans(); n != 1 {
		t.Fatalf("after the launch: %d orphans remembered, want 1", n)
	}
}
