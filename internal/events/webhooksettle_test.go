package events

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/attachments"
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
	// An issue event, which states no event-wait fact (a merge request's or a pipeline's is recorded after the delivery).
	f.accept(src, headerID("m1"), normalised(t, src, map[string]any{"object_kind": "issue", "event_type": "issue",
		"project": map[string]any{"id": 1, "path_with_namespace": "team/app"}, "object_attributes": map[string]any{"iid": 7, "action": "open", "confidential": false}}))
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

// The item, its delivery and the end of the target are made together or not at all, also on the second try, without the
// payload, when the space has no room for it.
func TestWebhookDeliveryFailureUndoesTheItem(t *testing.T) {
	for name, c := range map[string]struct {
		on        string
		overQuota bool
	}{
		"the history":                      {on: "INSERT ON event_deliveries"},
		"the target":                       {on: "UPDATE OF state ON webhook_delivery_targets"},
		"the history, without the payload": {on: "INSERT ON event_deliveries", overQuota: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWebhookFx(t)
			src := f.source("own", "spc_a")
			a := f.mustSub("spc_a", "a", src)
			if c.overQuota {
				f.onWrite(attachments.Options{QuotaBytes: 1}, func() {})
			}
			f.exec("CREATE TRIGGER t_fail BEFORE " + c.on + " BEGIN SELECT RAISE(ABORT, 'broken'); END")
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

// cannotTell is an observer that cannot tell whether a delivery concerns it.
type cannotTell struct{ WaitObserver }

// While an event wait is to hear of an event, its target ends only after the wait has, so a failure or a stop in between
// has the event handled again. An observer that cannot tell is always still to hear of it.
func TestWebhookTargetWaitsForTheEventWait(t *testing.T) {
	for name, observer := range map[string]func(WaitObserver) WaitObserver{
		"an observer that can tell": func(w WaitObserver) WaitObserver { return w },
		"an observer that cannot":   func(w WaitObserver) WaitObserver { return cannotTell{w} },
	} {
		t.Run(name, func(t *testing.T) { testWebhookTargetWaits(t, observer) })
	}
}

func testWebhookTargetWaits(t *testing.T, observer func(WaitObserver) WaitObserver) {
	f := newWebhookFx(t)
	x := &waitsFx{delivered: map[string]int{}}
	ew := eventwaits.New(f.s, eventwaits.Options{Audit: f.svc.audit, Changes: changefeed.New(nil),
		Deliver: func(_ context.Context, _ *store.Tx, w *eventwaits.Wait) (string, error) { return "msg_" + w.ID, nil }})
	f.svc.o.Waits = observer(&failingOnce{Service: ew})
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

// A failure after the commit that ended the target, here of reading the new item back, leaves nothing to retry, so the
// subscription's state shows no error, also not one of an earlier attempt, and the event counts as delivered.
func TestWebhookFailureAfterTheTargetEnded(t *testing.T) {
	var f *fx
	var unreadable atomic.Bool
	f = newWebhookFx(t, func(o *store.Options) {
		guard := o.TxObserver
		o.TxObserver = func(name string, d time.Duration, err error) {
			guard(name, d, err)
			if name == "inbox.create" && err == nil && unreadable.CompareAndSwap(true, false) {
				f.exec("ALTER TABLE attachment_refs RENAME TO attachment_refs_gone")
			}
		}
	})
	var logged syncBuffer
	f.svc.o.Log = slog.New(slog.NewTextHandler(&logged, nil))
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	f.exec("CREATE TRIGGER t_fail BEFORE INSERT ON event_deliveries BEGIN SELECT RAISE(ABORT, 'broken'); END")
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	f.deliver()
	f.failedOnce(a)
	eventually(t, "the error shown", func() bool { _, last := f.state(a); return last == webhookFailedState })
	unreadable.Store(true)
	f.exec("DROP TRIGGER t_fail")
	f.exec("UPDATE webhook_delivery_targets SET next_attempt_at = 1")
	f.svc.webhookWakers.wake(a.ID)
	f.settled(a)
	eventually(t, "the error cleared", func() bool { _, last := f.state(a); return last == "" })
	if out := logged.String(); !strings.Contains(out, "failed after it was delivered") {
		t.Fatalf("log: %s", out)
	}
	f.wantTargets("m1", "a:done")
	eventually(t, "counted", func() bool { return f.metric(webhookOutcomes, "delivered") == 1 })
	if n := f.metric(webhookOutcomes, "retried"); n != 1 {
		t.Fatalf("%v retried", n)
	}
}

const webhookOutcomes = "spaceman_webhook_deliveries_total"

// An event that is given up while it is handled and then fails was not delivered: the state keeps the error of the event
// that still waits for its retry, and nothing is counted as retried.
func TestWebhookFailureAfterTheTargetExpired(t *testing.T) {
	f := newWebhookFx(t)
	var logged syncBuffer
	f.svc.o.Log = slog.New(slog.NewTextHandler(&logged, nil))
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	var expire atomic.Bool
	f.onWrite(attachments.Options{}, func() {
		if expire.CompareAndSwap(true, false) {
			f.exec(`UPDATE webhook_delivery_targets SET state = 'expired', finished_at = 1
				WHERE delivery_id = (SELECT id FROM webhook_deliveries WHERE message_id = 'm2')`)
		}
	})
	f.exec("CREATE TRIGGER t_fail BEFORE INSERT ON event_deliveries BEGIN SELECT RAISE(ABORT, 'broken'); END")
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one"))
	f.deliver()
	f.failedOnce(a)
	eventually(t, "the error shown", func() bool { _, last := f.state(a); return last == webhookFailedState })
	expire.Store(true)
	f.accept(src, headerID("m2"), gitlabEvent(t, src, "team/app", 2, "two"))
	eventually(t, "the second failure", func() bool { return strings.Contains(logged.String(), "failed after it was given up") })
	if _, last := f.state(a); last != webhookFailedState {
		t.Fatalf("last error %q", last)
	}
	if n := f.metric(webhookOutcomes, "retried"); n != 1 {
		t.Fatalf("%v retried", n)
	}
	f.wantTargets("m2", "a:expired")
}

// An entry that an earlier attempt left open, as after a stop between it and the end of the target, is closed when the
// event is delivered.
func TestWebhookDeliveryClosesTheOpenEntry(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one"))
	f.exec(`INSERT INTO event_quarantine (id, subscription_id, event_id, subject, type, source, event_time, content_type, payload, error, created_at)
		SELECT 'evq_left', ?1, id, subject, 't', 'x', 0, 'application/json', x'7b7d', 'e', 1 FROM webhook_deliveries`, a.ID)
	f.deliver()
	f.settled(a)
	q, err := f.svc.Quarantine(f.ctx, "spc_a", a.ID, "")
	must(t, err)
	if len(q) != 1 || q[0].Status != "reprocessed" || len(f.items("spc_a")) != 1 {
		t.Fatalf("quarantine %s", mustJSON(q))
	}
}
