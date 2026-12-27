package events

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics/metricstest"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// onWrite runs a hook when a payload's content is written: after the event was checked, before its item is made.
type onWrite struct {
	attachments.Blobs
	hook func()
}

func (b onWrite) Write(ctx context.Context, r io.Reader, max int64) (string, int64, []byte, error) {
	b.hook()
	return b.Blobs.Write(ctx, r, max)
}

func (f *fx) onWrite(o attachments.Options, hook func()) {
	f.svc.att = attachments.New(f.s, onWrite{attachments.NewLocal(f.t.TempDir()), hook}, f.svc.audit, o)
}

// failedOnce waits until the subscription's event has failed and waits for its next attempt.
func (f *fx) failedOnce(s *Subscription) {
	f.t.Helper()
	eventually(f.t, "a failed attempt", func() bool {
		return f.count("SELECT count(*) FROM webhook_delivery_targets WHERE subscription_id = ? AND state = 'waiting' AND attempts > 0", s.ID) == 1
	})
}

// An event the inbox refuses as invalid is refused again however often it is tried, so it goes to quarantine at once.
func TestWebhookInvalidItemIsQuarantined(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	a, err := f.svc.CreateSubscription(f.ctx, admin, "spc_a", SubscriptionInput{Name: "a", ConnectionID: src.ID, Custom: &template.Definition{
		Subject: "evt.gitlab.own.webhook.>", Title: "GitLab", Body: "b"}})
	must(t, err)
	// Nothing a valid definition renders is refused (keys are bounded), so the stored one is damaged.
	f.exec("UPDATE event_subscriptions SET custom_json = json_set(custom_json, '$.urgency', 'bogus') WHERE id = ?", a.ID)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	f.deliver()
	f.settled(a)
	f.wantTargets("m1", "a:done")
	q, err := f.svc.Quarantine(f.ctx, "spc_a", a.ID, "")
	must(t, err)
	if len(q) != 1 || !strings.Contains(q[0].Error, "urgency") {
		t.Fatalf("quarantine %s", mustJSON(q))
	}
	if n := f.count("SELECT count(*) FROM webhook_delivery_targets WHERE attempts > 0"); n != 0 || len(f.items("spc_a")) != 0 ||
		f.count("SELECT count(*) FROM attachments") != 0 {
		t.Fatalf("%d retried targets, or an item or attachment", n)
	}
	// Reprocessing it is refused the same way and stores nothing either.
	again, err := f.svc.ResolveQuarantine(f.ctx, admin, "spc_a", a.ID, q[0].ID, true)
	if err != nil || again.Status != "open" || f.count("SELECT count(*) FROM attachments") != 0 {
		t.Fatalf("%+v %v", again, err)
	}
}

// A failed attempt leaves no attachment, so a grant revoked before the next one leaves the space nothing at all.
func TestWebhookFailedAttemptLeavesNothing(t *testing.T) {
	for name, table := range map[string]string{"the item": "inbox_items", "the reference": "attachment_refs"} {
		t.Run(name, func(t *testing.T) {
			f := newWebhookFx(t)
			src := f.source("shared", "")
			g := f.grant(src, "spc_a", "team/")
			a := f.mustSub("spc_a", "a", src)
			f.exec("CREATE TRIGGER t_fail BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT, 'broken'); END")
			f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
			stop := f.deliver()
			f.failedOnce(a)
			stop()
			if f.count("SELECT count(*) FROM attachments") != 0 || len(f.items("spc_a")) != 0 {
				t.Fatal("the failed attempt left something")
			}
			must(t, f.svc.RemoveWebhookGrant(f.ctx, admin, src.ID, g.ID))
			f.exec("UPDATE webhook_delivery_targets SET next_attempt_at = NULL")
			f.deliver()
			f.settled(a)
			f.noTrace(a)
		})
	}
}

// The item's transaction checks the grant and include_confidential again.
func TestWebhookRevokedWhileTheItemIsMade(t *testing.T) {
	t.Run("grant", func(t *testing.T) {
		f := newWebhookFx(t)
		src := f.source("shared", "")
		g := f.grant(src, "spc_a", "team/")
		a := f.mustSub("spc_a", "a", src)
		f.onWrite(attachments.Options{}, func() { must(t, f.svc.RemoveWebhookGrant(f.ctx, admin, src.ID, g.ID)) })
		f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
		f.deliver()
		f.settled(a)
		f.noTrace(a)
		if _, last := f.state(a); last != "" {
			t.Fatalf("the subscription tells of the event: %q", last)
		}
		f.wantNothingCounted()
		f.wantTotals()
	})
	t.Run("include_confidential", func(t *testing.T) {
		f := newWebhookFx(t)
		src := f.source("own", "spc_a")
		a := f.mustSub("spc_a", "a", src)
		f.exec("UPDATE event_subscriptions SET include_confidential = 1")
		f.onWrite(attachments.Options{}, func() { f.exec("UPDATE event_subscriptions SET include_confidential = 0") })
		f.accept(src, headerID("m1"), confidentialIssue(t, src))
		f.deliver()
		f.settled(a)
		f.noTrace(a)
	})
	t.Run("part of the grant", func(t *testing.T) {
		f := newWebhookFx(t)
		src := f.source("shared", "")
		f.grant(src, "spc_a", "team/")
		other := f.grant(src, "spc_a", "hidden/")
		a := f.mustSub("spc_a", "a", src)
		revoke := func() {
			if f.count("SELECT count(*) FROM webhook_grants") == 2 {
				must(t, f.svc.RemoveWebhookGrant(f.ctx, admin, src.ID, other.ID))
			}
		}
		f.onWrite(attachments.Options{}, revoke)
		f.accept(src, headerID("m1"), triggered(t, src))
		f.deliver()
		f.settled(a) // on the retry, with what the space may see by then
		items := f.items("spc_a")
		if len(items) != 1 || f.count("SELECT count(*) FROM attachments") != 1 {
			t.Fatalf("%d items", len(items))
		}
		full, err := f.inbox.Get(f.ctx, "spc_a", items[0].ID)
		must(t, err)
		if all := mustJSON(full) + f.attachment("spc_a", items[0]); strings.Contains(all, upstream) {
			t.Fatalf("item %s", all)
		}
	})
}

// As for a Pulse event, a space without room for the payload gets the item without it.
func TestWebhookPayloadOverQuota(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	f.onWrite(attachments.Options{QuotaBytes: 1}, func() {})
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	f.deliver()
	f.settled(a)
	items := f.items("spc_a")
	if len(items) != 1 || items[0].PayloadRef != "" || items[0].Trusted["payload"] != nil ||
		!strings.Contains(mustJSON(items[0].Trusted["payload_error"]), "quota") || f.count("SELECT count(*) FROM attachments") != 0 {
		t.Fatalf("items %s", mustJSON(items))
	}
}

// The second try, without the payload, checks the grant again: it may have gone since the first.
func TestWebhookRevokedBeforeTheSecondTry(t *testing.T) {
	// afterRefusal runs once the first transaction that makes the item has rolled back, outside the write lock.
	var afterRefusal func()
	f := newWebhookFx(t, func(o *store.Options) {
		guard := o.TxObserver
		o.TxObserver = func(name string, d time.Duration, err error) {
			guard(name, d, err)
			if name == "inbox.create" && err != nil && afterRefusal != nil {
				run := afterRefusal
				afterRefusal = nil
				run()
			}
		}
	})
	src := f.source("shared", "")
	g := f.grant(src, "spc_a", "team/")
	a := f.mustSub("spc_a", "a", src)
	f.onWrite(attachments.Options{QuotaBytes: 1}, func() {})
	var revoked atomic.Bool
	afterRefusal = func() {
		if err := f.svc.RemoveWebhookGrant(f.ctx, admin, src.ID, g.ID); err != nil {
			t.Error(err)
		}
		revoked.Store(true)
	}
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	f.deliver()
	f.settled(a)
	if !revoked.Load() {
		t.Fatal("the first try did not fail")
	}
	f.noTrace(a)
	f.wantNothingCounted()
}

// wantNothingCounted checks that the ingestion metrics tell of no live event: a refused one is not counted.
func (f *fx) wantNothingCounted() {
	f.t.Helper()
	for _, result := range []string{"created", "error"} {
		if n := metricstest.Value(f.t, f.mt, "spaceman_ingest_deliveries_total", "delivery", "durable", "origin", "live", "result", result); n != 0 {
			f.t.Fatalf("%v events counted as %s", n, result)
		}
	}
}

// A subscription deleted while its item is made is refused, not retried.
func TestWebhookSubscriptionDeletedWhileTheItemIsMade(t *testing.T) {
	f := newWebhookFx(t)
	var logged syncBuffer
	f.svc.o.Log = slog.New(slog.NewTextHandler(&logged, nil))
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	deleted := make(chan struct{})
	f.onWrite(attachments.Options{}, func() {
		defer close(deleted)
		if err := f.svc.DeleteSubscription(f.ctx, admin, "spc_a", a.ID); err != nil {
			t.Error(err)
		}
	})
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	stop := f.deliver()
	<-deleted
	stop() // waits for the event being handled
	if len(f.items("spc_a")) != 0 || f.count("SELECT count(*) FROM attachments") != 0 {
		t.Fatal("an item or attachment for a deleted subscription")
	}
	if out := logged.String(); strings.Contains(out, "it is retried") {
		t.Fatalf("log: %s", out)
	}
	f.wantNothingCounted()
}

// halt waits for the event being handled.
func TestWebhookStopWaitsForTheWorker(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	f.mustSub("spc_a", "a", src)
	entered, release := make(chan struct{}), make(chan struct{})
	f.onWrite(attachments.Options{}, func() { close(entered); <-release })
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	stop := f.deliver()
	<-entered
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Error("stopped while an event was being handled")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-stopped
	if len(f.items("spc_a")) != 1 {
		t.Fatal("the event being handled was cut off")
	}
	f.wantTargets("m1", "a:done")
}

// Every handling slot is given back.
func TestWebhookMoreEventsThanSlots(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	for i := range webhookSlots + 2 {
		id := "m" + string(rune('a'+i))
		f.accept(src, headerID(id), gitlabEvent(t, src, "team/app", 1, id))
	}
	f.deliver()
	f.settled(a)
	if n := len(f.items("spc_a")); n != webhookSlots+2 {
		t.Fatalf("%d items", n)
	}
}

// When the database fails to record what became of an event, the worker rests before it looks again.
func TestWebhookPauseAfterADatabaseError(t *testing.T) {
	f := newWebhookFx(t)
	var logged syncBuffer
	f.svc.o.Log = slog.New(slog.NewTextHandler(&logged, nil))
	src := f.source("own", "spc_a")
	f.mustSub("spc_a", "a", src)
	f.exec("CREATE TRIGGER t_item BEFORE INSERT ON inbox_items BEGIN SELECT RAISE(ABORT, 'broken'); END")
	f.exec("CREATE TRIGGER t_retry BEFORE UPDATE ON webhook_delivery_targets BEGIN SELECT RAISE(ABORT, 'broken'); END")
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	f.deliver(func(m *Manager) { m.webhookPause = time.Hour })
	const failed = "webhook delivery failed"
	eventually(t, failed, func() bool { return strings.Contains(logged.String(), failed) })
	time.Sleep(200 * time.Millisecond)
	if n := strings.Count(logged.String(), failed); n != 1 {
		t.Fatalf("%d attempts without a pause", n)
	}
}
