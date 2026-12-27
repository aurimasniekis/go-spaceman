package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/backup"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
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

// metric reads a gauge or counter, of the series with the label value if one is given.
func (f *fx) metric(name, label string) float64 {
	f.t.Helper()
	families, err := f.mt.Registry().Gather()
	must(f.t, err)
	for _, fam := range families {
		if fam.GetName() != name {
			continue
		}
		for _, m := range fam.GetMetric() {
			if label == "" || (len(m.GetLabel()) == 1 && m.GetLabel()[0].GetValue() == label) {
				return m.GetGauge().GetValue() + m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func (f *fx) expired(reason string) float64 {
	f.t.Helper()
	return f.metric("spaceman_webhook_events_expired_total", reason)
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

// A restore leaves webhook subscriptions' cursors alone and disables every webhook source: nothing it brought back is
// delivered, whatever while_paused says, until an administrator enables the source.
func TestWebhookAfterRestore(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	own := f.source("own-b", "spc_a")
	subs := []*Subscription{f.mustSub("spc_a", "defer", src), f.mustSub("spc_a", "stop", src), f.mustSub("spc_a", "wake", src)}
	f.exec("UPDATE event_subscriptions SET while_paused = name WHERE name IN ('stop', 'wake')")
	// A subscription with an entry in quarantine from before the backup.
	bad, err := f.svc.CreateSubscription(f.ctx, admin, "spc_a", SubscriptionInput{Name: "bad", ConnectionID: src.ID, Custom: needs(src)})
	must(t, err)
	f.accept(src, headerID("m0"), gitlabEvent(t, src, "team/app", 1, "zero"))
	stop := f.deliver()
	f.settled(bad)
	for _, s := range subs {
		f.settled(s)
	}
	stop()
	q, err := f.svc.Quarantine(f.ctx, "spc_a", bad.ID, "open")
	must(t, err)
	if len(q) != 1 {
		t.Fatalf("%d quarantine entries", len(q))
	}
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one"))
	items := f.count("SELECT count(*) FROM inbox_items")
	generation := f.count("SELECT sum(cursor_generation) FROM event_subscriptions")

	pend, err := json.Marshal(backup.PendingRestore{BackupID: "bkp_1", BackupCreatedAt: time.Now().UTC(), RestoredAt: time.Now().UTC()})
	must(t, err)
	must(t, f.s.W().TxNamed(f.ctx, "test.pending", func(tx *store.Tx) error {
		return tx.Q.UpsertSetting(f.ctx, db.UpsertSettingParams{Key: backup.SettingRestorePending, Value: string(pend), UpdatedAt: tx.NowMicros()})
	}))
	rs, err := backup.ApplyPendingRestore(f.ctx, f.s, audit.NewWriter(f.svc.kr), changefeed.New(nil))
	must(t, err)
	if rs == nil || rs.SubscriptionsReset != 0 || rs.WebhookSourcesDisabled != 2 {
		t.Fatalf("restore state %+v", rs)
	}
	if n := f.count("SELECT sum(cursor_generation) FROM event_subscriptions"); n != generation {
		t.Fatal("a webhook subscription's cursor was reset")
	}
	restored, err := f.svc.GetWebhookSource(f.ctx, src.ID)
	must(t, err)
	if restored.Enabled || restored.DisabledReason != backup.RestoredSourceReason || restored.Version == src.Version {
		t.Fatalf("source after the restore %+v", restored)
	}
	// A space's own source goes off too, and the space reads why, of it and of an installation source.
	for _, id := range []string{own.ID, src.ID} {
		seen, err := f.svc.WebhookSourceForSpace(f.ctx, "spc_a", id)
		must(t, err)
		if seen.Enabled || seen.DisabledReason != backup.RestoredSourceReason {
			t.Fatalf("the space sees %+v", seen)
		}
	}
	// The spaces are paused by the restore; "wake" and "defer" would take events in a paused space.
	stop = f.deliver()
	// The gauge is set at the end of the manager's round, after it has started the workers it starts; one that had would
	// have delivered well within the pause.
	eventually(t, "the manager's round", func() bool { return f.metric("spaceman_webhook_events_waiting", "") == 4 })
	time.Sleep(300 * time.Millisecond)
	if _, err := f.svc.AcceptWebhook(f.ctx, src.ID, headerID("m2"), gitlabEvent(t, src, "team/app", 1, "two")); !errors.Is(err, ErrWebhookInactive) {
		t.Fatalf("accepted by a restored source: %v", err)
	}
	_, err = f.svc.ResolveQuarantine(f.ctx, admin, "spc_a", bad.ID, q[0].ID, true)
	wantCode(t, err, apperr.CodePrecondition)
	stop()
	f.wantTargets("m1", "bad:waiting defer:waiting stop:waiting wake:waiting")
	if n := f.count("SELECT count(*) FROM inbox_items"); n != items {
		t.Fatalf("%d items delivered before the review", n-items)
	}

	// A change that leaves it disabled keeps the reason.
	update := WebhookSourceUpdate{Name: restored.Name, GitLabURL: restored.GitLabURL}
	kept, err := f.svc.UpdateWebhookSource(f.ctx, admin, src.ID, restored.Version, update)
	must(t, err)
	if kept.DisabledReason != backup.RestoredSourceReason {
		t.Fatalf("reason %q", kept.DisabledReason)
	}
	update.Enabled = true
	enabled, err := f.svc.UpdateWebhookSource(f.ctx, admin, src.ID, kept.Version, update)
	must(t, err)
	if !enabled.Enabled || enabled.DisabledReason != "" {
		t.Fatalf("enabled %+v", enabled)
	}
	f.exec("UPDATE spaces SET state = 'active'")
	f.deliver()
	for _, s := range subs {
		f.settled(s)
	}
	if n := f.count("SELECT count(*) FROM inbox_items"); n != items+3 {
		t.Fatalf("%d items after the review", n-items)
	}
	if a := f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one")); !a.Repeat || a.Queued != 0 {
		t.Fatalf("a resend after the restore: %+v", a)
	}
}

// An open entry that a limit drops was never delivered: its target expires, so a resend is handled again.
func TestWebhookQuarantineLimitExpires(t *testing.T) {
	f := newWebhookFx(t)
	f.svc.webhookLimits.quarantinePerSubscription = 1
	src := f.source("own", "spc_a")
	s, err := f.svc.CreateSubscription(f.ctx, admin, "spc_a", SubscriptionInput{Name: "a", ConnectionID: src.ID, Custom: needs(src)})
	must(t, err)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one"))
	f.accept(src, headerID("m2"), gitlabEvent(t, src, "team/app", 1, "two"))
	f.deliver()
	// Trimmed right after the second entry was made, without a housekeeping run.
	eventually(t, "the first entry expired", func() bool { return f.targets("m1") == "a:expired" })
	f.wantTargets("m2", "a:done")
	if n := f.count("SELECT count(*) FROM event_quarantine"); n != 1 {
		t.Fatalf("%d entries", n)
	}
	if n := f.count("SELECT count(*) FROM webhook_delivery_targets WHERE detail = 'quarantine_limit'"); n != 1 {
		t.Fatal("the target does not say why it expired")
	}
	eventually(t, "counted", func() bool { return f.expired("quarantine_limit") == 1 })

	f.update(s, SubscriptionUpdate{Enabled: true, Custom: &template.Definition{Subject: needs(src).Subject, Title: "GitLab"}})
	if a := f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one")); a.Queued != 1 {
		t.Fatalf("a resend of the dropped event: %+v", a)
	}
	eventually(t, "delivered", func() bool { return len(f.items("spc_a")) == 1 })
}

// Only an open entry over a limit loses an event: a resolved one, and one past its retention, leave the target alone.
func TestWebhookQuarantineDropsThatLoseNothing(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	sub := f.mustSub("spc_a", "a", src)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one"))
	f.accept(src, headerID("m2"), gitlabEvent(t, src, "team/app", 1, "two"))
	f.expireAll("done")
	entry := func(message, status string, at time.Time) {
		f.exec(`INSERT INTO event_quarantine (id, subscription_id, event_id, subject, type, source, event_time, content_type, payload, error, status, created_at)
			SELECT message_id, ?1, id, 's', 't', 'x', 0, 'application/json', x'7b7d', 'e', ?3, ?4 FROM webhook_deliveries WHERE message_id = ?2`,
			sub.ID, message, status, at.UnixMicro())
	}
	entry("m1", "open", time.Now().Add(-31*24*time.Hour))
	entry("m2", "discarded", time.Now())
	f.svc.webhookLimits.quarantinePerSubscription = 0
	if c := f.clean(); c.Quarantine != 2 {
		t.Fatalf("cleaned %+v", c)
	}
	f.wantTargets("m1", "a:done")
	f.wantTargets("m2", "a:done")
	if f.expired("quarantine_limit") != 0 {
		t.Fatal("counted an event that was not lost")
	}

	// Dropped while the worker has not recorded the outcome yet: that must not make it done again.
	f.exec("UPDATE webhook_delivery_targets SET state = 'waiting', finished_at = NULL")
	entry("m1", "open", time.Now())
	_, err := f.svc.trimWebhookQuarantine(f.ctx, "spc_a")
	must(t, err)
	if f.count("SELECT count(*) FROM webhook_deliveries WHERE message_id = 'm1' AND body IS NOT NULL") != 0 {
		t.Fatal("the body of the dropped event stays although nobody waits for it")
	}
	must(t, f.s.W().TxNamed(f.ctx, "test.finish", func(tx *store.Tx) error {
		var id string
		if err := tx.SQL.QueryRowContext(f.ctx, "SELECT id FROM webhook_deliveries WHERE message_id = 'm1'").Scan(&id); err != nil {
			return err
		}
		_, err := tx.Q.FinishWebhookTarget(f.ctx, db.FinishWebhookTargetParams{DeliveryID: id, SubscriptionID: sub.ID})
		return err
	}))
	f.wantTargets("m1", "a:expired")
	f.wantTotals()
}

// What is deleted is checked again in the transaction: a message listed for deletion can have been queued again.
func TestWebhookDeleteGuards(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	f.mustSub("spc_a", "a", src)
	f.mustSub("spc_a", "b", src)
	for _, m := range []string{"again", "ended", "orphan"} {
		f.accept(src, headerID(m), gitlabEvent(t, src, "team/app", 1, m))
	}
	id := func(message string) (id string) {
		f.scan("SELECT id FROM webhook_deliveries WHERE message_id = '"+message+"'", func(v any) { id = fmt.Sprint(v) })
		return id
	}
	// again: done for a, waiting for b. ended: done for both, without a body. orphan: a body and no target.
	f.exec(`UPDATE webhook_delivery_targets SET state = 'done', finished_at = 1 WHERE delivery_id = ?1
		AND subscription_id = (SELECT id FROM event_subscriptions WHERE name = 'a')`, id("again"))
	f.exec("UPDATE webhook_delivery_targets SET state = 'done', finished_at = 1 WHERE delivery_id = ?", id("ended"))
	f.exec("UPDATE webhook_deliveries SET body = NULL, body_bytes = 0 WHERE id = ?", id("ended"))
	f.exec("DELETE FROM webhook_delivery_targets WHERE delivery_id = ?", id("orphan"))

	n, err := f.svc.deleteWebhookRows(f.ctx, []string{id("again"), id("orphan")})
	must(t, err)
	if n != 0 {
		t.Fatalf("deleted %d", n)
	}
	f.wantTargets("again", "a:done b:waiting")
	// The delete of the rows itself, for targets that appear after the ended ones were deleted.
	must(t, f.s.W().TxNamed(f.ctx, "test.delete", func(tx *store.Tx) error {
		n, err = tx.Q.DeleteWebhookDeliveriesByID(f.ctx, mustJSON([]string{id("again"), id("ended"), id("orphan")}))
		return err
	}))
	if n != 0 || f.messages() != "again ended orphan" {
		t.Fatalf("deleted %d, left %s", n, f.messages())
	}
	f.wantTargets("ended", "a:done b:done")
}

// The limits and the retention of the webhook quarantine leave the Pulse quarantine alone.
func TestWebhookCleanupLeavesPulseQuarantine(t *testing.T) {
	f := newFx(t)
	src := f.source("own", "spc_a")
	hook := f.mustSub("spc_a", "hook", src)
	pulseSub := func(space, name string) string {
		s, err := f.svc.CreateSubscription(f.ctx, admin, space, SubscriptionInput{Name: name, ConnectionID: f.conn.ID,
			TemplateVersionID: f.issue.Versions[0].ID, Vars: map[string]string{"account_key": "example-org", "repository": "example-org/tool"},
			Start: Cursor{Policy: StartNew}})
		must(t, err)
		return s.ID
	}
	a, b := pulseSub("spc_a", "pa"), pulseSub("spc_b", "pb")
	entry := func(sub, id string, at time.Time) {
		f.exec(`INSERT INTO event_quarantine (id, subscription_id, event_id, subject, type, source, event_time, content_type, payload, error, created_at)
			VALUES (?1, ?2, ?1, 's', 't', 'x', 0, 'application/json', x'7b7d', 'e', ?3)`, id, sub, at.UnixMicro())
	}
	old := time.Now().Add(-90 * 24 * time.Hour)
	entry(a, "pa-old", old)
	entry(a, "pa-new", time.Now())
	entry(b, "pb-old", old)
	entry(hook.ID, "hook-1", time.Now())
	entry(hook.ID, "hook-2", time.Now())
	f.svc.webhookLimits.quarantinePerSubscription, f.svc.webhookLimits.quarantinePerSpace = 1, 1
	if c := f.clean(); c.Quarantine != 1 {
		t.Fatalf("cleaned %+v", c)
	}
	if n := f.count("SELECT count(*) FROM event_quarantine WHERE subscription_id <> ?", hook.ID); n != 3 {
		t.Fatalf("%d Pulse entries left", n)
	}
	spaces, err := f.svc.s.R().ListWebhookQuarantineSpaces(f.ctx)
	must(t, err)
	if len(spaces) != 1 || spaces[0] != "spc_a" {
		t.Fatalf("spaces %v", spaces)
	}
}

// A message can have more targets than one transaction deletes.
func TestWebhookCleanManyTargets(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	for i := range 5 {
		sub := f.mustSub("spc_a", fmt.Sprint("s", i), src)
		if i == 0 {
			f.stored(src.ID, "", "", webhookRowBatch)
		}
		f.exec(`INSERT INTO webhook_delivery_targets (delivery_id, subscription_id, connection_id, space_id, state, queued_at, finished_at)
			SELECT id, ?1, connection_id, 'spc_a', 'done', 1, 1 FROM webhook_deliveries`, sub.ID)
	}
	if n := f.count("SELECT count(*) FROM webhook_delivery_targets"); n <= webhookTargetBatch {
		t.Fatalf("only %d targets", n)
	}
	if c := f.clean(); c.Rows != webhookRowBatch {
		t.Fatalf("cleaned %+v", c)
	}
	if n := f.count("SELECT (SELECT count(*) FROM webhook_deliveries) + (SELECT count(*) FROM webhook_delivery_targets)"); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

// An intake that is refused expires nothing, so it counts nothing.
func TestWebhookExpiryCountedAfterCommit(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	f.mustSub("spc_a", "a", src)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one"))
	f.svc.webhookBudgets.subscriptionEvents, f.svc.webhookBudgets.totalBytes = 1, 1
	if _, err := f.svc.AcceptWebhook(f.ctx, src.ID, headerID("m2"), gitlabEvent(t, src, "team/app", 1, "two")); !errors.Is(err, ErrWebhookStoreFull) {
		t.Fatalf("over the total: %v", err)
	}
	if n := f.expired("subscription_budget"); n != 0 {
		t.Fatalf("counted %v of a refused intake", n)
	}
	f.svc.webhookBudgets.totalBytes = 1 << 30
	f.accept(src, headerID("m2"), gitlabEvent(t, src, "team/app", 1, "two"))
	if n := f.expired("subscription_budget"); n != 1 {
		t.Fatalf("counted %v", n)
	}
}

func TestWebhookGaugesSetByTheManager(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	s := f.mustSub("spc_a", "a", src)
	f.update(s, SubscriptionUpdate{Enabled: false})
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one"))
	f.deliver()
	eventually(t, "the waiting gauge", func() bool { return f.metric("spaceman_webhook_events_waiting", "") == 1 })
}

func TestPurgeDeliveriesInBatches(t *testing.T) {
	var batches atomic.Int32
	f := newWebhookFx(t, func(o *store.Options) {
		guard := o.TxObserver
		o.TxObserver = func(name string, d time.Duration, err error) {
			guard(name, d, err)
			if name == "events.delivery_purge" {
				batches.Add(1)
			}
		}
	})
	src := f.source("own", "spc_a")
	sub := f.mustSub("spc_a", "a", src)
	rows := func(n int, at time.Time) {
		f.exec(`WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM i WHERE i < ?2)
			INSERT INTO event_deliveries (subscription_id, event_id, subject, outcome, at) SELECT ?1, i, 's', 'accepted', ?3 FROM i`,
			sub.ID, n, at.UnixMicro())
	}
	rows(2*deliveryPurgeBatch+5, time.Now().Add(-31*24*time.Hour))
	rows(3, time.Now().Add(-29*24*time.Hour))
	n, err := f.svc.PurgeDeliveries(f.ctx)
	must(t, err)
	if n != 2*deliveryPurgeBatch+5 || batches.Load() != 3 || f.count("SELECT count(*) FROM event_deliveries") != 3 {
		t.Fatalf("purged %d in %d batches", n, batches.Load())
	}
}

func TestWebhookQuarantineChunk(t *testing.T) {
	f := newWebhookFx(t)
	f.svc.webhookBatchBytes = 10
	entries := func(sizes ...int64) (out []quarantineEntrySize) {
		for i, s := range sizes {
			out = append(out, quarantineEntrySize{fmt.Sprint(i), s})
		}
		return out
	}
	for _, c := range []struct {
		sizes []int64
		want  int
	}{{[]int64{4, 6, 1}, 2}, {[]int64{11, 1}, 1}, {[]int64{1, 1}, 2}, {make([]int64, webhookRowBatch+1), webhookRowBatch}} {
		if got := len(f.svc.quarantineChunk(entries(c.sizes...))); got != c.want {
			t.Fatalf("%d entries of %d, want %d", got, len(c.sizes), c.want)
		}
	}
}
