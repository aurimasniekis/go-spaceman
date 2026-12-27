package fleet

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// SM-INQ-012: the hub authenticates every inquiry call itself and answers only for an inquiry run on its own node; the
// repository's key is added for the fetch alone, and an internal error is not told.
func TestInquiryCallChecksTheRun(t *testing.T) {
	e := ulEnv(t)
	for _, id := range []string{"run_1", "run_2", "run_3"} {
		e.runOn(id, "spc_a", "acc_1", "")
	}
	e.exec(`UPDATE runs SET kind = 'inquiry', role = 'inquiry' WHERE id IN ('run_1', 'run_2')`)
	token := func(run string) string {
		t.Helper()
		tok, err := e.svc.runToken(e.ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	h := e.svc.hub
	s := &session{nodeID: "nod_1", seq: 1, log: slog.New(slog.DiscardHandler)}
	other := &session{nodeID: "nod_2", seq: 1, log: slog.New(slog.DiscardHandler)}
	call := func(run, tok string) proto.InquiryCall {
		return proto.InquiryCall{CallID: "c1", RunID: run, RunToken: tok, Op: proto.InquirySources}
	}
	if r := h.inquiryCall(e.ctx, s, call("run_1", token("run_1"))); r.Code != string(apperr.CodeUnavailable) || r.CallID != "c1" {
		t.Fatalf("without a hook: %+v", r)
	}
	for minor, refused := range map[int]bool{proto.MinorInquiry - 1: true, proto.MinorInquiry: false} {
		// An empty message: a session of minor 22 gets as far as reading it.
		err := h.inquiryCallMessage(e.ctx, &session{nodeID: "nod_1", minor: minor, log: s.log}, proto.Envelope{Type: proto.TypeInquiryCall})
		if err == nil || strings.Contains(err.Error(), "protocol minor") != refused {
			t.Errorf("a node of minor %d: %v", minor, err)
		}
	}
	calls := 0
	var fail error
	h.InquiryCall = func(_ context.Context, run string, _ proto.InquiryCall) (proto.InquiryReply, error) {
		calls++
		return proto.InquiryReply{Sources: []proto.InquirySource{{Repository: proto.RepoSource{ID: "rep_1", Name: run}}}}, fail
	}
	h.RepoKey = func(_ context.Context, spaceID, repoID string) (string, error) {
		return "key of " + spaceID + repoID, nil
	}
	if r := h.inquiryCall(e.ctx, s, call("run_1", token("run_1"))); r.Error != "" || r.CallID != "c1" || r.Sources[0].Repository.SSHKey != "key of spc_arep_1" || r.Sources[0].Repository.Name != "run_1" {
		t.Fatalf("own run: %+v", r)
	}
	for name, r := range map[string]proto.InquiryReply{
		"another run's token": h.inquiryCall(e.ctx, s, call("run_2", token("run_1"))),
		"no token":            h.inquiryCall(e.ctx, s, call("run_1", "")),
		"a worker":            h.inquiryCall(e.ctx, s, call("run_3", token("run_3"))),
		"another node":        h.inquiryCall(e.ctx, other, call("run_1", token("run_1"))),
	} {
		if r.Code != string(apperr.CodeForbidden) && r.Code != string(apperr.CodeUnauthorized) || r.Sources != nil {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if calls != 1 {
		t.Errorf("%d calls got through", calls)
	}
	fail = errors.New("disk path x")
	if r := h.inquiryCall(e.ctx, s, call("run_1", token("run_1"))); r.Error == "" || strings.Contains(r.Error, "disk") || r.Sources != nil {
		t.Errorf("an internal error: %+v", r)
	}
}
