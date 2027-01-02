package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

const spaceY = "spc_00000000000000000000000002"

// connect stores an MCP connection (ADR-0135) and returns its ID.
func (f *fx) connect(p *Principal, in MCPConnectionInput) (string, error) {
	if in.TTL == 0 {
		in.TTL = time.Hour
	}
	err := f.s.W().Tx(context.Background(), func(tx *store.Tx) error { return f.svc.CreateMCPConnectionTx(f.ctx, tx, p, in) })
	return in.ID, err
}

func viewerIn(domains ...string) []TokenGrantInput {
	out := make([]TokenGrantInput, len(domains))
	for i, d := range domains {
		out[i] = TokenGrantInput{Role: authz.RoleViewer, Domain: d}
	}
	return out
}

// A connection is viewer or operator in named spaces, never administrator or everywhere, and never more than its user
// has; only a person signed in to the web UI makes one (ADR-0135).
func TestMCPConnectionRefusals(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	admin := f.bootstrap()
	sys := audit.Actor{Type: audit.ActorUser, ID: admin.ID}
	viewer, err := f.svc.Create(f.ctx, sys, CreateInput{Email: "vera@example.com", DisplayName: "Vera", Grants: []GrantInput{{Role: authz.RoleViewer, Domain: spaceX}}})
	must(t, err)
	web := &Principal{User: viewer, SessionID: "ses_1"}
	good := MCPConnectionInput{ID: ids.New(ids.APIToken), ClientID: "client", Name: "App", Grants: viewerIn(spaceX)}
	change := func(mod func(*MCPConnectionInput)) MCPConnectionInput {
		in := good
		mod(&in)
		return in
	}

	for name, g := range map[string][]TokenGrantInput{
		"no grant":       nil,
		"administrator":  {{Role: authz.RoleAdmin, Domain: spaceX}},
		"every space":    {{Role: authz.RoleViewer, Domain: authz.Global}},
		"unknown role":   {{Role: "root", Domain: spaceX}},
		"more than held": {{Role: authz.RoleOperator, Domain: spaceX}},
		"another space":  viewerIn(spaceY),
	} {
		if _, err := f.connect(web, change(func(in *MCPConnectionInput) { in.Grants = g })); !errors.Is(err, apperr.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, in := range map[string]MCPConnectionInput{
		"no ID":     change(func(in *MCPConnectionInput) { in.ID = "" }),
		"no client": change(func(in *MCPConnectionInput) { in.ClientID = "" }),
	} {
		if _, err := f.connect(web, in); !errors.Is(err, apperr.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, p := range map[string]*Principal{
		"nobody":            nil,
		"no session":        {User: viewer},
		"an API token":      {User: viewer, SessionID: "atk_1", TokenID: "atk_1"},
		"the MCP endpoint":  {User: viewer, SessionID: "ses_1", MCPEndpoint: true},
		"a limited session": {User: viewer, SessionID: "ses_1", Limited: true},
	} {
		if _, err := f.connect(p, good); !errors.Is(err, apperr.ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, write, err := ValidMCPConnectionGrants(viewerIn(spaceX)); err != nil || write {
		t.Errorf("viewer: write %v, %v", write, err)
	}
	if _, write, err := ValidMCPConnectionGrants([]TokenGrantInput{{Role: authz.RoleOperator, Domain: spaceX}}); err != nil || !write {
		t.Errorf("operator: write %v, %v", write, err)
	}
	if l, err := f.svc.ListMCPConnections(f.ctx, viewer.ID); err != nil || len(l) != 0 {
		t.Fatalf("refused connections were stored: %v %v", l, err)
	}
}

// A connection's row is a principal only for the MCP endpoint, only while it is usable, and is listed only then; an API
// token's row is never one (ADR-0135).
func TestMCPConnectionPrincipal(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	admin := f.bootstrap()
	sys := audit.Actor{Type: audit.ActorUser, ID: admin.ID}
	user, err := f.svc.Create(f.ctx, sys, CreateInput{Email: "olga@example.com", DisplayName: "Olga", Grants: []GrantInput{{Role: authz.RoleOperator, Domain: spaceX}}})
	must(t, err)
	web := &Principal{User: user, SessionID: "ses_1"}
	connect := func(ttl time.Duration) string {
		t.Helper()
		id, err := f.connect(web, MCPConnectionInput{ID: ids.New(ids.APIToken), ClientID: "client", Name: "App", Grants: viewerIn(spaceX), TTL: ttl})
		must(t, err)
		return id
	}
	refused := func(why, id string) {
		t.Helper()
		if _, err := f.svc.MCPConnectionPrincipal(f.ctx, id, ""); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("%s: %v", why, err)
		}
	}
	listed := func(want int) {
		t.Helper()
		l, err := f.svc.ListMCPConnections(f.ctx, user.ID)
		must(t, err)
		if len(l) != want {
			t.Errorf("%d connections, want %d", len(l), want)
		}
	}

	id := connect(time.Hour)
	p, err := f.svc.MCPConnectionPrincipal(f.ctx, id, "192.0.2.1")
	must(t, err)
	if p.TokenID != id || p.MCPClientID != "client" || p.User.ID != user.ID || !f.allowed(p, spaceX, authz.SpaceRead) || f.allowed(p, spaceX, authz.QueueWrite) {
		t.Fatalf("principal %+v", p)
	}
	if _, err := f.svc.TokenPrincipal(f.ctx, id); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("as an API token: %v", err)
	}
	if own, err := f.svc.ListUserAPITokens(f.ctx, user.ID); err != nil || len(own) != 0 {
		t.Errorf("among the API tokens: %v %v", own, err)
	}
	listed(1)
	if l, err := f.svc.ListMCPConnections(f.ctx, admin.ID); err != nil || len(l) != 0 {
		t.Errorf("another user's list: %v %v", l, err)
	}

	api, _, err := f.svc.CreateAPIToken(f.ctx, &Principal{User: user}, "ci", []GrantInput{{Role: authz.RoleViewer, Domain: spaceX}}, 24*time.Hour, false)
	must(t, err)
	refused("an API token's row", api.ID)
	refused("unknown", "atk_unknown")

	_, err = f.svc.SetEnabled(f.ctx, sys, user.ID, false)
	must(t, err)
	refused("a disabled user", id)
	_, err = f.svc.SetEnabled(f.ctx, sys, user.ID, true)
	must(t, err)
	_, err = f.svc.RevokeAPIToken(f.ctx, sys, id)
	must(t, err)
	refused("revoked", id)
	listed(0)
	expired := connect(time.Hour)
	f.clk.Advance(time.Hour)
	refused("expired", expired)
	listed(0)
}

// A connection ends when the last space it was given is purged, and not before (ADR-0135).
func TestMCPConnectionEndsWithItsLastSpace(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	admin := f.bootstrap()
	id, err := f.connect(&Principal{User: admin, SessionID: "ses_1"},
		MCPConnectionInput{ID: ids.New(ids.APIToken), ClientID: "client", Name: "App", Grants: viewerIn(spaceX, spaceY)})
	must(t, err)
	purge := func(space string) {
		t.Helper()
		must(t, f.s.W().Tx(f.ctx, func(tx *store.Tx) error { return f.svc.RemoveDomainGrants(f.ctx, tx, space) }))
	}
	purge(spaceX)
	if _, err := f.svc.MCPConnectionPrincipal(f.ctx, id, ""); err != nil {
		t.Fatalf("with one space left: %v", err)
	}
	purge(spaceY)
	if _, err := f.svc.MCPConnectionPrincipal(f.ctx, id, ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("without any space: %v", err)
	}
}
