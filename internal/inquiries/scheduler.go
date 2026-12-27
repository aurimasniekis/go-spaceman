package inquiries

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

const (
	// reconcileEvery is how often Run looks at everything again, whatever it was told: a lost kick or stop costs no more.
	reconcileEvery = time.Minute
	// exitGrace is how long a run may go on after it recorded its result, before it is killed.
	exitGrace = time.Minute
	// lostFor is how long a lost run is still looked at: its node may come back and report how it really ended.
	lostFor = 24 * time.Hour
	// failedFetches is how many of an account's runs in a row can fail to fetch settings before an administrator is told.
	failedFetches = 3
	// noticePrefix is the reserved namespace of the notices' keys (human.ReservedDedup).
	noticePrefix = "inquiry-account:"
)

// Kick makes Run look now. It never waits.
func (svc *Service) Kick() {
	select {
	case svc.wake <- struct{}{}:
	default:
	}
}

// Run starts queued inquiries, takes the ends of runs into account, stops what must not be alive and ends what is overdue,
// until ctx is over. All state is in the database, so the first round after a start of central goes on where it stopped
// (SM-INQ-017).
func (svc *Service) Run(ctx context.Context) {
	for {
		t := time.NewTimer(svc.Step(context.WithoutCancel(ctx)))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-svc.wake:
		case <-t.C:
		}
		t.Stop()
	}
}

// Step does everything that is due and returns how long until something else may be.
func (svc *Service) Step(ctx context.Context) time.Duration {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	next := reconcileEvery
	due := func(t time.Time) { next = min(next, max(t.Sub(svc.clock.Now()), 0)) }
	warn := func(what string, err error, attrs ...any) {
		if err != nil {
			svc.o.Log.Warn(what, append(attrs, obs.Err(err))...)
		}
	}
	runs, err := svc.s.R().ListUnsettledInquiryRuns(ctx)
	if err != nil {
		warn("list inquiry runs", err)
		return next
	}
	// The ends come first: a run that ended in time is not overdue because central looks late.
	for _, r := range runs {
		if !fleet.Live(r.Observed) {
			warn("take the end of an inquiry run into account", svc.settle(ctx, r), slog.String("run.id", r.RunID))
		}
	}
	if _, err := svc.Expire(ctx); err != nil {
		warn("end overdue inquiries", err)
	}
	if runs, err = svc.s.R().ListUnsettledInquiryRuns(ctx); err != nil {
		warn("list inquiry runs", err)
		return next
	}
	alive := map[string]bool{} // inquiries with a run that is still alive
	stops := map[string]time.Time{}
	for _, r := range runs {
		switch {
		case !fleet.Live(r.Observed): // one that ended just now is taken into account in the next round
			continue
		case r.IsCurrent == 1 && r.RecordedAt == 0:
			continue
		case r.IsCurrent == 1:
			if end := micros(r.RecordedAt).Add(exitGrace); svc.clock.Now().Before(end) {
				due(end)
				continue
			}
		default:
			alive[r.InquiryID] = true
		}
		// One stop is on its way or being carried out for a while: another one only adds to it.
		last := svc.stops[r.RunID]
		if again := last.Add(reconcileEvery); last.IsZero() || !svc.clock.Now().Before(again) {
			last = svc.clock.Now()
			svc.stop(ctx, r.RunID)
		}
		stops[r.RunID] = last
	}
	svc.stops = stops
	queued, err := svc.s.R().ListQueuedInquiries(ctx)
	if err != nil {
		warn("list queued inquiries", err)
		return next
	}
	busy := map[string]bool{} // spaces that take no further run now
	for _, q := range queued {
		if busy[q.SpaceID] || alive[q.ID] {
			continue
		}
		err := svc.Start(ctx, q.ID, q.AccountID)
		if err != nil {
			busy[q.SpaceID] = !errors.Is(err, ErrStale)
		}
		if err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrStale) {
			warn("start an inquiry", err, slog.String("inquiry.id", q.ID))
		}
	}
	if t, err := svc.NextDeadline(ctx); err != nil {
		warn("read the next inquiry deadline", err)
	} else if !t.IsZero() {
		due(t)
	}
	return max(next, 100*time.Millisecond) // a failing round is not repeated in a tight loop
}

// settle takes a run that is not alive into account: its inquiry goes on, and its account is blocked when the settings check
// asks for it, also when the inquiry had moved on before (ADR-0130, point 5). It can be repeated, so a central that dies in
// between does it again.
func (svc *Service) settle(ctx context.Context, r db.ListUnsettledInquiryRunsRow) error {
	end := RunEnd{State: r.Observed, Error: r.Error, Settings: r.InquirySettings, Fetched: r.FetchedAt > 0}
	if r.ExitCode.Valid {
		c := int(r.ExitCode.Int64)
		end.ExitCode = &c
	}
	outcome, block := end.Outcome()
	refused := r.LimitKind != "" || fleet.AccountFailureClass(r.Failure) || r.Failure == "verification_required"
	switch {
	case block != "":
	case outcome == RunCompleted && r.RecordedAt > 0:
		// What was confirmed is this version. Another one ran because the node changed in between.
		c, err := svc.s.R().GetInquiryAccount(ctx, r.SpaceID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if c.HarnessVersion != r.HarnessVersion {
			outcome = RunNotCounted
		}
	case refused:
		outcome = RunNoAccount
	}
	if r.IsCurrent == 1 {
		if err := svc.Finish(ctx, Ref{InquiryID: r.InquiryID, RunID: r.RunID}, outcome); err != nil && !errors.Is(err, ErrStale) {
			return err
		}
	}
	if block != "" {
		if err := svc.BlockAccount(ctx, system, r.AccountID, block); err != nil {
			return err
		}
	}
	if r.Observed == proto.RunLost && r.InquirySettings == "" && svc.clock.Now().Before(micros(r.StartedAt).Add(lostFor)) {
		return nil
	}
	return svc.s.W().TxNamed(ctx, "inquiries.settle", func(tx *store.Tx) error {
		n, err := tx.Q.SettleInquiryRun(ctx, db.SettleInquiryRunParams{Now: tx.NowMicros(), Settings: r.InquirySettings, RunID: r.RunID})
		if err != nil || n == 0 {
			return err
		}
		if block != "" {
			return svc.notify(ctx, tx, r, "blocked", "An account was blocked for inquiries",
				"The log of an inquiry run shows settings of the account's organisation, or doesn't say that there are none. Such settings can change "+
					"what a run may do, so SpaceMan uses the account for no more inquiries, in any space.\n\nAn installation administrator has to look "+
					"at the organisation's settings and then unblock the account. Its normal work goes on.")
		}
		if r.InquirySettings != proto.InquirySettingsFetchFailed {
			return nil
		}
		last, err := tx.Q.ListLastInquiryRunSettings(ctx, db.ListLastInquiryRunSettingsParams{AccountID: r.AccountID, Limit: failedFetches})
		if err != nil || len(last) < failedFetches {
			return err
		}
		for _, s := range last {
			if s != proto.InquirySettingsFetchFailed {
				return nil
			}
		}
		return svc.notify(ctx, tx, r, "fetch-failed", "Inquiries can't check their account's settings",
			fmt.Sprintf("The last %d inquiry runs on an account could not fetch the settings of its organisation, so they didn't count. The account is not "+
				"blocked, and inquiries are still tried.\n\nAn installation administrator should look at the connection between the node and the provider.", failedFetches))
	})
}

// notify leaves a notice for the people of the run's space, once a day for each account and problem. It names the account by
// ID only and nothing of the inquiry. It is delivered as the notices of accounts at their usage limit are.
func (svc *Service) notify(ctx context.Context, tx *store.Tx, r db.ListUnsettledInquiryRunsRow, what, title, body string) error {
	day := tx.Now.UTC().Truncate(24 * time.Hour)
	if err := tx.Q.InsertPoolExhaustedNotice(ctx, db.InsertPoolExhaustedNoticeParams{SpaceID: r.SpaceID,
		DedupKey: noticePrefix + r.AccountID + ":" + what + ":" + day.Format("20060102"), WaitID: r.RunID, Title: title,
		Body: body + "\n\nAccount: " + r.AccountID, CreatedAt: tx.NowMicros(), ExpiresAt: tx.Now.Add(24 * time.Hour).UnixMicro()}); err != nil {
		return err
	}
	if svc.o.Noticed != nil {
		tx.AfterCommit(svc.o.Noticed)
	}
	return nil
}

// busyUnless turns an error that says "not now" into ErrBusy.
func busyUnless(err error) error {
	switch apperr.CodeOf(err) {
	case apperr.CodePrecondition, apperr.CodeUnavailable:
		return apperr.Wrap(apperr.CodeConflict, ErrBusy, "%s", err)
	}
	return err
}
