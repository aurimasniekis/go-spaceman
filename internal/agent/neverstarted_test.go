package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// stopAt hangs a launch at a step, as if the agent had died there: none of the launch's own clean-up runs before the
// test ends. It returns once the launch is there.
func stopAt(t *testing.T, a *Agent, step string, launch func()) {
	t.Helper()
	reached, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	a.atStep = func(s string) {
		if s == step {
			close(reached)
			<-release
		}
	}
	go func() { defer close(done); launch() }()
	t.Cleanup(func() {
		close(release)
		<-done
	})
	select {
	case <-reached:
	case <-done:
		t.Fatalf("the launch ended before the step %s", step)
	case <-time.After(30 * time.Second):
		t.Fatalf("the launch did not reach the step %s", step)
	}
}

// restarted is the next agent on the same journal and data folder.
func restarted(a *Agent) *Agent {
	n := New(a.j, a.o)
	n.log = a.log
	return n
}

// Wherever the agent dies before a program is started, the reconcile that ends the run leaves no secrets file, and the
// folders of an inquiry whose start was never asked for are gone. From the write before the start on, the program may
// exist: the folders stay.
func TestNeverStartedLeftovers(t *testing.T) {
	steps := []string{"prepared", "built", "secrets", "starting"}
	for _, step := range steps {
		for _, inquiry := range []bool{false, true} {
			name := "worker " + step
			if inquiry {
				name = "inquiry " + step
			}
			t.Run(name, func(t *testing.T) {
				var a *Agent
				var run string
				if inquiry {
					e, _, _ := newFetchEnv(t)
					a, run = e.a, e.run
					a.pinSources = func(context.Context, string, string) error { return nil }
					stopAt(t, a, step, e.launch)
				} else {
					a, _ = ccAgent(t, t.TempDir(), nil, func(o *Options) { o.Claude = ClaudeOptions{} })
					run = "run_left"
					stopAt(t, a, step, func() {
						a.launch(context.Background(), proto.Command{CommandID: "cmd_" + run, Kind: proto.CmdLaunch, SpaceID: ccSpace, RunID: run, Generation: 1},
							proto.LaunchPayload{Harness: harness.KindClaude, Kind: "worker", Role: "implementor", InstanceID: "ins_cc", Prompt: "hello", RunToken: "run-token"})
					})
				}
				secrets := filepath.Join(a.runDir(run), SecretsFile)
				if step == "secrets" || step == "starting" {
					if gone(secrets) {
						t.Fatal("no secrets file at this step: the test proves nothing")
					}
					write(t, a.runDir(run), SecretsFile+".tmp", "half written")
				}
				n := restarted(a)
				if err := n.reconcileRunner(context.Background()); err != nil {
					t.Fatal(err)
				}
				if r := getRun(t, n, run); !ended(r.State) {
					t.Fatalf("run %+v", r)
				}
				if !gone(secrets) || !gone(secrets+".tmp") {
					t.Fatal("a secrets file is left")
				}
				if !inquiry {
					return
				}
				if kept := !gone(n.inquiryRoot(run)); kept != (step == "starting") {
					t.Fatalf("folders kept: %v", kept)
				}
			})
		}
	}
}

// A central stop can end such a run before the reconcile does; it clears the same. A run with a terminal keeps its
// folders.
func TestNeverStartedStop(t *testing.T) {
	e, _, _ := newFetchEnv(t)
	a := e.a
	a.pinSources = func(context.Context, string, string) error { return nil }
	stopAt(t, a, "secrets", e.launch)
	n := restarted(a)
	n.stop(context.Background(), e.run, "interrupt", time.Second, "test")
	if !gone(filepath.Join(n.runDir(e.run), SecretsFile)) || !gone(n.inquiryRoot(e.run)) {
		t.Fatal("left behind")
	}
	root := n.inquiryRoot("run_ran")
	for _, r := range []runRow{
		{RunID: "run_ran", Kind: proto.KindInquiry, State: proto.RunRunning, TerminalID: "t1", Harness: harness.KindClaude},
		{RunID: "run_ran", Kind: proto.KindInquiry, State: proto.RunStarting, SessionID: "s"},
	} {
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		n.clearNeverStarted(r)
		if gone(root) {
			t.Fatalf("removed for %+v", r)
		}
	}
}
