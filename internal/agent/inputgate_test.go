package agent

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// A run.input command's gate (ADR-0110): forced input types at once, a notice waits for a program at its prompt, and
// one marked working may also be queued into a Claude Code turn. Force wins over working.
func TestInputGate(t *testing.T) {
	for _, tc := range []struct {
		p    proto.InputPayload
		want runner.Gate
	}{
		{proto.InputPayload{Text: "x"}, runner.GateIdle},
		{proto.InputPayload{Text: "x", Working: true}, runner.GateQueued},
		{proto.InputPayload{Text: "x", Force: true}, runner.GateNone},
		{proto.InputPayload{Text: "x", Force: true, Working: true}, runner.GateNone},
	} {
		if got := inputGate(tc.p); got != tc.want {
			t.Errorf("inputGate(%+v) = %v, want %v", tc.p, got, tc.want)
		}
	}
}
