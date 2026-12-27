package control

import (
	"context"
	"log/slog"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
)

// Whether a new control run continues the last one's conversation (ADR-0056, amended 2026-12-26). The supervisor's
// restart, the watchdog's and auto-start decide it here, so a restart that a usage-limit hold puts off to auto-start
// ends the same way.

// continuation is what a new control run does with the conversation of the one before it.
type continuation struct {
	// session is the conversation to resume; "" starts a new one.
	session string
	// failed is the conversation that resuming didn't bring back: the run gets one fresh retry, outside the restart budget.
	failed string
}

// maxResumes is how often a session that finishes no turn is resumed before control starts in a new one.
const maxResumes = 2

// continueFrom decides how control goes on after run r, which ended (or, for the watchdog, is about to be stopped):
//   - a run that finished a turn, or reported working in its first one (runs.worked), has a conversation: it is resumed;
//   - a resume that ended without ever working has failed, and the conversation is not tried again, unless something else
//     than the program ended it (Run.Interrupted): that says nothing about the conversation;
//   - a conversation resumed maxResumes times since it last finished a turn is not tried again, whoever resumed it and
//     however those runs ended. A resume whose program never ran isn't counted.
//
// stalled is the watchdog's restart: control didn't answer, so its end, which the watchdog causes, is not an interruption.
func (sv *Supervisor) continueFrom(ctx context.Context, r *fleet.Run, stalled bool) continuation {
	if r.Turn > 0 {
		return continuation{session: r.SessionID}
	}
	resumed := r.ResumedSession()
	if resumed == "" {
		if !r.Worked {
			return continuation{} // it never got its prompt: there is no conversation
		}
		return continuation{session: r.SessionID}
	}
	if !r.Worked && (stalled || !r.Interrupted()) {
		return continuation{failed: resumed}
	}
	n, err := sv.fl.ResumesSinceTurn(ctx, r.SpaceID, r.InstanceID, resumed)
	if err != nil {
		sv.log.Warn("count the resumes of control's session", slog.String(obs.FieldRunID, r.ID), obs.Err(err)) // the next end counts them again
	}
	if n >= maxResumes {
		return continuation{failed: resumed}
	}
	return continuation{session: r.SessionID}
}

// restartBudget counts the supervisor's control restarts in the window and reports whether another may follow. The fresh
// retry after a failed resume may always: each needs a resume before it, and is never one itself, so it can't loop.
func (sv *Supervisor) restartBudget(ctx context.Context, r *fleet.Run, c continuation) (n int64, ok bool, err error) {
	n, err = sv.fl.CountRunsCreatedBy(ctx, r.SpaceID, agenttools.KindControl, SupervisorActor, sv.clock.Now().Add(-sv.Window))
	return n, err == nil && (n < sv.MaxRestarts || c.failed != ""), err
}

const (
	crashRestartReason = "SpaceMan restarted you after your previous session ended unexpectedly."
	// leaseRestartReason is crashRestartReason for a run its node's lease guard ended.
	leaseRestartReason = "SpaceMan restarted you after your node's lease guard ended your previous session, as the node had not renewed the space's lease."

	continuedNote = "This is your previous conversation, continued. A command that was running when you were stopped was cut off: check what it did before you run it again."
	lostNote      = "Your previous conversation could not be continued, so this is a new one. Earlier work may exist in the workspace: look before you start."
	newNote       = "There was no previous conversation to continue, so this is a new one."
	checkNote     = "Check spaceman_messages, the inbox and the queue, then continue."
)

// restartPrompt is a restarted control's prompt: why it was restarted and whether its conversation goes on. A new
// conversation starts with the prompt that began the previous one (a resumed run's own prompt is only such a note),
// without the notes of earlier restarts.
func (sv *Supervisor) restartPrompt(ctx context.Context, r *fleet.Run, c continuation, why string) string {
	if c.session != "" {
		return why + " " + continuedNote + " " + checkNote
	}
	first, note, session := r.Launch.Prompt, newNote, c.failed
	if session == "" && (r.Turn > 0 || r.Worked || r.ResumedSession() != "") {
		note, session = lostNote, r.SessionID // on another node, or its harness never named it ("")
	}
	if session != "" {
		note = lostNote
		p, err := sv.fl.SessionPrompt(ctx, r.SpaceID, r.InstanceID, session)
		if err != nil {
			sv.log.Warn("read the prompt of control's session", slog.String(obs.FieldRunID, r.ID), obs.Err(err))
		} else if p != "" {
			first = p
		}
	}
	return originalPrompt(first) + "\n\n" + why + " " + note + " " + checkNote
}

// originalPrompt is a control run's prompt without what earlier restarts put after it: restartPrompt's note, auto-start's,
// or that of a resume after a usage limit or a planned restart. Versions before the notes began with the same reasons.
func originalPrompt(p string) string {
	for _, why := range []string{crashRestartReason, leaseRestartReason, watchdogRestartReason} {
		p, _, _ = strings.Cut(p, "\n\n"+why)
	}
	return strings.TrimSuffix(fleet.WithoutFreshNote(p), " "+lostNote)
}
