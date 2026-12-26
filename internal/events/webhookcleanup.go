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

// defaultWebhookBatch is how many rows one transaction deletes.
const defaultWebhookBatch = 1000

func (svc *Service) webhookBatchSize() int64 {
	if svc.webhookBatch > 0 {
		return svc.webhookBatch
	}
	return defaultWebhookBatch
}

// deleteInBatches runs del in transactions of its own until a batch comes out short.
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
		if n < batch {
			return total, nil
		}
	}
}

// DeleteWebhookSource deletes a source that no subscription uses, with its grants and deliveries. It disables the source
// first; if it stops half way, the source stays, disabled, and can be deleted again.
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
		return tx.Q.DeleteWebhookDeliveriesBatch(ctx, db.DeleteWebhookDeliveriesBatchParams{ConnectionID: id, Batch: batch})
	})
	if err != nil {
		return err
	}
	err = svc.s.W().TxNamed(ctx, "events.webhook_delete", func(tx *store.Tx) error {
		// A subscription created meanwhile keeps the source.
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
// little. It does nothing to a space that is not archived, and stops when the space is restored meanwhile.
func (svc *Service) DrainSpaceWebhooks(ctx context.Context, spaceID string) error {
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
		if _, err := tx.Q.DisableWebhookSourcesOfSpace(ctx, db.DisableWebhookSourcesOfSpaceParams{SpaceID: owner, Now: tx.NowMicros()}); err != nil {
			return err
		}
		if subs, err = tx.Q.ListSubscriptionIDsOfSpace(ctx, spaceID); err != nil {
			return err
		}
		sources, err = tx.Q.ListWebhookSourcesOfSpace(ctx, owner)
		return err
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
		if err := drain(func(tx *store.Tx, batch int64) (int64, error) {
			return tx.Q.DeleteWebhookTargetsBatch(ctx, db.DeleteWebhookTargetsBatchParams{SubscriptionID: sub, Batch: batch})
		}); err != nil {
			return err
		}
	}
	for _, src := range sources {
		if err := drain(func(tx *store.Tx, batch int64) (int64, error) {
			return tx.Q.DeleteWebhookDeliveriesBatch(ctx, db.DeleteWebhookDeliveriesBatchParams{ConnectionID: src.ID, Batch: batch})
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
