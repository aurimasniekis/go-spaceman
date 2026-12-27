package events

import (
	"strconv"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

// SM-EVT-025: turning confidential events off releases a following subscription that publishing held for them, to the
// latest version that keeps its subject.
func TestTurningConfidentialOffReleasesTheHeldFollower(t *testing.T) {
	t.Parallel()
	f, src, tm, def := confidentialFollower(t)
	v1 := tm.Versions[0].ID
	with, explicit := f.follower(src, "with", v1, "latest", true), f.follower(src, "explicit", v1, "latest", true)
	pinned := f.follower(src, "pinned", v1, "pinned", true)
	def.Body = "second"
	d2, err := f.svc.SaveDraft(f.ctx, admin, tm.ID, def, "")
	must(t, err)
	v2, _, err := f.svc.Publish(f.ctx, admin, d2.ID)
	must(t, err)
	off := func(s *Subscription, versionID string) *Subscription {
		t.Helper()
		no := false
		s = f.sub(s.ID)
		got, err := f.svc.UpdateSubscription(f.ctx, admin, "spc_a", s.ID, s.Version, SubscriptionUpdate{Enabled: true, TemplateVersionID: versionID,
			IncludeConfidential: &no})
		must(t, err)
		return got
	}
	// Naming the current version is what a client that sends the whole subscription does.
	if got := off(with, v1); got.Template.VersionID != v2.ID || got.Follow != "latest" || got.VersionWaiting != 0 || got.IncludeConfidential {
		t.Fatalf("released: %+v waiting %d", got.Template, got.VersionWaiting)
	}
	// The audit log says which version the release moved to.
	if n := f.count(`SELECT count(*) FROM audit_events WHERE action = 'event_subscription.updated' AND target_id = ?
		AND json_extract(details_json, '$.template_version_id') = ?`, with.ID, v2.ID); n != 1 {
		t.Fatalf("audit entries naming the version: %d", n)
	}
	if got := off(pinned, ""); got.Template.VersionID != v1 {
		t.Fatalf("pinned moved: %+v", got.Template)
	}
	def.Body = "third"
	d3, err := f.svc.SaveDraft(f.ctx, admin, tm.ID, def, "")
	must(t, err)
	v3, _, err := f.svc.Publish(f.ctx, admin, d3.ID)
	must(t, err)
	// Another version named by the request is the caller's choice.
	if got := off(explicit, v2.ID); got.Template.VersionID != v2.ID {
		t.Fatalf("named version: %+v, latest %s", got.Template, v3.ID)
	}
}

// SM-EVT-025: an edit releases nothing while confidential events stay on, nor on a subscription that did not include
// them: the version stays where it was.
func TestEditReleasesNothingButTurningConfidentialOff(t *testing.T) {
	t.Parallel()
	f, src, tm, def := confidentialFollower(t)
	v1 := tm.Versions[0].ID
	held := f.follower(src, "held", v1, "latest", true)
	def.Body = "second"
	d2, err := f.svc.SaveDraft(f.ctx, admin, tm.ID, def, "")
	must(t, err)
	_, _, err = f.svc.Publish(f.ctx, admin, d2.ID)
	must(t, err)
	// Created on the older version, so it is behind without having been held for confidential events.
	without := f.follower(src, "without", v1, "latest", false)
	no := false
	for name, c := range map[string]struct {
		s            *Subscription
		confidential *bool
	}{"held": {held, nil}, "without": {without, nil}, "without, off again": {without, &no}} {
		s := f.sub(c.s.ID)
		got, err := f.svc.UpdateSubscription(f.ctx, admin, "spc_a", s.ID, s.Version, SubscriptionUpdate{Name: s.Name + "-renamed", Enabled: true,
			IncludeConfidential: c.confidential, ConfidentialAuthority: allow})
		must(t, err)
		if got.Template.VersionID != v1 {
			t.Fatalf("%s: moved to %+v", name, got.Template)
		}
	}
}

// A version that would change the subject is never followed silently, turning confidential events off included; a
// follower without confidential events that is behind for that reason shows no version that waits for an administrator.
func TestTurningConfidentialOffKeepsTheSubject(t *testing.T) {
	t.Parallel()
	f, src, tm, def := confidentialFollower(t)
	v1 := tm.Versions[0].ID
	with, without := f.follower(src, "with", v1, "latest", true), f.follower(src, "without", v1, "latest", false)
	def.Subject = "evt.gitlab.own-a.webhook.push.>"
	d2, err := f.svc.SaveDraft(f.ctx, admin, tm.ID, def, "")
	must(t, err)
	_, _, err = f.svc.Publish(f.ctx, admin, d2.ID)
	must(t, err)
	if got := f.sub(without.ID); got.Template.VersionID != v1 || got.VersionWaiting != 0 {
		t.Fatalf("without: %+v waiting %d", got.Template, got.VersionWaiting)
	}
	no := false
	got, err := f.svc.UpdateSubscription(f.ctx, admin, "spc_a", with.ID, f.sub(with.ID).Version, SubscriptionUpdate{Enabled: true, IncludeConfidential: &no})
	must(t, err)
	if got.Template.VersionID != v1 || got.Subject != with.Subject {
		t.Fatalf("moved: %+v %s", got.Template, got.Subject)
	}
}

// SM-EVT-022: a space is told of its source's last event however many newer messages are outside its allowed projects,
// and never of one outside them or of a confidential one.
func TestSpaceLastEventAt(t *testing.T) {
	t.Parallel()
	// The test's own clock: what is newest must not depend on the machine's clock never being set back.
	clk := clock.NewFake(time.Now())
	f := newWebhookFx(t, storetest.WithClock(clk))
	in := sourceInput("own-a", "spc_a")
	in.AllowedProjects = []string{"Team/App", "group/"}
	src, _, err := f.svc.CreateWebhookSource(f.ctx, admin, in)
	must(t, err)
	lastEvent := func() *time.Time {
		t.Helper()
		view, err := f.svc.WebhookSourceForSpace(f.ctx, "spc_a", src.ID)
		must(t, err)
		return view.LastEventAt
	}
	n := 0
	push := func(project string) time.Time {
		t.Helper()
		n++
		clk.Advance(time.Millisecond) // a later received_at
		f.accept(src, headerID("m"+strconv.Itoa(n)), normalised(t, src, map[string]any{"object_kind": "push", "ref": "refs/heads/main",
			"project": map[string]any{"id": n, "path_with_namespace": project}}))
		all, err := f.svc.ListWebhookDeliveries(f.ctx, src.ID, false, 1)
		must(t, err)
		return all[0].ReceivedAt
	}
	want := func(at time.Time) {
		t.Helper()
		if got := lastEvent(); got == nil || !got.Equal(at) {
			t.Fatalf("last event %v, want %v", got, at)
		}
	}
	// Not of a project outside the list, and not of one that only shares the group's beginning.
	push("other/app")
	push("group2/app")
	if got := lastEvent(); got != nil {
		t.Fatalf("outside the list: %v", got)
	}
	want(push("team/app"))
	push("group/a") // an older project of the group
	at := push("Group/sub/app")
	want(at)
	for range 101 {
		push("other/app")
	}
	f.accept(src, headerID("secret"), confidentialIssue(t, src))
	want(at)

	// The list as it is now decides; without one every project counts.
	update := func(projects ...string) {
		t.Helper()
		cur, err := f.svc.GetWebhookSource(f.ctx, src.ID)
		must(t, err)
		_, err = f.svc.UpdateWebhookSource(f.ctx, admin, src.ID, cur.Version, WebhookSourceUpdate{Name: cur.Name, GitLabURL: cur.GitLabURL,
			Enabled: true, AllowedProjects: projects, AllowedAddresses: []string{}})
		must(t, err)
	}
	update("nothing/here")
	if got := lastEvent(); got != nil {
		t.Fatalf("after narrowing: %v", got)
	}
	update()
	all, err := f.svc.ListSpaceWebhookDeliveries(f.ctx, "spc_a", src.ID, 1)
	must(t, err)
	want(all[0].ReceivedAt)

	// It goes with the messages it was taken from.
	f.exec("UPDATE webhook_project_events SET last_event_at = last_event_at - ?", (31 * 24 * time.Hour).Microseconds())
	f.clean()
	if got := lastEvent(); got != nil {
		t.Fatalf("past the retention: %v", got)
	}
}

// ADR-0129: a repeat of a message whose body is stored goes by the stored event's confidentiality, whatever it claims.
func TestRepeatKeepsStoredConfidentiality(t *testing.T) {
	t.Parallel()
	f := newWebhookFx(t)
	src := f.source("own-a", "spc_a")
	with, err := f.webhookSub("spc_a", "with", src.ID)
	must(t, err)
	f.exec("UPDATE event_subscriptions SET include_confidential = 1 WHERE id = ?", with.ID)
	f.accept(src, headerID("m1"), confidentialIssue(t, src))
	without, err := f.webhookSub("spc_a", "without", src.ID)
	must(t, err)
	claim := confidentialIssue(t, src)
	claim.Confidential = false
	if a := f.accept(src, headerID("m1"), claim); !a.Repeat || a.Queued != 0 {
		t.Fatalf("repeat: %+v", a)
	}
	if n := f.count("SELECT count(*) FROM webhook_delivery_targets WHERE subscription_id = ?", without.ID); n != 0 {
		t.Fatalf("queued for a subscription without confidential events: %d", n)
	}
}
