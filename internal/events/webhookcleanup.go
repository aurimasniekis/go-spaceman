package events

import (
	"context"
	"database/sql"
	"errors"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Deleting a source or a space in one statement cascades through every stored delivery and holds the only writer for
// seconds, so the rows go first, in batches.

// What one transaction deletes at most: rows, and for deliveries also the bytes of their bodies, which can be 1 MiB each.
const (
	defaultWebhookBatch      = 1000
	defaultWebhookBatchBytes = 8 << 20
)

func (svc *Service) webhookBatchSize() int64 {
	if svc.webhookBatch > 0 {
		return svc.webhookBatch
	}
	return defaultWebhookBatch
}

func (svc *Service) webhookBatchByteLimit() int64 {
	if svc.webhookBatchBytes > 0 {
		return svc.webhookBatchBytes
	}
	return defaultWebhookBatchBytes
}

// deleteDeliveriesBatch deletes deliveries of a source: at most batch of them, and fewer when their bodies reach the byte
// limit, but always one.
func (svc *Service) deleteDeliveriesBatch(ctx context.Context, tx *store.Tx, sourceID string, batch int64) (int64, error) {
	sizes, err := tx.Q.ListWebhookDeliverySizes(ctx, db.ListWebhookDeliverySizesParams{ConnectionID: sourceID, Batch: batch})
	if err != nil {
		return 0, err
	}
	var n, bytes int64
	for _, size := range sizes {
		if n > 0 && bytes+size > svc.webhookBatchByteLimit() {
			break
		}
		n, bytes = n+1, bytes+size
	}
	if n == 0 {
		return 0, nil
	}
	return tx.Q.DeleteWebhookDeliveriesBatch(ctx, db.DeleteWebhookDeliveriesBatchParams{ConnectionID: sourceID, Batch: n})
}

// deleteInBatches runs del in transactions of its own until it deletes nothing more.
func (svc *Service) deleteInBatches(ctx context.Context, txName string, del func(tx *store.Tx, batch int64) (int64, error)) (total int64, err error) {
	for batch := svc.webhookBatchSize(); ; {
		var n int64
		if err := svc.s.W().TxNamed(ctx, txName, func(tx *store.Tx) (err error) {
			n, err = del(tx, batch)
			return err
		}); err != nil {
			return total, err
		}
		total += n
		if n == 0 {
			return total, nil
		}
	}
}

// DeleteWebhookSource deletes a source that no subscription uses, with its grants and deliveries. It disables the source
// first; if it stops half way, the source stays, disabled, and can be deleted again. Every batch checks that the source is
// still as that first step left it and unused, so a change of the source or a new subscription stops the delete; what
// earlier batches deleted stays deleted.
func (svc *Service) DeleteWebhookSource(ctx context.Context, actor audit.Actor, id string, version int64) error {
	var name, spaceID string
	err := svc.changeWebhookSource(ctx, "events.webhook_delete_start", id, version,
		func(cur db.GetWebhookSourceRow, conn *db.UpdateWebhookConnectionParams) (func(*store.Tx) error, error) {
			name, spaceID, conn.Enabled = cur.Name, cur.SpaceID.String, 0
			return func(tx *store.Tx) error {
				if err := unusedWebhookSource(ctx, tx.Q, id); err != nil {
					return err // rolls the disabling back
				}
				_, err := svc.audit.Append(ctx, tx, webhookAudit(actor, "webhook_source.delete_started", id, map[string]any{"name": name}))
				return err
			}, nil
		})
	if err != nil {
		return err
	}
	deliveries, err := svc.deleteInBatches(ctx, "events.webhook_delete_batch", func(tx *store.Tx, batch int64) (int64, error) {
		cur, err := tx.Q.GetWebhookSource(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, notFound("webhook source")
		} else if err != nil {
			return 0, err
		}
		if cur.Version != version+1 {
			return 0, errWebhookVersion(version + 1)
		}
		if err := unusedWebhookSource(ctx, tx.Q, id); err != nil {
			return 0, err
		}
		return svc.deleteDeliveriesBatch(ctx, tx, id, batch)
	})
	if err != nil {
		return err
	}
	err = svc.s.W().TxNamed(ctx, "events.webhook_delete", func(tx *store.Tx) error {
		// As in the batches: the source may have changed since the last one.
		if err := unusedWebhookSource(ctx, tx.Q, id); err != nil {
			return err
		}
		n, err := tx.Q.DeleteWebhookConnection(ctx, db.DeleteWebhookConnectionParams{ID: id, Version: version + 1})
		if err != nil {
			return err
		}
		if n == 0 {
			return errWebhookVersion(version + 1)
		}
		_, err = svc.audit.Append(ctx, tx, webhookAudit(actor, "webhook_source.deleted", id,
			map[string]any{"name": name, "space_id": spaceID, "deliveries": deliveries}))
		return err
	})
	if err == nil {
		svc.notify()
	}
	return err
}

func unusedWebhookSource(ctx context.Context, q *db.Queries, id string) error {
	n, err := q.CountSubscriptionsOfConnection(ctx, id)
	if err != nil {
		return err
	}
	if n > 0 {
		return apperr.New(apperr.CodePrecondition, "subscriptions still use this source")
	}
	return nil
}

// DrainSpaceWebhooks prepares the purge of an archived space: it disables the space's own sources and deletes, in
// batches, the targets of its subscriptions and the deliveries of its sources, so that deleting the space cascades over
// little. It does nothing to a space that is not archived, and stops when the space is restored meanwhile. Each source it
// disables is audited as the actor's, in the same transaction.
func (svc *Service) DrainSpaceWebhooks(ctx context.Context, actor audit.Actor, spaceID string) error {
	archived := func(q *db.Queries) (bool, error) {
		sp, err := q.GetSpace(ctx, spaceID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return sp.State == "archived", err
	}
	owner := sql.NullString{String: spaceID, Valid: true}
	var subs []string
	var sources []db.ListWebhookSourcesOfSpaceRow
	ok := false
	if err := svc.s.W().TxNamed(ctx, "events.webhook_drain_start", func(tx *store.Tx) (err error) {
		if ok, err = archived(tx.Q); err != nil || !ok {
			return err
		}
		if subs, err = tx.Q.ListSubscriptionIDsOfSpace(ctx, spaceID); err != nil {
			return err
		}
		if sources, err = tx.Q.ListWebhookSourcesOfSpace(ctx, owner); err != nil {
			return err
		}
		if _, err := tx.Q.DisableWebhookSourcesOfSpace(ctx, db.DisableWebhookSourcesOfSpaceParams{SpaceID: owner, Now: tx.NowMicros()}); err != nil {
			return err
		}
		// sources is as it was before the disabling: one already disabled has nothing to audit, so a rerun adds no row.
		for _, src := range sources {
			if src.Enabled != 1 {
				continue
			}
			if _, err := svc.audit.Append(ctx, tx, webhookAudit(actor, "webhook_source.disabled", src.ID,
				map[string]any{"name": src.Name, "space_id": spaceID, "reason": "space_purge"})); err != nil {
				return err
			}
		}
		return nil
	}); err != nil || !ok {
		return err
	}
	drain := func(del func(tx *store.Tx, batch int64) (int64, error)) error {
		_, err := svc.deleteInBatches(ctx, "events.webhook_drain_batch", func(tx *store.Tx, batch int64) (int64, error) {
			if ok, err := archived(tx.Q); err != nil || !ok {
				return 0, err
			}
			return del(tx, batch)
		})
		return err
	}
	// The targets first: a delivery's delete cascades to its targets.
	for _, sub := range subs {
		waiting, err := svc.s.R().ListWaitingWebhookTargets(ctx, sub)
		if err != nil {
			return err
		}
		if err := drain(func(tx *store.Tx, batch int64) (int64, error) {
			return tx.Q.DeleteWebhookTargetsBatch(ctx, db.DeleteWebhookTargetsBatchParams{SubscriptionID: sub, Batch: batch})
		}); err != nil {
			return err
		}
		// The bodies in an installation source would stay, and count, until the 30-day cleanup.
		if err := svc.clearWebhookBodies(ctx, waiting); err != nil {
			return err
		}
	}
	for _, src := range sources {
		if err := drain(func(tx *store.Tx, batch int64) (int64, error) {
			return svc.deleteDeliveriesBatch(ctx, tx, src.ID, batch)
		}); err != nil {
			return err
		}
	}
	return nil
}

// The running totals the budgets read.
const (
	WebhookTotalBacklog     = "backlog"      // per subscription: its waiting targets
	WebhookTotalStoredBytes = "stored_bytes" // per source: its stored bodies
)

// WebhookTotalDifference is a running total that does not match what it sums up.
type WebhookTotalDifference struct {
	Total string
	// ID is the subscription (backlog) or the source (stored_bytes).
	ID                       string
	StoredEvents, TrueEvents int64 // backlog only
	StoredBytes, TrueBytes   int64
}

// CheckWebhookTotals recomputes the running totals from the targets and deliveries and returns those that differ. It
// only reports: triggers keep the totals, so a difference is a bug or a lost trigger. It reads every waiting target and
// every delivery, so run it occasionally.
func (svc *Service) CheckWebhookTotals(ctx context.Context) ([]WebhookTotalDifference, error) {
	backlogs, err := svc.s.R().ListWebhookBacklogDifferences(ctx)
	if err != nil {
		return nil, err
	}
	stored, err := svc.s.R().ListWebhookStoredBytesDifferences(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]WebhookTotalDifference, 0, len(backlogs)+len(stored))
	for _, r := range backlogs {
		out = append(out, WebhookTotalDifference{Total: WebhookTotalBacklog, ID: r.SubscriptionID, StoredEvents: r.StoredEvents,
			TrueEvents: r.ActualEvents, StoredBytes: r.StoredBytes, TrueBytes: r.ActualBytes})
	}
	for _, r := range stored {
		out = append(out, WebhookTotalDifference{Total: WebhookTotalStoredBytes, ID: r.ConnectionID, StoredBytes: r.StoredBytes,
			TrueBytes: r.ActualBytes})
	}
	return out, nil
}
