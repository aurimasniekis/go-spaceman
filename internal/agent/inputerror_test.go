package agent

import (
	"context"
	"errors"
	"fmt"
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
	// The watch flags it from the screen itself: a flag set by hand is cleared by the watch's next read of a screen
	// without a dialog, which may run before the command does.
	e.show(fixture(t, "claude-unknown.txt"))
	waitFor(t, "flagged", func() bool { return e.a.dialogBlocked(e.run) })
	if got := send(); got != proto.AckRejected+": "+proto.RefusedDialog || len(e.f.Inputs(e.term)) != 1 {
		t.Fatalf("at a flagged dialog: %s, inputs %v", got, e.f.Inputs(e.term))
	}
}

type coreError string

func (e coreError) Error() string     { return "message with text" }
func (e coreError) ErrorKind() string { return string(e) }

// The log names why a send failed, by fixed names and the core's error kind only.
func TestSendFailure(t *testing.T) {
	for want, err := range map[string]error{
		"terminal_not_found": errors.Join(runner.ErrNotFound, coreError("not_found")),
		"terminal_finished":  runner.ErrFinished,
		"timeout":            context.DeadlineExceeded,
		"core:some_kind":     fmt.Errorf("send: %w", coreError("some_kind")),
		"unknown":            coreError("Some text"),
	} {
		if got := sendFailure(err); got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
}
