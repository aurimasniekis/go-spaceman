package fleet

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0109: attachment.stage is refused from a session below minor 17, before anything reaches the Stage hook.
func TestAttachmentStageNeedsItsMinor(t *testing.T) {
	e := ulEnv(t)
	e.svc.hub.Stage = func(context.Context, *RunPrincipal, proto.AttachmentStage) proto.AttachmentStageAck {
		t.Error("a part from an older session reached the hook")
		return proto.AttachmentStageAck{}
	}
	b, err := proto.Encode(ids.New(ids.Message), proto.TypeAttachmentStage, e.t0, proto.AttachmentStage{StageID: "stage_one1", RunID: "run_1", RunToken: "tok", Size: 1, Data: []byte("x")})
	if err != nil {
		t.Fatal(err)
	}
	env, err := proto.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	err = e.svc.hub.handle(e.ctx, &session{nodeID: "nod_1", seq: 1, minor: proto.MinorAttachmentUpload - 1, log: slog.New(slog.DiscardHandler)}, env)
	if err == nil || !strings.Contains(err.Error(), "minor 17") {
		t.Fatalf("got %v", err)
	}
}

// ADR-0109: the hub authenticates every part itself: a token of another run, or a run of another node, is refused
// before the Stage hook sees the part.
func TestAttachmentStageChecksRunAndNode(t *testing.T) {
	e := ulEnv(t)
	e.runOn("run_1", "spc_a", "acc_1", "")
	e.runOn("run_2", "spc_a", "acc_1", "")
	tok1, err := e.svc.runToken(e.ctx, "run_1")
	if err != nil {
		t.Fatal(err)
	}
	called := 0
	e.svc.hub.Stage = func(_ context.Context, p *RunPrincipal, st proto.AttachmentStage) proto.AttachmentStageAck {
		called++
		return proto.AttachmentStageAck{StageID: st.StageID, Next: int64(len(st.Data))}
	}
	s := &session{nodeID: "nod_1", seq: 1, minor: proto.MinorAttachmentUpload, log: slog.New(slog.DiscardHandler)}
	part := func(run, tok string) proto.AttachmentStage {
		return proto.AttachmentStage{StageID: "stage_one1", RunID: run, RunToken: tok, Size: 1, Data: []byte("x")}
	}
	if ack := e.svc.hub.attachmentStage(e.ctx, s, part("run_1", tok1)); ack.Error != "" || called != 1 {
		t.Fatalf("own run: %+v (%d calls)", ack, called)
	}
	// Run 1's token with run 2's ID.
	if ack := e.svc.hub.attachmentStage(e.ctx, s, part("run_2", tok1)); ack.Code != string(apperr.CodeUnauthorized) || called != 1 {
		t.Fatalf("another run's ID: %+v (%d calls)", ack, called)
	}
	if ack := e.svc.hub.attachmentStage(e.ctx, s, part("run_1", "spaceman_rn_nope")); ack.Code != string(apperr.CodeUnauthorized) || called != 1 {
		t.Fatalf("bad token: %+v (%d calls)", ack, called)
	}
	// The run belongs to another node than the session.
	other := &session{nodeID: "nod_2", seq: 1, minor: proto.MinorAttachmentUpload, log: slog.New(slog.DiscardHandler)}
	if ack := e.svc.hub.attachmentStage(e.ctx, other, part("run_1", tok1)); ack.Code != string(apperr.CodeForbidden) || called != 1 {
		t.Fatalf("another node: %+v (%d calls)", ack, called)
	}
}
