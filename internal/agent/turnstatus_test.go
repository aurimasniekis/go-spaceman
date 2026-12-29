package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	rt "github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// turnEnv is an agent with one live Claude Code run whose program reports no status (it never sends OSC 7501), on a fake
// clock; observes are made by hand.
type turnEnv struct {
	t     *testing.T
	a     *Agent
	f     *rt.Fake
	clk   *clock.Fake
	space string
	run   string
	term  string
}

func newTurnEnv(t *testing.T, kind string) *turnEnv {
	t.Helper()
	e := &turnEnv{t: t, clk: clock.NewFake(time.Now()), space: ids.New(ids.Space), run: ids.New(ids.Run)} // valid IDs, so commands pass validation
	e.a, e.f = ccAgent(t, t.TempDir(), nil, func(o *Options) { o.Clock = e.clk })
	e.a.leases[e.space] = leaseRow{SpaceID: e.space, Generation: 1, ExpiresAt: time.Now().Add(24 * time.Hour), Workdir: "cc"}
	e.a.launch(context.Background(), proto.Command{CommandID: ids.New(ids.Command), Kind: proto.CmdLaunch, SpaceID: e.space, RunID: e.run, Generation: 1},
		proto.LaunchPayload{Harness: harness.KindClaude, Kind: kind, Role: "implementor", InstanceID: "ins_cc", Prompt: "hello"})
	e.term = getRun(t, e.a, e.run).TerminalID
	e.report(runner.Status{})
	return e
}

// look observes the run as the monitor does.
func (e *turnEnv) look() runRow {
	e.t.Helper()
	p, err := e.f.Get(context.Background(), e.term)
	if err != nil {
		e.t.Fatal(err)
	}
	e.a.observe(context.Background(), getRun(e.t, e.a, e.run), *p, false)
	return getRun(e.t, e.a, e.run)
}

func (e *turnEnv) report(s runner.Status) runRow {
	e.t.Helper()
	e.f.SetStatusReport(e.term, s)
	return e.look()
}

// hook is a turn hook's call after d.
func (e *turnEnv) hook(d time.Duration, ev harness.TurnEvent, failure string) runRow {
	e.t.Helper()
	e.clk.Advance(d)
	e.a.turnEvent(context.Background(), getRun(e.t, e.a, e.run), ev, failure)
	return e.look()
}

func (e *turnEnv) event(d time.Duration, event string) runRow {
	e.t.Helper()
	return e.hook(d, harness.TurnEvent{Event: event}, "")
}

func (e *turnEnv) want(r runRow, status, kind string, turn uint64) {
	e.t.Helper()
	if r.Status != status || r.StatusKind != kind || r.Turn != turn {
		e.t.Fatalf("status %q kind %q turn %d, want %q %q %d", r.Status, r.StatusKind, r.Turn, status, kind, turn)
	}
}

// input sends the run a gated input, as a notice or a watchdog reminder is, and reports whether it was typed.
func (e *turnEnv) input(whileWorking bool) bool {
	e.t.Helper()
	n := len(e.f.Inputs(e.term))
	b, err := json.Marshal(proto.InputPayload{Text: "SpaceMan: 1 new message", Working: whileWorking})
	if err != nil {
		e.t.Fatal(err)
	}
	id := ids.New(ids.Command)
	e.a.command(context.Background(), proto.Command{CommandID: id, IdempotencyKey: "notice:" + id, Kind: proto.CmdInput, SpaceID: e.space,
		RunID: e.run, Generation: 1, Payload: b})
	return len(e.f.Inputs(e.term)) > n
}

// A run that never sends OSC 7501 gets its status and turns from its hooks: notices reach it at its prompt and nowhere
// else, also with notice_while_working on.
func TestStatuslessRunTakesNoticesWhenIdle(t *testing.T) {
	for _, kind := range []string{"control", "worker"} {
		t.Run(kind, func(t *testing.T) {
			e := newTurnEnv(t, kind)
			refused := func(when string) {
				t.Helper()
				if e.input(true) || e.input(false) {
					t.Fatalf("typed into the run %s", when)
				}
			}
			e.want(e.look(), "", "", 0)
			refused("while it starts")
			e.want(e.event(time.Second, harness.TurnPrompt), "", "", 0) // the program may still report itself
			refused("in the first seconds")
			e.clk.Advance(turnGrace)
			e.want(e.look(), "working", proto.StatusKindHooks, 0)
			refused("in its first turn")
			e.want(e.event(time.Minute, harness.TurnStop), "working", proto.StatusKindHooks, 0)
			refused("after a stop that another hook may have blocked")
			e.want(e.event(time.Minute, harness.TurnIdle), "done", "", 1)
			if !e.input(true) || !e.input(false) {
				t.Fatal("a run at its prompt got no notice")
			}
			e.want(e.event(time.Second, harness.TurnPrompt), "working", proto.StatusKindHooks, 1)
			refused("in its second turn")
			// A prompt queued meanwhile starts the next turn before Claude Code says that it waits: the turn still counts.
			e.event(time.Minute, harness.TurnStop)
			e.want(e.event(time.Second, harness.TurnPrompt), "working", proto.StatusKindHooks, 2)
			// Late word about the turn before is not taken for this one.
			e.want(e.event(time.Second, harness.TurnIdle), "working", proto.StatusKindHooks, 2)
			e.event(time.Minute, harness.TurnStop)
			e.want(e.event(time.Minute, harness.TurnIdle), "done", "", 3)
			e.want(e.event(time.Minute, harness.TurnIdle), "done", "", 3)
		})
	}
}

// A run that reports OSC 7501 is as before, whatever its hooks say, and no turn counts twice.
func TestReportedStatusWinsOverHooks(t *testing.T) {
	e := newTurnEnv(t, "worker")
	e.event(0, harness.TurnPrompt)
	e.want(e.report(runner.Status{State: "working", App: "claude-code"}), "working", "", 0)
	e.clk.Advance(time.Hour)
	e.want(e.look(), "working", "", 0)
	if !e.input(true) {
		t.Fatal("notice_while_working no longer reaches a run that reports its status")
	}
	e.event(time.Second, harness.TurnStop)
	e.want(e.report(runner.Status{State: "done", App: "claude-code"}), "done", "", 1)
	e.want(e.event(time.Minute, harness.TurnIdle), "done", "", 1)
	e.want(e.report(runner.Status{State: "blocked", App: "claude-code", Kind: "permission"}), "blocked", "permission", 1)
	if e.input(true) {
		t.Fatal("typed into a permission prompt")
	}
	e.want(e.report(runner.Status{}), "", "", 1) // cleared: the hooks don't take over again
}

// A program that starts to report after the hooks counted turns goes on from their count.
func TestReportedStatusTakesOverFromHooks(t *testing.T) {
	first := func(t *testing.T) *turnEnv {
		e := newTurnEnv(t, "control")
		e.event(0, harness.TurnPrompt)
		e.event(time.Minute, harness.TurnStop)
		e.want(e.event(time.Minute, harness.TurnIdle), "done", "", 1)
		e.want(e.event(time.Minute, harness.TurnPrompt), "working", proto.StatusKindHooks, 1)
		return e
	}
	t.Run("in a turn", func(t *testing.T) {
		e := first(t)
		e.want(e.report(runner.Status{State: "working", App: "claude-code"}), "working", "", 1)
		e.event(time.Minute, harness.TurnStop)
		e.want(e.report(runner.Status{State: "done", App: "claude-code"}), "done", "", 2)
		e.want(e.event(time.Minute, harness.TurnIdle), "done", "", 2)
	})
	t.Run("after a turn", func(t *testing.T) {
		e := first(t)
		e.event(time.Minute, harness.TurnStop)
		e.want(e.report(runner.Status{State: "idle", App: "claude-code"}), "idle", "", 2)
		e.want(e.event(time.Minute, harness.TurnIdle), "idle", "", 2)
	})
}

// A stop isn't the end of a turn that another Stop hook makes go on, and a run that stops without ever saying that it
// waits has no status again, until it shows life.
func TestStopAloneIsNotIdle(t *testing.T) {
	e := newTurnEnv(t, "worker")
	e.event(0, harness.TurnPrompt)
	e.event(time.Minute, harness.TurnStop)
	e.clk.Advance(turnLost - time.Second)
	e.want(e.look(), "working", proto.StatusKindHooks, 0)
	e.clk.Advance(time.Second)
	e.want(e.look(), "", "", 1)
	if e.input(true) || e.input(false) {
		t.Fatal("typed into a run nobody knows the state of")
	}
	// A tool call: the turn goes on, and counts once when it ends.
	e.a.turnActivity(context.Background(), getRun(t, e.a, e.run))
	e.want(e.look(), "working", proto.StatusKindHooks, 0)
	e.event(time.Minute, harness.TurnStop)
	e.clk.Advance(turnLost)
	e.want(e.look(), "", "", 1)
	e.event(time.Minute, harness.TurnStop) // the second stop of the same turn
	e.want(e.event(time.Minute, harness.TurnIdle), "done", "", 1)
	// While an agent works in the background Claude Code says nothing: that isn't lost.
	e.event(time.Minute, harness.TurnPrompt)
	e.hook(time.Minute, harness.TurnEvent{Event: harness.TurnStop, Background: true, Agents: true}, "")
	e.clk.Advance(time.Hour)
	e.want(e.look(), "working", proto.StatusKindHooks, 1)
}

// At its prompt a run is reported as the program itself would report it.
func TestHookStatusAtPrompt(t *testing.T) {
	for _, c := range []struct {
		name, failure string
		shell         bool
		status, kind  string
		input         bool
	}{
		{"done", "", false, "done", "", true},
		{"a shell still runs", "", true, "working", proto.StatusKindBackground, true},
		{"API error", "server_error", false, "error", "", true},
		{"not signed in", "authentication_failed", false, "blocked", proto.StatusKindAuth, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newTurnEnv(t, "worker")
			e.event(0, harness.TurnPrompt)
			e.hook(time.Minute, harness.TurnEvent{Event: harness.TurnStop, Background: c.shell}, c.failure)
			e.want(e.event(time.Minute, harness.TurnIdle), c.status, c.kind, 1)
			if got := e.input(false); got != c.input {
				t.Fatalf("typed %v, want %v", got, c.input)
			}
		})
	}
}

// The first look at a run whose first turn failed keeps the class of the failure; its next turn drops it.
func TestHookStatusKeepsFailureClass(t *testing.T) {
	e := newTurnEnv(t, "worker")
	class := func() string {
		e.a.mu.Lock()
		defer e.a.mu.Unlock()
		return e.a.failureClasses[e.run]
	}
	e.event(0, harness.TurnPrompt)
	e.a.stopFailureIntake(context.Background(), bridgeRequest{Run: e.run, Args: json.RawMessage(`{"error":"billing_error"}`)})
	e.clk.Advance(turnGrace)
	e.want(e.look(), "working", proto.StatusKindHooks, 0)
	if class() != "billing_error" {
		t.Fatalf("class %q", class())
	}
	e.want(e.event(time.Minute, harness.TurnIdle), "error", "", 1)
	e.event(time.Minute, harness.TurnPrompt)
	if class() != "" {
		t.Fatalf("a new turn kept the class %q", class())
	}
}

// Input is refused while the watch knows a dialog, also when the hooks said that the run waits; a turn that started
// before the dialog doesn't clear it, a new one does.
func TestHookStatusAndDialog(t *testing.T) {
	e := newTurnEnv(t, "control")
	e.event(0, harness.TurnPrompt)
	e.clk.Advance(turnGrace)
	e.look()
	block := func() {
		e.a.dlg.mu.Lock()
		e.a.dlg.watchLocked(e.run).blocked = &proto.RunDialog{ID: "dlg_1", RunID: e.run}
		e.a.dlg.mu.Unlock()
	}
	block()
	e.look()
	if !e.a.dialogBlocked(e.run) {
		t.Fatal("the same turn cleared the dialog")
	}
	e.event(time.Minute, harness.TurnStop)
	e.event(time.Minute, harness.TurnIdle) // a finished turn clears it, as for every run
	block()
	if e.input(true) || e.input(false) {
		t.Fatal("typed into a dialog")
	}
	e.event(time.Minute, harness.TurnPrompt)
	if e.a.dialogBlocked(e.run) {
		t.Fatal("a new turn kept the dialog")
	}
}

// A run that got no prompt has no status and gets no input, and a run that ends within the grace still shows that it
// worked, so its conversation is resumed.
func TestHookStatusOfRunThatEnds(t *testing.T) {
	e := newTurnEnv(t, "worker")
	e.clk.Advance(time.Hour)
	e.want(e.look(), "", "", 0)
	if e.input(true) || e.input(false) {
		t.Fatal("typed into a run that is still starting")
	}
	e.event(0, harness.TurnPrompt)
	e.f.Exit(e.term, 0, "exited")
	if r := e.look(); r.State != proto.RunExited || r.Status != "working" {
		t.Fatalf("state %s status %q", r.State, r.Status)
	}
}

// The state is on disk: another agent process goes on with it, and without a report of the program.
func TestHookStatusSurvivesAgentRestart(t *testing.T) {
	e := newTurnEnv(t, "control")
	e.event(0, harness.TurnPrompt)
	e.event(time.Minute, harness.TurnStop)
	e.event(time.Minute, harness.TurnIdle)
	a2 := New(e.a.j, e.a.o)
	a2.mem.base = context.Background()
	a2.leases[e.space] = e.a.leases[e.space]
	t.Cleanup(a2.stopRecorders)
	t.Cleanup(func() { a2.drain(10 * time.Second) })
	e.a = a2
	e.want(e.look(), "done", "", 1)
	if !e.input(false) {
		t.Fatal("no notice after an agent restart")
	}
	if fi, err := os.Stat(filepath.Join(a2.runDir(e.run), turnStateFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file %v %v", fi, err)
	}
}

// The hook command reaches the agent with the kind of event only, needs the run's token, and never fails or waits when
// there is no agent.
func TestTurnHookOverBridge(t *testing.T) {
	a, _, runID, socket, f := startHookAgent(t)
	f.SetStatusReport(getRun(t, a, runID).TerminalID, runner.Status{})
	ctx := context.Background()
	state := func() string {
		b, _ := os.ReadFile(filepath.Join(a.runDir(runID), turnStateFile))
		return string(b)
	}
	t.Setenv("SPACEMAN_RUN_TOKEN", "someone-elses-token")
	TurnHook(ctx, strings.NewReader("{}"), socket, runID, harness.TurnPrompt)
	if state() != "" {
		t.Fatal("a wrong token was accepted")
	}
	t.Setenv("SPACEMAN_RUN_TOKEN", "run-token-value")
	if err := sendHook(ctx, socket, runID, ToolHookTurn, map[string]any{"event": "made-up"}); err == nil {
		t.Fatal("an unknown event was accepted")
	}
	TurnHook(ctx, strings.NewReader(`{"prompt":"SECRET"}`), socket, runID, harness.TurnPrompt)
	if s := state(); s == "" || strings.Contains(s, "SECRET") {
		t.Fatalf("state %q", s)
	}
	start := time.Now()
	missing := filepath.Join(t.TempDir(), "missing.sock")
	TurnHook(ctx, strings.NewReader("{}"), missing, runID, harness.TurnPrompt)
	TurnHook(ctx, strings.NewReader("{}"), missing, runID, harness.TurnStop)
	TurnHook(ctx, nil, socket, runID, harness.TurnStop)
	if d := time.Since(start); d > 2*hookSendTimeout {
		t.Fatalf("hooks without an agent took %v", d)
	}
}

// Inquiry runs have no turn hooks, and a call that claims to be one is refused.
func TestTurnHookRefusedForInquiry(t *testing.T) {
	if inquiryMayCall(ToolHookTurn) {
		t.Fatal("an inquiry run may send turn hooks")
	}
}
