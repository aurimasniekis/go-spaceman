package fleet

import (
	"context"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

const inquiryCallTimeout = 10 * time.Second

// inquiryCallMessage answers a node that reads for an inquiry run (ADR-0130). The calls share the node's tool-call slots.
func (h *Hub) inquiryCallMessage(ctx context.Context, s *session, env proto.Envelope) error {
	if s.minor < proto.MinorInquiry {
		return apperr.New(apperr.CodeInvalid, "inquiry.call needs protocol minor %d", proto.MinorInquiry)
	}
	var call proto.InquiryCall
	if err := env.Decode(&call); err != nil {
		return err
	}
	select {
	case s.tools <- struct{}{}:
		h.spawn(func() {
			defer func() { <-s.tools }()
			_ = s.send(proto.TypeInquiryReply, h.svc.now(), h.inquiryCall(ctx, s, call))
		})
	default:
		_ = s.send(proto.TypeInquiryReply, h.svc.now(), proto.InquiryReply{CallID: call.CallID,
			Error: "too many concurrent tool calls from this node; retry", Code: string(apperr.CodeRateLimited)})
	}
	return nil
}

// inquiryCall authenticates the run itself, as toolCall does, and answers only for a run of kind inquiry on its own node.
func (h *Hub) inquiryCall(ctx context.Context, s *session, call proto.InquiryCall) proto.InquiryReply {
	ctx, cancel := context.WithTimeout(ctx, inquiryCallTimeout)
	defer cancel()
	fail := func(code apperr.Code, msg string) proto.InquiryReply {
		return proto.InquiryReply{CallID: call.CallID, Error: msg, Code: string(code)}
	}
	p, err := h.svc.AuthenticateRun(ctx, call.RunToken)
	if err != nil || p.RunID != call.RunID {
		return fail(apperr.CodeUnauthorized, "the run credential is not valid (the run ended or was relaunched)")
	}
	if r, err := h.svc.s.R().GetRun(ctx, p.RunID); err != nil || r.NodeID != s.nodeID {
		return fail(apperr.CodeForbidden, "the run is not assigned to this node")
	}
	if p.Kind != proto.KindInquiry {
		return fail(apperr.CodeForbidden, "only inquiry runs read this way")
	}
	if h.InquiryCall == nil {
		return fail(apperr.CodeUnavailable, "inquiries are not available")
	}
	out, err := h.InquiryCall(ctx, p.RunID, call)
	for i := range out.Sources {
		if err != nil || h.RepoKey == nil {
			break
		}
		out.Sources[i].Repository.SSHKey, err = h.RepoKey(ctx, p.SpaceID, out.Sources[i].Repository.ID)
	}
	if err != nil {
		if code := apperr.CodeOf(err); code != "" {
			return fail(code, err.Error())
		}
		s.log.Warn("inquiry call", slog.String(obs.FieldRunID, p.RunID), slog.String("op", call.Op), obs.Err(err))
		return fail(apperr.CodeUnavailable, "SpaceMan could not answer; try again")
	}
	out.CallID = call.CallID
	return out
}
