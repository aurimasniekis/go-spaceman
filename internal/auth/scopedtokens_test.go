package auth

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
)

var intakePerms = []string{"inbox:write", "inbox:read_own", "queue:read_own"}

// Scoped token grants (ADR-0117): a grant may be narrowed to some permissions of its role, and the token then holds
// only those; unknown or over-broad lists are refused; grants without a list are whole roles as before.
func TestScopedAPITokens(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	admin := f.bootstrap()
	sys := audit.Actor{Type: audit.ActorUser, ID: admin.ID}
	op, err := f.svc.Create(f.ctx, sys, CreateInput{Email: "olga@example.com", DisplayName: "Olga",
		Grants: []GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}}})
	must(t, err)
	p := &Principal{User: op}
	const day = 24 * time.Hour

	tok, raw, err := f.svc.CreateScopedAPIToken(f.ctx, p, "intake", []TokenGrantInput{{Role: authz.RoleOperator, Domain: authz.Global, Permissions: intakePerms}}, 30*day, false)
	must(t, err)
	if len(tok.Grants) != 1 || !slices.Equal(tok.Grants[0].Permissions, []string{"inbox:read_own", "inbox:write", "queue:read_own"}) ||
		tok.Grants[0].Role != authz.RoleOperator || tok.Grants[0].Domain != authz.Global {
		t.Fatalf("grants %+v, want operator in * narrowed to the sorted list", tok.Grants)
	}
	tp, err := f.svc.AuthenticateAPIToken(f.ctx, raw, "")
	must(t, err)
	for _, c := range []struct {
		perm authz.Permission
		want bool
	}{
		{authz.InboxWrite, true}, {authz.InboxReadOwn, true}, {authz.QueueReadOwn, true},
		{authz.InboxRead, false}, {authz.QueueRead, false}, {authz.QueueWrite, false}, {authz.RunControl, false},
		{authz.MessageWrite, false}, {authz.SpaceRead, false}, {authz.SpaceWrite, false}, {authz.AttachmentWrite, false},
	} {
		if got := f.allowed(tp, spaceX, c.perm); got != c.want {
			t.Errorf("narrowed token: %s = %v, want %v", c.perm, got, c.want)
		}
	}
	listed, err := f.svc.ListUserAPITokens(f.ctx, op.ID)
	must(t, err)
	if len(listed) != 1 || !slices.Equal(listed[0].Grants[0].Permissions, tok.Grants[0].Permissions) {
		t.Fatalf("listed %+v", listed)
	}

	// A whole-role grant is unchanged (no permission list, every permission of the role).
	whole, wholeRaw, err := f.svc.CreateScopedAPIToken(f.ctx, p, "whole", []TokenGrantInput{{Role: authz.RoleOperator, Domain: spaceX}}, 30*day, false)
	must(t, err)
	if whole.Grants[0].Permissions != nil {
		t.Fatalf("whole-role grant carries %v", whole.Grants[0].Permissions)
	}
	wp, err := f.svc.AuthenticateAPIToken(f.ctx, wholeRaw, "")
	must(t, err)
	if !f.allowed(wp, spaceX, authz.InboxRead) || !f.allowed(wp, spaceX, authz.QueueWrite) || !f.allowed(wp, spaceX, authz.RunControl) {
		t.Fatal("whole-role token lost permissions")
	}

	// Refused lists (fail closed).
	for name, g := range map[string]TokenGrantInput{
		"unknown permission":       {Role: authz.RoleOperator, Domain: authz.Global, Permissions: []string{"inbox:write", "inbox:delete"}},
		"not held by the role":     {Role: authz.RoleViewer, Domain: authz.Global, Permissions: []string{"inbox:write"}},
		"operator lacks takeover":  {Role: authz.RoleOperator, Domain: spaceX, Permissions: []string{"terminal:takeover"}},
		"empty list":               {Role: authz.RoleOperator, Domain: authz.Global, Permissions: []string{}},
		"wildcard":                 {Role: authz.RoleOperator, Domain: authz.Global, Permissions: []string{"*"}},
		"global-only in a space":   {Role: authz.RoleViewer, Domain: spaceX, Permissions: []string{"node:read"}},
		"unknown role with a list": {Role: "root", Domain: authz.Global, Permissions: []string{"inbox:write"}},
	} {
		if _, _, err := f.svc.CreateScopedAPIToken(f.ctx, p, "bad", []TokenGrantInput{g}, 30*day, false); !errors.Is(err, apperr.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Two different lists for one role and domain are ambiguous; identical entries merge.
	if _, _, err := f.svc.CreateScopedAPIToken(f.ctx, p, "dup", []TokenGrantInput{
		{Role: authz.RoleOperator, Domain: spaceX, Permissions: []string{"inbox:write"}},
		{Role: authz.RoleOperator, Domain: spaceX},
	}, 30*day, false); !errors.Is(err, apperr.ErrInvalid) {
		t.Errorf("conflicting duplicates: %v", err)
	}
	merged, _, err := f.svc.CreateScopedAPIToken(f.ctx, p, "same", []TokenGrantInput{
		{Role: authz.RoleOperator, Domain: spaceX, Permissions: []string{"inbox:write", "inbox:write"}},
		{Role: authz.RoleOperator, Domain: spaceX, Permissions: []string{"inbox:write"}},
	}, 30*day, false)
	must(t, err)
	if len(merged.Grants) != 1 {
		t.Fatalf("identical entries not merged: %+v", merged.Grants)
	}
	rows, err := f.s.R().ListRoleGrantsBySubject(f.ctx, TokenSubject(merged.ID))
	must(t, err)
	if len(rows) != 1 || rows[0].Permissions != "inbox:write" {
		t.Fatalf("stored %+v", rows)
	}

	// Coverage (ADR-0019): a narrowed grant is covered when the creator holds every listed permission there.
	vera, err := f.svc.Create(f.ctx, sys, CreateInput{Email: "vera@example.com", DisplayName: "Vera",
		Grants: []GrantInput{{Role: authz.RoleViewer, Domain: authz.Global}, {Role: authz.RoleOperator, Domain: spaceX}}})
	must(t, err)
	vp := &Principal{User: vera}
	if _, _, err := f.svc.CreateScopedAPIToken(f.ctx, vp, "esc", []TokenGrantInput{{Role: authz.RoleOperator, Domain: authz.Global, Permissions: []string{"inbox:write"}}}, 30*day, false); !errors.Is(err, apperr.ErrInvalid) {
		t.Errorf("inbox:write in * from a viewer in *: %v", err)
	}
	if _, _, err := f.svc.CreateScopedAPIToken(f.ctx, vp, "own", []TokenGrantInput{{Role: authz.RoleOperator, Domain: spaceX, Permissions: []string{"inbox:write", "inbox:read_own"}}}, 30*day, false); err != nil {
		t.Errorf("within the creator's space grant: %v", err)
	}
	if _, _, err := f.svc.CreateScopedAPIToken(f.ctx, vp, "read", []TokenGrantInput{{Role: authz.RoleViewer, Domain: authz.Global, Permissions: []string{"inbox:read_own"}}}, 30*day, false); err != nil {
		t.Errorf("viewer permission in *: %v", err)
	}
}

// A token can never mint a token broader than itself (ADR-0019, ADR-0117): every grant is checked against the issuing
// token's own grants too, not only its user's. Before this check a narrowed (or any) token could mint a token with
// its user's full grants.
// The issuing token's grants are read inside the minting transaction, not taken from the request's authentication: a
// token revoked after its request authenticated (its grant rows gone) mints nothing, although its user still could.
func TestStaleIssuerTokenCannotMint(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	admin := f.bootstrap()
	sys := audit.Actor{Type: audit.ActorUser, ID: admin.ID}
	op, err := f.svc.Create(f.ctx, sys, CreateInput{Email: "olga@example.com", DisplayName: "Olga",
		Grants: []GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}}})
	must(t, err)
	_, raw, err := f.svc.CreateScopedAPIToken(f.ctx, &Principal{User: op}, "intake", []TokenGrantInput{{Role: authz.RoleOperator, Domain: authz.Global, Permissions: intakePerms}}, 24*time.Hour, false)
	must(t, err)
	tp, err := f.svc.AuthenticateAPIToken(f.ctx, raw, "")
	must(t, err)
	want := []TokenGrantInput{{Role: authz.RoleOperator, Domain: spaceX, Permissions: []string{"inbox:write"}}}
	if _, _, err := f.svc.CreateScopedAPIToken(f.ctx, tp, "child", want, 24*time.Hour, false); err != nil {
		t.Fatalf("live token: %v", err)
	}
	_, err = f.svc.RevokeAPIToken(f.ctx, sys, tp.TokenID)
	must(t, err)
	if _, _, err := f.svc.CreateScopedAPIToken(f.ctx, tp, "late", want, 24*time.Hour, false); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("revoked token minted: %v", err)
	}
}

func TestTokenCannotMintBroaderToken(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	admin := f.bootstrap()
	sys := audit.Actor{Type: audit.ActorUser, ID: admin.ID}
	op, err := f.svc.Create(f.ctx, sys, CreateInput{Email: "olga@example.com", DisplayName: "Olga",
		Grants: []GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}}})
	must(t, err)
	const day = 24 * time.Hour
	issue := func(name string, gs []TokenGrantInput) *Principal {
		t.Helper()
		_, raw, err := f.svc.CreateScopedAPIToken(f.ctx, &Principal{User: op}, name, gs, 30*day, false)
		must(t, err)
		tp, err := f.svc.AuthenticateAPIToken(f.ctx, raw, "")
		must(t, err)
		return tp
	}
	narrow := issue("intake", []TokenGrantInput{{Role: authz.RoleOperator, Domain: authz.Global, Permissions: intakePerms}})
	viewer := issue("viewer", []TokenGrantInput{{Role: authz.RoleViewer, Domain: spaceX}})

	for name, c := range map[string]struct {
		p  *Principal
		gs []TokenGrantInput
	}{
		"narrowed token, whole operator":   {narrow, []TokenGrantInput{{Role: authz.RoleOperator, Domain: authz.Global}}},
		"narrowed token, whole viewer":     {narrow, []TokenGrantInput{{Role: authz.RoleViewer, Domain: spaceX}}},
		"narrowed token, extra permission": {narrow, []TokenGrantInput{{Role: authz.RoleOperator, Domain: spaceX, Permissions: []string{"queue:write"}}}},
		"narrowed token, inbox:read":       {narrow, []TokenGrantInput{{Role: authz.RoleViewer, Domain: spaceX, Permissions: []string{"inbox:read"}}}},
		"viewer token, operator":           {viewer, []TokenGrantInput{{Role: authz.RoleOperator, Domain: spaceX}}},
		"viewer token, other space":        {viewer, []TokenGrantInput{{Role: authz.RoleViewer, Domain: authz.Global}}},
		"viewer token, narrowed write":     {viewer, []TokenGrantInput{{Role: authz.RoleOperator, Domain: spaceX, Permissions: []string{"inbox:write"}}}},
	} {
		_, _, err := f.svc.CreateScopedAPIToken(f.ctx, c.p, "child", c.gs, 30*day, false)
		if !errors.Is(err, apperr.ErrInvalid) || !strings.Contains(err.Error(), "token you are using") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The same through the role-only entry point (CreateAPIToken), which every caller used before.
	if _, _, err := f.svc.CreateAPIToken(f.ctx, viewer, "child", []GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}}, 30*day, false); !errors.Is(err, apperr.ErrInvalid) {
		t.Errorf("viewer token minted its user's operator grant: %v", err)
	}
	// Within the issuing token's grants it still works.
	child, _, err := f.svc.CreateScopedAPIToken(f.ctx, narrow, "child", []TokenGrantInput{{Role: authz.RoleOperator, Domain: spaceX, Permissions: []string{"inbox:write"}}}, 30*day, false)
	must(t, err)
	if child.ParentTokenID != narrow.TokenID {
		t.Fatalf("parent %q", child.ParentTokenID)
	}
	if _, _, err := f.svc.CreateScopedAPIToken(f.ctx, viewer, "child", []TokenGrantInput{{Role: authz.RoleViewer, Domain: spaceX}}, 30*day, false); err != nil {
		t.Fatalf("viewer token, same grant: %v", err)
	}

	// The user's grants are read when the token is created, not when the request was authenticated.
	_, err = f.svc.SetGrants(f.ctx, sys, op.ID, []GrantInput{{Role: authz.RoleViewer, Domain: authz.Global}})
	must(t, err)
	stale := &Principal{User: op} // still carries operator in *
	if _, _, err := f.svc.CreateScopedAPIToken(f.ctx, stale, "late", []TokenGrantInput{{Role: authz.RoleOperator, Domain: spaceX}}, 30*day, false); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("grant the user lost was issued: %v", err)
	}
}
