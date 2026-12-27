package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	rt "github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// restart stops the agent and starts a new process on the same journal, data directory and runner, whose programs stay
// up. The new one's screen reads come quietAfter after its start. It returns the new process's hello.
func (e *dialogEnv) restart(quietAfter time.Duration, edits ...func(*Agent)) proto.Hello {
	e.t.Helper()
	e.stop()
	dialogQuiet = quietAfter // restored by newDialogEnv's cleanup
	old := e.a
	a := New(old.j, old.o)
	a.leases[e.space] = leaseRow{SpaceID: e.space, Generation: 1, ExpiresAt: time.Now().Add(time.Hour), Workdir: "cc"}
	for _, ed := range edits {
		ed(a)
	}
	fc := newWSCentral(e.t, proto.MinorDialog)
	e.a = a
	e.mu.Lock()
	e.got = nil
	e.mu.Unlock()
	e.stop = startAgent(e.t, a, fc, clock.System{})
	var hello proto.Hello
	select {
	case env := <-fc.msgs: // the first message of a connection
		if env.Type != proto.TypeHello {
			e.t.Fatalf("first message %s, want the hello", env.Type)
		}
		if err := env.Decode(&hello); err != nil {
			e.t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		e.t.Fatal("no hello")
	}
	e.collect(fc)
	waitFor(e.t, "connected", func() bool { return a.protocolAtLeast(proto.MinorDialog) })
	return hello
}

// report is the program's status, once the journal has it.
func (e *dialogEnv) report(status string) {
	e.t.Helper()
	e.f.SetStatusReport(e.term, runner.Status{State: status, App: "claude-code"})
	waitFor(e.t, "status "+status, func() bool { return getRun(e.t, e.a, e.run).Status == status })
}

// input sends a run.input command and returns the node's answer.
func (e *dialogEnv) input(force bool) string {
	e.t.Helper()
	cmd := ids.New(ids.Command)
	e.a.command(context.Background(), proto.Command{CommandID: cmd, IdempotencyKey: cmd, Kind: proto.CmdInput, SpaceID: e.space, RunID: e.run, Generation: 1,
		Payload: mustJSONT(e.t, proto.InputPayload{Text: "you have 1 message", Force: force})})
	waitFor(e.t, "answer to the input", func() bool { return e.ackReason(cmd) != "" })
	return e.ackReason(cmd)
}

func helloRun(t *testing.T, h proto.Hello, run string) proto.RunReport {
	t.Helper()
	for _, r := range h.Runs {
		if r.RunID == run {
			return r
		}
	}
	t.Fatalf("the hello has no report of %s: %+v", run, h.Runs)
	return proto.RunReport{}
}

// A dialog open when the agent restarts is reported in the hello, and safe input does not reach it, at idle, done and
// error alike. A person's input goes as before.
func TestDialogRestartKeepsOpenDialog(t *testing.T) {
	for _, status := range []string{"idle", "done", "error"} {
		t.Run(status, func(t *testing.T) {
			e := newDialogEnv(t, nil)
			e.report(status)
			e.show(fixture(t, "claude-unknown.txt"))
			waitFor(t, "flagged", func() bool { return e.a.dialogBlocked(e.run) })
			// No read before the test ends: what holds here is what the start restored.
			hello := e.restart(time.Hour)
			if r := helloRun(t, hello, e.run); r.Status != "blocked" || r.StatusKind != proto.StatusKindDialog {
				t.Fatalf("hello says %q %q, want blocked on a dialog", r.Status, r.StatusKind)
			}
			if got := e.input(false); !strings.Contains(got, proto.RefusedDialog) {
				t.Fatalf("safe input: %s", got)
			}
			if in := e.f.Inputs(e.term); len(in) != 0 {
				t.Fatalf("safe input reached the dialog: %v", in)
			}
			if got := e.input(true); !strings.HasPrefix(got, proto.AckAccepted) {
				t.Fatalf("a person's input: %s", got)
			}
		})
	}
}

// A dialog opened while the agent was down gets no safe input: it is refused as busy until the screen is read, then as
// waiting at the dialog.
func TestDialogRestartDialogOpenedWhileDown(t *testing.T) {
	for _, status := range []string{"idle", "done", "error"} {
		t.Run(status, func(t *testing.T) {
			e := newDialogEnv(t, nil)
			e.report(status)
			e.stop()
			e.f.SetScreen(e.term, fixture(t, "claude-unknown.txt"))
			e.restart(500 * time.Millisecond)
			if got := e.input(false); !strings.Contains(got, proto.RefusedUnread) {
				t.Fatalf("safe input before the first read: %s", got)
			}
			waitFor(t, "flagged", func() bool { return e.a.dialogBlocked(e.run) })
			if got := e.input(false); !strings.Contains(got, proto.RefusedDialog) {
				t.Fatalf("safe input after the first read: %s", got)
			}
			if in := e.f.Inputs(e.term); len(in) != 0 {
				t.Fatalf("safe input reached the dialog: %v", in)
			}
		})
	}
}

// A dialog that went away while the agent was down clears without new output, and the queued input then arrives.
func TestDialogRestartGoneDialogClears(t *testing.T) {
	e := newDialogEnv(t, nil)
	e.report("idle")
	e.show(fixture(t, "claude-unknown.txt"))
	waitFor(t, "flagged", func() bool { return len(e.dialogs()) == 1 })
	first := e.dialogs()[0]
	e.stop()
	e.f.SetScreen(e.term, fixture(t, "claude-2.1.328-main-idle.txt")) // no output
	e.restart(100 * time.Millisecond)
	waitFor(t, "cleared", func() bool {
		return len(e.dialogs()) > 0 && e.dialogs()[len(e.dialogs())-1].Outcome == proto.DialogCleared
	})
	if c := e.dialogs()[len(e.dialogs())-1]; c.ID != first.ID {
		t.Fatalf("cleared %+v, want occurrence %s", c, first.ID)
	}
	waitFor(t, "the run's own status", func() bool { r := e.lastReport(); return r.Status == "idle" && r.StatusKind == "" })
	waitFor(t, "read", func() bool { return !e.a.dialogUnread(e.run) })
	if got := e.input(false); !strings.HasPrefix(got, proto.AckAccepted) {
		t.Fatalf("queued input: %s", got)
	}
}

// The first read comes on time for a program that keeps drawing.
func TestDialogRestartReadsAProgramThatKeepsDrawing(t *testing.T) {
	e := newDialogEnv(t, nil)
	e.report("idle")
	e.stop()
	e.f.SetScreen(e.term, fixture(t, "claude-2.1.328-main-idle.txt"))
	e.restart(300 * time.Millisecond)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
				e.f.Output(e.term, ".")
			}
		}
	}()
	defer func() { close(done); <-stopped }()
	waitFor(t, "read", func() bool { return !e.a.dialogUnread(e.run) })
	if got := e.input(false); !strings.HasPrefix(got, proto.AckAccepted) {
		t.Fatalf("input after the first read: %s", got)
	}
}

// noScreen is a runner whose screen reads fail.
type noScreen struct{ *rt.Fake }

func (noScreen) ReadScreen(context.Context, string) (string, error) {
	return "", errors.New("no screen")
}

// A screen that cannot be read holds safe input for a bounded number of tries, not for ever.
func TestDialogRestartFailingReadEndsTheHold(t *testing.T) {
	e := newDialogEnv(t, nil)
	e.report("idle")
	e.restart(100*time.Millisecond, func(a *Agent) { a.o.Runner = noScreen{e.f} })
	if got := e.input(false); !strings.Contains(got, proto.RefusedUnread) {
		t.Fatalf("safe input before the first read: %s", got)
	}
	waitFor(t, "hold ended", func() bool { return !e.a.dialogUnread(e.run) })
	if got := e.input(false); !strings.HasPrefix(got, proto.AckAccepted) {
		t.Fatalf("input after the hold: %s", got)
	}
	// Central is told that nobody has seen that screen.
	waitFor(t, "central told", func() bool { return len(e.dialogs()) == 1 })
	if d := e.dialogs()[0]; d.Outcome != proto.DialogCleared || d.Signal != proto.DialogSignalUnreadable || !d.Valid() {
		t.Fatalf("told %+v", d)
	}
}

// unreachableScreen is a runner whose core is away when a screen is read.
type unreachableScreen struct {
	*rt.Fake
	reads *atomic.Int32
}

func (u unreachableScreen) ReadScreen(context.Context, string) (string, error) {
	u.reads.Add(1)
	return "", runner.ErrUnavailable
}

// While the core is away nothing can be typed either, so its failed reads do not count against the hold.
func TestDialogRestartUnreachableCoreKeepsTheHold(t *testing.T) {
	e := newDialogEnv(t, nil)
	e.report("idle")
	reads := &atomic.Int32{}
	e.restart(20*time.Millisecond, func(a *Agent) { a.o.Runner = unreachableScreen{e.f, reads} })
	waitFor(t, "more reads than the limit", func() bool { return reads.Load() > 2*dialogFirstReadTries })
	if got := e.input(false); !strings.Contains(got, proto.RefusedUnread) {
		t.Fatalf("safe input with the core away: %s", got)
	}
}

// A takeover does not end the hold: nothing has read the screen when the operator releases it.
func TestDialogRestartTakeoverKeepsTheHold(t *testing.T) {
	e := newDialogEnv(t, nil)
	e.report("idle")
	e.restart(200*time.Millisecond, func(a *Agent) { a.takeovers = map[string]*takeover{e.run: {runID: e.run}} })
	time.Sleep(time.Second) // several reads' time
	if !e.a.dialogUnread(e.run) {
		t.Fatal("the hold ended while the terminal was taken over")
	}
	e.a.mu.Lock()
	delete(e.a.takeovers, e.run)
	e.a.mu.Unlock()
	waitFor(t, "read after the takeover", func() bool { return !e.a.dialogUnread(e.run) })
}

// A program that reports it is working shows no dialog: that ends the hold without reading the screen.
func TestDialogRestartWorkingProgramEndsTheHold(t *testing.T) {
	e := newDialogEnv(t, nil)
	e.report("working")
	e.restart(100*time.Millisecond, func(a *Agent) { a.o.Runner = noScreen{e.f} })
	waitFor(t, "hold ended", func() bool { return !e.a.dialogUnread(e.run) })
	if d := e.dialogs(); len(d) != 0 {
		t.Fatalf("the screen was given up on, not the program trusted: %+v", d)
	}
}

// The start's recorder may have armed a run's timer with a context that ends with that recorder: the restore arms its
// own.
func TestDialogRestoreReplacesAnEarlierTimer(t *testing.T) {
	e := newDialogEnv(t, nil)
	e.report("idle")
	e.f.SetScreen(e.term, fixture(t, "claude-2.1.328-main-idle.txt"))
	dialogQuiet = 200 * time.Millisecond
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	e.a.dialogForget(e.run)
	e.a.dialogOutput(gone, runRow{RunID: e.run})
	e.a.dialogRestore(context.Background())
	waitFor(t, "read", func() bool { return !e.a.dialogUnread(e.run) })
}

// A run this process launched is not held, whatever its watch said before.
func TestDialogLaunchIsNotHeld(t *testing.T) {
	e := newDialogEnv(t, nil)
	e.a.dlg.mu.Lock()
	e.a.dlg.watchLocked(e.run).unread = true
	e.a.dlg.mu.Unlock()
	if err := e.a.saveDialogLaunch(e.run, "claude-code", "2.1.328", nil, harness.Launch{}, nil); err != nil {
		t.Fatal(err)
	}
	if e.a.dialogUnread(e.run) {
		t.Fatal("a launched run is held")
	}
}

// A journal that cannot list the live runs at start still holds safe input to each until its screen was read.
func TestDialogRestartUnlistedRunsAreHeld(t *testing.T) {
	e := newDialogEnv(t, nil)
	e.report("idle")
	e.stop()
	e.f.SetScreen(e.term, fixture(t, "claude-unknown.txt"))
	e.restart(300*time.Millisecond, func(a *Agent) {
		a.dialogList = func(context.Context, bool) ([]runRow, error) { return nil, errors.New("disk I/O error") }
	})
	if got := e.input(false); !strings.Contains(got, proto.RefusedUnread) {
		t.Fatalf("safe input before the screen was read: %s", got)
	}
	waitFor(t, "flagged", func() bool { return e.a.dialogBlocked(e.run) })
	if in := e.f.Inputs(e.term); len(in) != 0 {
		t.Fatalf("safe input reached the dialog: %v", in)
	}
}

// hungScreen is a runner whose screen reads never answer: they end only with their context.
type hungScreen struct{ *rt.Fake }

func (hungScreen) ReadScreen(ctx context.Context, _ string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// A screen read that hangs has a time limit and counts as a failed one: it does not hold safe input for ever.
func TestDialogRestartHangingReadEndsTheHold(t *testing.T) {
	old := dialogReadTimeout
	dialogReadTimeout = 50 * time.Millisecond
	t.Cleanup(func() { dialogReadTimeout = old }) // runs after the agent stopped
	e := newDialogEnv(t, nil)
	e.report("idle")
	e.restart(100*time.Millisecond, func(a *Agent) { a.o.Runner = hungScreen{e.f} })
	if got := e.input(false); !strings.Contains(got, proto.RefusedUnread) {
		t.Fatalf("safe input before the first read: %s", got)
	}
	waitFor(t, "hold ended", func() bool { return !e.a.dialogUnread(e.run) })
	if got := e.input(false); !strings.HasPrefix(got, proto.AckAccepted) {
		t.Fatalf("input after the hold: %s", got)
	}
}

// The hello of a reconnect, without a restart, carries the flag too.
func TestDialogReconnectHelloSaysBlocked(t *testing.T) {
	e := newDialogEnv(t, nil)
	e.report("idle")
	e.show(fixture(t, "claude-unknown.txt"))
	waitFor(t, "flagged", func() bool { return len(e.dialogs()) == 1 })
	e.mu.Lock()
	seen := len(e.got)
	e.mu.Unlock()
	e.drop.Store(true)
	_ = e.a.send(context.Background(), proto.TypeHeartbeat, proto.Heartbeat{})
	var hello proto.Hello
	waitFor(t, "second hello", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, env := range e.got[seen:] {
			if env.Type == proto.TypeHello {
				return env.Decode(&hello) == nil
			}
		}
		return false
	})
	if r := helloRun(t, hello, e.run); r.Status != "blocked" || r.StatusKind != proto.StatusKindDialog {
		t.Fatalf("hello says %q %q, want blocked on a dialog", r.Status, r.StatusKind)
	}
}
