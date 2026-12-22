package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

func orphanTerminal(t *testing.T, r runner.Runner, runID, parent string) *runner.Process {
	t.Helper()
	p, err := r.Start(context.Background(), runner.Spec{Name: RunName(runID), Argv: []string{"claude"}, Parent: parent,
		Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": runID, "spaceman.space": ccSpace}})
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
		p, err := f.Start(ctx, runner.Spec{Name: RunName("run_orphan"), Argv: []string{"claude"}, Parent: guard,
			Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": "run_orphan", "spaceman.space": "spc_restored"}})
		if err != nil {
			t.Fatal(err)
		}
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
	p := orphanTerminal(t, f, "run_orphan", "")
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
	p := orphanTerminal(t, f, "run_ended", "")
	if err := a.reconcileRunner(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the program stopped", func() bool { return !terminalLive(t, f, p.ID) })
	if r := getRun(t, a, "run_ended"); r.State != proto.RunLost || r.Reason != "process not found in the runner" {
		t.Fatalf("run %s (%s)", r.State, r.Reason)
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
	p := orphanTerminal(t, f, "run_orphan", "")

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
