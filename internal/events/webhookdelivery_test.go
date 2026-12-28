package events

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/keyring/keyringtest"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

// newWebhookFx is newFx without Pulse and without a running manager: what a source accepts waits until deliver is called.
// spc_b is active here, and there is a third space.
func newWebhookFx(t *testing.T, opts ...storetest.Option) *fx {
	t.Helper()
	s := storetest.Open(t, append([]storetest.Option{storetest.WithClock(clock.System{})}, opts...)...)
	kr := keyringtest.Load(t, s)
	aw := audit.NewWriter(kr)
	ch := changefeed.New(nil)
	att := attachments.New(s, attachments.NewLocal(t.TempDir()), aw, attachments.Options{})
	ib := inbox.New(s, aw, ch, att)
	mt := metrics.New()
	f := &fx{t: t, ctx: context.Background(), s: s, inbox: ib, svc: New(s, kr, aw, ch, ib, att, Options{Metrics: mt}), mt: mt}
	f.exec("INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)")
	for _, id := range []string{"spc_a", "spc_b", "spc_c"} {
		f.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at)
			VALUES (?1, substr(?1, 5) || 'aa', ?1, 'nod_1', 'active', ?1, 0, 't', 0)`, id)
	}
	return f
}

// deliver runs a manager until the test ends or stop is called. Its rounds are an hour apart, so what arrives is delivered
// because it was announced.
func (f *fx) deliver(change ...func(*Manager)) (stop func()) {
	f.t.Helper()
	m := NewManager(f.svc, f.svc.o.Log)
	m.retry = time.Hour
	m.webhookPause = 20 * time.Millisecond
	for _, c := range change {
		c(m)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	stop = sync.OnceFunc(func() { cancel(); <-done })
	f.t.Cleanup(stop)
	return stop
}

func (f *fx) state(s *Subscription) (string, string) {
	f.t.Helper()
	g, err := f.svc.GetSubscription(f.ctx, s.SpaceID, s.ID)
	must(f.t, err)
	return g.State, g.LastError
}

func (f *fx) running(subs ...*Subscription) {
	f.t.Helper()
	for _, s := range subs {
		eventually(f.t, s.Name+" running", func() bool { st, _ := f.state(s); return st == "running" })
	}
}

func (f *fx) update(s *Subscription, in SubscriptionUpdate) {
	f.t.Helper()
	cur, err := f.svc.GetSubscription(f.ctx, s.SpaceID, s.ID)
	must(f.t, err)
	in.ConfidentialAuthority = func() error { return nil } // as an installation administrator, for one that has it on
	_, err = f.svc.UpdateSubscription(f.ctx, admin, s.SpaceID, s.ID, cur.Version, in)
	must(f.t, err)
}

// settled waits until nothing waits for the subscription any more.
func (f *fx) settled(s *Subscription) {
	f.t.Helper()
	eventually(f.t, "nothing waits for "+s.Name, func() bool {
		return f.count("SELECT count(*) FROM webhook_delivery_targets WHERE subscription_id = ? AND state = 'waiting'", s.ID) == 0
	})
}

// noTrace checks that nothing in the space tells of an event.
func (f *fx) noTrace(s *Subscription) {
	f.t.Helper()
	for _, q := range []string{
		"SELECT count(*) FROM webhook_delivery_targets WHERE subscription_id = ?1", "SELECT count(*) FROM event_deliveries WHERE subscription_id = ?1",
		"SELECT count(*) FROM event_quarantine WHERE subscription_id = ?1", "SELECT count(*) FROM inbox_items WHERE subscription_id = ?1",
		"SELECT count(*) FROM attachments WHERE space_id = (SELECT space_id FROM event_subscriptions WHERE id = ?1)",
		"SELECT count(*) FROM event_subscriptions WHERE id = ?1 AND last_event_at IS NOT NULL",
	} {
		if n := f.count(q, s.ID); n != 0 {
			f.t.Fatalf("%d rows tell %s of the event: %s", n, s.SpaceID, q)
		}
	}
}

// attachment is the content of an item's only attachment.
func (f *fx) attachment(space string, it *inbox.Item) string {
	f.t.Helper()
	full, err := f.inbox.Get(f.ctx, space, it.ID)
	must(f.t, err)
	if len(full.Attachments) != 1 {
		f.t.Fatalf("attachments %+v", full.Attachments)
	}
	_, rc, err := f.svc.att.Open(f.ctx, space, full.Attachments[0].ID)
	must(f.t, err)
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	must(f.t, err)
	return string(b)
}

func normalised(t *testing.T, src *WebhookSource, body map[string]any) *gitlab.Event {
	t.Helper()
	b, err := json.Marshal(body)
	must(t, err)
	ev, err := gitlab.Normalise(b, gitlab.Options{SourceKey: src.SourceKey, Address: src.GitLabURL})
	must(t, err)
	return ev
}

const upstream = "hidden/upstream"

// triggered is a failed pipeline of team/app that a pipeline of the upstream project started.
func triggered(t *testing.T, src *WebhookSource) *gitlab.Event {
	t.Helper()
	ev := normalised(t, src, map[string]any{"object_kind": "pipeline", "project": map[string]any{"id": 1, "path_with_namespace": "team/app"},
		"object_attributes": map[string]any{"id": 31, "status": "failed", "ref": "main"},
		"source_pipeline":   map[string]any{"pipeline_id": 30, "project": map[string]any{"id": 2, "path_with_namespace": upstream}}})
	if !strings.Contains(string(ev.Data.ForStorage()), upstream) {
		t.Fatal("the event does not name the upstream project")
	}
	return ev
}

func confidentialIssue(t *testing.T, src *WebhookSource) *gitlab.Event {
	t.Helper()
	ev := normalised(t, src, map[string]any{"object_kind": "issue", "event_type": "confidential_issue",
		"project":           map[string]any{"id": 1, "path_with_namespace": "team/app"},
		"object_attributes": map[string]any{"iid": 5, "action": "open", "title": "the secret plan", "confidential": true}})
	if !ev.Confidential {
		t.Fatal("not confidential")
	}
	return ev
}

// SM-EVT-022, SM-EVT-024: one event becomes one item in each granted space, at once, and nothing elsewhere.
func TestWebhookDelivery(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "Team/")
	f.grant(src, "spc_b", "team/app")
	f.grant(src, "spc_c", "other/")
	a, b, c := f.mustSub("spc_a", "a", src), f.mustSub("spc_b", "b", src), f.mustSub("spc_c", "c", src)
	f.deliver()
	f.running(a, b, c)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	f.settled(a)
	f.settled(b)
	for _, s := range []*Subscription{a, b} {
		items := f.items(s.SpaceID)
		if len(items) != 1 {
			t.Fatalf("%d items in %s", len(items), s.SpaceID)
		}
		it, err := f.inbox.Get(f.ctx, s.SpaceID, items[0].ID)
		must(t, err)
		if it.Title != "GitLab" || !strings.Contains(it.Body, "hello") || it.Trusted["type"] != "gitlab.webhook.merge_request.open.v1" ||
			it.Trusted["subject"] != "evt.gitlab.shared.webhook.merge_request.open" || fmt.Sprint(it.Trusted["stream_seq"]) != "0" {
			t.Fatalf("item %+v", it)
		}
		if att := f.attachment(s.SpaceID, items[0]); !strings.Contains(att, "hello") {
			t.Fatalf("attachment %s", att)
		}
		if o := f.outcomes(s.SpaceID, s.ID); o[OutcomeAccepted] != 1 || len(o) != 1 {
			t.Fatalf("history %v", o)
		}
	}
	f.noTrace(c)
	f.wantTargets("m1", "a:done b:done")
	if f.count("SELECT count(*) FROM webhook_deliveries WHERE body IS NOT NULL") != 0 {
		t.Fatal("the body stays although nobody waits for it")
	}
	// A resend of a handled event reaches nobody.
	if again := f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello")); !again.Repeat || again.Queued != 0 {
		t.Fatalf("resend %+v", again)
	}
	f.wantTotals()
}

// Decision 2: the grant is checked again when the event is processed, and a dropped event leaves nothing, so a resend after
// a new grant arrives.
func TestWebhookGrantRevokedWhileWaiting(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	g := f.grant(src, "spc_a", "team/")
	f.grant(src, "spc_b", "team/")
	a, b := f.mustSub("spc_a", "a", src), f.mustSub("spc_b", "b", src)
	ev := gitlabEvent(t, src, "team/app", 1, "hello")
	f.accept(src, headerID("m1"), ev)
	must(t, f.svc.RemoveWebhookGrant(f.ctx, admin, src.ID, g.ID))
	f.deliver()
	f.settled(a)
	f.settled(b)
	f.noTrace(a)
	if len(f.items("spc_b")) != 1 {
		t.Fatal("the other space lost its event")
	}
	if state, last := f.state(a); state != "running" || last != "" {
		t.Fatalf("the subscription tells of the event: %s %q", state, last)
	}
	f.grant(src, "spc_a", "TEAM/APP")
	f.accept(src, headerID("m1"), ev)
	f.settled(a)
	if len(f.items("spc_a")) != 1 || len(f.items("spc_b")) != 1 {
		t.Fatal("the resend after the new grant did not arrive, or arrived twice elsewhere")
	}
	f.wantTotals()
}

// SM-EVT-024: a stop of central between the intake and the end of processing loses nothing and makes nothing twice.
func TestWebhookDeliveryAcrossRestarts(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "one"))
	stop := f.deliver()
	f.settled(a)
	stop()
	f.accept(src, headerID("m2"), gitlabEvent(t, src, "team/app", 1, "two")) // nobody is woken
	// As if central had stopped after the item was made and before that was recorded.
	f.exec("UPDATE webhook_delivery_targets SET state = 'waiting', finished_at = NULL WHERE delivery_id = (SELECT id FROM webhook_deliveries WHERE message_id = 'm1')")
	f.exec("UPDATE webhook_deliveries SET body = ?1, body_bytes = length(?1) WHERE message_id = 'm1'", gitlabEvent(t, src, "team/app", 1, "one").Data.ForStorage())
	f.deliver()
	f.settled(a)
	if n := len(f.items("spc_a")); n != 2 {
		t.Fatalf("%d items, want 2", n)
	}
	if o := f.outcomes("spc_a", a.ID); o[OutcomeAccepted] != 2 || o[OutcomeDuplicate] != 1 {
		t.Fatalf("history %v", o)
	}
	f.wantTargets("m1", "a:done")
}

// A lost wake-up costs one round of the manager at most.
func TestWebhookSweepFindsWhatWasNotAnnounced(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	// One round only: a second one, pending from the subscription's creation, could come late and find what is stored below.
	select {
	case <-f.svc.changed:
	default:
	}
	f.deliver()
	f.running(a)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "x"))
	f.settled(a)
	time.Sleep(50 * time.Millisecond)  // the worker is at rest
	f.stored(src.ID, "spc_a", a.ID, 1) // past AcceptWebhook, and damaged, so that it is dropped
	f.exec("UPDATE webhook_delivery_targets SET queued_at = ? WHERE state = 'waiting'", time.Now().UnixMicro())
	time.Sleep(100 * time.Millisecond)
	if f.count("SELECT count(*) FROM webhook_delivery_targets WHERE state = 'waiting'") != 1 {
		t.Fatal("handled without a wake-up: the test shows nothing")
	}
	f.svc.notify() // starts a round
	f.settled(a)
}

// What a stopped subscription, source or space has waiting stays, and is delivered when it runs again.
func TestWebhookDeliveryStops(t *testing.T) {
	for name, c := range map[string]struct {
		stop, start func(f *fx, src *WebhookSource, s *Subscription)
		state       string
		// unreceived: nothing is even taken for the space meanwhile, so the event arrives before the stop.
		unreceived bool
	}{
		"disabled subscription": {
			stop:  func(f *fx, _ *WebhookSource, s *Subscription) { f.update(s, SubscriptionUpdate{Enabled: false}) },
			start: func(f *fx, _ *WebhookSource, s *Subscription) { f.update(s, SubscriptionUpdate{Enabled: true}) },
			state: "disabled",
		},
		"paused space with while_paused stop": {
			stop: func(f *fx, _ *WebhookSource, s *Subscription) {
				f.update(s, SubscriptionUpdate{Enabled: true, WhilePaused: PausedStop})
				f.exec("UPDATE spaces SET state = 'paused' WHERE id = 'spc_a'")
				f.svc.SpaceStateChanged()
			},
			start: func(f *fx, _ *WebhookSource, _ *Subscription) {
				f.exec("UPDATE spaces SET state = 'active' WHERE id = 'spc_a'")
				f.svc.SpaceStateChanged()
			},
			state: "paused",
		},
		"disabled source": {
			stop: func(f *fx, src *WebhookSource, _ *Subscription) {
				f.exec("UPDATE event_connections SET enabled = 0, version = version + 1 WHERE id = ?", src.ID)
				f.svc.notify()
			},
			start: func(f *fx, src *WebhookSource, _ *Subscription) {
				f.exec("UPDATE event_connections SET enabled = 1, version = version + 1 WHERE id = ?", src.ID)
				f.svc.notify()
			},
			state: "stopped", unreceived: true,
		},
		"archived space": {
			stop: func(f *fx, _ *WebhookSource, _ *Subscription) {
				f.exec("UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'")
				f.svc.SpaceStateChanged()
			},
			start: func(f *fx, _ *WebhookSource, _ *Subscription) {
				f.exec("UPDATE spaces SET state = 'active' WHERE id = 'spc_a'")
				f.svc.SpaceStateChanged()
			},
			state: "stopped", unreceived: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWebhookFx(t)
			src := f.source("shared", "")
			f.grant(src, "spc_a", "team/")
			f.grant(src, "spc_b", "team/")
			a, b := f.mustSub("spc_a", "a", src), f.mustSub("spc_b", "b", src)
			stop := f.deliver()
			f.running(a, b)
			c.stop(f, src, a)
			eventually(t, c.state, func() bool { st, _ := f.state(a); return st == c.state })
			// No manager runs while the state is set back or the event is accepted: a disabled subscription or source shows its
			// state from the row before the manager has stopped its worker, and a round still pending would start the worker in
			// that gap. The manager runs again after the event, so the other subscription still gets its event.
			stop()
			if c.unreceived { // it was on its way when the stop came
				f.exec("UPDATE spaces SET state = 'active' WHERE id = 'spc_a'")
				f.exec("UPDATE event_connections SET enabled = 1 WHERE id = ?", src.ID)
			}
			f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "x"))
			if c.unreceived {
				c.stop(f, src, a)
			}
			f.deliver()
			time.Sleep(150 * time.Millisecond)
			if n := len(f.items("spc_a")); n != 0 {
				t.Fatalf("%d items while stopped", n)
			}
			var target string
			var attempts int
			must(t, f.s.ReadDB().QueryRowContext(f.ctx, "SELECT state, attempts FROM webhook_delivery_targets WHERE subscription_id = ?", a.ID).Scan(&target, &attempts))
			if target != webhookTargetWaiting || attempts != 0 {
				t.Fatalf("the event does not wait: state %s, attempts %d", target, attempts)
			}
			if name != "disabled source" {
				f.settled(b) // nobody else is held up
			}
			c.start(f, src, a)
			f.settled(a)
			f.settled(b)
			if len(f.items("spc_a")) != 1 || len(f.items("spc_b")) != 1 {
				t.Fatal("not delivered after the stop")
			}
		})
	}
}

// The ingestion rate limit is the Pulse subscriptions': what is over it waits, and counts as no attempt.
func TestWebhookRateLimit(t *testing.T) {
	f := newWebhookFx(t)
	f.svc.o.RateFor = func(_ context.Context, spaceID string) int64 { return map[string]int64{"spc_a": 1}[spaceID] }
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	f.grant(src, "spc_b", "team/")
	a, b := f.mustSub("spc_a", "a", src), f.mustSub("spc_b", "b", src)
	stop := f.deliver()
	for _, m := range []string{"m1", "m2", "m3"} {
		f.accept(src, headerID(m), gitlabEvent(t, src, "team/app", 1, m))
	}
	f.settled(b)
	eventually(t, "throttled", func() bool { _, last := f.state(a); return strings.HasPrefix(last, "throttled: ") })
	if len(f.items("spc_a")) != 1 || len(f.items("spc_b")) != 3 {
		t.Fatalf("%d and %d items", len(f.items("spc_a")), len(f.items("spc_b")))
	}
	if f.count("SELECT count(*) FROM webhook_delivery_targets WHERE subscription_id = ? AND state = 'waiting' AND attempts = 0", a.ID) != 2 {
		t.Fatal("the events over the limit do not wait")
	}
	start := time.Now()
	stop()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("a throttled subscription held the stop up for %s", d)
	}
}

// A failure is retried later and holds up neither the next event nor another subscription.
func TestWebhookDeliveryRetries(t *testing.T) {
	f := newWebhookFx(t)
	var logged syncBuffer
	f.svc.o.Log = slog.New(slog.NewTextHandler(&logged, nil))
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	f.grant(src, "spc_b", "team/")
	a, b := f.mustSub("spc_a", "a", src), f.mustSub("spc_b", "b", src)
	f.exec("CREATE TRIGGER t_fail BEFORE INSERT ON inbox_items WHEN NEW.space_id = 'spc_a' AND NEW.body LIKE '%poison%' BEGIN SELECT RAISE(ABORT, 'broken'); END")
	f.deliver()
	f.running(a, b)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "poison"))
	eventually(t, "a failed attempt", func() bool {
		return f.count("SELECT count(*) FROM webhook_delivery_targets WHERE subscription_id = ? AND state = 'waiting' AND attempts = 1 AND next_attempt_at > 0", a.ID) == 1
	})
	if _, last := f.state(a); last != webhookFailedState {
		t.Fatalf("last error %q", last)
	}
	f.accept(src, headerID("m2"), gitlabEvent(t, src, "team/app", 1, "fine"))
	f.settled(b)
	eventually(t, "the next event", func() bool { return len(f.items("spc_a")) == 1 })
	f.wantTargets("m1", "a:waiting b:done")
	f.exec("DROP TRIGGER t_fail")
	f.settled(a) // by itself, when its time has come
	if len(f.items("spc_a")) != 2 || len(f.items("spc_b")) != 2 {
		t.Fatal("not every event arrived")
	}
	eventually(t, "the error cleared", func() bool { _, last := f.state(a); return last == "" })
	if out := logged.String(); !strings.Contains(out, "it is retried") || strings.Contains(out, "poison") {
		t.Fatalf("log: %s", out)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// SM-EVT-025, decision 8: a confidential event reaches only a subscription that includes them, custom definitions too.
func TestWebhookConfidential(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	without, with := f.mustSub("spc_a", "without", src), f.mustSub("spc_a", "with", src)
	f.exec("UPDATE event_subscriptions SET include_confidential = 1 WHERE id = ?", with.ID)
	f.deliver()
	f.accept(src, headerID("m1"), confidentialIssue(t, src))
	f.settled(without)
	f.settled(with)
	items := f.items("spc_a")
	if len(items) != 1 || items[0].SourceID != with.ID {
		t.Fatalf("items %+v", items)
	}
	if n := f.count("SELECT (SELECT count(*) FROM event_deliveries WHERE subscription_id = ?1) + (SELECT count(*) FROM webhook_delivery_targets WHERE subscription_id = ?1)", without.ID); n != 0 {
		t.Fatal("the dropped event left a trace")
	}
}

// A subscription that asks for something else meanwhile does not get what waited for its old subject.
func TestWebhookSubjectChangedWhileWaiting(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	a := f.mustSub("spc_a", "a", src)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "x"))
	f.update(a, SubscriptionUpdate{Enabled: true, Custom: &template.Definition{Subject: "evt.gitlab.own.webhook.pipeline.*", Title: "x"}})
	f.deliver()
	f.settled(a)
	f.noTrace(a)
}

// leftover puts an open quarantine entry of the subscription on the event of the message, as an earlier attempt that
// did not finish would have left it. It returns the entry's ID.
func (f *fx) leftover(s *Subscription, messageID string) string {
	f.t.Helper()
	var eventID string
	must(f.t, f.s.ReadDB().QueryRowContext(f.ctx, "SELECT id FROM webhook_deliveries WHERE message_id = ?", messageID).Scan(&eventID))
	const id = "qrn_leftover"
	f.exec(`INSERT INTO event_quarantine (id, subscription_id, event_id, subject, type, source, event_time, content_type, payload, error, created_at, depth)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, s.ID, eventID, "evt.gitlab.shared.webhook.merge_request.open",
		"gitlab.webhook.merge_request.open.v1", "gitlab", 0, "application/json", []byte("{}"), "left by an earlier attempt", 0, 0)
	return id
}

// quarantineStatus is the status of a quarantine entry.
func (f *fx) quarantineStatus(id string) string {
	f.t.Helper()
	var st string
	must(f.t, f.s.ReadDB().QueryRowContext(f.ctx, "SELECT status FROM event_quarantine WHERE id = ?", id).Scan(&st))
	return st
}

// A delivery closes an open entry of the same event, but a discarded one stays discarded: its operator decided against it.
func TestWebhookDeliveryKeepsADiscardedEntry(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	s := f.mustSub("spc_a", "a", src)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	id := f.leftover(s, "m1")
	if _, err := f.svc.ResolveQuarantine(f.ctx, admin, "spc_a", s.ID, id, false); err != nil {
		t.Fatalf("discard: %v", err)
	}
	f.deliver()
	f.settled(s)
	f.wantTargets("m1", "a:done")
	if st := f.quarantineStatus(id); st != "discarded" {
		t.Fatalf("the discarded entry is %s after the delivery", st)
	}
	if n := len(f.items("spc_a")); n != 1 {
		t.Fatalf("%d items", n)
	}
}

// A delivery closes an open entry of the same event as reprocessed, and the change feed tells the subscription changed.
func TestWebhookDeliveryClosesAnOpenEntry(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	s := f.mustSub("spc_a", "a", src)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "hello"))
	id := f.leftover(s, "m1")
	changed := func() int {
		return f.count("SELECT count(*) FROM changes WHERE space_id = 'spc_a' AND resource_type = 'event_subscription' AND resource_id = ? AND action = 'updated'", s.ID)
	}
	before := changed()
	f.deliver()
	f.settled(s)
	f.wantTargets("m1", "a:done")
	if st := f.quarantineStatus(id); st != "reprocessed" {
		t.Fatalf("the open entry is %s after the delivery", st)
	}
	if n := changed() - before; n != 1 {
		t.Fatalf("%d change records for the closed entry, want 1", n)
	}
}

// needs is a definition that accepts no GitLab event, and quotes the upstream project when it refuses one.
func needs(src *WebhookSource) *template.Definition {
	return &template.Definition{Subject: "evt.gitlab." + src.SourceKey + ".webhook.>", Title: "GitLab", Body: "{{data | json}}",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"payload":{"type":"object","properties":{
			"object_attributes":{"type":"object","properties":{"title":{"pattern":"^never$"}}},
			"source_pipeline":{"type":"object","properties":{"project":{"type":"object","properties":{
				"path_with_namespace":{"pattern":"^never$"}}}}}}}}}`)}
}

// Every reader of a stored event sees what the space may see at the time it reads.
func TestWebhookReaders(t *testing.T) {
	setup := func(t *testing.T, make func(*testing.T, *WebhookSource) *gitlab.Event) (f *fx, s *Subscription, own, other *WebhookGrant, src *WebhookSource) {
		f = newWebhookFx(t)
		src = f.source("shared", "")
		own, other = f.grant(src, "spc_a", "team/"), f.grant(src, "spc_a", "hidden/")
		var err error
		s, err = f.svc.CreateSubscription(f.ctx, admin, "spc_a", SubscriptionInput{Name: "a", ConnectionID: src.ID, Custom: needs(src)})
		must(t, err)
		f.exec("UPDATE event_subscriptions SET include_confidential = 1 WHERE id = ?", s.ID)
		f.accept(src, headerID("m1"), make(t, src))
		return f, s, own, other, src
	}
	revoke := func(f *fx, src *WebhookSource, g *WebhookGrant) {
		f.t.Helper()
		must(f.t, f.svc.RemoveWebhookGrant(f.ctx, admin, src.ID, g.ID))
	}
	entry := func(f *fx, s *Subscription) *QuarantineEntry {
		f.t.Helper()
		q, err := f.svc.Quarantine(f.ctx, "spc_a", s.ID, "")
		must(f.t, err)
		if len(q) != 1 {
			f.t.Fatalf("%d quarantine entries", len(q))
		}
		return q[0]
	}
	anyBody := template.Definition{Subject: "evt.gitlab.shared.webhook.>", Title: "GitLab", Body: "{{data | json}}"}

	t.Run("inbox", func(t *testing.T) {
		f, s, _, other, src := setup(t, triggered)
		f.update(s, SubscriptionUpdate{Enabled: true, Custom: &anyBody})
		f.accept(src, headerID("m2"), triggered(t, src))
		revoke(f, src, other) // while both wait
		f.deliver()
		f.settled(s)
		items := f.items("spc_a")
		if len(items) != 2 {
			t.Fatalf("%d items", len(items))
		}
		for _, it := range items {
			full, err := f.inbox.Get(f.ctx, "spc_a", it.ID)
			must(t, err)
			if all := mustJSON(full) + f.attachment("spc_a", it); strings.Contains(all, upstream) || strings.Contains(all, `"refs"`) || !strings.Contains(all, "team/app") {
				t.Fatalf("item %s", all)
			}
		}
	})
	t.Run("inbox within the grant", func(t *testing.T) {
		f, s, _, _, _ := setup(t, triggered)
		f.update(s, SubscriptionUpdate{Enabled: true, Custom: &anyBody})
		f.deliver()
		f.settled(s)
		if att := f.attachment("spc_a", f.items("spc_a")[0]); !strings.Contains(att, upstream) || strings.Contains(att, `"refs"`) {
			t.Fatalf("attachment %s", att)
		}
	})
	t.Run("quarantine", func(t *testing.T) {
		f, s, own, other, src := setup(t, triggered)
		f.deliver()
		f.settled(s)
		q := entry(f, s)
		if !strings.Contains(q.Payload, upstream) || strings.Contains(q.Payload, `"refs"`) || q.Status != "open" {
			t.Fatalf("entry within the grant %+v", q)
		}
		// Nothing that is kept as text quotes the project, because text cannot be filtered later.
		if strings.Contains(q.Error, upstream) || f.count("SELECT count(*) FROM event_deliveries WHERE detail LIKE '%hidden%'") != 0 {
			t.Fatalf("error %q", q.Error)
		}
		revoke(f, src, other)
		if q = entry(f, s); strings.Contains(q.Payload, "hidden") || !strings.Contains(q.Payload, "team/app") {
			t.Fatalf("entry after the revoke %+v", q)
		}
		if n := f.count("SELECT count(*) FROM event_quarantine WHERE instr(payload, 'hidden/upstream') > 0"); n != 1 {
			t.Fatal("the entry lost its marks")
		}
		revoke(f, src, own)
		if q = entry(f, s); q.Payload != "" || !strings.HasPrefix(q.Error, "withheld: ") || strings.Contains(q.Error, "team") {
			t.Fatalf("entry without a grant %+v", q)
		}
	})
	t.Run("quarantine of a confidential event", func(t *testing.T) {
		f, s, _, _, _ := setup(t, confidentialIssue)
		f.deliver()
		f.settled(s)
		if q := entry(f, s); !strings.Contains(q.Payload, "the secret plan") || !strings.Contains(q.Error, "the secret plan") {
			t.Fatalf("entry %+v", q)
		}
		f.exec("UPDATE event_subscriptions SET include_confidential = 0")
		if q := entry(f, s); strings.Contains(mustJSON(q), "secret plan") || !strings.HasPrefix(q.Error, "withheld: ") {
			t.Fatalf("entry %+v", q)
		}
		_, err := f.svc.ResolveQuarantine(f.ctx, admin, "spc_a", s.ID, entry(f, s).ID, true)
		wantCode(t, err, apperr.CodePrecondition)
	})
	t.Run("reprocess", func(t *testing.T) {
		f, s, own, other, src := setup(t, triggered)
		f.deliver()
		f.settled(s)
		id := entry(f, s).ID
		// It fails again; the answer is an entry as well.
		q, err := f.svc.ResolveQuarantine(f.ctx, admin, "spc_a", s.ID, id, true)
		if err != nil || q.Status != "open" || strings.Contains(q.Payload, `"refs"`) || strings.Contains(q.Error, "hidden") {
			t.Fatalf("%+v %v", q, err)
		}
		f.update(s, SubscriptionUpdate{Enabled: true, Custom: &anyBody})
		revoke(f, src, other)
		revoke(f, src, own)
		_, err = f.svc.ResolveQuarantine(f.ctx, admin, "spc_a", s.ID, id, true)
		wantCode(t, err, apperr.CodePrecondition)
		if !strings.Contains(err.Error(), "no grant covers it") || entry(f, s).Status != "open" || len(f.items("spc_a")) != 0 {
			t.Fatalf("reprocessing without a grant: %v", err)
		}
		f.grant(src, "spc_a", "team/")
		q, err = f.svc.ResolveQuarantine(f.ctx, admin, "spc_a", s.ID, id, true)
		if err != nil || q.Status != "reprocessed" {
			t.Fatalf("%+v %v", q, err)
		}
		if att := f.attachment("spc_a", f.items("spc_a")[0]); strings.Contains(att, "hidden") {
			t.Fatalf("attachment %s", att)
		}
	})
	t.Run("discard", func(t *testing.T) {
		f, s, own, _, src := setup(t, triggered)
		f.deliver()
		f.settled(s)
		revoke(f, src, own)
		q, err := f.svc.ResolveQuarantine(f.ctx, admin, "spc_a", s.ID, entry(f, s).ID, false)
		if err != nil || q.Status != "discarded" || q.Payload != "" {
			t.Fatalf("%+v %v", q, err)
		}
	})
	t.Run("history", func(t *testing.T) {
		f, s, _, _, _ := setup(t, triggered)
		f.deliver()
		f.settled(s)
		d, err := f.svc.Deliveries(f.ctx, "spc_a", s.ID, 10)
		must(t, err)
		// The detail quotes no cause, because a cause can quote the event and the history is not filtered.
		if len(d) != 1 || d[0].Outcome != OutcomeQuarantined || d[0].Detail != "see the quarantine entry" || strings.Contains(mustJSON(d), "hidden") || strings.Contains(mustJSON(d), "team/app") {
			t.Fatalf("history %s", mustJSON(d))
		}
	})
	t.Run("replay", func(t *testing.T) {
		f, s, _, _, _ := setup(t, triggered)
		_, err := f.svc.Replay(f.ctx, admin, "spc_a", s.ID, 1, ReplayInput{Policy: StartAll, Reason: "again"})
		wantCode(t, err, apperr.CodePrecondition)
	})
}

// The two ways into processing do not mix: a webhook event is processed from its stored form only.
func TestProcessRefusesTheWrongForm(t *testing.T) {
	f := newFx(t)
	src := f.source("own", "spc_a")
	hook := f.mustSub("spc_a", "hook", src)
	pulse := f.subscribe("spc_a", "issues", Cursor{})
	ev := gitlabEvent(t, src, "team/app", 1, "x")
	e := template.Event{ID: "e1", Subject: ev.Subject, Data: ev.Data.ForStorage()}
	if err := f.svc.Process(f.ctx, hook.ID, e, 0, Origin{}); err == nil {
		t.Fatal("Process took a webhook event")
	}
	if err := f.svc.processWebhook(f.ctx, pulse.ID, e, ev.Data, Origin{}); err == nil {
		t.Fatal("processWebhook took an event for a Pulse subscription")
	}
	if f.count("SELECT count(*) FROM event_deliveries") != 0 || len(f.items("spc_a")) != 0 {
		t.Fatal("something was recorded")
	}
}

// Decision 6: nothing waits longer than its time, also where nothing runs and no further event arrives.
func TestWebhookTooOldWithoutAnotherEvent(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	idle, active := f.mustSub("spc_a", "idle", src), f.mustSub("spc_a", "live", src)
	f.update(idle, SubscriptionUpdate{Enabled: false})
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "old"))
	f.accept(src, headerID("m2"), gitlabEvent(t, src, "team/app", 1, "new"))
	f.exec("UPDATE webhook_delivery_targets SET queued_at = ? WHERE delivery_id = (SELECT id FROM webhook_deliveries WHERE message_id = 'm1')",
		time.Now().Add(-7*24*time.Hour-time.Minute).UnixMicro())
	f.deliver()
	f.settled(active)
	eventually(t, "the idle one's expired", func() bool { return f.targets("m1") == "idle:expired live:expired" })
	f.wantTargets("m2", "idle:waiting live:done")
	if n := len(f.items("spc_a")); n != 1 {
		t.Fatalf("%d items", n)
	}
	if f.count("SELECT count(*) FROM webhook_deliveries WHERE message_id = 'm1' AND body IS NOT NULL") != 0 {
		t.Fatal("the body stays")
	}
	f.wantTotals()
}

// A deleted subscription and a purged space leave no body that nobody waits for, and take none from others.
func TestWebhookBodiesOfTheDeleted(t *testing.T) {
	f := newWebhookFx(t)
	f.svc.webhookBatch = 2
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	f.grant(src, "spc_b", "team/shared")
	a, b := f.mustSub("spc_a", "a", src), f.mustSub("spc_b", "b", src)
	send := func(prefix string) {
		for i := range 5 {
			f.accept(src, headerID(fmt.Sprint(prefix, i)), gitlabEvent(t, src, "team/app", 1, "x"))
		}
		f.accept(src, headerID(prefix+"-shared"), gitlabEvent(t, src, "team/shared", 2, "x"))
	}
	bodies := func(want int) {
		t.Helper()
		if n := f.count("SELECT count(*) FROM webhook_deliveries WHERE body IS NOT NULL"); n != want {
			t.Fatalf("%d bodies, want %d", n, want)
		}
		f.wantTotals()
	}
	send("m")
	bodies(6)
	must(t, f.svc.DeleteSubscription(f.ctx, admin, "spc_a", a.ID))
	bodies(1)
	f.mustSub("spc_a", "again", src)
	send("n")
	bodies(7)
	f.exec("UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'")
	must(t, f.svc.DrainSpaceWebhooks(f.ctx, admin, "spc_a"))
	bodies(2)
	f.deliver()
	f.settled(b)
	bodies(0)
	if len(f.items("spc_b")) != 2 {
		t.Fatal("the other space lost events")
	}
}
