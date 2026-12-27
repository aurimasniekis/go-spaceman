package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks"
)

// webhookRefusalEvery is the shortest time between two audit records of one source's refused requests (ADR-0129).
const webhookRefusalEvery = time.Minute

// webhookRefusals sums up in the audit log the requests the webhook endpoint refused, at most one record a source and
// minute, however many arrive: only a known hook ID is counted, but anyone who has one can send requests.
type webhookRefusals struct {
	sources func(ctx context.Context) ([]string, error)
	results func(sourceID string) map[metrics.WebhookResult]webhooks.ResultCount
	record  func(ctx context.Context, sourceID string, refused map[metrics.WebhookResult]int64) error
	seen    map[string]map[metrics.WebhookResult]int64 // the counts already recorded
}

// refusedResult reports whether a result is a request that was not taken in.
func refusedResult(r metrics.WebhookResult) bool {
	switch r {
	case metrics.WebhookStored, metrics.WebhookRepeat, metrics.WebhookUnsupported, metrics.WebhookNoProject:
		return false
	}
	return true
}

// flush records what was refused since the last record. A source whose record fails keeps its count for the next one.
func (w *webhookRefusals) flush(ctx context.Context) error {
	ids, err := w.sources(ctx)
	if err != nil {
		return err
	}
	seen := make(map[string]map[metrics.WebhookResult]int64, len(ids))
	var failed error
	for _, id := range ids {
		now, refused := map[metrics.WebhookResult]int64{}, map[metrics.WebhookResult]int64{}
		for r, c := range w.results(id) {
			if !refusedResult(r) {
				continue
			}
			now[r] = c.Count
			if n := c.Count - w.seen[id][r]; n > 0 {
				refused[r] = n
			}
		}
		if len(refused) > 0 {
			if err := w.record(ctx, id, refused); err != nil {
				failed, seen[id] = err, w.seen[id]
				continue
			}
		}
		seen[id] = now
	}
	w.seen = seen // a deleted source is forgotten
	return failed
}

func (c *Central) newWebhookRefusals() *webhookRefusals {
	return &webhookRefusals{
		sources: func(ctx context.Context) ([]string, error) {
			l, err := c.Events.ListWebhookSources(ctx)
			ids := make([]string, 0, len(l))
			for _, s := range l {
				ids = append(ids, s.ID)
			}
			return ids, err
		},
		results: c.Webhooks.Results,
		record: func(ctx context.Context, sourceID string, refused map[metrics.WebhookResult]int64) error {
			return c.Store.W().TxNamed(ctx, "webhooks.refused", func(tx *store.Tx) error {
				_, err := c.Audit.Append(ctx, tx, audit.Event{Actor: audit.System, Action: "webhook_source.requests_refused",
					Target: audit.Target{Type: "webhook_source", ID: sourceID}, Outcome: audit.OutcomeDenied,
					Details: map[string]any{"refused": refused}})
				return err
			})
		},
	}
}

func (c *Central) auditWebhookRefusals(ctx context.Context) {
	w := c.newWebhookRefusals()
	t := time.NewTicker(webhookRefusalEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := w.flush(ctx); err != nil && ctx.Err() == nil {
				c.Log.Warn("webhooks: recording refused requests failed", slog.String("op", "webhooks.refused"), obs.Err(err))
			}
		}
	}
}
