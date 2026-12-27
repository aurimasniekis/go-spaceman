package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// failureClassText says what an account-level StopFailure class means, for people and control (ADR-0111). It never
// carries the harness's error text, only the class.
func failureClassText(class string) string {
	switch class {
	case "authentication_failed":
		return "its credential was refused (for example an expired or revoked OAuth token)"
	case "oauth_org_not_allowed":
		return "its organization is not allowed to use this login"
	case "account_on_hold":
		return "the provider put the account on hold"
	case "billing_error":
		return "the provider reported a billing problem"
	}
	return "the provider refused it"
}

// failureReasonText says why a refused run was not moved.
func failureReasonText(reason string) string {
	switch reason {
	case fleet.SwitchFailoverOff:
		return "usage-limit failover is off in this space, so SpaceMan neither holds the account nor moves the run"
	case fleet.SwitchNoEligibleAccount:
		return "no other account of its pool can take it (none is bound, enabled, in the role's pool, free of holds and above the headroom gate)"
	case fleet.SwitchBudgetSpent:
		return "the instance has used its daily account-switch budget"
	case fleet.SwitchNoSession:
		return "it has no session to resume on another account"
	case fleet.SwitchRunNotMovable:
		return "runs of this kind, or in this state, are not moved"
	case fleet.SwitchNoAccount:
		return "its launch names no account"
	}
	return "it could not be moved"
}

// OnAccountFailureTx tells control, inside the report transaction, that a run was refused by its account (fleet
// OnAccountFailureTx, ADR-0111): one message per run and class, deduplicated on both. A run that is being moved is told
// once, when it continues on the new account (OnLimitWaitTx), so only a run that stays where it is is announced here.
// When the account is held and the run could not move, the space's people are told as well, once per account, class
// and day. Control's own refusal isn't announced to it.
func (sv *Supervisor) OnAccountFailureTx(ctx context.Context, tx *store.Tx, ev fleet.AccountFailureEvent) error {
	if ev.Switch != nil && ev.Switch.State == fleet.SwitchPending {
		return nil
	}
	r := ev.Run
	acct := accountName(ctx, tx, ev.AccountID)
	if ev.Held {
		if err := sv.tellAccountFailurePeopleTx(ctx, tx, ev, acct); err != nil {
			return err
		}
	}
	if r.Kind == agenttools.KindControl {
		return nil
	}
	held := fmt.Sprintf("SpaceMan put the account on hold: no run starts or resumes on it, in any space, until an operator clears the hold, "+
		"the account's secret is rotated or another run on it shows it works again; at the latest the hold ends on its own at %s.", ev.HoldEndsAt.Format(time.RFC3339))
	if !ev.Held {
		held = "The account is not held."
	}
	// A run with a wait (a drain or a restart parked it, or is about to) comes back by itself.
	next, todo := "The run stays idle where it is.", "Fix the account (or ask an operator to), then message or relaunch the run; "+
		"relaunching it on the same account fails the same way."
	w, err := tx.Q.GetLimitWaitByRun(ctx, r.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if ev.DrainParks || err == nil && (w.State == fleet.WaitWaiting || w.State == fleet.WaitResuming) {
		next = "SpaceMan restarts this run by itself, as a new run on the same instance, once nothing holds it back."
		todo = "Fix the account (or ask an operator to); don't relaunch or reassign the run."
		if ev.DrainParks {
			todo += " If the drain is lifted before the run is parked, the run stays idle: then message or relaunch it."
		}
	}
	body := fmt.Sprintf("Run %s (%s, %s) stopped because account %s was refused by the provider: %s (StopFailure %s). It was not moved to another "+
		"account: %s. %s %s%s %s", r.ID, r.Kind, r.Role, acct, failureClassText(ev.Class), ev.Class,
		failureReasonText(ev.Reason), held, next, limitTask(ctx, tx, r.ID), todo)
	_, err = sv.msgs.NotifyControlTx(ctx, tx, r.SpaceID, fmt.Sprintf("account-failure:%s:%s", r.ID, ev.Class),
		fmt.Sprintf("%s run refused by its account (%s)", r.Role, ev.Class), body)
	return err
}

// OnRunFailureTx tells control once about a run's failure class that SpaceMan won't handle itself (fleet
// OnRunFailureTx, ADR-0111): a transient API error that came back after its last retry prompt (once per episode), or a
// class that needs a person (once per run, class and turn), or a run that stays stopped at an error (once per run and
// turn, ADR-0128). Control's own run isn't told about itself: the space's operators are, once per turn (ADR-0128).
func (sv *Supervisor) OnRunFailureTx(ctx context.Context, tx *store.Tx, ev fleet.RunFailureEvent) error {
	r := ev.Run
	if r.Kind == agenttools.KindControl {
		return sv.tellControlStoppedTx(ctx, tx, ev)
	}
	var key, subject, body string
	switch ev.Why {
	case fleet.FailureRetriesExhausted:
		since, idle := "", ""
		if !ev.Since.IsZero() {
			since = fmt.Sprintf("%d", ev.Since.UnixMicro())
			idle = fmt.Sprintf(" The first failure of this episode was at %s (about %s ago).", ev.Since.Format(time.RFC3339), approxDuration(tx.Now.Sub(ev.Since)))
		}
		key = fmt.Sprintf("run-failure-retries:%s:%s:%d", r.ID, since, r.Turn)
		subject = fmt.Sprintf("%s run keeps stopping with an API error (%s)", r.Role, ev.Class)
		body = fmt.Sprintf("Run %s (%s, %s) stopped again with a temporary API error (StopFailure %s) after SpaceMan sent it %d retry prompt(s); "+
			"SpaceMan stops retrying it.%s The account is not held and the run is not moved: these errors are usually the provider's. The run "+
			"stays idle. Check the provider's status, then message the run to continue, or stop it.%s", r.ID, r.Kind, r.Role, ev.Class, ev.Retries,
			idle, limitTask(ctx, tx, r.ID))
	case fleet.FailureNeedsPerson:
		key = fmt.Sprintf("run-failure:%s:%s:%d", r.ID, ev.Class, r.Turn)
		subject = fmt.Sprintf("%s run needs a verification (%s)", r.Role, ev.Class)
		body = fmt.Sprintf("Run %s (%s, %s) stopped because the provider asks for a verification (StopFailure %s), which only a person can do. "+
			"SpaceMan does not hold the account or move the run. The run stays idle; ask an operator to complete the verification for its "+
			"account, then message the run to continue.%s", r.ID, r.Kind, r.Role, ev.Class, limitTask(ctx, tx, r.ID))
	case fleet.FailureSignIn:
		key = fleet.RunErrorKey(r.ID, r.Turn)
		subject = fmt.Sprintf("%s run stopped at a sign-in prompt and is not continued", r.Role)
		body = fmt.Sprintf("Run %s (%s, %s) stopped at its sign-in prompt (%s) at %s, and SpaceMan will not continue it: its credential was "+
			"refused and SpaceMan types nothing into a blocked run, so messages don't reach it either. Fix the credential (or ask an operator to). "+
			"A person typing in the run's terminal then continues it; otherwise restart the run or stop it.%s", r.ID, r.Kind, r.Role, failureClassLabel(ev.Class), ev.Since.Format(time.RFC3339), limitTask(ctx, tx, r.ID))
	case fleet.FailureRetryRefused, fleet.FailureRetryNoEffect, fleet.FailureRetriesOff, fleet.FailureNotRetried:
		key = fleet.RunErrorKey(r.ID, r.Turn)
		subject = fmt.Sprintf("%s run stopped at an API error and is not continued", r.Role)
		body = fmt.Sprintf("Run %s (%s, %s) stopped at an API error (%s) at %s, and SpaceMan will not continue it: %s. The run stays at its "+
			"prompt. Look at its terminal, then message the run to continue, restart it, or stop it.%s%s", r.ID, r.Kind, r.Role, failureClassLabel(ev.Class),
			ev.Since.Format(time.RFC3339), uncontinuedText(ev), uncontinuedHint(ev), limitTask(ctx, tx, r.ID))
	default:
		return nil
	}
	_, err := sv.msgs.NotifyControlTx(ctx, tx, r.SpaceID, key, subject, body)
	return err
}

// failureClassLabel names the StopFailure class of a stopped run.
func failureClassLabel(class string) string {
	if class == "" {
		return "no StopFailure class was reported"
	}
	return "StopFailure " + class
}

// tellControlStoppedTx tells the space's operators that its control run stopped and SpaceMan will not continue it
// (ADR-0128), once per turn whatever the reason.
func (sv *Supervisor) tellControlStoppedTx(ctx context.Context, tx *store.Tx, ev fleet.RunFailureEvent) error {
	r := ev.Run
	space := r.SpaceID
	if sp, err := tx.Q.GetSpace(ctx, space); err == nil {
		space = sp.Name
	}
	var why, todo string
	switch ev.Why {
	case fleet.FailureSignIn:
		why = "it waits at its sign-in prompt, where nothing is typed, because its credential was refused"
		todo = "Fix the credential. Typing in control's terminal then continues it; you can also restart control, or stop it and start it again."
	case fleet.FailureRetriesExhausted:
		why = fmt.Sprintf("the error came back after %d retry prompt(s)", ev.Retries)
	case fleet.FailureNeedsPerson:
		why = "the provider asks for a verification, which only a person can do"
	default:
		why = uncontinuedText(ev)
	}
	if todo == "" {
		todo = "Open control's terminal and continue it, restart it, or stop it and start control again." + uncontinuedHint(ev)
	}
	_, err := sv.msgs.NotifyOperatorsTx(ctx, tx, r.SpaceID, fleet.RunErrorKey(r.ID, r.Turn), "Control stopped at an API error in "+space,
		fmt.Sprintf("In %s, control run %s stopped at an API error (%s) and SpaceMan will not continue it: %s. Until control continues, the "+
			"space's work waits on it. %s", space, r.ID, failureClassLabel(ev.Class), why, todo))
	return err
}

// uncontinuedText says why SpaceMan won't continue a run that stopped at an error (ADR-0128). The refusal is one of the
// fixed texts of proto.KnownRefusal.
func uncontinuedText(ev fleet.RunFailureEvent) string {
	switch ev.Why {
	case fleet.FailureRetryRefused:
		return fmt.Sprintf("its node refused the retry prompt %d time(s) (last reason: %s)", ev.Refused, ev.Refusal)
	case fleet.FailureRetryNoEffect:
		return "a retry prompt was sent to it, but no new turn started"
	case fleet.FailureRetriesOff:
		return "retries of temporary API errors are off in this space (usage_limit_failure_retry_after_minutes is 0)"
	}
	return "this error is not one it retries"
}

// uncontinuedHint adds what a refused prompt can mean for the messages control sends next.
func uncontinuedHint(ev fleet.RunFailureEvent) string {
	if ev.Why != fleet.FailureRetryRefused || ev.Refusal != proto.RefusedBusy {
		return ""
	}
	return " A node agent older than this SpaceMan refuses all automated input to a run stopped at an error, so messages don't wake the " +
		"run either until that agent is upgraded: restart the run instead, or ask an operator to type into its terminal."
}

// accountFailureWaitTx tells control about the wait that moves a run off an account that refused it (ADR-0111): once,
// when the run continues on the new account, and when the move can't go on (no account left at the resume, the wait
// given up, the resume failed).
func (sv *Supervisor) accountFailureWaitTx(ctx context.Context, tx *store.Tx, ev fleet.LimitWaitEvent, task string) error {
	w := ev.Wait
	how := "with its session"
	if ev.Fresh {
		how = "in a fresh session (its session could not be carried over), with its original prompt"
	}
	var key, subject, body string
	switch ev.Change {
	case fleet.LimitWaitResumed:
		sw := ev.Switch
		if sw == nil {
			key, subject = "limit-wait-resumed:"+w.ID, fmt.Sprintf("%s run restarted after its account was refused", w.Role)
			body = fmt.Sprintf("Run %s (%s, %s) was stopped to move off an account that refused it; SpaceMan continued it as run %s on the same "+
				"instance, %s.%s Don't relaunch or reassign it.", w.RunID, w.RunKind, w.Role, ev.NewRunID, how, taskNow(task, ev.NewRunID))
			break
		}
		key, subject = "account-switch:"+sw.ID, fmt.Sprintf("%s run moved: its account was refused (%s)", w.Role, sw.LimitKind)
		body = fmt.Sprintf("Run %s (%s, %s) stopped because account %s was refused by the provider: %s (StopFailure %s). SpaceMan put that "+
			"account on hold and continued the run as run %s on account %s, on the same instance, %s.%s Don't relaunch or reassign it. "+
			"The account stays held until an operator clears it, its secret is rotated, or another run on it shows it works again. The switch is %s.",
			w.RunID, w.RunKind, w.Role, accountName(ctx, tx, sw.FromAccountID), failureClassText(sw.LimitKind), sw.LimitKind, ev.NewRunID,
			accountName(ctx, tx, sw.ToAccountID), how, taskNow(task, ev.NewRunID), sw.ID)
	case fleet.LimitWaitParked:
		if ev.Repark || ev.Switch != nil {
			return nil // a switch's own park is told with its resume
		}
		key, subject = "limit-wait:"+w.ID, fmt.Sprintf("%s run waiting: no account can take it", w.Role)
		body = fmt.Sprintf("Run %s (%s, %s) was stopped to move off an account that refused it, but no account of its pool can take it now. "+
			"It waits on the same instance until the refused account's hold ends or its pool gains an eligible account, and resumes then.%s",
			w.RunID, w.RunKind, w.Role, task)
	case fleet.LimitWaitReleased:
		key, subject = "limit-wait-released:"+w.ID, fmt.Sprintf("%s run given up after its account was refused", w.Role)
		body = fmt.Sprintf("Run %s (%s, %s) was stopped to move off an account that refused it and was not resumed; SpaceMan gave up on it (%s).%s",
			w.RunID, w.RunKind, w.Role, w.LastError, task)
		if ev.TaskStatus == "ready" {
			body += " The task is back in the queue, ready and unassigned: launch a worker for it."
		}
	case fleet.LimitWaitResumeFailed:
		key, subject = "limit-wait-resume-failed:"+w.ID, fmt.Sprintf("%s run's resume failed; restarted fresh", w.Role)
		body = fmt.Sprintf("Run %s (%s, %s), moved off an account that refused it, ended before it started working: resuming its session failed. "+
			"SpaceMan starts it again now in a fresh session with its original prompt, on the same instance.%s", w.RunID, w.RunKind, w.Role, task)
	default:
		return nil
	}
	_, err := sv.msgs.NotifyControlTx(ctx, tx, w.SpaceID, key, subject, body)
	return err
}

// tellAccountFailurePeopleTx records the people notice of an account that refused a run and could not be left behind,
// in the report's transaction; it is raised after the commit like the pool-exhausted notice, which it shares a table
// and a sweep with (a crash or a space at its action cap leaves it for the next sweep).
func (sv *Supervisor) tellAccountFailurePeopleTx(ctx context.Context, tx *store.Tx, ev fleet.AccountFailureEvent, acct string) error {
	space := ev.Run.SpaceID
	if sp, err := tx.Q.GetSpace(ctx, space); err == nil {
		space = sp.Name
	}
	now := tx.Now
	title := fmt.Sprintf("Account %s was refused (%s)", acct, ev.Class)
	body := fmt.Sprintf("In %s, run %s (role %s) stopped because account %s was refused by the provider: %s (StopFailure %s). SpaceMan put the "+
		"account on hold, so no run starts or resumes on it in any space, and could not move the run to another account: %s.\n\nTo fix it, "+
		"renew the account's credential (rotating its secret ends the hold), resolve the problem with the provider, or bind another account to "+
		"the role's pool. An operator can also clear the hold. If nobody does, the hold expires on its own at %s (in about %s); a run on the "+
		"account that is refused again then holds it again. You get one such notice per account, problem and day.",
		space, ev.Run.ID, ev.Run.Role, acct, failureClassText(ev.Class), ev.Class, failureReasonText(ev.Reason), ev.HoldEndsAt.Format(time.RFC3339),
		approxDuration(ev.HoldEndsAt.Sub(now)))
	key := fmt.Sprintf("account-failure:%s:%s:%s:%s", ev.Run.SpaceID, ev.AccountID, ev.Class, now.UTC().Format("20060102"))
	expires := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	if err := tx.Q.InsertPoolExhaustedNotice(ctx, db.InsertPoolExhaustedNoticeParams{SpaceID: ev.Run.SpaceID, DedupKey: key, WaitID: ev.Run.ID, Title: title,
		Body: body, CreatedAt: tx.NowMicros(), ExpiresAt: expires.UnixMicro()}); err != nil {
		return err
	}
	tx.AfterCommit(func() {
		if _, err := sv.TellPoolExhausted(context.WithoutCancel(ctx)); err != nil {
			sv.log.Info("account failure people notice left for the next sweep", slog.String(obs.FieldRunID, ev.Run.ID), obs.Err(err))
		}
	})
	return nil
}
