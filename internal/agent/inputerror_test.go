package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// ADR-0128: a retry prompt (safe input) reaches a Claude Code run whose turn stopped with an API error, and still never
// a dialog: neither one the program reports nor one the node flagged while the status says error.
func TestSafeInputAtError(t *testing.T) {
	e := newDialogEnv(t, nil)
	send := func() string {
		t.Helper()
		id := ids.New(ids.Command)
		e.a.command(context.Background(), proto.Command{CommandID: id, IdempotencyKey: "failure-retry:" + id, Kind: proto.CmdInput, SpaceID: e.space, RunID: e.run,
			Generation: 1, Payload: mustJSONT(t, proto.InputPayload{Text: "continue"})})
		waitFor(t, "ack", func() bool { return e.ackReason(id) != "" })
		return e.ackReason(id)
	}
	e.f.SetStatusReport(e.term, runner.Status{State: "blocked", App: "claude-code", Kind: "permission"})
	if got := send(); !strings.HasPrefix(got, proto.AckRejected) || len(e.f.Inputs(e.term)) != 0 {
		t.Fatalf("at a permission dialog: %s, inputs %v", got, e.f.Inputs(e.term))
	}
	e.f.SetStatusReport(e.term, runner.Status{State: "error", App: "claude-code", Message: "API Error: 500"})
	if got := send(); !strings.HasPrefix(got, proto.AckAccepted) || len(e.f.Inputs(e.term)) != 1 {
		t.Fatalf("at an API error: %s, inputs %v", got, e.f.Inputs(e.term))
	}
	e.a.dlg.mu.Lock()
	e.a.dlg.watchLocked(e.run).blocked = &proto.RunDialog{}
	e.a.dlg.mu.Unlock()
	if got := send(); got != proto.AckRejected+": "+proto.RefusedDialog || len(e.f.Inputs(e.term)) != 1 {
		t.Fatalf("at a flagged dialog: %s, inputs %v", got, e.f.Inputs(e.term))
	}
}
