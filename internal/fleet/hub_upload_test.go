package fleet

import (
	"context"
	"log/slog"
	"strings"
	"testing"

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
