package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/backup"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

func (f *fx) clean() WebhookCleanup {
	f.t.Helper()
	c, err := f.svc.CleanWebhooks(f.ctx)
	must(f.t, err)
	return c
}

// age moves a message and its targets into the past.
func (f *fx) age(messageID string, by time.Duration) {
	f.t.Helper()
	f.exec("UPDATE webhook_deliveries SET received_at = received_at - ? WHERE message_id = ?", by.Microseconds(), messageID)
}

func (f *fx) messages() string {
	f.t.Helper()
	var out []string
	f.scan("SELECT message_id FROM webhook_deliveries ORDER BY message_id", func(v any) { out = append(out, fmt.Sprint(v)) })
	return strings.Join(out, " ")
}

func (f *fx) expireAll(state string) {
	f.t.Helper()
	f.exec("UPDATE webhook_delivery_targets SET state = ?, finished_at = 1", state)
}

func TestWebhookCleanRows(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	f.mustSub("spc_a", "a", src)
	f.accept(src, headerID("old-done"), gitlabEvent(t, src, "team/app", 1, "one"))
	f.expireAll("done")
	f.accept(src, headerID("old-waiting"), gitlabEvent(t, src, "team/app", 1, "two"))
	f.accept(src, headerID("old-unmatched"), gitlabEvent(t, src, "other/app", 2, "three"))
	f.accept(src, headerID("new-unmatched"), gitlabEvent(t, src, "other/app", 2, "four"))
	for _, m := range []string{"old-done", "old-waiting", "old-unmatched"} {
		f.age(m, 31*24*time.Hour)
	}
	c := f.clean()
	// The finished message still had its body, as one that a stop of central left behind does.
	if c.Bodies != 1 || c.Rows != 2 || c.RowsOverLimit != 0 {
		t.Fatalf("cleaned %+v", c)
	}
	if got := f.messages(); got != "new-unmatched old-waiting" {
		t.Fatalf("messages left: %s", got)
	}
	f.wantTargets("old-waiting", "a:waiting")
	if f.count("SELECT count(*) FROM webhook_deliveries WHERE message_id = 'old-waiting' AND body IS NOT NULL") != 1 {
		t.Fatal("a waiting event lost its body")
	}
	f.wantTotals()
	if c := f.clean(); c != (WebhookCleanup{}) {
		t.Fatalf("a second run cleaned %+v", c)
	}
}

func TestWebhookRowLimit(t *testing.T) {
	f := newWebhookFx(t)
	f.svc.webhookLimits.rows = 3
	src, other := f.source("busy", ""), f.source("calm", "")
	f.grant(src, "spc_a", "team/")
	f.mustSub("spc_a", "a", src)
	ids := []string{"m1", "m2", "m3", "m4", "m5", "m6"}
	for i, m := range ids {
		project := "other/app"
		if i == 0 || i == 1 {
			project = "team/app"
		}
		f.accept(src, headerID(m), gitlabEvent(t, src, project, 1, m))
		f.age(m, 48*time.Hour+time.Duration(len(ids)-i)*time.Hour)
	}
	f.accept(src, headerID("m7"), gitlabEvent(t, src, "other/app", 1, "recent"))
	f.expireAll("done")
	f.accept(other, headerID("o1"), gitlabEvent(t, other, "other/app", 2, "x"))
	// Four over the limit: m3 to m6 had no subscription and are old, so they go before the older m1 and m2. The recent m7
	// stays.
	if c := f.clean(); c.RowsOverLimit != 4 {
		t.Fatalf("cleaned %+v", c)
	}
	if got := f.messages(); got != "m1 m2 m7 o1" {
		t.Fatalf("messages left: %s", got)
	}
	// With no old untargeted row left, the oldest go.
	f.svc.webhookLimits.rows = 1
	if c := f.clean(); c.RowsOverLimit != 2 {
		t.Fatalf("cleaned %+v", c)
	}
	if got := f.messages(); got != "m7 o1" {
		t.Fatalf("messages left: %s", got)
	}
}

func TestWebhookQuarantineLimits(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own-a", "spc_a")
	a, b := f.mustSub("spc_a", "a", src), f.mustSub("spc_a", "b", src)
	entry := func(sub *Subscription, id, status string, at time.Time, size int) {
		f.exec(`INSERT INTO event_quarantine (id, subscription_id, event_id, subject, type, source, event_time, content_type, payload, error, status, created_at)
			VALUES (?1, ?2, ?1, 's', 't', 'x', 0, 'application/json', zeroblob(?3), 'e', ?4, ?5)`, id, sub.ID, size, status, at.UnixMicro())
	}
	left := func() string {
		var out []string
		f.scan("SELECT id FROM event_quarantine ORDER BY id", func(v any) { out = append(out, fmt.Sprint(v)) })
		return strings.Join(out, " ")
	}
	now := time.Now()
	entry(a, "a1-open", "open", now.Add(-4*time.Hour), 10)
	entry(a, "a2-done", "discarded", now.Add(-time.Hour), 10)
	entry(a, "a3-open", "open", now.Add(-3*time.Hour), 10)
	entry(a, "a4-old", "open", now.Add(-31*24*time.Hour), 10)
	entry(b, "b1-open", "open", now.Add(-2*time.Hour), 10)
	f.svc.webhookLimits.quarantinePerSubscription = 2
	// a4 is past the retention; of the rest of a, the resolved entry goes before the older open ones.
	if c := f.clean(); c.Quarantine != 2 {
		t.Fatalf("cleaned %+v", c)
	}
	if got := left(); got != "a1-open a3-open b1-open" {
		t.Fatalf("entries left: %s", got)
	}
	f.svc.webhookLimits.quarantineSpaceBytes = 25
	n, err := f.svc.trimWebhookQuarantine(f.ctx, "spc_a")
	must(t, err)
	if n != 1 || left() != "a3-open b1-open" {
		t.Fatalf("over the space's bytes: %d, left %s", n, left())
	}
	f.svc.webhookLimits.quarantineSubscriptionBytes = 5
	n, err = f.svc.trimWebhookQuarantine(f.ctx, "spc_a")
	must(t, err)
	if n != 2 || left() != "" {
		t.Fatalf("over a subscription's bytes: %d, left %s", n, left())
	}
}

func TestWebhookCleanRepairsTotals(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own-a", "spc_a")
	sub := f.mustSub("spc_a", "mine", src)
	f.stored(src.ID, "spc_a", sub.ID, 5)
	f.exec("UPDATE webhook_deliveries SET received_at = ?", time.Now().UnixMicro())
	f.exec("UPDATE webhook_backlogs SET events = 9")
	f.exec("UPDATE webhook_sources SET stored_bytes = 1")
	if c := f.clean(); c.Repaired != 2 {
		t.Fatalf("cleaned %+v", c)
	}
	f.wantTotals()
	// Checked once a day only.
	f.exec("UPDATE webhook_sources SET stored_bytes = 1")
	if c := f.clean(); c.Repaired != 0 {
		t.Fatalf("checked again at once: %+v", c)
	}
}

func TestWebhookCleanSecrets(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.exec("UPDATE webhook_sources SET previous_secret_enc = secret_enc, previous_secret_until = ?", time.Now().Add(time.Hour).UnixMicro())
	if c := f.clean(); c.Secrets != 0 {
		t.Fatalf("a secret in its overlap went: %+v", c)
	}
	f.exec("UPDATE webhook_sources SET previous_secret_until = 1 WHERE connection_id = ?", src.ID)
	if c := f.clean(); c.Secrets != 1 {
		t.Fatalf("cleaned %+v", c)
	}
	if f.count("SELECT count(*) FROM webhook_sources WHERE previous_secret_enc IS NOT NULL OR previous_secret_until IS NOT NULL") != 0 {
		t.Fatal("the expired secret is still stored")
	}
}

func TestWebhookGauges(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	f.mustSub("spc_a", "a", src)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one"))
	f.exec("UPDATE webhook_sources SET last_event_at = ?", time.Now().Add(-8*24*time.Hour).UnixMicro())
	f.svc.observeWebhooks(f.ctx, time.Now().Add(-time.Minute).UnixMicro())
	families, err := f.mt.Registry().Gather()
	must(t, err)
	got := map[string]float64{}
	for _, m := range families {
		if len(m.GetMetric()) == 1 && m.GetMetric()[0].GetGauge() != nil {
			got[m.GetName()] = m.GetMetric()[0].GetGauge().GetValue()
		}
	}
	if got["spaceman_webhook_events_waiting"] != 1 || got["spaceman_webhook_silent_sources"] != 1 || got["spaceman_webhook_stored_bytes"] <= 0 ||
		got["spaceman_webhook_oldest_waiting_seconds"] < 60 {
		t.Fatalf("gauges %v", got)
	}
}

// A restore leaves webhook subscriptions alone: they have no stream to replay, their events wait in the database, and a
// resend of one that was handled is still a repeat.
func TestWebhookAfterRestore(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	sub := f.mustSub("spc_a", "a", src)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one"))

	generation := f.count("SELECT cursor_generation FROM event_subscriptions WHERE id = ?", sub.ID)
	pend, err := json.Marshal(backup.PendingRestore{BackupID: "bkp_1", BackupCreatedAt: time.Now().UTC(), RestoredAt: time.Now().UTC()})
	must(t, err)
	must(t, f.s.W().TxNamed(f.ctx, "test.pending", func(tx *store.Tx) error {
		return tx.Q.UpsertSetting(f.ctx, db.UpsertSettingParams{Key: backup.SettingRestorePending, Value: string(pend), UpdatedAt: tx.NowMicros()})
	}))
	rs, err := backup.ApplyPendingRestore(f.ctx, f.s, audit.NewWriter(f.svc.kr), changefeed.New(nil))
	must(t, err)
	if rs == nil || rs.SubscriptionsReset != 0 {
		t.Fatalf("restore state %+v", rs)
	}
	if f.count("SELECT count(*) FROM event_subscriptions WHERE id = ? AND start_policy = 'new' AND cursor_generation = ?", sub.ID, generation) != 1 {
		t.Fatal("the webhook subscription's cursor was reset")
	}
	f.exec("UPDATE spaces SET state = 'active'")
	f.deliver()
	f.settled(sub)
	if a := f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one")); !a.Repeat || a.Queued != 0 {
		t.Fatalf("a resend after the restore: %+v", a)
	}
	if n := f.count("SELECT count(*) FROM inbox_items WHERE subscription_id = ?", sub.ID); n != 1 {
		t.Fatalf("%d items", n)
	}
}
