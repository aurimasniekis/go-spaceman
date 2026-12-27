package events

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

// gitlabEvent is a normalised merge request event of the project; text makes its body differ.
func gitlabEvent(t *testing.T, src *WebhookSource, project string, projectID int64, text string) *gitlab.Event {
	t.Helper()
	b, err := json.Marshal(map[string]any{"object_kind": "merge_request", "project": map[string]any{"id": projectID, "path_with_namespace": project},
		"object_attributes": map[string]any{"iid": 7, "action": "open", "state": "opened", "title": text}})
	must(t, err)
	ev, err := gitlab.Normalise(b, gitlab.Options{SourceKey: src.SourceKey, Address: src.GitLabURL})
	must(t, err)
	return ev
}

func headerID(v string) WebhookMessageID { return WebhookMessageID{Kind: WebhookIDHeader, Value: v} }

func (f *fx) accept(src *WebhookSource, id WebhookMessageID, ev *gitlab.Event) AcceptedWebhook {
	f.t.Helper()
	a, err := f.svc.AcceptWebhook(f.ctx, src.ID, id, ev)
	must(f.t, err)
	return a
}

func (f *fx) grant(src *WebhookSource, space, path string) *WebhookGrant {
	f.t.Helper()
	g, err := f.svc.AddWebhookGrant(f.ctx, admin, src.ID, WebhookGrantInput{SpaceID: space, Path: path})
	must(f.t, err)
	return g
}

func (f *fx) mustSub(space, name string, src *WebhookSource) *Subscription {
	f.t.Helper()
	s, err := f.webhookSub(space, name, src.ID)
	must(f.t, err)
	return s
}

// targets lists the targets of the message as "subscription name:state", in order of name.
func (f *fx) targets(messageID string) string {
	f.t.Helper()
	var out []string
	f.scan(fmt.Sprintf(`SELECT s.name || ':' || t.state FROM webhook_delivery_targets t JOIN webhook_deliveries d ON d.id = t.delivery_id
		JOIN event_subscriptions s ON s.id = t.subscription_id WHERE d.message_id = '%s' ORDER BY s.name`, messageID), func(v any) { out = append(out, fmt.Sprint(v)) })
	return strings.Join(out, " ")
}

func (f *fx) wantTargets(messageID, want string) {
	f.t.Helper()
	if got := f.targets(messageID); got != want {
		f.t.Fatalf("targets of %s: %q, want %q", messageID, got, want)
	}
}

// wantTotals checks that the running totals still add up.
func (f *fx) wantTotals() {
	f.t.Helper()
	diff, err := f.svc.CheckWebhookTotals(f.ctx)
	must(f.t, err)
	if len(diff) != 0 {
		f.t.Fatalf("running totals differ: %+v", diff)
	}
}

func TestWebhookEndpoint(t *testing.T) {
	f := newWebhookFx(t)
	in := sourceInput("own", "spc_a")
	in.AllowedAddresses = []string{"192.0.2.0/24", "2001:db8::1"}
	src, _, err := f.svc.CreateWebhookSource(f.ctx, admin, in)
	must(t, err)
	endpoint := func() *WebhookEndpoint {
		t.Helper()
		ep, err := f.svc.WebhookEndpoint(f.ctx, src.HookID)
		must(t, err)
		return ep
	}
	ep := endpoint()
	if ep.SourceID != src.ID || ep.SourceKey != "own" || ep.AuthMode != WebhookSigning || !ep.Active || !ep.LastEventAt.IsZero() ||
		fmt.Sprint(ep.AllowedAddresses) != "[192.0.2.0/24 2001:db8::1/128]" {
		t.Fatalf("endpoint %+v", ep)
	}
	_, err = f.svc.WebhookEndpoint(f.ctx, strings.Repeat("A", 22))
	wantCode(t, err, "not_found")

	must(t, f.svc.TouchWebhookSource(f.ctx, src.ID))
	if endpoint().LastEventAt.IsZero() {
		t.Fatal("last event not recorded")
	}
	f.exec("UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'")
	if endpoint().Active {
		t.Fatal("a source of an archived space is active")
	}
	f.exec("UPDATE spaces SET state = 'active' WHERE id = 'spc_a'")
	f.exec("UPDATE event_connections SET enabled = 0 WHERE id = ?", src.ID)
	if endpoint().Active {
		t.Fatal("a disabled source is active")
	}
	// A damaged list must not become an empty one, which allows everybody.
	f.exec(`UPDATE webhook_sources SET allowed_addresses_json = '["nonsense"]' WHERE connection_id = ?`, src.ID)
	if _, err := f.svc.WebhookEndpoint(f.ctx, src.HookID); err == nil {
		t.Fatal("a damaged allowlist was accepted")
	}
}

// SM-EVT-022, SM-EVT-024: an event waits for the subscriptions of the spaces that may see it, and leaves nothing elsewhere.
func TestWebhookAssignment(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/app")
	f.grant(src, "spc_b", "other/")
	f.mustSub("spc_a", "a-one", src)
	f.mustSub("spc_a", "a-two", src)
	f.mustSub("spc_b", "b-one", src)
	f.exec("UPDATE event_subscriptions SET effective_subject = 'evt.gitlab.shared.webhook.pipeline.*' WHERE name = 'a-two'")

	if a := f.accept(src, headerID("m1"), gitlabEvent(t, src, "Team/App", 1, "x")); a.Repeat || a.Queued != 1 {
		t.Fatalf("accepted %+v", a)
	}
	f.wantTargets("m1", "a-one:waiting")
	if n := f.count("SELECT count(*) FROM webhook_deliveries WHERE message_id = 'm1' AND unmatched = 0 AND body IS NOT NULL AND project_path = 'Team/App' AND project_id = 1"); n != 1 {
		t.Fatal("the delivery is not stored as expected")
	}

	// Outside every grant: listed for administrators, without a body or anything in a space.
	f.accept(src, headerID("m2"), gitlabEvent(t, src, "team/app-other", 2, "x"))
	f.wantTargets("m2", "")
	if n := f.count("SELECT count(*) FROM webhook_deliveries WHERE message_id = 'm2' AND unmatched = 1 AND body IS NULL"); n != 1 {
		t.Fatal("an unmatched event is not stored as expected")
	}
	if n := f.count("SELECT count(*) FROM event_deliveries"); n != 0 {
		t.Fatal("the intake wrote to the delivery history")
	}

	// Granted, but the space is archived.
	f.exec("UPDATE spaces SET state = 'archived' WHERE id = 'spc_b'")
	f.accept(src, headerID("m3"), gitlabEvent(t, src, "other/x", 3, "x"))
	f.wantTargets("m3", "")
	f.exec("UPDATE spaces SET state = 'paused' WHERE id = 'spc_b'")
	f.accept(src, headerID("m4"), gitlabEvent(t, src, "other/sub/x", 3, "x"))
	f.wantTargets("m4", "b-one:waiting")

	// The allowed-projects list narrows the grants.
	_, err := f.svc.UpdateWebhookSource(f.ctx, admin, src.ID, src.Version, WebhookSourceUpdate{Name: "shared", GitLabURL: src.GitLabURL, Enabled: true,
		AllowedProjects: []string{"other/"}})
	must(t, err)
	f.accept(src, headerID("m5"), gitlabEvent(t, src, "team/app", 1, "x"))
	f.wantTargets("m5", "")

	// A space's own source needs no grant.
	own := f.source("own", "spc_b")
	f.mustSub("spc_b", "b-own", own)
	f.accept(own, headerID("m6"), gitlabEvent(t, own, "any/thing", 9, "x"))
	f.wantTargets("m6", "b-own:waiting")
	f.wantTotals()
}

func TestWebhookInactiveSource(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	f.mustSub("spc_a", "a", src)
	for name, change := range map[string][2]string{
		"disabled": {"UPDATE event_connections SET enabled = 0 WHERE name = 'own'", "UPDATE event_connections SET enabled = 1 WHERE name = 'own'"},
		"archived": {"UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'", "UPDATE spaces SET state = 'active' WHERE id = 'spc_a'"},
	} {
		f.exec(change[0])
		if _, err := f.svc.AcceptWebhook(f.ctx, src.ID, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "x")); !errors.Is(err, ErrWebhookInactive) {
			t.Fatalf("%s: %v", name, err)
		}
		f.exec(change[1])
	}
	if _, err := f.svc.AcceptWebhook(f.ctx, "ecn_gone", headerID("m1"), gitlabEvent(t, src, "team/app", 1, "x")); !errors.Is(err, ErrWebhookInactive) {
		t.Fatalf("deleted: %v", err)
	}
	if n := f.count("SELECT count(*) FROM webhook_deliveries"); n != 0 {
		t.Fatalf("%d deliveries stored", n)
	}
}

// Decision 6: a repeat adds only targets that are missing or expired, and never changes a stored body.
func TestWebhookRepeats(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	f.mustSub("spc_a", "one", src)
	first, second := gitlabEvent(t, src, "team/app", 1, "first"), gitlabEvent(t, src, "team/app", 1, "second")
	body := func() (out string) {
		f.scan("SELECT coalesce(body, 'none') FROM webhook_deliveries WHERE message_id = 'm1'", func(v any) { out = fmt.Sprintf("%s", v) })
		return out
	}
	f.accept(src, headerID("m1"), first)
	if a := f.accept(src, headerID("m1"), second); !a.Repeat || a.Queued != 0 {
		t.Fatalf("repeat %+v", a)
	}
	// A subscription added since gets the stored body.
	f.mustSub("spc_a", "two", src)
	if a := f.accept(src, headerID("m1"), second); !a.Repeat || a.Queued != 1 {
		t.Fatalf("repeat %+v", a)
	}
	f.wantTargets("m1", "one:waiting two:waiting")
	if body() != string(first.Data.ForStorage()) {
		t.Fatal("a repeat replaced the stored body")
	}

	// All handled, body gone: nobody gets it twice, a new subscription gets the repeat's body.
	f.exec("UPDATE webhook_delivery_targets SET state = 'done', finished_at = 1")
	f.exec("UPDATE webhook_deliveries SET body = NULL, body_bytes = 0")
	if a := f.accept(src, headerID("m1"), second); a.Queued != 0 || body() != "none" {
		t.Fatalf("repeat of a handled event %+v", a)
	}
	f.mustSub("spc_a", "xtra", src)
	f.accept(src, headerID("m1"), second)
	f.wantTargets("m1", "one:done two:done xtra:waiting")
	if body() != string(second.Data.ForStorage()) {
		t.Fatal("the repeat's body was not taken")
	}
	// An expired target waits again.
	f.exec("UPDATE webhook_delivery_targets SET state = 'expired', finished_at = 1, attempts = 3, detail = 'x' WHERE state = 'waiting'")
	f.accept(src, headerID("m1"), second)
	f.wantTargets("m1", "one:done two:done xtra:waiting")
	if n := f.count("SELECT count(*) FROM webhook_delivery_targets WHERE state = 'waiting' AND attempts = 0 AND finished_at IS NULL AND detail = ''"); n != 1 {
		t.Fatal("the target was not reset")
	}
	if n := f.count("SELECT count(*) FROM webhook_deliveries"); n != 1 {
		t.Fatalf("%d deliveries", n)
	}
	f.wantTotals()
}

// The message ID of a secret-token source is not authenticated: a repeat that claims another project must not open the
// stored event to that project's spaces, nor change it.
func TestWebhookRepeatOfAnotherProject(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	f.grant(src, "spc_b", "other/")
	f.mustSub("spc_a", "a", src)
	f.mustSub("spc_b", "b", src)
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "x"))
	for range 2 {
		if a := f.accept(src, headerID("m1"), gitlabEvent(t, src, "other/app", 2, "x")); !a.Repeat || a.Queued != 0 {
			t.Fatalf("repeat %+v", a)
		}
		f.wantTargets("m1", "a:waiting")
		if n := f.count("SELECT count(*) FROM webhook_deliveries WHERE project_path = 'team/app'"); n != 1 {
			t.Fatal("the stored event changed")
		}
		// The second time without a stored body.
		f.exec("UPDATE webhook_deliveries SET body = NULL, body_bytes = 0")
	}
}

func TestWebhookGrantAfterTheEvent(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("shared", "")
	ev := gitlabEvent(t, src, "team/app", 1, "x")
	f.accept(src, headerID("m1"), ev)
	f.grant(src, "spc_a", "team/app")
	f.mustSub("spc_a", "a", src)
	if a := f.accept(src, headerID("m1"), ev); !a.Repeat || a.Queued != 1 {
		t.Fatalf("resend after the grant %+v", a)
	}
	if n := f.count("SELECT count(*) FROM webhook_deliveries WHERE unmatched = 1"); n != 0 {
		t.Fatal("still listed as unmatched")
	}
}

// Header IDs are unique by kind and value; a hash is a repeat for 10 minutes only.
func TestWebhookMessageIDs(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own", "spc_a")
	f.mustSub("spc_a", "a", src)
	ev := gitlabEvent(t, src, "team/app", 1, "x")
	hash := sha256.Sum256([]byte("body"))
	byHash := WebhookMessageID{Kind: WebhookIDBodyHash, Hash: hash[:]}
	for i, c := range []struct {
		id     WebhookMessageID
		repeat bool
	}{
		{headerID("m1"), false}, {headerID("m1"), true}, {headerID("M1"), false},
		{WebhookMessageID{Kind: WebhookIDIdempotency, Value: "m1"}, false}, {WebhookMessageID{Kind: WebhookIDIdempotency, Value: "m1"}, true},
		{byHash, false}, {byHash, true},
	} {
		if a := f.accept(src, c.id, ev); a.Repeat != c.repeat {
			t.Fatalf("%d: %+v", i, a)
		}
	}
	other := f.source("other", "spc_a")
	if a := f.accept(other, byHash, gitlabEvent(t, other, "team/app", 1, "x")); a.Repeat {
		t.Fatal("a hash matched another source's")
	}
	age := func(d time.Duration) {
		f.exec("UPDATE webhook_deliveries SET received_at = ? WHERE body_hash IS NOT NULL", time.Now().Add(-d).UnixMicro())
	}
	age(webhookHashWindow - 10*time.Second)
	if a := f.accept(src, byHash, ev); !a.Repeat {
		t.Fatal("not a repeat within the window")
	}
	age(webhookHashWindow + time.Second)
	if a := f.accept(src, byHash, ev); a.Repeat || a.Queued != 1 {
		t.Fatalf("after the window %+v", a)
	}
	if n := f.count("SELECT count(DISTINCT id) FROM webhook_deliveries WHERE connection_id = ? AND body_hash IS NOT NULL", src.ID); n != 2 {
		t.Fatalf("%d events of the same body, want 2", n)
	}
}

// Decision 6, budgets: the oldest events of whoever is over a budget expire, and their bodies go.
func TestWebhookBudgets(t *testing.T) {
	setup := func(t *testing.T) (*fx, *WebhookSource, int64) {
		f := newWebhookFx(t)
		src := f.source("shared", "")
		f.grant(src, "spc_a", "team/")
		f.grant(src, "spc_b", "other/")
		return f, src, int64(len(gitlabEvent(t, src, "team/app", 1, "x").Data.ForStorage()))
	}
	send := func(f *fx, src *WebhookSource, project string, messages ...string) {
		f.t.Helper()
		for _, m := range messages {
			f.accept(src, headerID(m), gitlabEvent(f.t, src, project, 1, "x"))
		}
	}
	detail := func(f *fx, want string, n int) {
		f.t.Helper()
		if got := f.count("SELECT count(*) FROM webhook_delivery_targets WHERE state = 'expired' AND detail = ? AND finished_at > 0", want); got != n {
			f.t.Fatalf("%d targets expired for %s, want %d", got, want, n)
		}
		if got := f.count(`SELECT count(*) FROM webhook_deliveries d WHERE (body IS NOT NULL) <>
			EXISTS (SELECT 1 FROM webhook_delivery_targets t WHERE t.delivery_id = d.id AND t.state = 'waiting')`); got != 0 {
			f.t.Fatalf("%d bodies do not match what waits", got)
		}
		f.wantTotals()
	}
	t.Run("events of a subscription", func(t *testing.T) {
		f, src, _ := setup(t)
		f.svc.webhookBudgets.subscriptionEvents = 2
		f.mustSub("spc_a", "a", src)
		send(f, src, "team/app", "m1", "m2", "m3")
		f.wantTargets("m1", "a:expired")
		f.wantTargets("m3", "a:waiting")
		detail(f, webhookExpiredSubscription, 1)
	})
	t.Run("bytes of a subscription", func(t *testing.T) {
		f, src, n := setup(t)
		f.svc.webhookBudgets.subscriptionBytes = 2 * n
		f.mustSub("spc_a", "a", src)
		f.mustSub("spc_b", "b", src)
		send(f, src, "other/app", "o1")
		send(f, src, "team/app", "m1", "m2", "m3", "m4")
		f.wantTargets("m2", "a:expired")
		f.wantTargets("m3", "a:waiting")
		f.wantTargets("o1", "b:waiting")
		detail(f, webhookExpiredSubscription, 2)
	})
	t.Run("a space", func(t *testing.T) {
		f, src, n := setup(t)
		f.svc.webhookBudgets.spaceBytes = 3*n + n/2
		f.mustSub("spc_a", "a1", src)
		f.mustSub("spc_a", "a2", src)
		f.mustSub("spc_b", "b", src)
		send(f, src, "other/app", "o1")
		send(f, src, "team/app", "m1", "m2") // two subscriptions each: four bodies' worth
		if got := f.count("SELECT count(*) FROM webhook_delivery_targets WHERE state = 'waiting' AND space_id = 'spc_a'"); got != 3 {
			t.Fatalf("%d waiting", got)
		}
		f.wantTargets("m2", "a1:waiting a2:waiting")
		f.wantTargets("o1", "b:waiting")
		detail(f, webhookExpiredSpace, 1)
	})
	t.Run("a source: the space holding the most first", func(t *testing.T) {
		f, src, n := setup(t)
		f.svc.webhookBudgets.sourceBytes = 5*n + n/2
		// Space a has more, spread over three subscriptions; space b's one subscription is the largest.
		f.mustSub("spc_a", "a1", src)
		f.mustSub("spc_a", "a2", src)
		f.mustSub("spc_a", "a3", src)
		f.mustSub("spc_b", "b", src)
		send(f, src, "other/app", "o1", "o2")
		send(f, src, "team/app", "m1")
		send(f, src, "team/app", "m2")
		f.wantTargets("o1", "b:waiting")
		f.wantTargets("o2", "b:waiting")
		detail(f, webhookExpiredSource, 3)
	})
	t.Run("a bounded number per request", func(t *testing.T) {
		f, src, _ := setup(t)
		f.mustSub("spc_a", "a", src)
		send(f, src, "team/app", "m1", "m2", "m3", "m4")
		f.svc.webhookBudgets.subscriptionEvents, f.svc.webhookBudgets.perRequest = 1, 2
		send(f, src, "team/app", "m5")
		detail(f, webhookExpiredSubscription, 2)
		send(f, src, "team/app", "m6")
		send(f, src, "team/app", "m7")
		f.wantTargets("m6", "a:expired")
		f.wantTargets("m7", "a:waiting")
		detail(f, webhookExpiredSubscription, 6)
	})
	t.Run("250 per request unless set otherwise", func(t *testing.T) {
		f, src, _ := setup(t)
		f.mustSub("spc_a", "a", src)
		for i := range 260 {
			send(f, src, "team/app", fmt.Sprint("m", i))
		}
		f.svc.webhookBudgets.subscriptionEvents = 1
		send(f, src, "team/app", "last")
		detail(f, webhookExpiredSubscription, 250)
	})
	t.Run("too old", func(t *testing.T) {
		f, src, _ := setup(t)
		f.mustSub("spc_a", "a", src)
		send(f, src, "team/app", "m1", "m2")
		f.exec("UPDATE webhook_delivery_targets SET queued_at = ? WHERE delivery_id = (SELECT id FROM webhook_deliveries WHERE message_id = 'm1')",
			time.Now().Add(-7*24*time.Hour-time.Minute).UnixMicro())
		send(f, src, "team/app", "m3")
		f.wantTargets("m1", "a:expired")
		f.wantTargets("m2", "a:waiting")
		detail(f, webhookExpiredAge, 1)
	})
	t.Run("the total", func(t *testing.T) {
		f, src, n := setup(t)
		f.svc.webhookBudgets.totalBytes = 2 * n
		f.mustSub("spc_a", "a", src)
		send(f, src, "team/app", "m1", "m2")
		if _, err := f.svc.AcceptWebhook(f.ctx, src.ID, headerID("m3"), gitlabEvent(t, src, "team/app", 1, "x")); !errors.Is(err, ErrWebhookStoreFull) {
			t.Fatalf("over the total: %v", err)
		}
		if f.count("SELECT count(*) FROM webhook_deliveries") != 2 {
			t.Fatal("a refused event was stored")
		}
		// What needs no space is still taken: a repeat, and an event nobody waits for.
		send(f, src, "team/app", "m1")
		send(f, src, "nobody/app", "m4")
		detail(f, webhookExpiredSubscription, 0)
	})
}
