package fleet

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Transient StopFailure classes (ADR-0111). overloaded and server_error are usually the provider's, not the account's:
// nothing is held and nothing moves. A run still idle at one usage_limit_failure_retry_after_minutes after it was
// stored gets one retry prompt, typed by its node when the program is idle (a notice: refused while the terminal is
// taken over or the run is at a usage limit). An episode (from the first such failure until a turn finishes) gets at
// most failureRetryMax prompts; when the class comes back after the last one, control is told once and SpaceMan stops
// retrying. verification_required needs a person: control is told once per episode, and nothing else happens.
//
// A prompt the node refuses was not a retry (ADR-0128): it is taken off the count and sent again after the same time, at
// most failureRefusedMax times at one turn. One the node can't tell was delivered (proto.RefusedInputUncertain) stays
// counted and is not repeated: it may have reached the run. A run that stays stopped at an error with nothing left that would continue it
// is told to control once per turn, whatever its class (uncontinued.go). Both work from central's own records, so they hold
// with a node agent that refuses every prompt to such a run.

// DefaultFailureRetryAfter is the installation default of usage_limit_failure_retry_after_minutes.
const DefaultFailureRetryAfter = 5 * time.Minute

// failureRetryMax is how many retry prompts one episode of transient failures gets.
const failureRetryMax = 2

// failureRefusedMax is how many refused retry prompts one stopped turn gets before control is told.
const failureRefusedMax = 3

// failureRetryKey starts the idempotency key of a retry prompt's command.
const failureRetryKey = "failure-retry:"

// failureRetryText is the retry prompt. It is fixed text: nothing from the failure or the harness goes into it.
const failureRetryText = "SpaceMan: your last turn stopped with a temporary API error. Please continue where you left off."

// ClassVerificationRequired is the StopFailure class that needs a person (ADR-0111).
const ClassVerificationRequired = "verification_required"

// Why control is told about a run's failure (RunFailureEvent.Why).
const (
	FailureRetriesExhausted = "retries_exhausted"
	FailureNeedsPerson      = "needs_person"
	// The run stays stopped at an error and SpaceMan won't continue it (uncontinued.go).
	FailureRetryRefused  = "retry_refused"   // the node refused the retry prompt failureRefusedMax times
	FailureRetryNoEffect = "retry_no_effect" // the retry prompt was sent, but no turn started
	FailureRetriesOff    = "retries_off"     // a transient class, with the space's retries off
	FailureNotRetried    = "not_retried"     // a class SpaceMan doesn't retry, or none was reported
	FailureSignIn        = "sign_in"         // blocked at the sign-in prompt (kind auth), where nothing is typed
)

// TransientFailureClass reports whether a StopFailure class is a transient API error that is retried.
func TransientFailureClass(class string) bool {
	return class == "overloaded" || class == "server_error"
}

// RunFailureEvent is a run failure control is told about once (Options.OnRunFailureTx): retries of a transient class
// ran out, a class that needs a person, or a run that stays stopped at an error.
type RunFailureEvent struct {
	Run   *Run
	Class string
	Why   string
	// Retries is the retry prompts sent in the episode; Since when the episode began (zero when unknown). For a run that
	// stays stopped at an error, Since is when it stopped.
	Retries int
	Since   time.Time
	// Refused is how many retry prompts the node refused at the run's current turn (FailureRetryRefused), and Refusal the
	// last reason, one of the fixed texts (proto.KnownRefusal).
	Refused int
	Refusal string
}

// runFailureTx runs in the report transaction after a run's stored failure class changed from prev to next (r is the
// run before the report): control is told when a transient class comes back after the last retry, or a class needs a
// person. A new transient class wakes the retry job.
func (svc *Service) runFailureTx(ctx context.Context, tx *store.Tx, r db.Run, next string) error {
	var ev RunFailureEvent
	switch {
	case TransientFailureClass(next):
		tx.AfterCommit(svc.wakeDeadlines)
		if r.FailureRetries < failureRetryMax {
			return nil
		}
		ev = RunFailureEvent{Class: next, Why: FailureRetriesExhausted, Retries: int(r.FailureRetries)}
		if r.FailureSince.Valid {
			ev.Since = time.UnixMicro(r.FailureSince.Int64).UTC()
		}
	case next == ClassVerificationRequired:
		ev = RunFailureEvent{Class: next, Why: FailureNeedsPerson}
	default:
		return nil
	}
	if svc.opts.OnRunFailureTx == nil {
		return nil
	}
	cur, err := tx.Q.GetRun(ctx, r.ID)
	if err != nil {
		return err
	}
	ev.Run = runFromRow(cur)
	return svc.opts.OnRunFailureTx(ctx, tx, ev)
}

// failureRetryable reports whether a run may get its retry prompt now: live and wanted, at an idle point (a busy run's
// next idle report wakes the job), and at no usage limit (its limit wait or switch takes it from there).
func failureRetryable(r db.Run) bool {
	return idleStatus(r.Status) && r.Desired == "running" && Live(r.Observed) && r.LimitKind == ""
}

// failureRetryDue is when a candidate run's retry prompt is due, and false when it never is (retries off).
func failureRetryDue(r db.Run, ul UsageLimitSettings) (time.Time, bool) {
	if ul.FailureRetryAfter <= 0 || !r.FailureAt.Valid {
		return time.Time{}, false
	}
	return time.UnixMicro(r.FailureAt.Int64).Add(ul.FailureRetryAfter), true
}

// failureRetryCandidates lists the live runs idle at a transient class that may still get a retry, with each space's
// settings.
func (svc *Service) failureRetryCandidates(ctx context.Context, q *db.Queries) ([]db.Run, map[string]UsageLimitSettings, error) {
	rows, err := q.ListFailureRetryCandidates(ctx, db.ListFailureRetryCandidatesParams{MaxRetries: failureRetryMax, Lim: maxLimitRows})
	if err != nil {
		return nil, nil, err
	}
	settings := map[string]UsageLimitSettings{}
	for _, r := range rows {
		if _, ok := settings[r.SpaceID]; !ok {
			settings[r.SpaceID] = svc.ulSettings(ctx, q, r.SpaceID)
		}
	}
	return rows, settings, nil
}

// NextFailureRetry is the earliest time a run idle at a transient failure gets its retry prompt (zero: none).
func (svc *Service) NextFailureRetry(ctx context.Context) (time.Time, error) {
	rows, settings, err := svc.failureRetryCandidates(ctx, svc.s.R())
	if err != nil {
		return time.Time{}, err
	}
	var next time.Time
	for _, r := range rows {
		// A run that isn't idle isn't due; its next idle report wakes the job (runs.go).
		if at, ok := failureRetryDue(r, settings[r.SpaceID]); ok && failureRetryable(r) && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	return next, nil
}

// FailureRetriesDue types the retry prompt into each run whose transient failure has been idle long enough (one per
// run and failure; a run that is busy, taken over or at a usage limit is skipped). It returns how many were queued.
func (svc *Service) FailureRetriesDue(ctx context.Context) (int, error) {
	rows, settings, err := svc.failureRetryCandidates(ctx, svc.s.R())
	if err != nil {
		return 0, err
	}
	now := svc.now()
	n := 0
	var errs []error
	for _, row := range rows {
		if at, ok := failureRetryDue(row, settings[row.SpaceID]); !ok || at.After(now) || !failureRetryable(row) {
			continue
		}
		queued := false
		err := svc.s.W().TxNamed(ctx, "fleet.failure_retry", func(tx *store.Tx) error {
			queued = false
			r, err := tx.Q.GetRun(ctx, row.ID)
			if err != nil {
				return err
			}
			if r.Failure != row.Failure || r.FailureAt != row.FailureAt || r.FailureRetries != row.FailureRetries || !failureRetryable(r) {
				return nil
			}
			// Idle-gated (not typed into a working turn): the prompt continues a turn that stopped.
			if _, err := svc.queueNotice(ctx, tx, r.ID, failureRetryText, failureRetryPrefix(r.ID, r.Turn)+ids.New(ids.Message), false); apperr.CodeOf(err) == apperr.CodePrecondition || errors.Is(err, ErrTakenOver) {
				// Refused (the terminal is taken over, the run is stopping): no retry now, and the idle time starts again,
				// so the job doesn't come back for it at once.
				tx.AfterCommit(func() {
					obs.Component(svc.opts.Log, "fleet").Info("failure retry refused; deferred", slog.String(obs.FieldRunID, r.ID), obs.Err(err))
				})
				_, err := tx.Q.DeferRunFailureRetry(ctx, db.DeferRunFailureRetryParams{Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, ID: r.ID, Failure: r.Failure, FailureAt: r.FailureAt})
				return err
			} else if err != nil {
				return err
			}
			if c, err := tx.Q.SetRunFailureRetried(ctx, db.SetRunFailureRetriedParams{Now: tx.NowMicros(), ID: r.ID, Failure: r.Failure,
				FailureAt: r.FailureAt, Retries: r.FailureRetries}); err != nil || c == 0 {
				if err == nil {
					err = errors.New("run changed while its retry was queued")
				}
				return err
			}
			if err := svc.record(ctx, tx, r.SpaceID, "run", r.ID, "updated", r.Version+1); err != nil {
				return err
			}
			if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: SwitchActor, Action: "run.failure_retry", Target: audit.Target{Type: "run", ID: r.ID},
				Details: map[string]any{"space_id": r.SpaceID, "class": r.Failure, "retry": r.FailureRetries + 1}}); err != nil {
				return err
			}
			queued = true
			tx.AfterCommit(func() { svc.hub.Kick(r.NodeID) })
			return nil
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if queued {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// failureRetryPrefix starts the idempotency key of every retry prompt sent for a run's stopped turn.
func failureRetryPrefix(runID string, turn int64) string {
	return failureRetryKey + runID + ":" + strconv.FormatInt(turn, 10) + ":"
}

// failureRetryPrompts lists the retry prompts sent for a run's current turn, oldest first.
func failureRetryPrompts(ctx context.Context, q *db.Queries, r db.Run) ([]db.ListNodeCommandsByKeyRangeRow, error) {
	from := failureRetryPrefix(r.ID, r.Turn)
	return q.ListNodeCommandsByKeyRange(ctx, db.ListNodeCommandsByKeyRangeParams{NodeID: r.NodeID, FromKey: from,
		ToKey: strings.TrimSuffix(from, ":") + ";"}) // ';' follows ':'
}

// promptRefused reports whether the node's answer says the prompt never reached the run. A rejected answer that leaves
// the delivery open does not.
func promptRefused(state, reason string) bool {
	return state == proto.AckRejected && reason != proto.RefusedInputUncertain
}

// refusedPrompts counts the prompts the node refused, without those held only until a restarted agent had read the
// run's screen (proto.RefusedUnread).
func refusedPrompts(prompts []db.ListNodeCommandsByKeyRangeRow) int {
	n := 0
	for _, p := range prompts {
		if promptRefused(p.State, p.Reason) && p.Reason != proto.RefusedUnread {
			n++
		}
	}
	return n
}

// failureRetryAcked runs in the transaction that stores a node's answer to a command. A refused retry prompt never
// reached the run, so it is taken off the episode's count. While the run is still stopped at the same turn it is sent
// again after the usual time, up to failureRefusedMax refusals; after that nothing more is sent and the deadline loop
// tells control (UncontinuedRunsDue).
func (svc *Service) failureRetryAcked(ctx context.Context, tx *store.Tx, cmd db.NodeCommand, a proto.Ack) error {
	if cmd.Kind != proto.CmdInput || !cmd.RunID.Valid || !strings.HasPrefix(cmd.IdempotencyKey, failureRetryKey) {
		return nil
	}
	tx.AfterCommit(svc.wakeDeadlines) // whether the run is continued depends on the answer
	if !promptRefused(a.Result, a.Reason) {
		return nil
	}
	r, err := tx.Q.GetRun(ctx, cmd.RunID.String)
	if err != nil {
		return err
	}
	refused, again := 0, false
	if strings.HasPrefix(cmd.IdempotencyKey, failureRetryPrefix(r.ID, r.Turn)) {
		prompts, err := failureRetryPrompts(ctx, tx.Q, r)
		if err != nil {
			return err
		}
		refused = refusedPrompts(prompts)
		again = refused < failureRefusedMax && TransientFailureClass(r.Failure) && !r.FailureAt.Valid
	}
	n, err := tx.Q.UndoRunFailureRetry(ctx, db.UndoRunFailureRetryParams{Now: tx.NowMicros(), Again: b2i(again), ID: r.ID, QueuedAt: cmd.CreatedAt})
	if err != nil || n == 0 {
		return err // the episode ended meanwhile: nothing to take back
	}
	if err := svc.record(ctx, tx, r.SpaceID, "run", r.ID, "updated", r.Version+1); err != nil {
		return err
	}
	_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: SwitchActor, Action: "run.failure_retry_refused", Target: audit.Target{Type: "run", ID: r.ID},
		Details: map[string]any{"space_id": r.SpaceID, "class": r.Failure, "refusal": proto.KnownRefusal(a.Reason), "refused": refused, "again": again}})
	return err
}
