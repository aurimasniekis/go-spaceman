package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/events"
	"github.com/aurimasniekis/go-spaceman/internal/events/pulsetest"
	eventtemplate "github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// Event waits through the agent tools and the real ingest (ADR-0123 T3 over T2a; simulated: the fake runner stands in
// for the harness, and a test Pulse server stands in for the source, which has already verified the webhook's signature
// before it publishes the observation). A worker calls spaceman_wait_for over the bridge, the event is published to
// Pulse, the subscription ingests it, and the result reaches only the instance that waited.

// waitTool calls an event wait tool as a run and decodes the answer's object.
func waitTool(t *testing.T, e *fleetEnv, r *fleet.Run, tool string, args any) map[string]any {
	t.Helper()
	res := e.bridgeCall(r.ID, e.runToken(r.ID), tool, args)
	if !res.OK {
		t.Fatalf("%s: %+v", tool, res)
	}
	var out map[string]any
	if err := json.Unmarshal(res.Result, &out); err != nil {
		t.Fatalf("%s result %s: %v", tool, res.Result, err)
	}
	return out
}

// inboxOf is the messages spaceman_messages returns to a run.
func inboxOf(t *testing.T, e *fleetEnv, r *fleet.Run) []*messages.Message {
	t.Helper()
	res := e.bridgeCall(r.ID, e.runToken(r.ID), "spaceman_messages", nil)
	var in messages.Inbox
	if err := json.Unmarshal(res.Result, &in); err != nil || !res.OK {
		t.Fatalf("spaceman_messages: %+v %v", res, err)
	}
	return in.Messages
}

func TestEventWaitToolsEndToEnd(t *testing.T) {
	t.Parallel()
	nats := pulsetest.Start(t)
	e, sp := waitSpaceUncovered(t, "waittools")
	startNotifier(t, e)
	ctx := context.Background()
	mctx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	go events.NewManager(e.c.Events, nil).Run(mctx) // Serve runs it; the test central is not served

	// The space receives workflow runs of o/r from a facts-only subscription, as a person or control would add it.
	conn, err := e.c.Events.CreateConnection(ctx, admin, events.ConnectionInput{Name: "pulse", URL: nats.URL, Creds: string(nats.Creds("waittools-in")), Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := e.c.Events.CreateSubscription(ctx, admin, sp.ID, events.SubscriptionInput{Name: "ci", ConnectionID: conn.ID, Delivery: events.DeliveryCore,
		Custom: &eventtemplate.Definition{Subject: waitSubject, Variables: []eventtemplate.Variable{}, Title: "ci", FactsOnly: true,
			Filters: []eventtemplate.Filter{{Path: "data.repository.full_name", Op: "eq", Value: "o/r"}}}})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "subscription running", func() bool {
		s, _ := e.c.Events.GetSubscription(ctx, sp.ID, sub.ID)
		return s != nil && s.State == "running"
	})
	src := nats.Conn("waittools-source")
	t.Cleanup(src.Close)
	publish := func(run int, sha byte) {
		t.Helper()
		data := fmt.Sprintf(`{"repository":{"full_name":"o/r"},"payload":{"workflow_run":{"id":%d,"run_attempt":1,"head_sha":%q,"conclusion":"success","path":".github/workflows/ci.yml","name":"CI","html_url":"https://github.com/o/r/actions/runs/%d"}}}`,
			run, waitSHA(sha), run)
		if err := src.Publish(waitSubject, []byte(data)); err != nil {
			t.Fatal(err)
		}
		if err := src.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	launch := func(prompt string) *fleet.Run {
		t.Helper()
		r, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: "free", Harness: hns.KindClaude, Prompt: prompt})
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "worker running", func() bool { return e.run1(r.ID).Observed == "running" })
		return e.run1(r.ID)
	}
	waitArgs := func(sha byte, note string) map[string]any {
		return map[string]any{"kind": "workflow_run", "repository": "o/r", "head_sha": waitSHA(sha), "timeout": "1h", "note": note}
	}
	wrk, other := launch("worker that waits"), launch("worker that does not")
	if wrk.InstanceID == other.InstanceID {
		t.Fatalf("both workers are instance %s", wrk.InstanceID)
	}

	// A matching event resolves the wait; its result message is the waiting instance's alone.
	ack := waitTool(t, e, wrk, "spaceman_wait_for", waitArgs('a', "then merge"))
	matchedID, _ := ack["id"].(string)
	if ack["state"] != "waiting" || !strings.HasPrefix(matchedID, "ewt_") {
		t.Fatalf("spaceman_wait_for: %v", ack)
	}
	e.run.SetStatus(wrk.TerminalID, "idle") // the agent ended its turn
	publish(812, 'a')
	eventually(t, "wait matched", func() bool { return getWait(t, e.c, sp.ID, matchedID).State == eventwaits.StateMatched })
	var m *messages.Message // the wait's message is written with its resolution, so one read is enough
	for _, x := range inboxOf(t, e, wrk) {
		if strings.Contains(x.Subject, "Wait "+matchedID+" matched") {
			m = x
		}
	}
	if m == nil {
		t.Fatalf("no result in the worker's inbox: %+v", inboxOf(t, e, wrk))
	}
	if m.ToKind != messages.ToInstance || m.ToID != wrk.InstanceID || m.FromKind != "system" || m.FromID != eventwaits.ResultSender ||
		!strings.Contains(m.Body, "https://github.com/o/r/actions/runs/812") || !strings.Contains(m.Body, "Your note: `then merge`") {
		t.Fatalf("result %+v", m)
	}
	if got := inboxOf(t, e, other); len(got) != 0 {
		t.Fatalf("another instance's inbox: %+v", got)
	}
	if res := e.bridgeCall(other.ID, e.runToken(other.ID), "spaceman_waits_list", map[string]any{"state": "all"}); !res.OK || strings.Contains(string(res.Result), matchedID) {
		t.Fatalf("another instance lists the wait: %+v", res)
	}

	// A wait past its deadline resolves as timed out, with a message to the same instance.
	ack = waitTool(t, e, wrk, "spaceman_wait_for", waitArgs('b', "give up"))
	timedID, _ := ack["id"].(string)
	if err := e.c.Store.W().TxNamed(ctx, "seed", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(ctx, `UPDATE event_waits SET deadline = ? WHERE id = ?`, time.Now().Add(-time.Minute).UnixMicro(), timedID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := e.c.EventWaits.Due(ctx); err != nil || n != 1 {
		t.Fatalf("due: %d %v", n, err)
	}
	if w := getWait(t, e.c, sp.ID, timedID); w.State != eventwaits.StateTimedOut || w.MessageID == "" {
		t.Fatalf("timed out wait: %+v", w)
	}
	var tm *messages.Message
	for _, x := range inboxOf(t, e, wrk) {
		if strings.Contains(x.Subject, "Wait "+timedID) {
			tm = x
		}
	}
	if tm == nil || tm.ToKind != messages.ToInstance || tm.ToID != wrk.InstanceID || !strings.Contains(tm.Subject, "timed out") {
		t.Fatalf("timeout message %+v", tm)
	}

	// A cancelled wait sends no message, and a later matching event does not resurrect it.
	ack = waitTool(t, e, wrk, "spaceman_wait_for", waitArgs('c', "never mind"))
	cancelID, _ := ack["id"].(string)
	if res := e.bridgeCall(other.ID, e.runToken(other.ID), "spaceman_wait_cancel", map[string]any{"wait_id": cancelID}); res.OK {
		t.Fatalf("another instance cancelled the wait: %+v", res)
	}
	before := len(inboxOf(t, e, wrk))
	if got := waitTool(t, e, wrk, "spaceman_wait_cancel", map[string]any{"wait_id": cancelID}); got["state"] != eventwaits.StateCancelled {
		t.Fatalf("spaceman_wait_cancel: %v", got)
	}
	if w := getWait(t, e.c, sp.ID, cancelID); w.State != eventwaits.StateCancelled || w.MessageID != "" {
		t.Fatalf("cancelled wait: %+v", w)
	}
	publish(814, 'c')
	eventually(t, "event ingested", func() bool {
		var n int
		_ = e.c.Store.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM event_facts WHERE space_id = ? AND object_key = '814'", sp.ID).Scan(&n)
		return n == 1
	})
	if w := getWait(t, e.c, sp.ID, cancelID); w.State != eventwaits.StateCancelled || w.MessageID != "" {
		t.Fatalf("cancelled wait after the event: %+v", w)
	}
	if after := len(inboxOf(t, e, wrk)); after != before {
		t.Fatalf("the worker's inbox went from %d to %d messages after a cancel", before, after)
	}
}
