package agent

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// Orphaned run terminals (ADR-0127): a program that is live under a run's label while the journal has no live run for it,
// because the journal was restored from a snapshot taken before the launch, or because the run was already ended here.
// Its tool calls can't be authenticated and its lease generation is unknown, so it can't be adopted. It is killed, and a
// run the journal does not know is reported once central says it still wants it.
//
// The core may be shared by mistake: its socket's default does not depend on the data directory. So only a terminal
// launched with this agent's own secrets file (ownsTerminal) is ever killed or reported. A killed orphan stays in the
// core as a finished terminal, which is what is left of a pending report after an agent restart: nothing is persisted.

// orphanReason is the end reason reported for a run whose orphaned program was stopped. It is herdr-core's reason for a
// program an agent restart stopped, so central resumes the run's task as it does after such a restart (ADR-0098).
const orphanReason = "stopped_by_restart"

const orphanError = "the node agent's journal had no record of this run, so its running program was stopped"

// killedReason is herdr-core's reason for a terminal that was killed, by terminal.kill or with its parent.
const killedReason = "killed"

// The wait for an orphan to go after its kill; variables so a test can shorten it.
var (
	orphanKillWait = 15 * time.Second
	orphanKillPoll = 100 * time.Millisecond
)

// ownsTerminal reports whether this agent started p for runID: the command before "--" names the run's secrets file in
// this agent's data directory (wrap).
func (a *Agent) ownsTerminal(p runner.Process, runID string) bool {
	file, ok := secretsArg(p)
	return ok && file == filepath.Join(a.runDir(runID), SecretsFile)
}

// startedRun is the run this agent started p for, read from that command and not from p's labels, which can be changed
// on a live program. It is false for a program this agent did not start.
func (a *Agent) startedRun(p runner.Process) (string, bool) {
	file, ok := secretsArg(p)
	if !ok {
		return "", false
	}
	id := filepath.Base(filepath.Dir(file))
	return id, a.ownsTerminal(p, id)
}

// runOf is the run p is for. A program this agent started is known by the run its command names: labels can be changed
// while it lives. Another's goes by its label, and is only logged (killOrphan).
func (a *Agent) runOf(p runner.Process) string {
	if id, own := a.startedRun(p); own {
		return id
	}
	return p.Labels["spaceman.run"]
}

// startedRunID is startedRun for a log line.
func (a *Agent) startedRunID(p runner.Process) string {
	id, _ := a.startedRun(p)
	return id
}

// secretsArg is the secrets file p's launch command names before "--".
func secretsArg(p runner.Process) (string, bool) {
	end := slices.Index(p.Argv, "--")
	if end < 0 {
		return "", false
	}
	shim := p.Argv[:end]
	i := slices.Index(shim, "--secrets-file")
	if i < 0 || i+1 >= len(shim) {
		return "", false
	}
	return shim[i+1], true
}

// stopOrphans stops, in the background, the live run terminals of procs whose run is not among active, the journal's
// live runs. A killed one whose run has no live terminal is looked at for a report that was lost with a restart
// (rememberOrphan). active must have been read after procs: a launch journals its run before it starts the program.
func (a *Agent) stopOrphans(ctx context.Context, procs []runner.Process, active []runRow) {
	known := make(map[string]bool, len(active))
	for _, r := range active {
		known[r.RunID] = true
	}
	live := map[string]bool{}
	for _, p := range procs {
		if p.State == runner.StateLive {
			live[a.runOf(p)] = true
		}
	}
	for _, p := range procs {
		id := a.runOf(p)
		switch {
		case id == "" || known[id]:
		case p.State == runner.StateLive:
			a.goTrack(func() { a.stopOrphan(context.WithoutCancel(ctx), id, p) })
		case p.State == runner.StateFinished && p.Reason == killedReason && !live[id]:
			a.goTrack(func() { a.rememberOrphan(context.WithoutCancel(ctx), id, p) })
		}
	}
}

// rememberOrphan takes up again a killed terminal of a run the journal does not know: an orphan stopped before an agent
// restart, or whose end was not seen because the core connection dropped, and not yet reported.
func (a *Agent) rememberOrphan(ctx context.Context, runID string, p runner.Process) {
	if !a.ownsTerminal(p, runID) {
		return
	}
	unlock := a.runLock(runID)
	unknown := false
	if !a.launchRunning(runID) {
		_, err := a.j.getRun(ctx, runID)
		unknown = errors.Is(err, sql.ErrNoRows)
	}
	if unknown {
		a.addOrphan(runID, p)
	}
	unlock()
	if unknown {
		a.reportOrphan(ctx, runID)
	}
}

// addOrphan keeps a stopped orphan of an unknown run until it can be reported.
func (a *Agent) addOrphan(runID string, p runner.Process) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.orphans == nil {
		a.orphans = map[string]runner.Process{}
	}
	a.orphans[runID] = p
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
	if !a.ownsTerminal(p, runID) {
		log.Warn("a run's terminal was not started by this agent; leaving its program alone (another agent on the same core?)")
		return false
	}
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
		a.addOrphan(runID, p)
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
