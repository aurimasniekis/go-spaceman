package events

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/events/template"
)

// An event the inbox refuses every time is quarantined at once and leaves no attachment behind. A body of the template's
// 50000 characters can be over the inbox's 200000 bytes.
func TestRefusedPulseEventIsQuarantined(t *testing.T) {
	f := newFx(t)
	def := template.Definition{Subject: issueSubject, Title: "Big", Body: "{{data.text}}"}
	s, err := f.svc.CreateSubscription(f.ctx, admin, "spc_a", SubscriptionInput{Name: "big", ConnectionID: f.conn.ID, Custom: &def})
	must(t, err)
	eventually(t, "subscription running", func() bool { g, _ := f.svc.GetSubscription(f.ctx, "spc_a", s.ID); return g.State == "running" })
	f.publish(issueSubject, issueType, []byte(`{"text":"`+strings.Repeat("😀", template.MaxBody+1)+`"}`), "evt-big")
	eventually(t, "quarantined", func() bool {
		return f.count("SELECT count(*) FROM event_quarantine WHERE subscription_id = '"+s.ID+"'") == 1
	})
	if n := f.count("SELECT count(*) FROM attachments"); n != 0 {
		t.Fatalf("%d attachments left behind", n)
	}
	if n := f.count("SELECT count(*) FROM inbox_items"); n != 0 {
		t.Fatalf("%d items", n)
	}
}
