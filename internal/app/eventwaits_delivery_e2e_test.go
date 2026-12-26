package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/app"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	eventtemplate "github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// Event-wait delivery end to end (ADR-0123 T2a; simulated: the fake runner or a scripted node stands in for the node
// agent and its harness, and events are offered to the ingestion hook directly, as events.Process does after it recorded
// the delivery).

const waitSubject = "evt.github.example-org.webhook.workflow_run.completed"

// coverWaits gives a space a subscription that delivers o/r's workflow runs, so waits on o/r are covered.
func coverWaits(t *testing.T, c *app.Central, spaceID string) string {
	t.Helper()
	sub := "sub_ci" + spaceID[len(spaceID)-6:]
	def := `{"subject":"` + waitSubject + `","variables":[],"filters":[{"path":"data.repository.full_name","op":"eq","value":"o/r"}],"title":"t","body":""}`
	ctx := context.Background()
	if err := c.Store.W().TxNamed(ctx, "seed", func(tx *store.Tx) error {
		for _, q := range []string{
			`INSERT INTO event_connections (id, name, kind, url, creds_enc, client_id, created_at, created_by, updated_at) VALUES ('ecn_` + sub + `', '` + sub + `', 'pulse', 'nats://x', x'00', 'c', 0, 't', 0)`,
			`INSERT INTO event_subscriptions (id, space_id, name, connection_id, custom_json, effective_subject, durable, created_at, created_by, updated_at)
			 VALUES ('` + sub + `', '` + spaceID + `', 'ci', 'ecn_` + sub + `', '` + def + `', '` + waitSubject + `', 'd-` + sub + `', 0, 't', 0)`,
		} {
			if _, err := tx.SQL.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return sub
}

func waitSHA(c byte) string { return strings.Repeat(string(c), 40) }

// awaitCI creates a wait of run r's instance for o/r's CI on a commit, as spaceman_wait_for does.
func awaitCI(t *testing.T, c *app.Central, r *fleet.Run, sha byte) *eventwaits.Wait {
	t.Helper()
	cr, err := c.EventWaits.Create(context.Background(), eventwaits.CreateInput{SpaceID: r.SpaceID, InstanceID: r.InstanceID, RunID: r.ID, RunKind: r.Kind,
		Actor: audit.Actor{Type: audit.ActorAgent, ID: r.ID}, Matcher: eventwaits.Matcher{Kind: eventwaits.KindWorkflowRun, Repository: "o/r", HeadSHA: waitSHA(sha)},
		Timeout: time.Hour, Note: "then merge"})
	if err != nil || !cr.Wait.Open() {
		t.Fatalf("create: %+v %v", cr, err)
	}
	return cr.Wait
}

// ciCompleted offers a completed workflow run of o/r on a commit to the ingestion hook.
func ciCompleted(t *testing.T, c *app.Central, spaceID, sub string, run int, sha byte) {
	t.Helper()
	data := fmt.Sprintf(`{"repository":{"full_name":"o/r"},"payload":{"workflow_run":{"id":%d,"run_attempt":1,"head_sha":%q,"conclusion":"success","path":".github/workflows/ci.yml","name":"CI","html_url":"https://github.com/o/r/actions/runs/%d"}}}`,
		run, waitSHA(sha), run)
	if err := c.EventWaits.Observe(context.Background(), eventwaits.Observation{SpaceID: spaceID, SubscriptionID: sub, InScope: true, Outcome: "filtered",
		Origin: "live", Event: eventtemplate.Event{ID: fmt.Sprintf("evt-%d", run), Subject: waitSubject, Data: []byte(data)}}); err != nil {
		t.Fatal(err)
	}
}

func getWait(t *testing.T, c *app.Central, spaceID, id string) *eventwaits.Wait {
	t.Helper()
	w, err := c.EventWaits.Get(context.Background(), spaceID, id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// waitSpace is a space on the fake-runner node with control auto-start on, the notifier running and o/r covered.
func waitSpace(t *testing.T, slug string) (*fleetEnv, *fleet.Space, string) {
	t.Helper()
	e, sp := waitSpaceUncovered(t, slug)
	sub := coverWaits(t, e.c, sp.ID)
	startNotifier(t, e)
	return e, sp, sub
}

// waitSpaceUncovered is waitSpace without a subscription and without the notifier.
func waitSpaceUncovered(t *testing.T, slug string) (*fleetEnv, *fleet.Space) {
	t.Helper()
	e := newFleetEnv(t, func(c *config.Config) { c.Limits.ControlAutostart = 1 })
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: slug, Name: slug, NodeID: nodes[0].ID, StarterRoles: true})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	return e, sp
}

// startNotifier runs the notifier and the human service, which Serve runs and the test central is not served for.
func startNotifier(t *testing.T, e *fleetEnv) {
	t.Helper()
	nctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go e.c.Notifier.Run(nctx)
	go e.c.Human.Run(nctx)
}

// The worker waits for CI and idles at its prompt; the event arrives; the notifier types its content-free line; the
// worker's spaceman_messages returns the result, addressed to its instance. A result the worker never read moves to
// control when an operator stops the worker for good, and the wait still open then is cancelled.
func TestEventWaitResultReachesTheWorker(t *testing.T) {
	t.Parallel()
	e, sp, sub := waitSpace(t, "waitwrk")
	ctx := context.Background()
	wrk, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: "free", Harness: hns.KindClaude, Prompt: "build it"})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "worker running", func() bool { return e.run1(wrk.ID).Observed == "running" })
	wrk = e.run1(wrk.ID)
	term := wrk.TerminalID
	w := awaitCI(t, e.c, wrk, 'a')
	e.run.SetStatus(term, "idle") // the agent ended its turn after spaceman_wait_for
	ciCompleted(t, e.c, sp.ID, sub, 812, 'a')
	if got := getWait(t, e.c, sp.ID, w.ID); got.State != eventwaits.StateMatched || got.MessageID == "" {
		t.Fatalf("wait after the event: %+v", got)
	}
	e.c.Notifier.Kick()
	eventually(t, "worker told", func() bool { return len(e.run.Inputs(term)) >= 1 })
	if in := e.run.Inputs(term); len(in) != 1 || !strings.Contains(in[0], "1 new message") || strings.Contains(in[0], "matched") {
		t.Fatalf("notices %q", in)
	}
	res := e.bridgeCall(wrk.ID, e.runToken(wrk.ID), "spaceman_messages", nil)
	var inbox messages.Inbox
	if err := json.Unmarshal(res.Result, &inbox); err != nil || !res.OK {
		t.Fatalf("spaceman_messages: %+v %v", res, err)
	}
	if len(inbox.Messages) != 1 {
		t.Fatalf("inbox %+v", inbox.Messages)
	}
	m := inbox.Messages[0]
	if m.ToKind != messages.ToInstance || m.ToID != wrk.InstanceID || m.FromKind != "system" || m.FromID != eventwaits.ResultSender ||
		!strings.Contains(m.Subject, "Wait "+w.ID+" matched") || !strings.Contains(m.Body, "https://github.com/o/r/actions/runs/812") ||
		!strings.Contains(m.Body, "Your note: `then merge`") {
		t.Fatalf("result %+v", m)
	}
	if res := e.bridgeCall(wrk.ID, e.runToken(wrk.ID), "spaceman_message_ack", map[string]any{"id": m.ID}); !res.OK {
		t.Fatalf("ack %+v", res)
	}

	// A second result arrives and is never read; a third wait is still open when an operator stops the worker.
	unread := awaitCI(t, e.c, wrk, 'b')
	open := awaitCI(t, e.c, wrk, 'c')
	ciCompleted(t, e.c, sp.ID, sub, 813, 'b')
	if _, err := e.c.Fleet.StopRun(ctx, admin, wrk.ID, "kill", "done here"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "worker ended", func() bool { o := e.run1(wrk.ID).Observed; return o == "exited" || o == "failed" })
	eventually(t, "open wait cancelled", func() bool { return !getWait(t, e.c, sp.ID, open.ID).Open() })
	if got := getWait(t, e.c, sp.ID, open.ID); got.State != eventwaits.StateCancelled || got.EndReason != eventwaits.EndReasonEnded {
		t.Fatalf("open wait at the end: %s/%s", got.State, got.EndReason)
	}
	routed, err := e.c.Messages.Get(ctx, sp.ID, getWait(t, e.c, sp.ID, unread.ID).MessageID)
	if err != nil {
		t.Fatal(err)
	}
	if routed.ToKind != "control" || routed.RoutedFrom != "instance:"+wrk.InstanceID || routed.RouteReason != messages.RouteInstanceEnded {
		t.Fatalf("unread result after the end: %+v", routed)
	}
	if acked, _ := e.c.Messages.Get(ctx, sp.ID, m.ID); acked.ToKind != messages.ToInstance {
		t.Fatalf("the acknowledged result moved: %+v", acked)
	}
}

// §9.2: control's idle stop is unchanged; a wait of control stays open while no control runs, and its result, a message
// to control, starts control (ADR-0056), which reads it.
func TestEventWaitResultStartsControl(t *testing.T) {
	t.Parallel()
	e, sp, sub := waitSpace(t, "waitctl")
	ctx := context.Background()
	ctrl, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "control", Role: "control", Harness: hns.KindClaude})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "control running", func() bool { return e.run1(ctrl.ID).Observed == "running" })
	w := awaitCI(t, e.c, e.run1(ctrl.ID), 'a')
	if _, err := e.c.Fleet.StopRun(ctx, admin, ctrl.ID, "kill", "idle stop"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "control ended", func() bool { o := e.run1(ctrl.ID).Observed; return o == "exited" || o == "failed" })
	time.Sleep(300 * time.Millisecond)
	if !getWait(t, e.c, sp.ID, w.ID).Open() {
		t.Fatal("control's wait ended with its run")
	}
	ciCompleted(t, e.c, sp.ID, sub, 900, 'a')
	e.c.Notifier.Kick()
	var started *fleet.Run
	eventually(t, "control started for the result", func() bool {
		runs, _ := e.c.Fleet.ListRuns(ctx, sp.ID, 50)
		for _, r := range runs {
			if r.Kind == "control" && r.ID != ctrl.ID {
				started = r
				return true
			}
		}
		return false
	})
	if started.CreatedBy != "system:control-autostart" {
		t.Fatalf("started by %q", started.CreatedBy)
	}
	eventually(t, "control running", func() bool { return e.run1(started.ID).Observed == "running" })
	res := e.bridgeCall(started.ID, e.runToken(started.ID), "spaceman_messages", nil)
	var inbox messages.Inbox
	_ = json.Unmarshal(res.Result, &inbox)
	found := false
	for _, m := range inbox.Messages {
		found = found || (m.ToKind == "control" && strings.Contains(m.Subject, "Wait "+w.ID+" matched"))
	}
	if !found {
		t.Fatalf("control inbox %+v", res)
	}
}

// §6.2, §9.3 with a relaunch (simulated: a scripted node, fake clock). A worker parked at its usage limit keeps its
// wait; a result that arrives while it is parked is read by the run that resumes it. Another parked worker's wait is
// cancelled when its limit wait is released (given up), not before.
func TestEventWaitSurvivesAParkAndEndsWithARelease(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	e := newFleetEnvClock(t, clk, func(c *config.Config) { c.Limits.MaxTopLevelTasks = 5 })
	e.enroll()
	ctx := context.Background()
	n, sp := hvNode(t, e, "waitpark", proto.MinorUsageLimit, false)
	runLimitWaits(t, e)
	sub := coverWaits(t, e.c, sp.ID)
	park := func(r *fleet.Run, gen int64) {
		t.Helper()
		reset := clk.Now().Add(3 * 24 * time.Hour)
		l := &proto.RunLimit{Kind: proto.LimitSevenDay, ResetsAt: &reset, Since: clk.Now()}
		n.send(t, proto.TypeRunReport, proto.RunReport{RunID: r.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunRunning, Status: "idle", Turn: 2,
			SessionID: "ses-" + r.ID, Limit: l, ObservedAt: time.Now().UTC()})
		n.command(t, r.ID, proto.CmdStop)
		n.send(t, proto.TypeRunReport, proto.RunReport{RunID: r.ID, SpaceID: sp.ID, Generation: gen, State: proto.RunExited, Reason: "stopped", Turn: 2,
			SessionID: "ses-" + r.ID, Limit: l, ObservedAt: time.Now().UTC()})
		eventually(t, "parked", func() bool {
			w, _ := e.c.Fleet.LimitWaitForRun(ctx, r.ID)
			return w != nil && w.State == fleet.WaitWaiting
		})
	}
	w1, gen1, _ := assignedWorker(t, e, n, sp.ID, "Park and resume", "")
	kept := awaitCI(t, e.c, e.run1(w1.ID), 'a')
	park(w1, gen1)
	time.Sleep(300 * time.Millisecond) // the end check after the run ended has run
	if !getWait(t, e.c, sp.ID, kept.ID).Open() {
		t.Fatal("a parked worker's wait was cancelled")
	}
	ciCompleted(t, e.c, sp.ID, sub, 700, 'a') // while it is parked

	w2, gen2, _ := assignedWorker(t, e, n, sp.ID, "Park and give up", bindAnotherClaude(t, e, sp.ID)) // the first account is at its limit
	given := awaitCI(t, e.c, e.run1(w2.ID), 'b')
	park(w2, gen2)
	time.Sleep(300 * time.Millisecond)
	if !getWait(t, e.c, sp.ID, given.ID).Open() {
		t.Fatal("the second parked worker's wait was cancelled at its park")
	}
	lw, err := e.c.Fleet.LimitWaitForRun(ctx, w2.ID)
	if err != nil || lw == nil {
		t.Fatalf("limit wait %+v %v", lw, err)
	}
	if _, err := e.c.Fleet.ReleaseLimitWait(ctx, admin, sp.ID, lw.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "released worker's wait cancelled", func() bool { return !getWait(t, e.c, sp.ID, given.ID).Open() })
	if got := getWait(t, e.c, sp.ID, given.ID); got.State != eventwaits.StateCancelled || got.EndReason != eventwaits.EndReasonEnded {
		t.Fatalf("after the release: %s/%s", got.State, got.EndReason)
	}

	// The first worker resumes at its reset; its new run reads the result written while it was parked.
	followWait(t, e, n, clk, sp.ID, w1.ID)
	cmd, _ := n.launchFor(t, w1.InstanceID)
	resumed := e.run1(cmd.RunID)
	if resumed.InstanceID != w1.InstanceID || resumed.ID == w1.ID {
		t.Fatalf("resumed %+v", resumed)
	}
	in, err := e.c.Messages.Fetch(ctx, messages.Recipient{SpaceID: sp.ID, RunID: resumed.ID, Role: resumed.Role, InstanceID: resumed.InstanceID})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Messages) != 1 || !strings.Contains(in.Messages[0].Subject, "Wait "+kept.ID+" matched") || in.Messages[0].ToKind != messages.ToInstance {
		t.Fatalf("the resumed run's inbox %+v", in.Messages)
	}
}
