package events

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
)

// A node event (ADR-0108) as the outbox publishes it: node nod_9 with spc_b pinned to it.
const otherNodeEvent = `{"node_id":"nod_9","name":"build-9","labels":{"site":"lab"},"spaces":[{"space_id":"spc_b","slug":"bravo"}],` +
	`"last_seen_at":"2026-11-26T08:00:00Z","disconnected_at":"2026-11-26T08:00:30Z"}`

// subscribeNode creates an ingest_own subscription on a node event subject in spc_a with scope, and waits for it.
func (f *fx) subscribeNode(name, subject, scope string) *Subscription {
	f.t.Helper()
	s, err := f.svc.CreateSubscription(f.ctx, admin, "spc_a", SubscriptionInput{Name: name, ConnectionID: f.conn.ID,
		Custom: &template.Definition{Subject: subject, Title: "Node {{data.node_id}}", Body: "{{data | json}}"}, IngestOwn: true, IngestOwnScope: scope})
	must(f.t, err)
	eventually(f.t, "subscription running", func() bool { g, _ := f.svc.GetSubscription(f.ctx, "spc_a", s.ID); return g.State == "running" })
	return s
}

// ADR-0108: the node connection events are on the ingest_own allow-list. With scope space a node event is the
// subscription's space's when that space is pinned to the node (data.spaces); any other node's events, and one with
// no node_id, are filtered. With scope fleet and the operator's grant every node's events are admitted with all their
// fields; after a revocation they are filtered again; depth 0 still holds.
func TestIngestOwnNodeEvents(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.svc.o.Origin = ownOrigin
	disc, conn := outbox.NodeDisconnectedName.Subject(), outbox.NodeConnectedName.Subject()
	if subs := OwnIngestSubjects(); !strings.Contains(strings.Join(subs, " "), disc) || !strings.Contains(strings.Join(subs, " "), conn) {
		t.Fatalf("allow-list %v", subs)
	}
	space := f.subscribeNode("node-space", disc, ScopeSpace)
	mine := strings.Replace(otherNodeEvent, `"spc_b","slug":"bravo"}`, `"spc_b","slug":"bravo"},{"space_id":"spc_a","slug":"alpha"}`, 1)
	f.publishOwnOn(disc, "evt-node-mine", mine, "")
	f.publishOwnOn(disc, "evt-node-other", otherNodeEvent, "")
	f.publishOwnOn(disc, "evt-node-noid", `{"spaces":[{"space_id":"spc_a","slug":"alpha"}]}`, "")
	eventually(t, "space scope handled", func() bool {
		return f.outcomes("spc_a", space.ID)[OutcomeAccepted] == 1 && f.detailsOf(space.ID)[OutcomeFiltered+": "+OwnOtherSpaceDetail] == 2
	})

	// The event named spc_b too: the space-scoped item shows only the subscription's own space, whatever else is kept.
	var own map[string]json.RawMessage
	for _, it := range f.items("spc_a") {
		if it.Title == "Node nod_9" {
			must(t, json.Unmarshal([]byte(it.Body), &own))
		}
	}
	if string(own["spaces"]) != `[{"slug":"alpha","space_id":"spc_a"}]` || string(own["node_id"]) != `"nod_9"` || string(own["name"]) != `"build-9"` ||
		strings.Contains(string(own["spaces"]), "spc_b") || strings.Contains(string(own["spaces"]), "bravo") {
		t.Fatalf("space scope item %v", own)
	}

	must(t, grantFleet(f, "spc_a"))
	fleet := f.subscribeNode("node-fleet", conn, ScopeFleet)
	back := strings.TrimSuffix(otherNodeEvent, `}`) + `,"connected_at":"2026-11-26T09:00:00Z"}`
	f.publishOwnOn(conn, "evt-node-back", back, "")
	eventually(t, "fleet admitted", func() bool { return f.outcomes("spc_a", fleet.ID)[OutcomeAccepted] == 1 })
	var body map[string]json.RawMessage
	for _, it := range f.items("spc_a") {
		if it.Title == "Node nod_9" && strings.Contains(it.Body, `"connected_at"`) {
			must(t, json.Unmarshal([]byte(it.Body), &body))
		}
	}
	for _, k := range []string{"node_id", "name", "labels", "spaces", "last_seen_at", "disconnected_at", "connected_at"} {
		if _, ok := body[k]; !ok {
			t.Errorf("fleet node item lacks %s: %v", k, body)
		}
	}
	// Fleet scope keeps every pinned space.
	if !strings.Contains(string(body["spaces"]), "spc_b") {
		t.Errorf("fleet scope spaces %s", body["spaces"])
	}

	f.publishOwnOn(conn, "evt-node-caused", back, "1")
	eventually(t, "caused filtered", func() bool { return f.detailsOf(fleet.ID)[OutcomeFiltered+": "+OwnCausedDetail] == 1 })
	must(t, f.svc.RevokeFleetScope(f.ctx, admin, "spc_a"))
	f.publishOwnOn(conn, "evt-node-revoked", back, "")
	eventually(t, "revoked filtered", func() bool { return f.detailsOf(fleet.ID)[OutcomeFiltered+": "+OwnFleetUngrantedDetail] == 1 })
}
