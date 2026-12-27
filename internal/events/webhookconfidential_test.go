package events

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
)

func allow() error { return nil }

// confidentialFollower is a template with two published versions to come, on a source of spc_a.
func confidentialFollower(t *testing.T) (f *fx, src *WebhookSource, tm *Template, def template.Definition) {
	t.Helper()
	f = newWebhookFx(t)
	src = f.source("own-a", "spc_a")
	def = template.Definition{Subject: "evt.gitlab.own-a.webhook.>", Variables: []template.Variable{{Name: "label", Pattern: "[a-z]+"}},
		Title: "GitLab", Body: "b"}
	tm, err := f.svc.CreateTemplate(f.ctx, admin, "own-gitlab", "Own GitLab", "", def)
	must(t, err)
	_, _, err = f.svc.Publish(f.ctx, admin, tm.Versions[0].ID)
	must(t, err)
	return f, src, tm, def
}

func (f *fx) follower(src *WebhookSource, name string, v1 string, follow string, confidential bool) *Subscription {
	f.t.Helper()
	s, err := f.svc.CreateSubscription(f.ctx, admin, "spc_a", SubscriptionInput{Name: name, ConnectionID: src.ID, TemplateVersionID: v1,
		Follow: follow, IncludeConfidential: confidential, ConfidentialAuthority: allow})
	must(f.t, err)
	return s
}

func (f *fx) sub(id string) *Subscription {
	f.t.Helper()
	s, err := f.svc.GetSubscription(f.ctx, "spc_a", id)
	must(f.t, err)
	return s
}

// SM-EVT-025: publishing needs no installation administrator, so it does not change what arrives of confidential events:
// a following subscription that includes them stays on its version until an administrator moves it.
func TestPublishHoldsConfidentialFollowers(t *testing.T) {
	t.Parallel()
	f, src, tm, def := confidentialFollower(t)
	v1 := tm.Versions[0].ID
	with, without := f.follower(src, "with", v1, "latest", true), f.follower(src, "without", v1, "latest", false)
	pinned := f.follower(src, "pinned", v1, "pinned", true)
	def.Body = "{{data | json}}"
	v2, err := f.svc.SaveDraft(f.ctx, admin, tm.ID, def, "everything")
	must(t, err)
	if got := f.sub(with.ID); got.VersionWaiting != 0 {
		t.Fatalf("a draft waits: %d", got.VersionWaiting)
	}
	_, held, err := f.svc.Publish(f.ctx, admin, v2.ID)
	must(t, err)
	if !slices.Equal(held, []string{with.ID}) {
		t.Fatalf("held %v", held)
	}
	if got := f.sub(with.ID); got.Template.VersionID != v1 || got.VersionWaiting != 2 || !got.IncludeConfidential {
		t.Fatalf("with: %+v waiting %d", got.Template, got.VersionWaiting)
	}
	if got := f.sub(without.ID); got.Template.VersionID != v2.ID || got.VersionWaiting != 0 {
		t.Fatalf("without: %+v waiting %d", got.Template, got.VersionWaiting)
	}
	if got := f.sub(pinned.ID); got.VersionWaiting != 0 {
		t.Fatalf("pinned: %d", got.VersionWaiting)
	}
	got := f.sub(with.ID)
	got, err = f.svc.UpdateSubscription(f.ctx, admin, "spc_a", got.ID, got.Version, SubscriptionUpdate{Enabled: true, TemplateVersionID: v2.ID,
		ConfidentialAuthority: allow})
	must(t, err)
	if got.Template.VersionID != v2.ID || got.VersionWaiting != 0 || got.Follow != "latest" {
		t.Fatalf("moved: %+v", got)
	}
}

// SM-EVT-025: while confidential events are included, a change of the following, the variables or the version alone needs
// the same authority as turning them on.
func TestConfidentialAuthorityOnEveryChange(t *testing.T) {
	t.Parallel()
	f, src, tm, def := confidentialFollower(t)
	v1 := tm.Versions[0].ID
	def.Body = "other"
	d2, err := f.svc.SaveDraft(f.ctx, admin, tm.ID, def, "")
	must(t, err)
	v2, _, err := f.svc.Publish(f.ctx, admin, d2.ID)
	must(t, err)
	s := f.follower(src, "with", v1, "pinned", true)
	for name, in := range map[string]SubscriptionUpdate{
		"follow":  {Follow: "latest"},
		"vars":    {Vars: map[string]string{"label": "other"}},
		"version": {TemplateVersionID: v2.ID},
	} {
		in.Enabled = true
		_, err := f.svc.UpdateSubscription(f.ctx, admin, "spc_a", s.ID, s.Version, in)
		if apperr.CodeOf(err) != apperr.CodeForbidden {
			t.Errorf("a change of the %s alone: %v", name, err)
			s = f.sub(s.ID)
		}
	}
	_, err = f.svc.UpdateSubscription(f.ctx, admin, "spc_a", s.ID, s.Version, SubscriptionUpdate{Enabled: true, Name: "renamed"})
	must(t, err)
}

// SM-EVT-022, SM-EVT-025: a space's own list leaves confidential events out, whatever its subscriptions include, and
// neither a short page, its last event nor a subscription's counts tell of them.
func TestSpaceDoesNotListConfidentialEvents(t *testing.T) {
	t.Parallel()
	f := newWebhookFx(t)
	src := f.source("own-a", "spc_a")
	without, err := f.webhookSub("spc_a", "without", src.ID)
	must(t, err)
	with, err := f.webhookSub("spc_a", "with", src.ID)
	must(t, err)
	f.exec("UPDATE event_subscriptions SET include_confidential = 1 WHERE id = ?", with.ID)
	f.accept(src, headerID("m1"), normalised(t, src, map[string]any{"object_kind": "push", "ref": "refs/heads/main",
		"project": map[string]any{"id": 1, "path_with_namespace": "team/app"}}))
	time.Sleep(time.Millisecond) // a later received_at
	f.accept(src, headerID("m2"), confidentialIssue(t, src))

	for _, limit := range []int{1, 100} {
		l, err := f.svc.ListSpaceWebhookDeliveries(f.ctx, "spc_a", src.ID, limit)
		must(t, err)
		if len(l) != 1 || l[0].Event != "push" || l[0].Confidential {
			t.Fatalf("limit %d: %+v", limit, l)
		}
	}
	all, err := f.svc.ListWebhookDeliveries(f.ctx, src.ID, false, 100)
	must(t, err)
	if len(all) != 2 || !all[0].Confidential {
		t.Fatalf("administrators: %+v", all)
	}
	view, err := f.svc.WebhookSourceForSpace(f.ctx, "spc_a", src.ID)
	must(t, err)
	if view.LastEventAt == nil || !view.LastEventAt.Equal(all[1].ReceivedAt) {
		t.Fatalf("last event %v, want %v", view.LastEventAt, all[1].ReceivedAt)
	}
	// Nothing is queued for a subscription that does not include them: it holds none of that subscription's budget.
	if n := f.count("SELECT count(*) FROM webhook_delivery_targets WHERE subscription_id = ?", without.ID); n != 1 {
		t.Fatalf("targets of without: %d", n)
	}
	waiting := func(id string) int64 { return f.sub(id).Webhook.Waiting }
	if a, b := waiting(without.ID), waiting(with.ID); a != 1 || b != 2 {
		t.Fatalf("waiting %d and %d", a, b)
	}
	// Turned off again: what was queued meanwhile is not counted, expired or waiting.
	f.exec("UPDATE event_subscriptions SET include_confidential = 0")
	if n := waiting(with.ID); n != 1 {
		t.Fatalf("waiting after turning it off: %d", n)
	}
	f.exec("UPDATE webhook_delivery_targets SET state = 'expired', finished_at = 1 WHERE subscription_id = ?", with.ID)
	if s := f.sub(with.ID).Webhook; s.Expired != 1 {
		t.Fatalf("expired %d", s.Expired)
	}
}

// ADR-0129: a space's list keeps to its source's allowed projects; the administrators' list has every message.
func TestSpaceListKeepsToAllowedProjects(t *testing.T) {
	t.Parallel()
	f := newWebhookFx(t)
	in := sourceInput("own-a", "spc_a")
	in.AllowedProjects = []string{"team/"}
	src, _, err := f.svc.CreateWebhookSource(f.ctx, admin, in)
	must(t, err)
	for i, project := range []string{"team/app", "other/app"} {
		f.accept(src, headerID(project), normalised(t, src, map[string]any{"object_kind": "push", "ref": "refs/heads/main",
			"project": map[string]any{"id": i + 1, "path_with_namespace": project}}))
	}
	l, err := f.svc.ListSpaceWebhookDeliveries(f.ctx, "spc_a", src.ID, 100)
	must(t, err)
	if len(l) != 1 || l[0].Project != "team/app" {
		t.Fatalf("space: %+v", l)
	}
	all, err := f.svc.ListWebhookDeliveries(f.ctx, src.ID, false, 100)
	must(t, err)
	if len(all) != 2 {
		t.Fatalf("administrators: %+v", all)
	}
}

// ADR-0129: administrators get the full URL where webhooks.public_base_url is set, a space never; without an https public
// address a signing source comes with a warning and a secret-token one is refused, both naming the setting.
func TestWebhookAddress(t *testing.T) {
	t.Parallel()
	f := newWebhookFx(t)
	src := f.source("own-a", "spc_a")
	if src.URL != nil {
		t.Fatalf("URL without the setting: %s", *src.URL)
	}
	if w := f.svc.WebhookAddressWarning(); !strings.Contains(w, "webhooks.public_base_url") {
		t.Fatalf("warning %q", w)
	}
	in := sourceInput("secret", "")
	in.AuthMode = WebhookSecretToken
	_, _, err := f.svc.CreateWebhookSource(f.ctx, admin, in)
	if apperr.CodeOf(err) != apperr.CodePrecondition || !strings.Contains(err.Error(), "webhooks.public_base_url") {
		t.Fatalf("secret token: %v", err)
	}
	f.svc.o.WebhookBaseURL, f.svc.o.WebhookPublicBaseURL = "https://hooks.example.com", "https://hooks.example.com/"
	if w := f.svc.WebhookAddressWarning(); w != "" {
		t.Fatalf("warning %q", w)
	}
	got, err := f.svc.GetWebhookSource(f.ctx, src.ID)
	must(t, err)
	want := "https://hooks.example.com/webhooks/gitlab/" + got.HookID
	list, err := f.svc.ListWebhookSources(f.ctx)
	must(t, err)
	if got.URL == nil || *got.URL != want || list[0].URL == nil || *list[0].URL != want {
		t.Fatalf("URL %v", got.URL)
	}
	space, err := f.svc.GetSpaceWebhookSource(f.ctx, "spc_a", src.ID)
	must(t, err)
	spaceList, err := f.svc.ListSpaceWebhookSources(f.ctx, "spc_a")
	must(t, err)
	if space.URL != nil || spaceList[0].URL != nil {
		t.Fatal("a space read the URL")
	}
}
