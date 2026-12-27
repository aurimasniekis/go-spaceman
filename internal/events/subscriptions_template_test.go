package events

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/events/template"
)

// A subscription moved to a version of another template follows that one: publishing the first template again leaves it.
func TestSubscriptionSwitchedTemplateStaysSwitched(t *testing.T) {
	f := newFx(t)
	def := template.Definition{Subject: issueSubject, Title: "Issue"}
	publish := func(versionID string) *TemplateVersion {
		t.Helper()
		v, _, err := f.svc.Publish(f.ctx, admin, versionID)
		must(t, err)
		return v
	}
	first, err := f.svc.CreateTemplate(f.ctx, admin, "first", "First", "", def)
	must(t, err)
	second, err := f.svc.CreateTemplate(f.ctx, admin, "second", "Second", "", def)
	must(t, err)
	v1, other := publish(first.Versions[0].ID), publish(second.Versions[0].ID)
	s, err := f.svc.CreateSubscription(f.ctx, admin, "spc_a", SubscriptionInput{Name: "s", ConnectionID: f.conn.ID, TemplateVersionID: v1.ID, Follow: "latest"})
	must(t, err)
	s, err = f.svc.UpdateSubscription(f.ctx, admin, "spc_a", s.ID, s.Version, SubscriptionUpdate{TemplateVersionID: other.ID, Enabled: true})
	must(t, err)
	draft, err := f.svc.SaveDraft(f.ctx, admin, first.ID, def, "")
	must(t, err)
	publish(draft.ID)
	got, err := f.svc.GetSubscription(f.ctx, "spc_a", s.ID)
	must(t, err)
	if got.Template == nil || got.Template.TemplateID != second.ID || got.Template.VersionID != other.ID {
		t.Fatalf("after the first template is published: %+v", got.Template)
	}
}
