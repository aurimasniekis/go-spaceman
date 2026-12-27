package events

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Housekeeping of the webhook intake (ADR-0129, GL-T9). Budgets and the 7 days that bound what waits are applied at the
// intake and by the manager's rounds; this deletes what is left behind.

// webhookLimits bound what is kept of events that nobody waits for.
type webhookLimits struct {
	// rowAge is how long a message's row, with its ID, is kept from receipt.
	rowAge time.Duration
	// rows bounds the rows without a body of one source. Over it the oldest go, so a source that busy forgets the IDs of
	// its messages before rowAge.
	rows int64
	// projects bounds the projects of one source whose last event time is kept. Over it the oldest go.
	projects int64
	// The quarantine of webhook subscriptions.
	quarantineAge               time.Duration
	quarantinePerSubscription   int
	quarantineSubscriptionBytes int64
	quarantinePerSpace          int
	quarantineSpaceBytes        int64
}

func defaultWebhookLimits() webhookLimits {
	return webhookLimits{rowAge: 30 * 24 * time.Hour, rows: 100_000, projects: 5000, quarantineAge: 30 * 24 * time.Hour,
		quarantinePerSubscription: 100, quarantineSubscriptionBytes: 16 << 20, quarantinePerSpace: 1000, quarantineSpaceBytes: 64 << 20}
}

const (
	// webhookCandidates is how many candidates are read at once, off the writer.
	webhookCandidates = 5000
	// webhookRowBatch and webhookTargetBatch are what one transaction deletes at most.
	webhookRowBatch    = 250
	webhookTargetBatch = 1000
	// webhookTotalsInterval is how often the running totals are checked: it reads every delivery.
	webhookTotalsInterval = 24 * time.Hour
	// webhookRecent is how long a row without a subscription is not preferred for deletion.
	webhookRecent = 24 * time.Hour
	// WebhookSilentAfter is when a source that used to send counts as silent.
	WebhookSilentAfter = 7 * 24 * time.Hour
)

// WebhookCleanup is what one housekeeping run deleted and repaired.
type WebhookCleanup struct {
	Secrets, Bodies, Rows, RowsOverLimit, Quarantine int64
	// Repaired counts the running totals that were wrong.
	Repaired int
}

// CleanWebhooks drops expired secrets, the bodies nobody waits for, the rows past their retention or over a source's
// limit and old quarantine entries, and once a day checks the running totals. Every transaction is small, and each step
// runs also when an earlier one failed. Central calls it at start and hourly.
func (svc *Service) CleanWebhooks(ctx context.Context) (out WebhookCleanup, err error) {
	var errs []error
	step := func(n *int64, kind metrics.WebhookCleaned, clean func(context.Context) (int64, error)) {
		var e error
		*n, e = clean(ctx)
		errs = append(errs, e)
		svc.o.Metrics.WebhookCleanup(kind, *n)
	}
	step(&out.Secrets, metrics.WebhookCleanedSecrets, svc.dropExpiredWebhookSecrets)
	// Before the rows: a row keeps its body until nobody waits for it, and only a row without one is deleted.
	step(&out.Bodies, metrics.WebhookCleanedBodies, svc.cleanWebhookBodies)
	step(&out.Rows, metrics.WebhookCleanedRows, svc.cleanOldWebhookRows)
	step(&out.RowsOverLimit, metrics.WebhookCleanedOverLimit, svc.trimWebhookRows)
	step(&out.Quarantine, metrics.WebhookCleanedQuarantine, svc.cleanWebhookQuarantine)
	if now := svc.o.Clock.Now(); svc.webhookTotalsDue(now) {
		n, e := svc.repairWebhookTotals(ctx)
		out.Repaired, errs = n, append(errs, e)
		if e == nil {
			svc.webhookTotalsChecked(now)
		}
	}
	return out, errors.Join(errs...)
}

func (svc *Service) dropExpiredWebhookSecrets(ctx context.Context) (n int64, err error) {
	err = svc.s.W().TxNamed(ctx, "events.webhook_secrets_expire", func(tx *store.Tx) (err error) {
		n, err = tx.Q.DropExpiredWebhookSecrets(ctx, tx.NowMicros())
		return err
	})
	return n, err
}

// cleanWebhookBodies clears the bodies that no target waits for.
func (svc *Service) cleanWebhookBodies(ctx context.Context) (total int64, err error) {
	for ctx.Err() == nil {
		rows, err := svc.s.R().ListOrphanedWebhookBodies(ctx, webhookCandidates)
		if err != nil {
			return total, err
		}
		left := make([]db.ListWaitingWebhookTargetsRow, len(rows))
		for i, r := range rows {
			left[i] = db.ListWaitingWebhookTargetsRow{DeliveryID: r.ID, BodyBytes: r.BodyBytes}
		}
		if err := svc.clearWebhookBodies(ctx, left); err != nil {
			return total, err
		}
		total += int64(len(rows))
		if len(rows) < webhookCandidates {
			return total, nil
		}
	}
	return total, ctx.Err()
}

// deleteWebhookRows deletes the messages that still have no body and nobody waiting, their ended targets first.
func (svc *Service) deleteWebhookRows(ctx context.Context, ids []string) (total int64, err error) {
	for chunk := range slices.Chunk(ids, webhookRowBatch) {
		list := mustJSON(chunk)
		for more := true; more; {
			if err := svc.s.W().TxNamed(ctx, "events.webhook_clean_targets", func(tx *store.Tx) error {
				targets, err := tx.Q.ListEndedWebhookTargets(ctx, db.ListEndedWebhookTargetsParams{DeliveryIds: list, Batch: webhookTargetBatch})
				if err != nil {
					return err
				}
				more = len(targets) == webhookTargetBatch
				for _, t := range targets {
					if _, err := tx.Q.DeleteWebhookTarget(ctx, db.DeleteWebhookTargetParams(t)); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return total, err
			}
		}
		var n int64
		if err := svc.s.W().TxNamed(ctx, "events.webhook_clean_rows", func(tx *store.Tx) (err error) {
			n, err = tx.Q.DeleteWebhookDeliveriesByID(ctx, list)
			return err
		}); err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func (svc *Service) cleanOldWebhookRows(ctx context.Context) (total int64, err error) {
	cutoff := svc.o.Clock.Now().Add(-svc.webhookLimits.rowAge).UnixMicro()
	// What a space is told about its source's last event goes with the messages it was taken from.
	if err := svc.cleanOldWebhookProjects(ctx, cutoff); err != nil {
		return 0, err
	}
	for ctx.Err() == nil {
		ids, err := svc.s.R().ListOldWebhookDeliveries(ctx, db.ListOldWebhookDeliveriesParams{Cutoff: cutoff, Batch: webhookCandidates})
		if err != nil {
			return total, err
		}
		n, err := svc.deleteWebhookRows(ctx, ids)
		total += n
		if err != nil || n == 0 || len(ids) < webhookCandidates {
			return total, err
		}
	}
	return total, ctx.Err()
}

func (svc *Service) cleanOldWebhookProjects(ctx context.Context, cutoff int64) error {
	sources, err := svc.s.R().ListWebhookSourcesWithOldProjects(ctx, cutoff)
	if err != nil {
		return err
	}
	for _, id := range sources {
		for n := int64(webhookRowBatch); n == webhookRowBatch; {
			if err := svc.s.W().TxNamed(ctx, "events.webhook_clean_projects", func(tx *store.Tx) (err error) {
				n, err = tx.Q.DeleteOldWebhookProjectEvents(ctx, db.DeleteOldWebhookProjectEventsParams{ConnectionID: id, Cutoff: cutoff, Batch: webhookRowBatch})
				return err
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// trimWebhookRows brings each source back within its limit of rows without a body: those no subscription had and that
// are older than a day first, then the oldest.
func (svc *Service) trimWebhookRows(ctx context.Context) (total int64, err error) {
	limit := svc.webhookLimits.rows
	over, err := svc.s.R().ListWebhookSourcesOverRowLimit(ctx, limit)
	if err != nil {
		return 0, err
	}
	recent := svc.o.Clock.Now().Add(-webhookRecent).UnixMicro()
	for _, src := range over {
		excess := src.Bodyless - limit
		for _, list := range []func(batch int64) ([]string, error){
			func(batch int64) ([]string, error) {
				return svc.s.R().ListUntargetedWebhookDeliveries(ctx, db.ListUntargetedWebhookDeliveriesParams{ConnectionID: src.ConnectionID, Before: recent, Batch: batch})
			},
			func(batch int64) ([]string, error) {
				return svc.s.R().ListBodylessWebhookDeliveries(ctx, db.ListBodylessWebhookDeliveriesParams{ConnectionID: src.ConnectionID, Batch: batch})
			},
		} {
			for excess > 0 && ctx.Err() == nil {
				ids, err := list(min(excess, webhookCandidates))
				if err != nil {
					return total, err
				}
				n, err := svc.deleteWebhookRows(ctx, ids)
				total, excess = total+n, excess-n
				if err != nil {
					return total, err
				}
				if n == 0 {
					break
				}
			}
		}
	}
	return total, ctx.Err()
}

// quarantineEntrySize is an entry to delete and what deleting it costs: a payload can be 1 MiB.
type quarantineEntrySize struct {
	id    string
	bytes int64
}

// quarantineChunk returns the IDs one transaction deletes: at most webhookRowBatch, and fewer when their payloads reach
// the byte limit, but always one.
func (svc *Service) quarantineChunk(entries []quarantineEntrySize) []string {
	var ids []string
	var size int64
	for _, e := range entries {
		if len(ids) == webhookRowBatch || (len(ids) > 0 && size+e.bytes > svc.webhookBatchByteLimit()) {
			break
		}
		ids, size = append(ids, e.id), size+e.bytes
	}
	return ids
}

// deleteQuarantine deletes entries. With overLimit they go because of a limit: the events of those still open were never
// delivered, so their targets expire in the same transaction and a resend is handled again.
func (svc *Service) deleteQuarantine(ctx context.Context, entries []quarantineEntrySize, overLimit bool) (total int64, err error) {
	for len(entries) > 0 {
		ids := svc.quarantineChunk(entries)
		entries = entries[len(ids):]
		var n int64
		if err := svc.s.W().TxNamed(ctx, "events.webhook_clean_quarantine", func(tx *store.Tx) error {
			gone, err := tx.Q.DeleteQuarantineEntries(ctx, mustJSON(ids))
			if err != nil {
				return err
			}
			n = int64(len(gone))
			if !overLimit {
				return nil
			}
			lost := map[string]int64{} // by subscription
			for _, e := range gone {
				if e.Status != "open" {
					continue
				}
				if _, err := tx.Q.ExpireDroppedWebhookTarget(ctx, db.ExpireDroppedWebhookTargetParams{DeliveryID: e.EventID,
					SubscriptionID: e.SubscriptionID, Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}}); err != nil {
					return err
				}
				if _, err := tx.Q.ClearFinishedWebhookBody(ctx, e.EventID); err != nil {
					return err
				}
				lost[e.SubscriptionID]++
			}
			tx.AfterCommit(func() {
				for sub, events := range lost {
					svc.o.Metrics.WebhookExpired(metrics.WebhookExpiredQuarantine, events)
					svc.o.Log.Warn("webhook quarantine over its limit: events dropped before delivery; resend them from GitLab",
						slog.String("subscription", sub), slog.Int64("events", events))
				}
			})
			return nil
		}); err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// trimWebhookQuarantine brings the webhook quarantine of a space within its limits: resolved entries go before open ones,
// older before newer.
func (svc *Service) trimWebhookQuarantine(ctx context.Context, spaceID string) (int64, error) {
	rows, err := svc.s.R().ListWebhookQuarantineOfSpace(ctx, spaceID)
	if err != nil {
		return 0, err
	}
	l := svc.webhookLimits
	type used struct {
		n     int
		bytes int64
	}
	var space used
	subs := map[string]used{}
	var over []quarantineEntrySize
	for _, r := range rows {
		s := subs[r.SubscriptionID]
		if s.n >= l.quarantinePerSubscription || s.bytes+r.Bytes > l.quarantineSubscriptionBytes ||
			space.n >= l.quarantinePerSpace || space.bytes+r.Bytes > l.quarantineSpaceBytes {
			over = append(over, quarantineEntrySize{r.ID, r.Bytes})
			continue
		}
		subs[r.SubscriptionID] = used{s.n + 1, s.bytes + r.Bytes}
		space = used{space.n + 1, space.bytes + r.Bytes}
	}
	return svc.deleteQuarantine(ctx, over, true)
}

func (svc *Service) cleanWebhookQuarantine(ctx context.Context) (total int64, err error) {
	cutoff := svc.o.Clock.Now().Add(-svc.webhookLimits.quarantineAge).UnixMicro()
	for ctx.Err() == nil {
		rows, err := svc.s.R().ListOldWebhookQuarantine(ctx, db.ListOldWebhookQuarantineParams{Cutoff: cutoff, Batch: webhookRowBatch})
		if err != nil {
			return total, err
		}
		old := make([]quarantineEntrySize, len(rows))
		for i, r := range rows {
			old[i] = quarantineEntrySize{r.ID, r.Bytes}
		}
		n, err := svc.deleteQuarantine(ctx, old, false)
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 || len(rows) < webhookRowBatch {
			break
		}
	}
	// The limits are applied when an entry is made; this covers a stop in between.
	spaces, err := svc.s.R().ListWebhookQuarantineSpaces(ctx)
	if err != nil {
		return total, err
	}
	for _, id := range spaces {
		n, err := svc.trimWebhookQuarantine(ctx, id)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, ctx.Err()
}

func (svc *Service) webhookTotalsDue(now time.Time) bool {
	svc.totalsMu.Lock()
	defer svc.totalsMu.Unlock()
	return svc.totalsCheckedAt.IsZero() || now.Sub(svc.totalsCheckedAt) >= webhookTotalsInterval
}

func (svc *Service) webhookTotalsChecked(now time.Time) {
	svc.totalsMu.Lock()
	defer svc.totalsMu.Unlock()
	svc.totalsCheckedAt = now
}

// repairWebhookTotals recomputes the running totals that CheckWebhookTotals reports wrong, and logs each.
func (svc *Service) repairWebhookTotals(ctx context.Context) (int, error) {
	diffs, err := svc.CheckWebhookTotals(ctx)
	if err != nil {
		return 0, err
	}
	for i, d := range diffs {
		if err := svc.s.W().TxNamed(ctx, "events.webhook_repair_total", func(tx *store.Tx) error {
			if d.Total == WebhookTotalStoredBytes {
				return tx.Q.RebuildWebhookStoredBytes(ctx, d.ID)
			}
			if err := tx.Q.DeleteWebhookBacklog(ctx, d.ID); err != nil {
				return err
			}
			return tx.Q.RebuildWebhookBacklog(ctx, d.ID)
		}); err != nil {
			return i, err
		}
		svc.o.Metrics.WebhookTotalRepaired(metrics.WebhookTotal(d.Total))
		svc.o.Log.Warn("repaired a webhook running total", slog.String("total", d.Total), slog.String("id", d.ID),
			slog.Int64("stored_events", d.StoredEvents), slog.Int64("events", d.TrueEvents),
			slog.Int64("stored_bytes", d.StoredBytes), slog.Int64("bytes", d.TrueBytes))
	}
	return len(diffs), nil
}

// trimQuarantine keeps the quarantine within its limits after the worker made an entry.
func (w *webhookWorker) trimQuarantine(ctx context.Context) {
	svc := w.m.svc
	n, err := svc.trimWebhookQuarantine(ctx, w.spaceID)
	svc.o.Metrics.WebhookCleanup(metrics.WebhookCleanedQuarantine, n)
	if err != nil {
		w.m.log.Warn("trim the webhook quarantine", slog.String("subscription", w.subID), obs.Err(err))
	}
}

// observeWebhooks sets the gauges of the intake; oldest is when the oldest waiting event was queued (0: none).
func (svc *Service) observeWebhooks(ctx context.Context, oldest int64) {
	if svc.o.Metrics == nil {
		return
	}
	now := svc.o.Clock.Now()
	waiting, err1 := svc.s.R().GetWebhookWaiting(ctx)
	stored, err2 := svc.s.R().GetWebhookStoredBytes(ctx)
	silent, err3 := svc.s.R().CountSilentWebhookSources(ctx, now.Add(-WebhookSilentAfter).UnixMicro())
	if err := errors.Join(err1, err2, err3); err != nil {
		svc.o.Log.Warn("read the webhook intake's state", obs.Err(err))
		return
	}
	var age float64
	if oldest > 0 {
		age = max(now.Sub(fromMicros(oldest)).Seconds(), 0)
	}
	svc.o.Metrics.WebhookState(waiting, stored, silent, age)
}
