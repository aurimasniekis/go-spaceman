package retention

import (
	"context"
	"errors"
	"testing"
)

// The event-wait prune hook (ADR-0123) runs in every pass; its counts are recorded and its error fails the pass without
// stopping the rest.
func TestPassPrunesEventFacts(t *testing.T) {
	f := newFx(t, 0)
	calls := 0
	f.svc.o.PruneEventFacts = func(context.Context) (int64, int64, error) { calls++; return 3, 2, nil }
	p, err := f.svc.Run(f.ctx, admin)
	must(t, err)
	if calls != 1 || p.State != StateSucceeded || p.Deleted[KindEventFacts] != 3 || p.Deleted[KindEventWaitCoverage] != 2 {
		t.Fatalf("calls %d pass %+v", calls, p)
	}
	f.svc.o.PruneEventFacts = func(context.Context) (int64, int64, error) { return 1, 0, errors.New("prune failed") }
	p, err = f.svc.Run(f.ctx, admin)
	if p == nil || p.State != StateFailed || p.Deleted[KindEventFacts] != 1 {
		t.Fatalf("a failing hook: err %v pass %+v", err, p)
	}
}
