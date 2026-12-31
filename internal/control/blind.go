package control

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// blindAfter is how long (in the supervisor's IdleUnit, minutes outside tests) a run that shows life goes without a status
// before people are told.
const blindAfter = 10

// blindMark is a run without a status, as the passes saw it.
type blindMark struct {
	space string
	since time.Time
	told  bool
}

// blind reports whether a live Claude Code run got its prompt but has no status (ADR-0133): SpaceMan can't tell whether it
// works or waits, types nothing into it and doesn't remind it. One that is still starting, or waits at a startup dialog, never
// got its prompt (Run.Worked); a dialog the node knows and a usage limit are told about by themselves.
func blind(r *fleet.Run) bool {
	return r.Harness == harness.KindClaude && r.Kind != proto.KindInquiry && r.Desired == "running" && r.Observed == proto.RunRunning &&
		r.Status == "" && r.Worked && r.Limit == nil
}

// checkBlind tells control and the operators, once per run, about each run that stays blind.
func (w *Watchdog) checkBlind(ctx context.Context, spaceID string) {
	runs, _, err := w.workers(ctx, spaceID)
	if err != nil {
		w.sv.log.Warn("watchdog: read runs", slog.String("space.id", spaceID), obs.Err(err))
		return
	}
	now := w.sv.clock.Now()
	var tell, unseen []*fleet.Run
	seen := map[string]bool{}
	for _, r := range runs {
		if !blind(r) {
			continue
		}
		wt, err := w.waits(ctx, spaceID, r.ID)
		switch {
		case err != nil:
			w.sv.log.Warn("watchdog: read a run's waits", slog.String(obs.FieldRunID, r.ID), obs.Err(err))
			seen[r.ID] = true // its clock stays; the next pass asks again
		case !wt.TakenOver: // an operator at its terminal sees it, and is what keeps it without a status: the clock starts after
			seen[r.ID] = true
			unseen = append(unseen, r)
		}
	}
	w.mu.Lock()
	for _, r := range unseen {
		m := w.unseen[r.ID]
		if m == nil {
			m = &blindMark{space: spaceID, since: now}
			w.unseen[r.ID] = m
		}
		if !m.told && now.Sub(m.since) >= blindAfter*w.sv.IdleUnit {
			m.told = true
			tell = append(tell, r)
		}
	}
	for id, m := range w.unseen {
		if m.space == spaceID && !seen[id] {
			delete(w.unseen, id)
		}
	}
	w.mu.Unlock()
	for _, r := range tell {
		subject, body := blindText(r)
		// The dedup keys keep it at one each, also when the run is blind again later or central restarts.
		w.tell(ctx, spaceID, "run-blind:"+r.ID, subject, body)
		w.tellPeople(ctx, spaceID, "run-blind-operators:"+r.ID, subject, body)
	}
}

func blindText(r *fleet.Run) (subject, body string) {
	who, todo := r.Role+" run", "Open its terminal. If it waits at its prompt, stop the run and resume it: its conversation continues, and the new run "+
		"normally reports its status again. If it works, let it finish first."
	if r.Kind == agenttools.KindControl {
		who, todo = "Control run", "Open its terminal. If it waits at its prompt, type a line there to wake it, or stop control and start it again: "+
			"its conversation continues, and the new run normally reports its status again."
	}
	return who + " doesn't tell SpaceMan whether it works or waits",
		fmt.Sprintf("Run %s (%s, %s) is running and got its prompt, but SpaceMan has had no status from Claude Code for at least %d minutes. "+
			"Until it has one, SpaceMan types no message notices or reminders into its terminal, so messages wait until the run reads them by itself. %s",
			r.ID, r.Kind, r.Role, blindAfter, todo)
}

// notifyOperators sends the space's operators a durable notification, once per dedup key.
func (sv *Supervisor) notifyOperators(ctx context.Context, spaceID, dedup, subject, body string) {
	if _, _, err := sv.msgs.Send(ctx, audit.System, spaceID, messages.From{Kind: "system", Label: "SpaceMan"},
		messages.SendInput{To: "operators", Kind: "notification", Subject: subject, Body: body, DedupKey: dedup}); err != nil {
		sv.log.Warn("notify the operators", slog.String("space.id", spaceID), obs.Err(err))
	}
}
