package fleet

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Account-level StopFailure classes (ADR-0111, amending ADR-0079 and ADR-0090). Claude Code's StopFailure hook names
// why a turn stopped; the node reports the class (never text) and central stores it on the run (runs.failure). Four
// classes say the account itself is refused: authentication_failed (an expired or revoked OAuth token),
// oauth_org_not_allowed, account_on_hold and billing_error. Any run on that account fails the same way, so with failover
// on the report transaction that stores such a class
//
//   - holds the account: a usage_limits row of the class as its kind, source stop_failure, with no reset and no probe
//     time, so every launch or resume on the account is refused in every space and failover passes it over;
//   - moves the run, as a usage-limit switch does (cause account_failure): armed now, parked at its idle point with a
//     wait due at once on another eligible account of the run's pool (the role pool, RequirePoolMember, the headroom
//     gate, holds and the daily switch budget all apply), and resumed there with --resume of its session;
//   - tells control once, naming the class (OnAccountFailureTx), and the space's people as well when no account could
//     take the run.
//
// With failover off nothing is held or moved: control is told only. A gateway run is not touched: its account is the
// gateway's. The hold ends when an operator clears it, when the account's secret is rotated, when a run on the account
// that was never refused itself shows ordered evidence of a turn finished without a failure (cleanTurnEvidence: the
// account works), or at the expiry sweep's AccountFailureHoldMax; each of these re-evaluates the pools the account is in.

// SwitchCauseAccountFailure is the cause of a switch away from an account that refused the run (ADR-0111).
const SwitchCauseAccountFailure = "account_failure"

// WaitCauseAccountFailure is the cause of the wait that moves a run off an account that refused it (ADR-0111).
const WaitCauseAccountFailure = "account_failure"

// SourceStopFailure is the source of a hold a run's StopFailure class opened (ADR-0111).
const SourceStopFailure = "stop_failure"

// Reasons an account-failure switch records, besides the usage-limit ones.
const (
	// SwitchFailureCleared: the run started a new turn before its idle point, so the failure was over.
	SwitchFailureCleared = "failure_cleared"
	// SwitchFailedAtOnce: the run a switch started stopped with an account class before its first turn.
	SwitchFailedAtOnce = "failed_at_once"
	// SwitchRunNotMovable: the run is of a kind that is never parked, or it is not live and wanted.
	SwitchRunNotMovable = "run_not_movable"
)

// AccountFailureHoldMax is how long an account-failure hold lasts at most: the expiry sweep ends it then, so a
// misclassified or passing refusal never holds an account in every space for longer (ADR-0111).
const AccountFailureHoldMax = 6 * time.Hour

// ClearedBySecretRotated is cleared_by on an account-failure hold that ended because the account's secret was replaced.
const ClearedBySecretRotated = "secret_rotated"

// AccountFailureClasses are the StopFailure classes that hold the account (ADR-0111).
var AccountFailureClasses = []string{"authentication_failed", "oauth_org_not_allowed", "account_on_hold", "billing_error"}

// AccountFailureClass reports whether a StopFailure class is about the account itself.
func AccountFailureClass(class string) bool {
	switch class {
	case "authentication_failed", "oauth_org_not_allowed", "account_on_hold", "billing_error":
		return true
	}
	return false
}

// AccountFailureEvent is what one account-class failure of a run did (Options.OnAccountFailureTx).
type AccountFailureEvent struct {
	Run *Run
	// Class is the StopFailure class; AccountID the account that refused the run.
	Class     string
	AccountID string
	// Held is set when the account is on hold (failover on); HoldEndsAt is when the hold expires on its own at the latest.
	Held       bool
	HoldEndsAt time.Time
	// Switch is the switch that was decided: armed (pending; control hears about it again when the run continues on
	// the new account) or fell back. Nil when none was recorded.
	Switch *AccountSwitch
	// Reason is why the run is not moved (a Switch* reason); empty when it is.
	Reason string
	// DrainParks is set for a live run its draining node will park (drain mode park) at its next idle point or at the
	// deadline: it comes back by itself, although it has no wait yet.
	DrainParks bool
}

// switchDue reports whether an armed switch still has what armed it: the run's limit for a usage-limit switch, the
// account class for an account-failure one.
func switchDue(r db.Run, sw db.AccountSwitch) bool {
	if sw.Cause == SwitchCauseAccountFailure {
		return AccountFailureClass(r.Failure)
	}
	return r.LimitKind != ""
}

// accountFailureTx runs in the report transaction after a run's stored failure class changed from prev to next. r is
// the run with the report's session and turn. A new account class holds the account and decides a switch; a class that
// ended cancels the switch it armed. It returns what to tell of a new account class (nil: nothing): the caller tells it
// with tellAccountFailureTx once the report has parked what it parks, so the message knows whether the run comes back.
func (svc *Service) accountFailureTx(ctx context.Context, tx *store.Tx, r db.Run, prev, next string, live bool) (*AccountFailureEvent, error) {
	if !AccountFailureClass(next) {
		if !AccountFailureClass(prev) {
			return nil, nil
		}
		sw, err := tx.Q.GetPendingAccountSwitchByRun(ctx, r.ID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && sw.Cause != SwitchCauseAccountFailure {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		_, _, err = svc.moveSwitchTx(ctx, tx, sw, SwitchCancelled, SwitchFailureCleared, nil)
		return nil, err
	}
	if next == prev {
		return nil, nil
	}
	scope, account, _, ok := limitScope(r, "")
	if !ok || scope != LimitScopeAccount {
		return nil, nil // a gateway run, or a run with no account: nothing of ours refused it
	}
	// The run's own later turns are never evidence that the account works: a lost hook would make a failed turn look clean.
	if err := tx.Q.SetRunAccountRefused(ctx, r.ID); err != nil {
		return nil, err
	}
	// A run another switch started that is refused before its first turn: that switch failed.
	if sw, err := tx.Q.GetResumedAccountSwitchByNewRun(ctx, r.ID); err == nil {
		if _, _, err := svc.moveSwitchTx(ctx, tx, sw, SwitchFailed, SwitchFailedAtOnce, nil); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	r.Failure = next
	ev := AccountFailureEvent{Run: runFromRow(r), Class: next, AccountID: account}
	ul := svc.ulSettings(ctx, tx.Q, r.SpaceID)
	if !ul.Failover {
		ev.Reason = SwitchFailoverOff
		return &ev, nil
	}
	ends, err := svc.openFailureHoldTx(ctx, tx, r, account, next)
	if err != nil {
		return nil, err
	}
	ev.Held, ev.HoldEndsAt = true, ends
	sw, reason, err := svc.armFailureSwitchTx(ctx, tx, r, account, next, ul, live)
	if err != nil {
		return nil, err
	}
	if sw != nil {
		out := accountSwitchFromRow(*sw)
		ev.Switch = &out
	}
	ev.Reason = reason
	return &ev, nil
}

func (svc *Service) tellAccountFailureTx(ctx context.Context, tx *store.Tx, ev AccountFailureEvent) error {
	if svc.opts.OnAccountFailureTx == nil {
		return nil
	}
	// The class can reach central in a report that still says working: the park then comes with a later one.
	r, err := tx.Q.GetRun(ctx, ev.Run.ID)
	if err != nil {
		return err
	}
	if r.Desired == "running" && Live(r.Observed) {
		n, err := tx.Q.GetNode(ctx, r.NodeID)
		if err != nil {
			return err
		}
		if n.DrainMode == DrainPark {
			if ev.DrainParks, err = svc.drainParksTx(ctx, tx, r); err != nil {
				return err
			}
		}
	}
	return svc.opts.OnAccountFailureTx(ctx, tx, ev)
}

// openFailureHoldTx holds an account that refused run r with class, in r's space: no reset and no probe time, so only a
// clear (or the expiry sweep) ends it. A hold of the same class already open is left as it is. It returns when the
// hold expires at the latest.
func (svc *Service) openFailureHoldTx(ctx context.Context, tx *store.Tx, r db.Run, account, class string) (time.Time, error) {
	cur, err := tx.Q.GetOpenUsageLimit(ctx, db.GetOpenUsageLimitParams{SpaceID: r.SpaceID, Scope: LimitScopeAccount, AccountID: account, Kind: class})
	if err == nil {
		return holdExpiry(cur).UTC(), nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, err
	}
	now := tx.NowMicros()
	row := db.UsageLimit{ID: ids.New(ids.UsageLimit), SpaceID: r.SpaceID, Scope: LimitScopeAccount, AccountID: account, Kind: class,
		Source: SourceStopFailure, FirstRunID: r.ID, SeenAt: now, Version: 1, CreatedAt: now, UpdatedAt: now}
	if err := tx.Q.InsertUsageLimit(ctx, db.InsertUsageLimitParams{ID: row.ID, SpaceID: row.SpaceID, Scope: row.Scope, AccountID: row.AccountID,
		Kind: row.Kind, Source: row.Source, FirstRunID: row.FirstRunID, SeenAt: row.SeenAt, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}); err != nil {
		return time.Time{}, err
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: SwitchActor, Action: "usage_limit.account_failure", Target: audit.Target{Type: "usage_limit", ID: row.ID},
		Details: map[string]any{"space_id": r.SpaceID, "run_id": r.ID, "account_id": account, "class": class}}); err != nil {
		return time.Time{}, err
	}
	if _, err := svc.opts.Outbox.Enqueue(ctx, tx, outbox.Event{Payload: outbox.UsageLimitReached{UsageLimit: outboxUsageLimit(row)}, Correlation: r.ID}); err != nil {
		return time.Time{}, err
	}
	return holdExpiry(row).UTC(), svc.record(ctx, tx, row.SpaceID, "usage_limit", row.ID, "created", row.Version)
}

// armFailureSwitchTx decides and records the switch of a run an account refused: armed (pending) to the pool's next
// eligible account, or fell back with its reason. A run that can't be moved at all records nothing and returns the
// reason. The decision is ADR-0090's without the reset rule: no reset is coming, so there is nothing to wait for.
func (svc *Service) armFailureSwitchTx(ctx context.Context, tx *store.Tx, r db.Run, from, class string, ul UsageLimitSettings, live bool) (*db.AccountSwitch, string, error) {
	if !parkKind(r.Kind) || !live || r.Desired != "running" || svc.opts.ResolveAccount == nil {
		return nil, SwitchRunNotMovable, nil
	}
	reason, target := "", ""
	if _, ok, err := limitSwitchSession(ctx, tx.Q, r); err != nil {
		return nil, "", err
	} else if !ok {
		reason = SwitchNoSession
	}
	if reason == "" {
		spent, err := svc.switchBudgetSpentTx(ctx, tx, r.SpaceID, r.InstanceID, ul)
		if err != nil {
			return nil, "", err
		}
		if spent {
			reason = SwitchBudgetSpent
		}
	}
	if reason == "" {
		var err error
		if target, err = svc.switchTargetTx(ctx, tx, r.SpaceID, r.Harness, r.Role, from, ""); err != nil {
			return nil, "", err
		}
		if target == "" {
			reason = SwitchNoEligibleAccount
		}
	}
	// One active switch per instance: an older one gives way, as at a usage limit.
	if old, err := tx.Q.GetActiveAccountSwitch(ctx, db.GetActiveAccountSwitchParams{SpaceID: r.SpaceID, InstanceID: r.InstanceID}); err == nil {
		if _, _, err := svc.moveSwitchTx(ctx, tx, old, SwitchCancelled, WaitSuperseded, nil); err != nil {
			return nil, "", err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, "", err
	}
	lim := limitState{kind: class}
	if target == "" {
		sw, err := svc.insertSwitchTx(ctx, tx, r, lim, SwitchCauseAccountFailure, from, "", SwitchFellBack, reason)
		return &sw, reason, err
	}
	sw, err := svc.insertSwitchTx(ctx, tx, r, lim, SwitchCauseAccountFailure, from, target, SwitchPending, "")
	if err != nil {
		return nil, "", err
	}
	return &sw, "", nil
}

// cleanTurnSettle is how long after a turn ended the next one must start for the ended turn to count as finished
// without a failure: the StopFailure class travels over the hook bridge, separately from the runner's status, and may
// arrive after the turn's idle report. A var for tests.
var cleanTurnSettle = 30 * time.Second

// cleanTurnEvidence reports whether a report of r is ordered evidence that the run's previous turn finished without a
// StopFailure class (ADR-0111). The runner advances the turn counter at every working-to-idle transition, a failed turn
// included, so the failed turn's own idle report proves nothing: its class may still be on the way, or lost. The
// evidence is the start of the next turn instead: the stored status was at an idle point with the turn this report
// carries (no turn passed unseen), a turn ended there at least cleanTurnSettle ago, the report is a foreground
// working status, and neither the stored run nor the report carries a class or a limit. A class that arrives later than
// the settle time is attributed to the turn in progress (the node keeps it), so it can't be mistaken for a clean turn
// before it. Anything less, such as a fast idle-to-working whose idle report central never saw, is simply no evidence.
func cleanTurnEvidence(r db.Run, rep proto.RunReport, failure string, now time.Time) bool {
	return !ended(rep.State) && rep.Status == "working" && rep.StatusKind != proto.StatusKindBackground &&
		(r.Status == "idle" || r.Status == "done") && r.Turn >= 0 && uint64(r.Turn) == rep.Turn && r.TurnEndedAt.Valid &&
		!time.UnixMicro(r.TurnEndedAt.Int64).Add(cleanTurnSettle).After(now) &&
		r.Failure == "" && failure == "" && r.LimitKind == "" && (rep.Limit == nil || rep.Limit.Cleared)
}

// accountWorksTx runs in the report transaction of a run with ordered evidence that its previous turn finished without
// a failure (cleanTurnEvidence): its account works, so the account-failure holds on it end, in every space. A run that
// stored an account class itself is never such evidence (its hook may be lost the next time too). The run's own space
// names the run; another space's hold is cleared as evidence, as clearHoldsTx does. Pools are re-evaluated after the
// commit.
func (svc *Service) accountWorksTx(ctx context.Context, tx *store.Tx, r db.Run) error {
	if r.AccountRefused != 0 {
		return nil
	}
	scope, account, _, ok := limitScope(r, "")
	if !ok || scope != LimitScopeAccount {
		return nil
	}
	rows, err := tx.Q.ListOpenUsageLimitsByAccount(ctx, account)
	if err != nil {
		return err
	}
	cleared := false
	for _, u := range rows {
		if !AccountFailureClass(u.Kind) {
			continue
		}
		by, corr := ClearedByEvidence, u.ID
		if u.SpaceID == r.SpaceID {
			by, corr = "run:"+r.ID, r.ID
		}
		if err := svc.clearHoldTx(ctx, tx, u, by, corr); err != nil {
			return err
		}
		cleared = true
	}
	if cleared {
		tx.AfterCommit(func() { svc.PoolChangedForAccount(context.WithoutCancel(ctx), PoolChangeHoldCleared, account) })
	}
	return nil
}

// AccountSecretRotated ends the account-failure holds on an account whose secret was just replaced, in every space
// (ADR-0111): the refused credential is gone. Each cleared hold is audited, its space's control told, and the pools it
// is in re-evaluated.
func (svc *Service) AccountSecretRotated(ctx context.Context, accountID string) error {
	var cleared []ClearedHold
	err := svc.s.W().TxNamed(ctx, "fleet.account_failure_rotated", func(tx *store.Tx) error {
		cleared = nil
		rows, err := tx.Q.ListOpenUsageLimitsByAccount(ctx, accountID)
		if err != nil {
			return err
		}
		var limitIDs []string
		for _, u := range rows {
			if !AccountFailureClass(u.Kind) {
				continue
			}
			if err := svc.clearHoldTx(ctx, tx, u, ClearedBySecretRotated, u.ID); err != nil {
				return err
			}
			h := svc.clearedHold(ctx, tx.Q, u)
			h.By = ClearedBySecretRotated
			cleared = append(cleared, h)
			limitIDs = append(limitIDs, u.ID)
		}
		if len(limitIDs) == 0 {
			return nil
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: SwitchActor, Action: "account.failure_holds_cleared", Target: audit.Target{Type: "account", ID: accountID},
			Details: map[string]any{"why": ClearedBySecretRotated, "usage_limits": limitIDs}})
		return err
	})
	if err != nil {
		return err
	}
	svc.holdsCleared(ctx, cleared)
	return nil
}
