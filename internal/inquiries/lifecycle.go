package inquiries

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// maxAttempts is how many runs an inquiry gets, whatever the reason.
const maxAttempts = 2

// maxAnswer is the longest answer, in characters.
const maxAnswer = 8000

var system = audit.Actor{Type: audit.ActorSystem, ID: "inquiries"}

// Ref names one run of an inquiry. What an earlier run says changes nothing.
type Ref struct {
	InquiryID string
	RunID     string
}

// Result is what a run records: an answer with its evidence, or a reason to decline.
type Result struct {
	Answer   string
	Evidence []Evidence
	Decline  string
}

// Outcome is how a run ended, as far as the node and its log tell.
type Outcome int

// Outcomes.
const (
	// RunCompleted: the process exited and the settings check passed. Only then does a recorded result count.
	RunCompleted Outcome = iota + 1
	// RunNotCounted: the settings could not be fetched; the run doesn't count and is tried once more.
	RunNotCounted
	// RunNotVerified: the settings check did not pass.
	RunNotVerified
	// RunNoSource: a repository could not be fetched.
	RunNoSource
	// RunNoAccount: the account is refused or limited.
	RunNoAccount
	// RunDied: the run could not start, died or was killed.
	RunDied
)

// tokensUsed is what the space's inquiry runs of the last 24 hours reported. It comes late, after a run, so the allowance can
// be passed by what runs then (SM-INQ-017).
func tokensUsed(ctx context.Context, tx *store.Tx, spaceID string) (int64, error) {
	return limits.InquiryTokens(ctx, tx.Q, spaceID, tx.Now.Add(-24*time.Hour))
}

func stale() error { return apperr.Wrap(apperr.CodeConflict, ErrStale, "inquiry") }

// usableAccount reports whether an account exists, is enabled and is not blocked for inquiries.
func usableAccount(ctx context.Context, tx *store.Tx, id string) (bool, error) {
	n, err := tx.Q.CountUsableInquiryAccount(ctx, id)
	return n > 0, err
}

// allowed reports whether the space, its settings and the account still allow an unfinished inquiry.
func allowed(ctx context.Context, tx *store.Tx, r db.Inquiry) (Settings, bool, error) {
	set, err := settingsOf(ctx, tx.Q, r.SpaceID)
	if err != nil {
		return set, false, err
	}
	sp, err := tx.Q.GetSpace(ctx, r.SpaceID)
	if err != nil {
		return set, false, err
	}
	if !set.Enabled || sp.State == "archived" || Level(r.Level).rank() > set.MaxLevel.rank() {
		return set, false, nil
	}
	if r.AccountID == "" {
		return set, true, nil
	}
	ok, err := usableAccount(ctx, tx, r.AccountID)
	return set, ok, err
}

// end makes an unfinished inquiry final. A running one has its run stopped after the commit, and a held one has its
// review closed, unless the caller is the review's own decision (closeReview is then skipped by ReleaseTx).
func (svc *Service) end(ctx context.Context, tx *store.Tx, actor audit.Actor, r *db.Inquiry, state State, decline, failure string) error {
	was := State(r.State)
	if was == AwaitingReview && r.ReviewActionID != "" && svc.o.CloseReview != nil && !decided(ctx) {
		if err := svc.o.CloseReview(ctx, tx, r.SpaceID, r.ReviewActionID); err != nil {
			return err
		}
	}
	if was == Running {
		svc.stopAfterCommit(ctx, tx, r.RunID)
	}
	r.State, r.DeclineReason, r.FailureCode = string(state), decline, failure
	r.FinishedAt, r.RunDeadlineAt = tx.NowMicros(), 0
	if err := save(ctx, tx, r); err != nil {
		return err
	}
	details := map[string]any{}
	if decline != "" {
		details["decline_reason"] = decline
	}
	if failure != "" {
		details["failure_code"] = failure
	}
	return svc.record(ctx, tx, actor, "inquiry."+string(state), *r, details)
}

func (svc *Service) fail(ctx context.Context, tx *store.Tx, actor audit.Actor, r *db.Inquiry, code string) error {
	return svc.end(ctx, tx, actor, r, Failed, "", code)
}

type decidedKey struct{}

// decided marks a context as inside the review's own decision: its human action is being finalized already.
func decided(ctx context.Context) bool { return ctx.Value(decidedKey{}) != nil }

func (svc *Service) stopAfterCommit(ctx context.Context, tx *store.Tx, runID string) {
	tx.AfterCommit(svc.Kick)
	if svc.stopRun == nil || runID == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	tx.AfterCommit(func() { svc.stop(ctx, runID) })
}

func (svc *Service) stop(ctx context.Context, runID string) {
	if err := svc.stopRun(ctx, runID); err != nil {
		svc.o.Log.Warn("stop an inquiry run", slog.String("run.id", runID), obs.Err(err))
	}
}

// gate asks whether the space's inquiries may run now on the account, empty while none is chosen.
func (svc *Service) gate(ctx context.Context, tx *store.Tx, spaceID, accountID string) error {
	if svc.o.Gate == nil {
		return apperr.New(apperr.CodePrecondition, "inquiries can't be turned on: nothing confirms the account yet")
	}
	return svc.o.Gate(ctx, tx, spaceID, accountID)
}

// timeUp ends an inquiry whose time has passed. One that was still waiting while the gate refuses could not have run:
// it fails rather than expires.
func (svc *Service) timeUp(ctx context.Context, tx *store.Tx, r *db.Inquiry) error {
	if State(r.State) == Queued {
		if err := svc.gate(ctx, tx, r.SpaceID, ""); apperr.CodeOf(err) == apperr.CodePrecondition {
			return svc.fail(ctx, tx, system, r, Withdrawn)
		} else if err != nil {
			return err
		}
	}
	return svc.end(ctx, tx, system, r, Expired, "", "")
}

// retry gives a running inquiry its second run, or fails it with code.
func (svc *Service) retry(ctx context.Context, tx *store.Tx, r *db.Inquiry, code string) error {
	if r.Attempts >= maxAttempts {
		return svc.fail(ctx, tx, system, r, code)
	}
	svc.stopAfterCommit(ctx, tx, r.RunID)
	r.State, r.RunID, r.AccountID, r.RunDeadlineAt = string(Queued), "", "", 0
	r.ResultKind, r.ResultDecline, r.Answer, r.EvidenceJson = "", "", "", "[]"
	if err := save(ctx, tx, r); err != nil {
		return err
	}
	return svc.record(ctx, tx, system, "inquiry.requeued", *r, map[string]any{"after": code})
}

// Start gives a queued inquiry a run on account and launches it. ErrBusy leaves it queued: the space is paused, the
// gate refuses, a running limit is reached or the account can't serve it. ErrStale says it is not queued any more.
func (svc *Service) Start(ctx context.Context, id, accountID string) error {
	if svc.o.Launcher == nil {
		return apperr.New(apperr.CodeUnavailable, "inquiries can't be run yet")
	}
	busy := func(why string) error { return apperr.Wrap(apperr.CodeConflict, ErrBusy, "%s", why) }
	var l Launch
	ended := false
	err := svc.s.W().TxNamed(ctx, "inquiries.start", func(tx *store.Tx) error {
		ended = false
		r, err := load(ctx, tx, id)
		if err != nil {
			return err
		}
		if State(r.State) != Queued {
			return stale()
		}
		if tx.NowMicros() >= r.ExpiresAt {
			ended = true
			return svc.timeUp(ctx, tx, &r)
		}
		set, ok, err := allowed(ctx, tx, r)
		if err != nil {
			return err
		}
		if !ok {
			ended = true
			return svc.fail(ctx, tx, system, &r, Withdrawn)
		}
		sp, err := tx.Q.GetSpace(ctx, r.SpaceID)
		if err != nil {
			return err
		}
		if sp.State != "active" {
			return busy("the space is paused")
		}
		if err := svc.gate(ctx, tx, r.SpaceID, accountID); apperr.CodeOf(err) == apperr.CodePrecondition {
			return busy("the account is not confirmed for inquiries")
		} else if err != nil {
			return err
		}
		if ok, err := usableAccount(ctx, tx, accountID); err != nil {
			return err
		} else if !ok {
			return busy("the account can't serve inquiries")
		}
		if err := svc.o.Launcher.Ready(ctx, tx, r.SpaceID, accountID); err != nil {
			return busyUnless(err)
		}
		if used, err := tokensUsed(ctx, tx, r.SpaceID); err != nil {
			return err
		} else if used >= set.Limits.DailyTokens {
			return busy("the space's inquiries have used their tokens for the day")
		}
		if n, err := tx.Q.CountRunningInquiries(ctx, r.SpaceID); err != nil {
			return err
		} else if n >= set.Limits.Running {
			return busy("the space runs as many inquiries as it may")
		}
		if n, err := tx.Q.CountRunningInquiriesOnNode(ctx, sp.NodeID); err != nil {
			return err
		} else if n >= runningPerNode {
			return busy("the node runs as many inquiries as it may")
		}
		r.State, r.RunID, r.AccountID = string(Running), ids.New(ids.Run), accountID
		r.Attempts++
		r.RunDeadlineAt = tx.Now.Add(time.Duration(set.Limits.RunMinutes) * time.Minute).UnixMicro()
		if err := tx.Q.InsertInquiryRun(ctx, db.InsertInquiryRunParams{RunID: r.RunID, InquiryID: r.ID, Attempt: r.Attempts,
			AccountID: accountID, StartedAt: tx.NowMicros()}); err != nil {
			return err
		}
		if err := save(ctx, tx, &r); err != nil {
			return err
		}
		l = Launch{RunID: r.RunID, InquiryID: r.ID, SpaceID: r.SpaceID, AccountID: accountID, Model: set.Model, Attempt: int(r.Attempts)}
		return svc.record(ctx, tx, system, "inquiry.started", r, map[string]any{"attempt": r.Attempts})
	})
	if err != nil {
		return err
	}
	if ended {
		return stale()
	}
	if err := svc.o.Launcher.Launch(ctx, l); err != nil {
		ferr := svc.Finish(context.WithoutCancel(ctx), Ref{InquiryID: l.InquiryID, RunID: l.RunID}, RunDied)
		if errors.Is(ferr, ErrStale) {
			// It ended during the launch, when there may have been nothing yet to stop: an error doesn't say that the
			// node did not start the run.
			svc.stop(context.WithoutCancel(ctx), l.RunID)
			ferr = nil
		}
		return errors.Join(err, ferr)
	}
	// It may have ended while the run was being launched, when there was nothing yet to stop.
	r, err := svc.s.R().GetInquiry(context.WithoutCancel(ctx), l.InquiryID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (State(r.State) != Running || r.RunID != l.RunID)) {
		svc.stop(context.WithoutCancel(ctx), l.RunID)
		return nil
	}
	return err
}

func (r Result) validate() error {
	var v apperr.Validation
	switch {
	case r.Decline != "":
		if r.Answer != "" || len(r.Evidence) > 0 {
			v.Add("decline_reason", "comes without an answer")
		}
		switch r.Decline {
		case OutOfScope, NotFound, NotAllowed, Unclear:
		default:
			v.Add("decline_reason", "is not a reason")
		}
	case r.Answer == "" || !utf8.ValidString(r.Answer) || utf8.RuneCountInString(r.Answer) > maxAnswer:
		v.Add("answer", "is required, at most %d characters", maxAnswer)
	}
	return v.Err()
}

// current loads the inquiry of a run that still has a say: the current one, in time.
func current(ctx context.Context, tx *store.Tx, ref Ref) (db.Inquiry, error) {
	r, err := load(ctx, tx, ref.InquiryID)
	if err != nil {
		return r, err
	}
	now := tx.NowMicros()
	if State(r.State) != Running || r.RunID != ref.RunID || now >= r.ExpiresAt || now >= r.RunDeadlineAt {
		return r, stale()
	}
	return r, nil
}

// RecordFetch keeps that the running run was given its question (inquiry_get). Without it the run's result is refused.
// ErrStale says the run has no say any more, and then it must not be given the question.
func (svc *Service) RecordFetch(ctx context.Context, ref Ref) error {
	return svc.s.W().TxNamed(ctx, "inquiries.fetch", func(tx *store.Tx) error {
		if _, err := current(ctx, tx, ref); err != nil {
			return err
		}
		return tx.Q.MarkInquiryRunFetched(ctx, db.MarkInquiryRunFetchedParams{Now: tx.NowMicros(), RunID: ref.RunID, InquiryID: ref.InquiryID})
	})
}

// Record keeps what the running run said, to be released once the run is over. The first record of a run is final; a
// later one changes nothing and is told the same. ErrNotFetched refuses a run that was not given the question, and
// ErrStale says the run has no say any more.
func (svc *Service) Record(ctx context.Context, ref Ref, res Result) error {
	if err := res.validate(); err != nil {
		return err
	}
	return svc.s.W().TxNamed(ctx, "inquiries.record", func(tx *store.Tx) error {
		r, err := current(ctx, tx, ref)
		if err != nil {
			return err
		}
		return recordTx(ctx, tx, r, res)
	})
}

// recordTx keeps a valid result of r's current run.
func recordTx(ctx context.Context, tx *store.Tx, r db.Inquiry, res Result) error {
	if r.ResultKind != "" {
		return nil
	}
	if n, err := tx.Q.CountFetchedInquiryRun(ctx, db.CountFetchedInquiryRunParams{RunID: r.RunID, InquiryID: r.ID}); err != nil {
		return err
	} else if n == 0 {
		return apperr.Wrap(apperr.CodePrecondition, ErrNotFetched, "call inquiry_get first")
	}
	if err := tx.Q.MarkInquiryRunRecorded(ctx, db.MarkInquiryRunRecordedParams{Now: tx.NowMicros(), RunID: r.RunID}); err != nil {
		return err
	}
	// The run may still end by itself, and then be stopped, before its time is up: what it said would be lost otherwise.
	r.RunDeadlineAt = max(r.RunDeadlineAt, tx.Now.Add(2*exitGrace).UnixMicro())
	if res.Decline != "" {
		r.ResultKind, r.ResultDecline = "decline", res.Decline
		return save(ctx, tx, &r)
	}
	if res.Evidence == nil {
		res.Evidence = []Evidence{}
	}
	ev, err := json.Marshal(res.Evidence)
	if err != nil {
		return err
	}
	r.ResultKind, r.Answer, r.EvidenceJson = "answer", res.Answer, string(ev)
	return save(ctx, tx, &r)
}

// Finish applies how a run ended. A recorded result counts only with Completed: it is declined, released, or held for
// a person when the scan or the space says so. State, switch, level and account are checked again here. ErrStale says
// the inquiry had moved on and nothing changed.
func (svc *Service) Finish(ctx context.Context, ref Ref, outcome Outcome) error {
	// The scan runs outside the transaction. A recorded result never changes, so what it saw is what is released; an
	// answer it did not see is held.
	hold, findings, scanned := true, "", ""
	if outcome == RunCompleted {
		r, err := svc.s.R().GetInquiry(ctx, ref.InquiryID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && State(r.State) == Running && r.RunID == ref.RunID && r.ResultKind == "answer" {
			scanned = r.Answer
			hold, findings = svc.scan(ctx, r)
		}
	}
	return svc.s.W().TxNamed(ctx, "inquiries.finish", func(tx *store.Tx) error {
		r, err := load(ctx, tx, ref.InquiryID)
		if err != nil {
			return err
		}
		if State(r.State) != Running || r.RunID != ref.RunID {
			return stale()
		}
		if tx.NowMicros() >= r.ExpiresAt {
			return svc.end(ctx, tx, system, &r, Expired, "", "")
		}
		set, ok, err := allowed(ctx, tx, r)
		if err != nil {
			return err
		}
		if !ok {
			return svc.fail(ctx, tx, system, &r, Withdrawn)
		}
		switch outcome {
		case RunCompleted:
		case RunNotCounted:
			return svc.retry(ctx, tx, &r, NotVerified)
		case RunNotVerified:
			return svc.fail(ctx, tx, system, &r, NotVerified)
		case RunNoSource:
			return svc.retry(ctx, tx, &r, SourceUnavailable)
		case RunNoAccount:
			return svc.fail(ctx, tx, system, &r, AccountUnavailable)
		case RunDied:
			return svc.retry(ctx, tx, &r, RunFailed)
		default:
			return svc.fail(ctx, tx, system, &r, InternalError)
		}
		switch r.ResultKind {
		case "decline":
			return svc.end(ctx, tx, system, &r, Declined, r.ResultDecline, "")
		case "answer":
		default:
			return svc.retry(ctx, tx, &r, RunFailed)
		}
		held := set.ReviewMode != ReviewHeld || hold || scanned != r.Answer
		r.ScanResult = findings
		if !held {
			return svc.end(ctx, tx, system, &r, Answered, "", "")
		}
		space, err := tx.Q.CountHeldInquiries(ctx, r.SpaceID)
		if err != nil {
			return err
		}
		asker, err := tx.Q.CountHeldInquiriesByAsker(ctx, db.CountHeldInquiriesByAskerParams{UserID: r.UserID, TokenID: r.TokenID})
		if err != nil {
			return err
		}
		if space >= set.Limits.Held || asker >= set.Limits.HeldToken {
			return svc.fail(ctx, tx, system, &r, ReviewFull)
		}
		r.State, r.RunDeadlineAt = string(AwaitingReview), 0
		r.ExpiresAt = tx.Now.Add(time.Duration(set.Limits.ReviewHours) * time.Hour).UnixMicro()
		if svc.o.OpenReview != nil {
			r.ReviewActionID, err = svc.o.OpenReview(ctx, tx, r.SpaceID, r.ID, micros(r.ExpiresAt))
			if apperr.CodeOf(err) == apperr.CodeRateLimited {
				// The space has as many pending human actions as it may: nobody could be asked.
				r.State = string(Running)
				return svc.fail(ctx, tx, system, &r, ReviewFull)
			} else if err != nil {
				return err
			}
		}
		if err := save(ctx, tx, &r); err != nil {
			return err
		}
		return svc.record(ctx, tx, system, "inquiry.held", r, nil)
	})
}

// scan holds in doubt: without a scanner, on its error, a panic or its timeout.
func (svc *Service) scan(ctx context.Context, r db.Inquiry) (hold bool, findings string) {
	if svc.o.Scan == nil {
		return true, "not scanned"
	}
	var ev []Evidence
	if err := json.Unmarshal([]byte(r.EvidenceJson), &ev); err != nil {
		return true, "not scanned"
	}
	ctx, cancel := context.WithTimeout(ctx, svc.o.ScanTimeout)
	defer cancel()
	type verdict struct {
		hold     bool
		findings string
		err      error
	}
	done := make(chan verdict, 1)
	go func() {
		v := verdict{hold: true, err: errors.New("the scan panicked")}
		defer func() {
			_ = recover()
			done <- v
		}()
		h, f, err := svc.o.Scan(ctx, r.SpaceID, r.Answer, ev)
		v = verdict{h, f, err}
	}()
	select {
	case v := <-done:
		if v.err != nil || ctx.Err() != nil {
			return true, "the scan failed"
		}
		return v.hold, v.findings
	case <-ctx.Done():
		return true, "the scan failed"
	}
}

// ReleaseTx applies a person's decision on a held answer, inside the transaction that records the decision: approve
// releases it, deny declines it. State, switch, level and account are checked again: an inquiry that expired or is no
// longer allowed ends instead and nothing is released. ErrStale says it was not waiting for review. The state returned
// is what the inquiry became. Who may decide is the caller's to enforce (SM-INQ-015).
func (svc *Service) ReleaseTx(ctx context.Context, tx *store.Tx, actor audit.Actor, spaceID, id string, approve bool) (State, error) {
	ctx = context.WithValue(ctx, decidedKey{}, true)
	r, err := load(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if r.SpaceID != spaceID {
		return "", errNotFound
	}
	if State(r.State) != AwaitingReview {
		return State(r.State), stale()
	}
	if tx.NowMicros() >= r.ExpiresAt {
		err = svc.end(ctx, tx, system, &r, Expired, "", "")
		return State(r.State), err
	}
	_, ok, err := allowed(ctx, tx, r)
	if err != nil {
		return "", err
	}
	switch {
	case !ok:
		err = svc.fail(ctx, tx, system, &r, Withdrawn)
	case approve:
		err = svc.end(ctx, tx, actor, &r, Answered, "", "")
	default:
		err = svc.end(ctx, tx, actor, &r, Declined, NotReleased, "")
	}
	return State(r.State), err
}

// BlockAccount keeps an account from serving inquiries until it is unblocked, and ends the running and held ones that
// used it. reason is a short code, never text from a run.
func (svc *Service) BlockAccount(ctx context.Context, actor audit.Actor, accountID, reason string) error {
	return svc.s.W().TxNamed(ctx, "inquiries.block_account", func(tx *store.Tx) error {
		if err := tx.Q.BlockInquiryAccount(ctx, db.BlockInquiryAccountParams{AccountID: accountID, Reason: reason, BlockedAt: tx.NowMicros()}); err != nil {
			return err
		}
		open, err := tx.Q.ListOpenInquiriesByAccount(ctx, accountID)
		if err != nil {
			return err
		}
		for _, r := range open {
			if err := svc.fail(ctx, tx, actor, &r, Withdrawn); err != nil {
				return err
			}
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "inquiry.account_blocked", Target: audit.Target{Type: "account", ID: accountID},
			Details: map[string]any{"reason": reason, "ended": len(open)}})
		return err
	})
}

// UnblockAccount lets an account serve inquiries again. Only an installation administrator may call it.
func (svc *Service) UnblockAccount(ctx context.Context, actor audit.Actor, accountID string) error {
	return svc.s.W().TxNamed(ctx, "inquiries.unblock_account", func(tx *store.Tx) error {
		n, err := tx.Q.UnblockInquiryAccount(ctx, accountID)
		if err != nil || n == 0 {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "inquiry.account_unblocked", Target: audit.Target{Type: "account", ID: accountID}})
		return err
	})
}
