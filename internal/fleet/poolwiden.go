package fleet

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Pool widening (ADR-0090 amendment, 2026-11-30). A switch is decided in the report transaction that opens a run's
// limit window, and a parked wait resumes at its reset (or its pool's earliest reset, or the probe backoff when the
// reset is unknown). An account that joins the pool later (bound to the space, enabled, added to the role's pool,
// moved up the pool's order, or its hold cleared by an operator) would only be used when that time came, hours later,
// and a live run kept alive at its limit whose switch fell back for no_eligible_account would never be moved.
//
// Turning failover on, or loosening a switch guard (the headroom gate, the daily budget, the near-reset window), in a
// space's limits is such a change too (PoolChangeLimits): runs that hit a limit while failover was off have no switch
// record and no wait, only their limit.
//
// So every such change re-evaluates the space after it commits, in one transaction per space, with failover on only:
//   - A waiting limit wait of an account limit (a direct launch, its cause a usage limit or a refused account
//     (ADR-0111), not put off for a reason the pool can't fix) whose pool now has an eligible account other than the limited one (the switch's own rules:
//     bound, enabled, in the role's pool, no open hold, the headroom gate), whose reset isn't within
//     usage_limit_wait_if_reset_within and whose instance has daily switch budget left, is made due now. The wait job's claim
//     transaction re-resolves the account as it always does, so the resume runs on the new account.
//   - A live run at its account limit with no active switch of its instance is decided again exactly as its report
//     decided it (decideSwitchTx: failover, the run kind, a near reset, its session, the daily budget, the role's pool),
//     and armed only when that gives an eligible account that holds no open hold (a probe-due account, a last resort,
//     isn't a new member). A run at an idle point is parked for the switch at once; a busy one at its next idle point
//     or switchArmMax, as any armed switch.
//
// Nothing is decided when nothing changed for the run: no row is written for a run or a wait that still has no
// eligible account, so repeating a bind writes nothing. What a re-evaluation did is audited once per space
// (account.pool_widened) and control is told once (OnPoolWidenedTx), in the same transaction.

// Pool-widening causes (the audit's cause; a fixed set).
const (
	PoolChangeBindings      = "bindings"
	PoolChangeRolePool      = "role_pool"
	PoolChangeAccountEnable = "account_enabled"
	PoolChangeHoldCleared   = "hold_cleared"
	PoolChangeLimits        = "limits" // the space's limits turned failover on or loosened a switch guard
)

// PoolWidened is what one pool re-evaluation did in a space (Options.OnPoolWidenedTx).
type PoolWidened struct {
	SpaceID string
	Cause   string
	// Woken are the waits made due now; Armed the switches armed for live runs at their limit (pending, or parked when
	// the run was at an idle point).
	Woken []LimitWait
	Armed []AccountSwitch
}

// PoolChanged re-evaluates the limited runs and waits of spaces after a change that may have widened their account
// pools committed. It never fails the change: an error is logged, and the waits keep their times.
func (svc *Service) PoolChanged(ctx context.Context, cause string, spaceIDs ...string) {
	ctx = context.WithoutCancel(ctx)
	seen := map[string]bool{}
	for _, id := range spaceIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if err := svc.reevaluatePool(ctx, id, cause); err != nil {
			svc.opts.Log.Warn("re-evaluate account pool", slog.String(obs.FieldSpaceID, id), slog.String("cause", cause), obs.Err(err))
		}
	}
}

// PoolChangedForAccount is PoolChanged for every space an account is bound to.
func (svc *Service) PoolChangedForAccount(ctx context.Context, cause, accountID string) {
	ids, err := svc.s.R().ListAccountSpaceIDs(ctx, accountID)
	if err != nil {
		svc.opts.Log.Warn("list an account's spaces", obs.Err(err))
		return
	}
	svc.PoolChanged(ctx, cause, ids...)
}

// reevaluatePool is one space's re-evaluation. It reads first and writes only when a wait or a run has an eligible
// account.
func (svc *Service) reevaluatePool(ctx context.Context, spaceID, cause string) error {
	q := svc.s.R()
	if svc.opts.ResolveAccount == nil || !svc.ulSettings(ctx, q, spaceID).Failover {
		return nil
	}
	waits, err := q.ListWaitingLimitWaitsInSpace(ctx, db.ListWaitingLimitWaitsInSpaceParams{SpaceID: spaceID, ResumeAt: svc.now().UnixMicro(), Limit: limitWaitBatch})
	if err != nil {
		return err
	}
	runs, err := q.ListLimitedLiveRunsInSpace(ctx, db.ListLimitedLiveRunsInSpaceParams{SpaceID: spaceID, Limit: limitWaitBatch})
	if err != nil || len(waits)+len(runs) == 0 {
		return err
	}
	return svc.s.W().TxNamed(ctx, "fleet.pool_widened", func(tx *store.Tx) error {
		ul := svc.ulSettings(ctx, tx.Q, spaceID)
		if !ul.Failover {
			return nil
		}
		ev := PoolWidened{SpaceID: spaceID, Cause: cause}
		for _, row := range waits {
			w, err := tx.Q.GetLimitWait(ctx, row.ID)
			if err != nil {
				return err
			}
			ok, err := svc.wakeableTx(ctx, tx, w, ul)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if err := svc.deferWaitTx(ctx, tx, w, tx.Now, w.LastError); err != nil {
				return err
			}
			w.ResumeAt, w.Version, w.UpdatedAt = tx.NowMicros(), w.Version+1, tx.NowMicros()
			ev.Woken = append(ev.Woken, limitWaitFromRow(w))
		}
		for _, row := range runs {
			sw, err := svc.rearmTx(ctx, tx, row.ID, ul)
			if err != nil {
				return err
			}
			if sw != nil {
				ev.Armed = append(ev.Armed, accountSwitchFromRow(*sw))
			}
		}
		if len(ev.Woken)+len(ev.Armed) == 0 {
			return nil
		}
		woken := make([]string, 0, len(ev.Woken))
		for _, w := range ev.Woken {
			woken = append(woken, w.ID)
		}
		armed := make([]string, 0, len(ev.Armed))
		for _, sw := range ev.Armed {
			armed = append(armed, sw.ID)
		}
		if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: SwitchActor, Action: "account.pool_widened", Target: audit.Target{Type: "space", ID: spaceID},
			Details: map[string]any{"space_id": spaceID, "cause": cause, "limit_waits": woken, "account_switches": armed}}); err != nil {
			return err
		}
		if svc.opts.OnPoolWidenedTx != nil {
			if err := svc.opts.OnPoolWidenedTx(ctx, tx, ev); err != nil {
				return err
			}
		}
		tx.AfterCommit(svc.wakeDeadlines)
		return nil
	})
}

// wakeableTx reports whether a waiting wait is one a wider pool lets resume now: an account limit's wait (a usage
// limit's, or the wait of a run moving off an account that refused it (ADR-0111), not an agent restart's or a
// switch-back's) of a direct launch, not due yet, waiting for its limit (not put off
// because the node is away or the space is paused, which a pool doesn't fix), whose pool has an eligible account other
// than the limited one.
func (svc *Service) wakeableTx(ctx context.Context, tx *store.Tx, w db.LimitWait, ul UsageLimitSettings) (bool, error) {
	refused := w.Cause == WaitCauseAccountFailure // ADR-0111: moving off a refused account, at no limit
	if w.State != WaitWaiting || w.ResumeAt <= tx.NowMicros() || w.Cause != "" && !refused || w.LastError != "" && w.LastError != WaitAccountHeld {
		return false, nil
	}
	old, err := tx.Q.GetRun(ctx, w.RunID)
	if err != nil {
		return false, err
	}
	// The parked run's launch is the wait's: a gateway launch's limit is the gateway's, with no account to move from.
	scope, from, _, ok := limitScope(old, old.LimitKind)
	if !ok || old.LimitKind == "" && !refused || scope != LimitScopeAccount {
		return false, nil
	}
	// The switch's own guards (decideSwitchTx): a reset within the window is waited for, and an instance that spent its
	// daily budget isn't moved again.
	if old.LimitResetsAt.Valid && time.UnixMicro(old.LimitResetsAt.Int64).Sub(tx.Now) <= ul.WaitIfResetWithin {
		return false, nil
	}
	if spent, err := svc.switchBudgetSpentTx(ctx, tx, w.SpaceID, w.InstanceID, ul); err != nil || spent {
		return false, err
	}
	target, err := svc.freeTargetTx(ctx, tx, ul, w.SpaceID, w.Harness, w.Role, from)
	return target != "", err
}

// freeTargetTx is the eligible account a run limited on from could move to now, counting every open hold (a probe-due
// account is not a new member of the pool), or "".
func (svc *Service) freeTargetTx(ctx context.Context, tx *store.Tx, ul UsageLimitSettings, spaceID, harness, role, from string) (string, error) {
	now := tx.NowMicros()
	avoid := svc.withHeadroom(ctx, tx.Q, ul, func(id string) (bool, error) {
		if id == from {
			return true, nil
		}
		return accountHeld(ctx, tx.Q, id, now)
	})
	return svc.switchTargetAvoiding(ctx, tx, spaceID, harness, role, from, "", avoid)
}

// rearmTx arms a switch for a live run at its account limit that a wider pool lets move (see the file comment), and
// parks it at once when it is at an idle point. It returns the switch as it is left, or nil.
func (svc *Service) rearmTx(ctx context.Context, tx *store.Tx, runID string, ul UsageLimitSettings) (*db.AccountSwitch, error) {
	r, err := tx.Q.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if r.Desired != "running" || !Live(r.Observed) || r.LimitKind == "" || !parkKind(r.Kind) {
		return nil, nil
	}
	if _, err := tx.Q.GetActiveAccountSwitch(ctx, db.GetActiveAccountSwitchParams{SpaceID: r.SpaceID, InstanceID: r.InstanceID}); err == nil {
		return nil, nil // armed, parked or resuming already: it goes on as it is
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	lim := storedLimit(r)
	d, err := svc.decideSwitchTx(ctx, tx, r, lim, ul)
	if err != nil || !d.decided || d.target == "" {
		return nil, err
	}
	if held, err := accountHeld(ctx, tx.Q, d.target, tx.NowMicros()); err != nil || held {
		return nil, err
	}
	sw, err := svc.insertSwitchTx(ctx, tx, r, lim, SwitchCauseUsageLimit, d.from, d.target, SwitchPending, "")
	if err != nil {
		return nil, err
	}
	if idleStatus(r.Status) {
		if err := svc.parkSwitchedTx(ctx, tx, r, sw, "pool_widened"); err != nil {
			return nil, err
		}
		if sw, err = tx.Q.GetAccountSwitch(ctx, sw.ID); err != nil {
			return nil, err
		}
	}
	if !switchActive(sw.State) {
		return nil, nil
	}
	return &sw, nil
}

// clearedAccounts are the accounts of account-scoped holds, once each.
func clearedAccounts(hs []ClearedHold) []string {
	var out []string
	for _, h := range hs {
		if h.Scope == LimitScopeAccount && h.AccountID != "" && !slices.Contains(out, h.AccountID) {
			out = append(out, h.AccountID)
		}
	}
	return out
}
