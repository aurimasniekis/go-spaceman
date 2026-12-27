package events

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// A worker records a delivery and ends its target in one transaction, which for a new item is the item's own.
func TestWebhookDeliveryIsOneTransaction(t *testing.T) {
	var mu sync.Mutex
	txs := map[string]int{}
	f := newWebhookFx(t, func(o *store.Options) {
		guard := o.TxObserver
		o.TxObserver = func(name string, d time.Duration, err error) {
			mu.Lock()
			txs[name]++
			mu.Unlock()
			guard(name, d, err)
		}
	})
	f.svc.o.Waits = eventwaits.New(f.s, eventwaits.Options{Audit: f.svc.audit, Changes: changefeed.New(nil)})
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	filtered, err := f.svc.CreateSubscription(f.ctx, admin, "spc_a", SubscriptionInput{Name: "f", ConnectionID: src.ID, Custom: &template.Definition{
		Subject: "evt.gitlab.own.webhook.>", Title: "GitLab", Body: "b", Filters: []template.Filter{{Path: "data.object_kind", Op: "eq", Value: "none"}}}})
	must(t, err)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	mu.Lock()
	clear(txs)
	mu.Unlock()
	stop := f.deliver()
	f.settled(a)
	f.settled(filtered)
	stop()
	mu.Lock()
	got := mustJSON(map[string]int{"item": txs["inbox.create"], "delivery": txs["events.delivery"], "settle": txs["events.webhook_settle"],
		"observe": txs["eventwaits.observe"]})
	mu.Unlock()
	// The one delivery transaction is the filtered event's, which makes no item.
	if want := mustJSON(map[string]int{"item": 1, "delivery": 1, "settle": 0, "observe": 0}); got != want {
		t.Fatalf("transactions %s, want %s", got, want)
	}
	f.wantTargets("m1", "a:done f:done")
	if o := f.outcomes("spc_a", filtered.ID); o[OutcomeFiltered] != 1 || len(o) != 1 {
		t.Fatalf("history %v", o)
	}
	if f.count("SELECT count(*) FROM webhook_deliveries WHERE body IS NOT NULL") != 0 {
		t.Fatal("the body stays although nobody waits for it")
	}
	f.wantTotals()
}

// The item, its delivery and the end of the target are made together or not at all.
func TestWebhookDeliveryFailureUndoesTheItem(t *testing.T) {
	for name, on := range map[string]string{"the history": "INSERT ON event_deliveries", "the target": "UPDATE OF state ON webhook_delivery_targets"} {
		t.Run(name, func(t *testing.T) {
			f := newWebhookFx(t)
			src := f.source("own", "spc_a")
			a := f.mustSub("spc_a", "a", src)
			f.exec("CREATE TRIGGER t_fail BEFORE " + on + " BEGIN SELECT RAISE(ABORT, 'broken'); END")
			f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
			stop := f.deliver()
			f.failedOnce(a)
			stop()
			f.wantTargets("m1", "a:waiting")
			if f.count("SELECT count(*) FROM inbox_items")+f.count("SELECT count(*) FROM attachments")+f.count("SELECT count(*) FROM event_deliveries") != 0 {
				t.Fatal("the failed attempt left something")
			}
			f.exec("DROP TRIGGER t_fail")
			f.exec("UPDATE webhook_delivery_targets SET next_attempt_at = NULL")
			f.deliver()
			f.settled(a)
			f.wantTargets("m1", "a:done")
			if o := f.outcomes("spc_a", a.ID); o[OutcomeAccepted] != 1 || len(o) != 1 || len(f.items("spc_a")) != 1 {
				t.Fatalf("history %v", o)
			}
			f.wantTotals()
		})
	}
}

// failingOnce is the event-wait service with a first observation that fails.
type failingOnce struct {
	*eventwaits.Service
	failed atomic.Bool
}

func (w *failingOnce) Observe(ctx context.Context, o eventwaits.Observation) error {
	if w.failed.CompareAndSwap(false, true) {
		return errors.New("broken")
	}
	return w.Service.Observe(ctx, o)
}

// While an event wait is to hear of an event, its target ends only after the wait has, so a failure or a stop in between
// has the event handled again.
func TestWebhookTargetWaitsForTheEventWait(t *testing.T) {
	f := newWebhookFx(t)
	x := &waitsFx{delivered: map[string]int{}}
	ew := eventwaits.New(f.s, eventwaits.Options{Audit: f.svc.audit, Changes: changefeed.New(nil),
		Deliver: func(_ context.Context, _ *store.Tx, w *eventwaits.Wait) (string, error) { return "msg_" + w.ID, nil }})
	f.svc.o.Waits = &failingOnce{Service: ew}
	x.waitFx = &waitFx{fx: f, ew: ew}
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	w := x.wait(eventwaits.Matcher{Kind: "event", Subject: "evt.gitlab.own.webhook.merge_request.open"})
	time.Sleep(2 * time.Millisecond)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	stop := f.deliver()
	f.failedOnce(a)
	stop()
	f.wantTargets("m1", "a:waiting")
	if x.state(w.ID) != "open" || len(f.items("spc_a")) != 1 {
		t.Fatalf("wait %s, %d items", x.state(w.ID), len(f.items("spc_a")))
	}
	f.exec("UPDATE webhook_delivery_targets SET next_attempt_at = NULL")
	f.deliver()
	f.settled(a)
	f.wantTargets("m1", "a:done")
	if x.state(w.ID) != "matched" || len(f.items("spc_a")) != 1 {
		t.Fatalf("wait %s, %d items", x.state(w.ID), len(f.items("spc_a")))
	}
	if o := f.outcomes("spc_a", a.ID); o[OutcomeAccepted] != 1 || o[OutcomeDuplicate] != 1 {
		t.Fatalf("history %v", o)
	}
	f.wantTotals()
}
