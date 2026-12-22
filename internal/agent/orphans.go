package agent

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// Orphaned run terminals (ADR-0127): a program that is live under a run's label while the journal has no live run for it,
// because the journal was restored from a snapshot taken before the launch, or because the run was already ended here.
// Its tool calls can't be authenticated and its lease generation is unknown, so it can't be adopted. It is killed, and a
// run the journal does not know is reported once central says it still wants it.

// orphanReason is the end reason reported for a run whose orphaned program was stopped. It is herdr-core's reason for a
// program an agent restart stopped, so central resumes the run's task as it does after such a restart (ADR-0098).
const orphanReason = "stopped_by_restart"

const orphanError = "the node agent's journal had no record of this run, so its running program was stopped"

// The wait for an orphan to go after its kill; variables so a test can shorten it.
var (
	orphanKillWait = 15 * time.Second
	orphanKillPoll = 100 * time.Millisecond
)

// stopOrphans stops, in the background, the live run terminals of procs whose run is not among active, the journal's
// live runs. active must have been read after procs: a launch journals its run before it starts the program.
func (a *Agent) stopOrphans(ctx context.Context, procs []runner.Process, active []runRow) {
	known := make(map[string]bool, len(active))
	for _, r := range active {
		known[r.RunID] = true
	}
	for _, p := range procs {
		if id := p.Labels["spaceman.run"]; id != "" && p.State == runner.StateLive && !known[id] {
			a.goTrack(func() { a.stopOrphan(context.WithoutCancel(ctx), id, p) })
		}
	}
}

func (a *Agent) stopOrphan(ctx context.Context, runID string, p runner.Process) {
	if !a.killOrphan(ctx, runID, p) {
		return
	}
	if space := p.Labels["spaceman.space"]; space != "" {
		a.retireGuard(ctx, space)
	}
	a.reportOrphan(ctx, runID)
}

// killOrphan kills an orphan and reports whether it is gone. One that stays live is tried again by the next reconcile.
func (a *Agent) killOrphan(ctx context.Context, runID string, p runner.Process) bool {
	log := a.log.With(slog.String(obs.FieldRunID, runID), slog.String("terminal", p.ID))
	defer a.runLock(runID)() // a launch or a stop of the run finishes first
	if a.launchRunning(runID) {
		return false
	}
	row, err := a.j.getRun(ctx, runID)
	unknown := errors.Is(err, sql.ErrNoRows)
	if !unknown && (err != nil || !ended(row.State)) {
		return false // journaled as live meanwhile, or the journal can't be read: never kill on a guess
	}
	log.Warn("stopping a run's program that the journal does not have as live", slog.Bool("journaled", !unknown))
	if _, err := a.o.Runner.Kill(ctx, p.ID); err != nil && !errors.Is(err, runner.ErrNotFound) && !errors.Is(err, runner.ErrFinished) {
		log.Warn("kill an orphaned program", obs.Err(err))
		return false
	}
	// Kill may return before the program is gone, and central may start the run's successor in the same folder.
	for deadline := time.Now().Add(orphanKillWait); ; time.Sleep(orphanKillPoll) {
		now, err := a.o.Runner.Get(ctx, p.ID)
		if errors.Is(err, runner.ErrNotFound) {
			break
		}
		if err == nil && now.State == runner.StateFinished {
			p = *now
			break
		}
		if time.Now().After(deadline) {
			log.Warn("an orphaned program is still live after its kill")
			return false
		}
	}
	if unknown {
		a.mu.Lock()
		if a.orphans == nil {
			a.orphans = map[string]runner.Process{}
		}
		a.orphans[runID] = p
		a.mu.Unlock()
	}
	return true
}

// setDesired keeps the runs central listed in this connection's reconcile and reports the stopped orphans among them.
func (a *Agent) setDesired(ctx context.Context, want map[string]proto.DesiredRun) {
	a.mu.Lock()
	a.desired = want
	var stopped []string
	for id := range a.orphans {
		stopped = append(stopped, id)
	}
	a.mu.Unlock()
	for _, id := range stopped {
		a.reportOrphan(ctx, id)
	}
}

// reportOrphan journals and reports the end of a stopped orphan that central lists as active. Only central knows the
// run's lease generation, without which it would fence the report, so an orphan stopped before the connection waits for
// central's reconcile (setDesired). Central does not list a run that has ended there: nothing is left to report then.
func (a *Agent) reportOrphan(ctx context.Context, runID string) {
	a.mu.Lock()
	p, ok := a.orphans[runID]
	d, listed := a.desired[runID]
	if ok && listed {
		delete(a.orphans, runID)
	}
	a.mu.Unlock()
	if !ok || !listed {
		return
	}
	unlock := a.runLock(runID)
	unlockObs := a.observeLock(runID)
	row, err := a.j.getRun(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		row = runRow{RunID: runID, SpaceID: d.SpaceID, Generation: d.Generation, TerminalName: RunName(runID)}
		if err = a.j.insertRun(ctx, row); err == nil {
			row.Desired, row.State, row.Reason, row.Error = "stopped", proto.RunExited, orphanReason, orphanError
			row.TerminalID, row.CoreID, row.Identity, row.PID, row.ExitCode, row.Turn = p.ID, p.CoreID, p.Identity(), p.PID, p.ExitCode, p.Turn
			err = a.j.updateRun(ctx, row)
		}
	} // else a stop from central journaled the run as ended meanwhile (endUnlaunched): that is what is reported
	unlockObs()
	unlock()
	if err != nil {
		a.log.Error("journal a stopped orphan", slog.String(obs.FieldRunID, runID), obs.Err(err))
		return
	}
	a.reportCurrent(ctx, row)
}
