package inquiries

import (
	"context"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

const maxDueBatch = 100

// NextDeadline is when Expire next has work (zero: never).
func (svc *Service) NextDeadline(ctx context.Context) (time.Time, error) {
	var next time.Time
	t, err := svc.s.R().NextInquiryDeadline(ctx)
	if err != nil {
		return next, err
	}
	if t > 0 {
		next = micros(t)
	}
	old, err := svc.s.R().OldestUnpurgedInquiry(ctx)
	if err != nil {
		return next, err
	}
	if old > 0 {
		if p := micros(old).Add(svc.o.TextRetention); next.IsZero() || p.Before(next) {
			next = p
		}
	}
	return next, nil
}

// Expire ends the inquiries whose time is up, kills runs that took too long and removes the text of inquiries that
// ended long enough ago. It returns how many it touched.
func (svc *Service) Expire(ctx context.Context) (int, error) {
	now := svc.clock.Now()
	due, err := svc.s.R().ListDueInquiries(ctx, db.ListDueInquiriesParams{Now: now.UnixMicro(), MaxRows: maxDueBatch})
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, d := range due {
		touched := false
		err := svc.s.W().TxNamed(ctx, "inquiries.expire", func(tx *store.Tx) error {
			touched = false
			r, err := load(ctx, tx, d.ID)
			if err != nil || !State(r.State).open() {
				return err
			}
			switch {
			case tx.NowMicros() >= r.ExpiresAt:
				touched = true
				return svc.timeUp(ctx, tx, &r)
			case State(r.State) == Running && tx.NowMicros() >= r.RunDeadlineAt:
				touched = true
				return svc.retry(ctx, tx, &r, RunFailed)
			}
			return nil
		})
		if err != nil {
			errs = append(errs, err) // one failing row never starves the others
		} else if touched {
			n++
		}
	}
	purged, err := svc.purge(ctx, now.Add(-svc.o.TextRetention))
	return n + purged, errors.Join(append(errs, err)...)
}

// purge empties the text of inquiries that ended before the time. The row, its runs and the key's digest stay, for the
// limits and so that a key is never used twice. The request's digest goes with the text.
func (svc *Service) purge(ctx context.Context, before time.Time) (int, error) {
	due, err := svc.s.R().ListPurgeableInquiries(ctx, db.ListPurgeableInquiriesParams{Before: before.UnixMicro(), MaxRows: maxDueBatch})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range due {
		if err := svc.s.W().TxNamed(ctx, "inquiries.purge", func(tx *store.Tx) error {
			if err := tx.Q.PurgeInquiryText(ctx, db.PurgeInquiryTextParams{Now: tx.NowMicros(), ID: id}); err != nil {
				return err
			}
			if err := tx.Q.DeleteInquiryReads(ctx, id); err != nil {
				return err
			}
			return tx.Q.DeleteInquiryRevisions(ctx, id)
		}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// RestoreTx applies a restore from a backup, which loses later revocations: inquiries are turned off everywhere,
// every unfinished one ends and, with closeReview, so do their reviews (SM-INQ-024).
func RestoreTx(ctx context.Context, tx *store.Tx, aw *audit.Writer, closeReview CloseReview) error {
	svc := &Service{audit: aw, o: Options{CloseReview: closeReview}}
	if _, err := tx.Q.DisableAllInquiries(ctx, db.DisableAllInquiriesParams{Now: tx.NowMicros(), By: "restore"}); err != nil {
		return err
	}
	// The confirmation is asked for again: what the backup says about the account may no longer be so.
	if err := tx.Q.DeleteInquiryAccounts(ctx); err != nil {
		return err
	}
	open, err := tx.Q.ListOpenInquiries(ctx)
	if err != nil {
		return err
	}
	for _, r := range open {
		if err := svc.fail(ctx, tx, audit.System, &r, Withdrawn); err != nil {
			return err
		}
	}
	return nil
}
