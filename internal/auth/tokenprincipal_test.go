package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
)

// TokenPrincipal (ADR-0134) is the principal AuthenticateAPIToken gives, and fails once the token is revoked or expired or its
// user is disabled. It never acts for an internal token.
func TestTokenPrincipal(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	op := f.bootstrap()
	p := &Principal{User: op}
	sys := audit.Actor{Type: audit.ActorUser, ID: op.ID}
	issue := func(p *Principal) (string, string) {
		t.Helper()
		tok, raw, err := f.svc.CreateAPIToken(f.ctx, p, "ci", grants(authz.RoleAdmin), 30*24*time.Hour, false)
		must(t, err)
		return tok.ID, raw
	}
	refused := func(why, id string) {
		t.Helper()
		if _, err := f.svc.TokenPrincipal(f.ctx, id); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("%s: %v", why, err)
		}
	}
	id, raw := issue(p)
	got, err := f.svc.TokenPrincipal(f.ctx, id)
	must(t, err)
	want, err := f.svc.AuthenticateAPIToken(f.ctx, raw, "")
	must(t, err)
	if got.TokenID != id || got.Method != want.Method || got.User.ID != want.User.ID || !got.ExpiresAt.Equal(want.ExpiresAt) || !f.allowed(got, authz.Global, authz.UserWrite) {
		t.Fatalf("principal %+v, want %+v", got, want)
	}
	refused("unknown", "atk_unknown")
	internal, err := f.svc.CreateInternalToken(f.ctx, p, spacemanMCP("x", grants(authz.RoleAdmin), 0, true))
	must(t, err)
	refused("internal", internal.ID)
	_, err = f.svc.RevokeAPIToken(f.ctx, sys, id)
	must(t, err)
	refused("revoked", id)

	second, err := f.svc.Create(f.ctx, sys, CreateInput{Email: "second@example.com", DisplayName: "Second", Grants: grants(authz.RoleAdmin)})
	must(t, err)
	disabled, _ := issue(&Principal{User: second})
	_, err = f.svc.SetEnabled(f.ctx, sys, second.ID, false)
	must(t, err)
	refused("disabled user", disabled)
	expired, _ := issue(p)
	f.clk.Advance(30 * 24 * time.Hour)
	refused("expired", expired)
}
