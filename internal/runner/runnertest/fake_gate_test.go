package runnertest

import (
	"context"
	"errors"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// The fake's gate is the real runner's (runner.Status.Accepts; internal/runner/hc TestSendIdleGateFallback checks the
// same statuses against herdr-core's answers). A fake that let more through hid that every retry prompt to a run at
// status error was refused in production (ADR-0128).
func TestSendGate(t *testing.T) {
	for _, tc := range []struct {
		name         string
		s            runner.Status
		idle, queued bool
	}{
		{"idle", runner.Status{State: "idle"}, true, true},
		{"done", runner.Status{State: "done", App: "claude-code"}, true, true},
		{"background", runner.Status{State: "working", App: "claude-code", Message: "1 shell still running"}, true, true},
		{"working", runner.Status{State: "working", App: "claude-code"}, false, true},
		{"codex working", runner.Status{State: "working", App: "codex"}, false, false},
		{"error", runner.Status{State: "error", App: "claude-code"}, true, true},
		{"codex error", runner.Status{State: "error", App: "codex"}, false, false},
		{"error of an unknown app", runner.Status{State: "error"}, false, false},
		{"permission dialog", runner.Status{State: "blocked", App: "claude-code", Kind: "permission"}, false, false},
		{"no status", runner.Status{}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := New()
			p, err := f.Start(context.Background(), runner.Spec{Name: "x"})
			if err != nil {
				t.Fatal(err)
			}
			f.SetStatusReport(p.ID, tc.s)
			for gate, want := range map[runner.Gate]bool{runner.GateIdle: tc.idle, runner.GateQueued: tc.queued, runner.GateUnreported: tc.s.State == ""} {
				err := f.Send(context.Background(), p.ID, "x", gate)
				if want && err != nil || !want && !errors.Is(err, runner.ErrBusy) {
					t.Errorf("gate %d: %v, want typed %v", gate, err, want)
				}
			}
		})
	}
}
