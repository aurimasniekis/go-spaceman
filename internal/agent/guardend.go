package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// endReasonLeaseExpired is the end reason of a run its space's lease guard ended. Central counts it as an end that says
// nothing about the run's program or conversation.
const endReasonLeaseExpired = "lease_expired"

// guardNote is what a lease guard leaves beside the lease file when it ends its space's runs: why and when. The agent
// outlives such an end when it was only stalled, and herdr-core tells it no more than that the programs were killed.
type guardNote struct {
	Why string    `json:"why"`
	At  time.Time `json:"at"`
}

func guardNoteFile(leaseFile string) string { return leaseFile + ".ended" }

// A program the guard's end killed finishes within this long of the guard's note.
const (
	guardNoteBefore = 2 * time.Second // the clocks of the guard and the core are one host's; this is rounding
	guardNoteAfter  = time.Minute
)

// endedByGuard reports whether the finished program of a run of spaceID was ended by the space's lease guard, and why
// the guard did. key identifies that end of the guard.
func (a *Agent) endedByGuard(ctx context.Context, spaceID string, p runner.Process) (why, key string, ok bool) {
	if p.State != runner.StateFinished || p.Reason != "killed" || p.Parent == "" || p.Finished == nil {
		return "", "", false
	}
	file := a.leaseFile(spaceID)
	var note guardNote
	if b, err := os.ReadFile(guardNoteFile(file)); err == nil && json.Unmarshal(b, &note) == nil && //nolint:gosec // agent-owned path
		!p.Finished.Before(note.At.Add(-guardNoteBefore)) && !p.Finished.After(note.At.Add(guardNoteAfter)) {
		return note.Why, spaceID + "@" + note.At.UTC().Format(time.RFC3339Nano), true
	}
	// No note: a guard of an earlier release, or one that could not write it (a full disk). A guard that ended by itself
	// is told by its terminal, as long as it is still listed.
	g, err := a.o.Runner.Get(ctx, p.Parent)
	if err != nil || g.State != runner.StateFinished || g.Reason != "exited" || g.ExitCode == nil || *g.ExitCode == 0 ||
		g.Labels["spaceman.guard"] != spaceID {
		return "", "", false
	}
	var lf LeaseFile
	b, err := os.ReadFile(file) //nolint:gosec // agent-owned path
	switch {
	case err != nil || json.Unmarshal(b, &lf) != nil || lf.ValidUntil.IsZero():
		why = "lease file unreadable"
	case lf.Revoked:
		return "", "", false // central ended the lease, and says so itself
	case !lf.ValidUntil.After(*p.Finished):
		why = "lease expired at " + lf.ValidUntil.Format(time.RFC3339)
	default:
		why = "lease expired (it has been renewed since)"
	}
	return why, spaceID + "@" + g.ID, true
}

// noteGuardEnd marks the row of a run the space's lease guard ended, and logs that end of the guard once.
func (a *Agent) noteGuardEnd(ctx context.Context, row *runRow, p runner.Process) {
	why, key, ok := a.endedByGuard(ctx, row.SpaceID, p)
	if !ok {
		return
	}
	row.Reason, row.Error = endReasonLeaseExpired, "the space's lease guard ended this run: "+why
	a.mu.Lock()
	logged := a.guardEnds[key]
	a.guardEnds[key] = true
	a.mu.Unlock()
	if !logged {
		a.log.Warn("the space's lease guard ended its runs", slog.String(obs.FieldSpaceID, row.SpaceID), slog.String("reason", why))
	}
}
