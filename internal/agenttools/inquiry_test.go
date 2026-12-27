package agenttools

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

type anyArgs struct{}

func okTool(context.Context, *fleet.RunPrincipal, anyArgs) (any, error) { return "ran", nil }

type refusingGate struct{ calls int }

func (g *refusingGate) Gate(context.Context, *fleet.RunPrincipal, string, string, json.RawMessage) (func(error), error) {
	g.calls++
	return nil, apperr.New(apperr.CodeForbidden, "gated")
}

// SM-INQ-004: an inquiry run may use the six tools and nothing else, however a tool was registered; the upstream gateway is
// neither asked for its catalog nor called.
func TestInquiryRunsUseOnlyTheirTools(t *testing.T) {
	f := newFx(t)
	up, gate := &fakeUpstream{}, &refusingGate{}
	d := f.d
	d.Upstream, d.Gate = up, gate
	r := New(d)
	inq := &fleet.RunPrincipal{Kind: KindInquiry, Role: proto.RoleInquiry, RunID: "run_i", SpaceID: "spc_a", InstanceID: "ins_i"}
	names := func() (out []string) {
		t.Helper()
		raw, err := r.Dispatch(f.ctx, inq, proto.ToolCatalog, nil)
		must(t, err)
		var l []proto.AgentTool
		must(t, json.Unmarshal(raw, &l))
		for _, x := range l {
			if !x.Inquiry {
				t.Errorf("%s isn't marked as an inquiry's", x.Name)
			}
			out = append(out, x.Name)
		}
		return out
	}
	reads := []string{"repo_list", "repo_read", "repo_search"}
	if got := names(); !slices.Equal(got, reads) {
		t.Fatalf("catalog %v, want %v", got, reads)
	}
	for _, name := range reads {
		if _, err := r.Dispatch(f.ctx, inq, name, json.RawMessage(`{"repository":"app"}`)); apperr.CodeOf(err) != apperr.CodeUnavailable {
			t.Errorf("%s: %v; central itself reads nothing", name, err)
		}
	}
	if want := []string{"inquiry_answer", "inquiry_decline", "inquiry_get", "repo_list", "repo_read", "repo_search"}; !slices.Equal(proto.InquiryTools(), want) {
		t.Fatalf("the fixed list is %v, want %v (a change to ADR-0130)", proto.InquiryTools(), want)
	}
	if len(r.Names()) < 20 {
		t.Fatalf("only %d tools registered", len(r.Names()))
	}
	for _, name := range append(slices.DeleteFunc(r.Names(), proto.InquiryToolAllowed), "up__echo", "nope", "", "inquiry_get__x", "spaceman_inquiry_get") {
		if _, err := r.Dispatch(f.ctx, inq, name, nil); apperr.CodeOf(err) != apperr.CodeForbidden {
			t.Errorf("%q: %v, want forbidden", name, err)
		}
	}
	// One of the six that isn't registered yet is unknown, and is not looked for upstream.
	if _, err := r.Dispatch(f.ctx, inq, "inquiry_get", nil); apperr.CodeOf(err) != apperr.CodeNotFound {
		t.Errorf("inquiry_get: %v, want not found", err)
	}

	// A tool registered for every kind there is, by a mistake that got past Add, is refused by its name all the same.
	Add(r, "spaceman_new_tool", "x", allKinds, true, okTool)
	nt := r.tools["spaceman_new_tool"]
	nt.kinds = append(slices.Clone(allKinds), KindInquiry)
	r.tools["spaceman_new_tool"] = nt
	if _, err := r.Dispatch(f.ctx, inq, "spaceman_new_tool", nil); apperr.CodeOf(err) != apperr.CodeForbidden {
		t.Errorf("a tool outside the list: %v, want forbidden", err)
	}
	if got := names(); !slices.Equal(got, reads) || len(r.Catalog(KindInquiry)) != len(reads) {
		t.Errorf("catalog %v", got)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Add took a tool outside the list for inquiry runs")
			}
		}()
		Add(r, "spaceman_other_tool", "x", []string{KindInquiry}, true, okTool)
	}()

	// The six work once registered, for this kind only, and no approval policy sees their arguments.
	for _, name := range proto.InquiryTools() {
		Add(r, name, "x", []string{KindInquiry}, true, okTool)
		if _, err := r.Dispatch(f.ctx, inq, name, nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for _, p := range []*fleet.RunPrincipal{f.ctrl, f.wrk, f.diag} {
			if _, err := r.Dispatch(f.ctx, p, name, nil); apperr.CodeOf(err) != apperr.CodeForbidden {
				t.Errorf("%s by a %s run: %v, want forbidden", name, p.Kind, err)
			}
		}
	}
	if got := names(); !slices.Equal(got, proto.InquiryTools()) {
		t.Errorf("catalog %v", got)
	}
	if gate.calls != 0 || len(up.calls) != 0 {
		t.Errorf("%d approval checks and upstream calls %v, want none", gate.calls, up.calls)
	}
	// Uploads reach central on a message of their own.
	for _, p := range []*fleet.RunPrincipal{inq, f.wrk} {
		ack := r.Stage(f.ctx, p, proto.AttachmentStage{StageID: "stage_inq01", RunID: "run_i", RunToken: "tok", Size: 2, Data: []byte("x")})
		if p == inq && ack.Code != string(apperr.CodeForbidden) || p == f.wrk && ack.Error != "" {
			t.Errorf("an upload by a %s run: %+v", p.Kind, ack)
		}
	}
}
