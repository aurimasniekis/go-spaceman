package runner

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0100: Claude Code reports `working` with "… still running" after a finished turn while background tasks it
// started still run. Classify marks only that report KindBackground, which takes notices; nothing else changes.
func TestClassifyBackground(t *testing.T) {
	for _, tc := range []struct {
		in       Status
		kind     string
		takesNot bool
	}{
		{Status{State: "working", App: "claude-code", Message: "1 shell still running"}, KindBackground, true},
		{Status{State: "working", App: "claude-code", Message: "2 shells, 1 monitor still running"}, KindBackground, true},
		{Status{State: "working", App: "claude-code", Message: "1 monitor still running"}, KindBackground, true},
		{Status{State: "working", App: "claude-code", Message: "1 shell, 2 monitors still running"}, KindBackground, true},
		{Status{State: "working", App: "claude-code", Message: "fork still running"}, "", false},
		{Status{State: "working", App: "claude-code", Message: "tests still running"}, "", false},
		{Status{State: "working", App: "claude-code", Message: "1 background agent still running"}, "", false},
		{Status{State: "working", App: "claude-code", Message: "Waiting for the build, 1 shell still running"}, "", false},
		{Status{State: "working", App: "claude-code", Message: "shell still running"}, "", false},
		{Status{State: "working", App: "claude-code", Message: "1 shell still running now"}, "", false},
		{Status{State: "working", App: "claude-code", Message: "Reading files"}, "", false},
		{Status{State: "working", App: "claude-code"}, "", false},
		{Status{State: "working", App: "codex", Message: "1 shell still running"}, "", false},
		{Status{State: "blocked", App: "claude-code", Kind: "permission", Message: "1 shell still running"}, "permission", false},
		{Status{State: "done", App: "claude-code", Message: "1 shell still running"}, "", true},
		{Status{State: "idle"}, "", true},
		{Status{State: "error", App: "claude-code", Message: "API Error: 500"}, "", true}, // at its prompt (ADR-0128)
		{Status{State: "error", App: "claude-code", Kind: "auth"}, "auth", false},
		{Status{State: "error", App: "codex"}, "", false},
		{Status{State: "error"}, "", false},
		{Status{}, "", false},
	} {
		got := Classify(tc.in)
		if got.Kind != tc.kind || got.State != tc.in.State || got.Message != tc.in.Message || got.TakesNotice() != tc.takesNot {
			t.Errorf("Classify(%+v) = %+v (takes notice %v), want kind %q, takes notice %v", tc.in, got, got.TakesNotice(), tc.kind, tc.takesNot)
		}
	}
}

// Only Claude Code working with no kind takes a queued notice (ADR-0110): never a dialog, another harness or no status.
func TestTakesQueuedNotice(t *testing.T) {
	for _, tc := range []struct {
		s    Status
		want bool
	}{
		{Status{State: "working", App: "claude-code"}, true},
		{Status{State: "working", App: "claude-code", Message: "Reading files"}, true},
		{Status{State: "working", App: "claude-code", Kind: KindBackground}, false}, // TakesNotice covers it
		{Status{State: "working", App: "claude-code", Kind: "permission"}, false},
		{Status{State: "blocked", App: "claude-code", Kind: "permission"}, false},
		{Status{State: "blocked", App: "claude-code", Kind: "question"}, false},
		{Status{State: "blocked", App: "claude-code", Kind: "auth"}, false},
		{Status{State: "blocked", App: "claude-code", Kind: proto.StatusKindDialog}, false},
		{Status{State: "working", App: "codex"}, false},
		{Status{State: "working"}, false},
		{Status{}, false},
		{Status{State: "idle", App: "claude-code"}, false},
		{Status{State: "error", App: "claude-code"}, false},
	} {
		if got := tc.s.TakesQueuedNotice(); got != tc.want {
			t.Errorf("%+v.TakesQueuedNotice() = %v, want %v", tc.s, got, tc.want)
		}
	}
}
