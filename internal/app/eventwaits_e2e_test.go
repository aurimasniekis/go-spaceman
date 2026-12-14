package app_test

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/app"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/events"
	"github.com/aurimasniekis/go-spaceman/internal/events/pulsetest"
	eventtemplate "github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/retention"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// ADR-0123 T1a wiring: central hands ingested events to the event-wait service (a fact appears) and its retention pass
// deletes facts past 72 hours.
func TestEventWaitsAreWiredIntoCentral(t *testing.T) {
	t.Parallel()
	nats := pulsetest.Start(t)
	in := newInstallation(t, nats, "waits", false, nil)
	ctx := context.Background()
	if in.h.c.KB.OnSessionEnded == nil {
		t.Fatal("KB.OnSessionEnded is not wired to the end check of event waits")
	}
	sub := in.subscribe(t, "ci", "evt.github.example-org.webhook.workflow_run.completed", nil)
	raw, err := os.ReadFile("../events/template/testdata/pulse-github-workflow_run-completed.json")
	if err != nil {
		t.Fatal(err)
	}
	ev := eventtemplate.Event{ID: "evt-wired", Subject: "evt.github.example-org.webhook.workflow_run.completed", Type: "github.webhook", Data: raw}
	if err := in.h.c.Events.Process(ctx, sub.ID, ev, 1, events.Origin{}); err != nil {
		t.Fatal(err)
	}
	facts := func() int {
		var n int
		if err := in.h.c.Store.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM event_facts WHERE space_id = ?", in.space.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if facts() != 1 {
		t.Fatalf("facts = %d after an ingested event, want 1 (Events is not wired to EventWaits)", facts())
	}
	// A fact received before the retention window goes with the next pass; the recent one stays.
	old := in.h.clk.Now().Add(-(eventwaits.FactRetention + time.Minute)).UnixMicro()
	if err := in.h.c.Store.W().TxNamed(ctx, "seed", func(tx *store.Tx) error {
		return tx.Q.UpsertEventFact(ctx, db.UpsertEventFactParams{SpaceID: in.space.ID, Repository: "o/r", Kind: "workflow_run", ObjectKey: "1",
			PullRequests: "[]", SubscriptionID: sub.ID, EventID: "old", ReceivedAt: old})
	}); err != nil {
		t.Fatal(err)
	}
	if facts() != 2 {
		t.Fatalf("seeded facts = %d", facts())
	}
	pass, err := in.h.c.Retention.Run(ctx, audit.Actor{Type: audit.ActorUser, ID: "usr_test"})
	if err != nil {
		t.Fatal(err)
	}
	if pass.Deleted[retention.KindEventFacts] != 1 || facts() != 1 {
		t.Fatalf("retention counts %v, facts %d (the prune hook is not wired)", pass.Deleted, facts())
	}
}

// ADR-0123 T1b wiring: the deadline timer runs the event-wait timeouts, and the retention pass deletes waits resolved
// more than 30 days ago.
func TestEventWaitDeadlineAndRetentionAreWired(t *testing.T) {
	t.Parallel()
	nats := pulsetest.Start(t)
	in := newInstallation(t, nats, "waitsdue", false, nil)
	ctx := context.Background()
	if !slices.Contains(app.DeadlineNames(in.h.c), "event_waits") {
		t.Fatalf("the deadline timer does not run the event waits: %v", app.DeadlineNames(in.h.c))
	}
	resolved := in.h.clk.Now().Add(-(eventwaits.WaitRetention + time.Hour)).UnixMicro()
	if err := in.h.c.Store.W().TxNamed(ctx, "seed", func(tx *store.Tx) error {
		return tx.Q.InsertEventWait(ctx, db.InsertEventWaitParams{ID: "ewt_old", SpaceID: in.space.ID, InstanceID: "ins_x", CreatedRunID: "run_x", RunKind: "worker",
			Kind: "workflow_run", Repository: "o/r", MatcherJson: "{}", MatcherHash: "h", CoveredBy: "[]", AfterAttempts: "{}", ProgressJson: "{}",
			Deadline: resolved, State: "matched", OutcomeJson: "{}", CreatedBy: "agent:run_x", CreatedAt: resolved,
			ResolvedAt: sql.NullInt64{Int64: resolved, Valid: true}})
	}); err != nil {
		t.Fatal(err)
	}
	pass, err := in.h.c.Retention.Run(ctx, audit.Actor{Type: audit.ActorUser, ID: "usr_test"})
	if err != nil {
		t.Fatal(err)
	}
	if pass.Deleted[retention.KindEventWaits] != 1 {
		t.Fatalf("retention counts %v (the wait prune hook is not wired)", pass.Deleted)
	}
}
