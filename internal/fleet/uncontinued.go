package fleet

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Runs that stay stopped at an error (ADR-0128). A run whose turn stopped with an API error waits at its prompt until
// something types into it. SpaceMan continues it with a retry prompt, an account switch, the end of its usage limit or a
// restart. When none of these is pending, nobody else notices: the watchdog looks at idle runs only. Control is then told
// once per run and turn, whatever the class, also when no class was reported. The message's dedup key is the record that
// it was told, so a restart of central repeats nothing and no column is needed.
//
// Claude Code reports a 401 as blocked with kind auth, not as error. Such a run is stopped too, and nothing is ever typed
// into it: no retry prompt, only an account switch or a restart moves it. A permission prompt, a question or a dialog
// is not an error. About control's own run the space's operators are told instead.

// errorSettle is how long a run is stopped at an error before control is told: its StopFailure class travels
// separately from its status and may arrive a little later, and so may the turn a typed retry prompt starts.
const errorSettle = 2 * time.Minute

// RunErrorKey is the dedup key of the message that tells that a run stays stopped at an error. The query
// ListUncontinuedRuns leaves out runs by this key: change both together.
func RunErrorKey(runID string, turn int64) string { return fmt.Sprintf("run-error:%s:%d", runID, turn) }

// uncontinuedEvent decides whether nothing will continue a run of ListUncontinuedRuns, given the settings of its space
// and the retry prompts sent for its current turn, and from when it is told.
func uncontinuedEvent(r db.Run, ul UsageLimitSettings, prompts []db.ListNodeCommandsByKeyRangeRow) (RunFailureEvent, time.Time, bool) {
	ev := RunFailureEvent{Class: r.Failure, Why: FailureNotRetried, Retries: int(r.FailureRetries)}
	transient := TransientFailureClass(r.Failure)
	signIn := r.Status == "blocked" // ListUncontinuedRuns lists a blocked run only at kind auth
	switch {
	case r.Failure == ClassVerificationRequired:
		return ev, time.Time{}, false // told when the class was stored (runFailureTx)
	case transient && r.FailureAt.Valid && r.FailureRetries >= failureRetryMax:
		return ev, time.Time{}, false // told when the class came back after the last retry (runFailureTx)
	case transient && r.FailureAt.Valid && ul.FailureRetryAfter > 0 && !signIn:
		return ev, time.Time{}, false // its retry prompt is due
	case r.Status != "error" && !signIn && len(prompts) == 0:
		return ev, time.Time{}, false // idle after a turn of its own: the class is only left over
	}
	since := r.CreatedAt
	if r.StartedAt.Valid {
		since = r.StartedAt.Int64
	}
	if r.TurnEndedAt.Valid {
		since = r.TurnEndedAt.Int64
	}
	ev.Since = time.UnixMicro(since).UTC()
	due := ev.Since.Add(errorSettle)
	if r.FailureAt.Valid {
		due = later(due, time.UnixMicro(r.FailureAt.Int64).Add(errorSettle))
	}
	if signIn {
		ev.Why = FailureSignIn // no retry prompt is typed into it, whatever the class
		return ev, due, true
	}
	switch {
	case transient && !r.FailureAt.Valid && r.FailureRetries > 0:
		ev.Why = FailureRetryNoEffect // a prompt was sent, at an earlier turn or by a central that kept no refusals
	case transient && ul.FailureRetryAfter <= 0:
		ev.Why = FailureRetriesOff
	}
	for _, p := range prompts {
		answered := time.UnixMicro(p.AckedAt.Int64)
		switch {
		case p.State == "pending" || p.State == "sent":
			return ev, time.Time{}, false // still on its way to the node
		case p.State == proto.AckRejected && p.Reason == proto.RefusedUnread:
			due = later(due, answered) // held by a restarted agent for a moment: no refusal to report
		case promptRefused(p.State, p.Reason):
			ev.Why = FailureRetryRefused
			ev.Refused++
			due = later(due, answered)
		default:
			ev.Why = FailureRetryNoEffect
			due = later(due, answered.Add(errorSettle))
		}
	}
	return ev, due, true
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// uncontinuedRuns lists the runs control is to be told about (one run, or all with ""), each with its event and when it
// is due.
func (svc *Service) uncontinuedRuns(ctx context.Context, q *db.Queries, runID string, visit func(r db.Run, ev RunFailureEvent, due time.Time) error) error {
	rows, err := q.ListUncontinuedRuns(ctx, db.ListUncontinuedRunsParams{RunID: runID, Lim: maxLimitRows})
	if err != nil {
		return err
	}
	settings := map[string]UsageLimitSettings{}
	for _, r := range rows {
		ul, ok := settings[r.SpaceID]
		if !ok {
			ul = svc.ulSettings(ctx, q, r.SpaceID)
			settings[r.SpaceID] = ul
		}
		prompts, err := failureRetryPrompts(ctx, q, r)
		if err != nil {
			return err
		}
		ev, due, ok := uncontinuedEvent(r, ul, prompts)
		if !ok {
			continue
		}
		if ev.Why == FailureRetryRefused {
			last := len(prompts) - 1
			for last > 0 && prompts[last].Reason == proto.RefusedUnread {
				last--
			}
			cmd, err := q.GetNodeCommand(ctx, prompts[last].ID)
			if err != nil {
				return err
			}
			ev.Refusal = proto.KnownRefusal(cmd.Reason)
		}
		if err := visit(r, ev, due); err != nil {
			return err
		}
	}
	return nil
}

// NextUncontinuedRun is the earliest time control is told about a run that stays stopped at an error (zero: none).
func (svc *Service) NextUncontinuedRun(ctx context.Context) (time.Time, error) {
	var next time.Time
	if svc.opts.OnRunFailureTx == nil {
		return next, nil
	}
	err := svc.uncontinuedRuns(ctx, svc.s.R(), "", func(_ db.Run, _ RunFailureEvent, due time.Time) error {
		if next.IsZero() || due.Before(next) {
			next = due
		}
		return nil
	})
	return next, err
}

// UncontinuedRunsDue tells control, once per run and turn, about the runs that stay stopped at an error and that nothing
// will continue. Each is decided again in its own transaction. It returns how many were told.
func (svc *Service) UncontinuedRunsDue(ctx context.Context) (int, error) {
	if svc.opts.OnRunFailureTx == nil {
		return 0, nil
	}
	now := svc.now()
	var ids []string
	if err := svc.uncontinuedRuns(ctx, svc.s.R(), "", func(r db.Run, _ RunFailureEvent, due time.Time) error {
		if !due.After(now) {
			ids = append(ids, r.ID)
		}
		return nil
	}); err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, id := range ids {
		told := 0
		if err := svc.s.W().TxNamed(ctx, "fleet.run_uncontinued", func(tx *store.Tx) error {
			told = 0
			return svc.uncontinuedRuns(ctx, tx.Q, id, func(r db.Run, ev RunFailureEvent, due time.Time) error {
				if due.After(tx.Now) {
					return nil
				}
				ev.Run = runFromRow(r)
				told++
				return svc.opts.OnRunFailureTx(ctx, tx, ev)
			})
		}); err != nil {
			errs = append(errs, err)
			continue
		}
		n += told
	}
	return n, errors.Join(errs...)
}
