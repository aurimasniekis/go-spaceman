package fleet

import (
	"context"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// stagePartTimeout bounds one attachment.stage part on central, the last part's write into the blob store included.
const stagePartTimeout = 2 * time.Minute

// attachmentStageMessage takes one part of a file a run uploads (ADR-0109). Parts share the node's tool-call slots, so
// a node can't hold more of central's goroutines through uploads than through tool calls.
func (h *Hub) attachmentStageMessage(ctx context.Context, s *session, env proto.Envelope) error {
	if s.minor < proto.MinorAttachmentUpload {
		return apperr.New(apperr.CodeInvalid, "%s needs protocol minor %d", proto.TypeAttachmentStage, proto.MinorAttachmentUpload)
	}
	var st proto.AttachmentStage
	if err := env.Decode(&st); err != nil {
		return err
	}
	select {
	case s.tools <- struct{}{}:
		h.spawn(func() {
			defer func() { <-s.tools }()
			_ = s.send(proto.TypeAttachmentStageAck, h.svc.now(), h.attachmentStage(ctx, s, st))
		})
	default:
		_ = s.send(proto.TypeAttachmentStageAck, h.svc.now(), proto.AttachmentStageAck{StageID: st.StageID,
			Error: "too many concurrent tool calls from this node; retry", Code: string(apperr.CodeRateLimited)})
	}
	return nil
}

// attachmentStage authenticates the part's run itself, as toolCall does (the node's word is not enough), and hands the
// part to the Stage hook.
func (h *Hub) attachmentStage(ctx context.Context, s *session, st proto.AttachmentStage) proto.AttachmentStageAck {
	ctx, cancel := context.WithTimeout(ctx, stagePartTimeout)
	defer cancel()
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	fail := func(code apperr.Code, msg string) proto.AttachmentStageAck {
		return proto.AttachmentStageAck{StageID: st.StageID, Error: msg, Code: string(code)}
	}
	p, err := h.svc.AuthenticateRun(ctx, st.RunToken)
	if err != nil || p.RunID != st.RunID {
		return fail(apperr.CodeUnauthorized, "the run credential is not valid (the run ended or was relaunched)")
	}
	if r, err := h.svc.s.R().GetRun(ctx, p.RunID); err != nil || r.NodeID != s.nodeID {
		return fail(apperr.CodeForbidden, "the run is not assigned to this node")
	}
	if h.Stage == nil {
		return fail(apperr.CodeUnavailable, "uploads are not available")
	}
	return h.Stage(ctx, p, st)
}
