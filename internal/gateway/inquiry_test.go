package gateway

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// SM-INQ-004: no MCP grant reaches an inquiry run, neither one for every role nor one for its role's name.
func TestInquiryRunsHaveNoGrants(t *testing.T) {
	f := newFx(t)
	u := newUpstream(t)
	s := f.server(Input{Slug: "up", URL: u.srv.URL, AllowPrivate: true})
	for _, role := range []string{"*", proto.RoleInquiry} {
		_, err := f.svc.AddGrant(f.ctx, admin, s.ID, "spc_a", role, nil)
		must(t, err)
	}
	p := principal("run_i", "spc_a", proto.RoleInquiry)
	m, err := f.svc.ForManifest(f.ctx, "spc_a", p.Role, p.Kind)
	must(t, err)
	if len(m) != 1 || len(f.svc.Catalog(f.ctx, p)) == 0 {
		t.Fatalf("a worker of the role has %+v: the test proves nothing", m)
	}
	p.Kind = proto.KindInquiry
	m, err = f.svc.ForManifest(f.ctx, "spc_a", p.Role, p.Kind)
	must(t, err)
	if len(m) != 0 {
		t.Errorf("granted %+v", m)
	}
	if got := f.svc.Catalog(f.ctx, p); len(got) != 0 {
		t.Errorf("catalog %+v", got)
	}
	if _, err := f.svc.Call(f.ctx, p, "up__echo", []byte(`{"text":"x"}`)); apperr.CodeOf(err) != apperr.CodeForbidden && apperr.CodeOf(err) != apperr.CodeNotFound {
		t.Errorf("a call: %v", err)
	}
}
