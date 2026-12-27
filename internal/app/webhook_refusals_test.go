package app

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks"
)

// ADR-0129: refused requests are summed up per source; what was recorded is not recorded again, a failed record is
// retried with its count, and accepted requests are no refusals.
func TestWebhookRefusals(t *testing.T) {
	t.Parallel()
	counts := map[metrics.WebhookResult]int64{metrics.WebhookStored: 5, metrics.WebhookBadCredentials: 3}
	var records []map[metrics.WebhookResult]int64
	var fail error
	w := &webhookRefusals{
		sources: func(context.Context) ([]string, error) { return []string{"ecn_a"}, nil },
		results: func(string) map[metrics.WebhookResult]webhooks.ResultCount {
			out := map[metrics.WebhookResult]webhooks.ResultCount{}
			for r, n := range counts {
				out[r] = webhooks.ResultCount{Count: n}
			}
			return out
		},
		record: func(_ context.Context, _ string, refused map[metrics.WebhookResult]int64) error {
			if fail == nil {
				records = append(records, refused)
			}
			return fail
		},
	}
	flush := func() error { return w.flush(context.Background()) }
	if err := flush(); err != nil {
		t.Fatal(err)
	}
	if err := flush(); err != nil {
		t.Fatal(err)
	}
	counts[metrics.WebhookBadCredentials] = 7
	counts[metrics.WebhookStored] = 9
	fail = errors.New("busy")
	if err := flush(); err == nil {
		t.Fatal("no error")
	}
	counts[metrics.WebhookBusy] = 1
	fail = nil
	if err := flush(); err != nil {
		t.Fatal(err)
	}
	want := []map[metrics.WebhookResult]int64{{metrics.WebhookBadCredentials: 3}, {metrics.WebhookBadCredentials: 4, metrics.WebhookBusy: 1}}
	if len(records) != len(want) || !maps.Equal(records[0], want[0]) || !maps.Equal(records[1], want[1]) {
		t.Fatalf("records %v", records)
	}
}
