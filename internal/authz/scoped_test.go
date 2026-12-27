package authz

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Every permission declared in policy.go is in the catalog scoped grants are validated against (ADR-0117): a
// permission missing from it could never be named, one listed twice or invented would be a bug.
func TestCatalogListsEveryPermission(t *testing.T) {
	t.Parallel()
	f, err := parser.ParseFile(token.NewFileSet(), "policy.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	declared := 0
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.VAR {
			continue
		}
		for _, s := range g.Specs {
			vs := s.(*ast.ValueSpec)
			for _, v := range vs.Values {
				call, ok := v.(*ast.CallExpr)
				if !ok {
					continue
				}
				if id, ok := call.Fun.(*ast.Ident); ok && (id.Name == "perm" || id.Name == "global") {
					declared++
				}
			}
		}
	}
	seen := map[string]bool{}
	for _, p := range catalog {
		if seen[p.String()] {
			t.Errorf("%s listed twice", p)
		}
		seen[p.String()] = true
		if got, ok := PermissionByName(p.String()); !ok || got != p {
			t.Errorf("PermissionByName(%s) = %v, %v", p, got, ok)
		}
	}
	if declared == 0 || len(catalog) != declared {
		t.Fatalf("policy.go declares %d permissions, the catalog lists %d", declared, len(catalog))
	}
	for _, r := range Roles[:len(Roles)-1] {
		for _, p := range Permissions(r) {
			if !seen[p.String()] {
				t.Errorf("%s holds %s, which is not in the catalog", r, p)
			}
		}
	}
}

func TestOwnReadPermissionsAreViewerPermissions(t *testing.T) {
	t.Parallel()
	for _, r := range Roles {
		if !RoleHas(r, InboxReadOwn) || !RoleHas(r, QueueReadOwn) || !RoleHas(r, InquiryReadOwn) {
			t.Errorf("%s lacks inbox:read_own, queue:read_own or inquiry:read_own", r)
		}
	}
	if InboxReadOwn.String() != "inbox:read_own" || QueueReadOwn.String() != "queue:read_own" {
		t.Errorf("names %s, %s", InboxReadOwn, QueueReadOwn)
	}
}

func TestScopePermissions(t *testing.T) {
	t.Parallel()
	got, err := ScopePermissions(RoleOperator, Global, []string{"queue:read_own", "inbox:write", "inbox:read_own", "inbox:write"})
	if err != nil || !slices.Equal(got, []string{"inbox:read_own", "inbox:write", "queue:read_own"}) {
		t.Fatalf("operator list = %v, %v (want sorted, de-duplicated)", got, err)
	}
	if got, err := ScopePermissions(RoleAdmin, spaceA, []string{"terminal:takeover"}); err != nil || !slices.Equal(got, []string{"terminal:takeover"}) {
		t.Fatalf("admin list = %v, %v", got, err)
	}
	for name, c := range map[string]struct {
		r     Role
		dom   string
		names []string
	}{
		"empty":                  {RoleOperator, Global, []string{}},
		"nil":                    {RoleOperator, Global, nil},
		"unknown":                {RoleOperator, Global, []string{"inbox:delete"}},
		"wildcard":               {RoleAdmin, Global, []string{"*:*"}},
		"bare object":            {RoleOperator, Global, []string{"inbox"}},
		"case":                   {RoleOperator, Global, []string{"Inbox:Write"}},
		"not held by viewer":     {RoleViewer, Global, []string{"inbox:read_own", "inbox:write"}},
		"not held by operator":   {RoleOperator, spaceA, []string{"terminal:takeover"}},
		"global-only in a space": {RoleAdmin, spaceA, []string{"node:write"}},
		"global-only for viewer": {RoleViewer, spaceA, []string{"node:read"}},
		"unknown role":           {"root", Global, []string{"inbox:write"}},
		"too many":               {RoleAdmin, Global, slices.Repeat([]string{"inbox:write"}, MaxScopedPermissions+1)},
		"separator in a name":    {RoleOperator, Global, []string{"inbox:write,queue:write"}},
	} {
		if got, err := ScopePermissions(c.r, c.dom, c.names); err == nil {
			t.Errorf("%s: accepted as %v", name, got)
		} else if !errors.As(err, new(*ScopeError)) {
			t.Errorf("%s: %T %v", name, err, err)
		}
	}
	// A global-only permission is fine in "*".
	if _, err := ScopePermissions(RoleViewer, Global, []string{"node:read"}); err != nil {
		t.Fatal(err)
	}
}

func scopedGrant(sub string, r Role, dom string, perms ...string) db.RoleGrant {
	return db.RoleGrant{Subject: sub, Role: string(r), Domain: dom, Source: "token", Permissions: strings.Join(perms, ",")}
}

// A narrowed grant allows exactly its listed permissions, in its domain (ADR-0117), and is not a role.
func TestScopedGrantNarrowsItsRole(t *testing.T) {
	t.Parallel()
	e := engine(t,
		scopedGrant("token:intake", RoleOperator, Global, "inbox:read_own", "inbox:write", "queue:read_own"),
		grant("user:u", RoleOperator, Global),
		scopedGrant("token:space", RoleAdmin, spaceA, "queue:write"),
		grant("token:whole", RoleOperator, spaceA),
	)
	for _, c := range []struct {
		sub, dom string
		p        Permission
		want     bool
	}{
		{"token:intake", spaceA, InboxWrite, true},
		{"token:intake", spaceB, InboxReadOwn, true},
		{"token:intake", spaceB, QueueReadOwn, true},
		{"token:intake", Global, InboxWrite, true},
		{"token:intake", spaceA, InboxRead, false},
		{"token:intake", spaceA, QueueRead, false},
		{"token:intake", spaceA, QueueWrite, false},
		{"token:intake", spaceA, SpaceRead, false},
		{"token:intake", spaceA, RunControl, false},
		{"token:intake", spaceA, MessageWrite, false},
		{"token:intake", Global, NodeRead, false},
		{"token:space", spaceA, QueueWrite, true},
		{"token:space", spaceA, QueueRead, false},
		{"token:space", spaceB, QueueWrite, false},
		{"token:space", spaceA, SecretWrite, false},
		// A whole-role grant is unchanged.
		{"token:whole", spaceA, QueueWrite, true},
		{"token:whole", spaceA, InboxRead, true},
		{"token:whole", spaceA, InboxReadOwn, true},
	} {
		if got := e.Allowed(c.sub, c.dom, c.p); got != c.want {
			t.Errorf("Allowed(%s, %s, %s) = %v, want %v", c.sub, c.dom, c.p, got, c.want)
		}
	}
	if !e.AllowedAll([]string{"token:intake", "user:u"}, spaceA, InboxWrite) || e.AllowedAll([]string{"token:intake", "user:u"}, spaceA, InboxRead) {
		t.Error("token and user together: the token's narrowing must hold")
	}
	if r := e.RolesIn("token:intake", spaceA); len(r) != 0 {
		t.Errorf("a narrowed grant counted as roles %v", r)
	}
	if e.HoldsRole([]string{"token:intake"}, spaceA, RoleViewer) || e.HoldsRole([]string{"token:space"}, spaceA, RoleViewer) {
		t.Error("a narrowed grant holds a role")
	}
	if d := e.Domains("token:intake"); !slices.Equal(d, []string{Global}) {
		t.Errorf("Domains = %v", d)
	}
}

// A stored permission list that does not validate loads as no grant at all: never wider, never the whole role.
func TestInvalidScopedRowsIgnored(t *testing.T) {
	t.Parallel()
	e := engine(t,
		scopedGrant("token:unknown", RoleOperator, spaceA, "inbox:write", "inbox:purge"),
		scopedGrant("token:notheld", RoleViewer, spaceA, "inbox:read", "inbox:write"),
		scopedGrant("token:unsorted", RoleOperator, spaceA, "queue:write", "inbox:write"),
		scopedGrant("token:globalonly", RoleAdmin, spaceA, "node:write"),
		db.RoleGrant{Subject: "token:empties", Role: "operator", Domain: spaceA, Permissions: ","},
	)
	for _, sub := range []string{"token:unknown", "token:notheld", "token:unsorted", "token:globalonly", "token:empties"} {
		for _, p := range []Permission{InboxWrite, InboxRead, QueueWrite, SpaceRead, NodeWrite} {
			for _, dom := range []string{spaceA, Global} {
				if e.Allowed(sub, dom, p) {
					t.Errorf("%s allowed %s in %s", sub, p, dom)
				}
			}
		}
	}
}

func TestCoversNarrowed(t *testing.T) {
	t.Parallel()
	g := func(r Role, dom string, perms ...string) Grant {
		return Grant{Role: r, Domain: dom, Permissions: perms}
	}
	user := []Grant{g(RoleOperator, Global)}
	narrow := []Grant{g(RoleOperator, Global, "inbox:read_own", "inbox:write", "queue:read_own")}
	spaceOnly := []Grant{g(RoleOperator, spaceA), g(RoleViewer, spaceB)}
	for _, c := range []struct {
		name   string
		holder []Grant
		want   Grant
		ok     bool
	}{
		{"requester's grant under an operator in *", user, narrow[0], true},
		{"narrowed under an admin in *", []Grant{g(RoleAdmin, Global)}, narrow[0], true},
		{"same list", narrow, narrow[0], true},
		{"subset of the list", narrow, g(RoleOperator, spaceA, "inbox:write"), true},
		{"viewer list under the narrowed operator", narrow, g(RoleViewer, spaceA, "inbox:read_own"), true},
		{"permission outside the list", narrow, g(RoleOperator, spaceA, "inbox:write", "queue:write"), false},
		{"whole role under a narrowed holder", narrow, g(RoleOperator, spaceA), false},
		{"whole viewer under a narrowed holder", narrow, g(RoleViewer, spaceA), false},
		{"space holder, other space", spaceOnly, g(RoleOperator, spaceB, "inbox:write"), false},
		{"space holder, viewer permission elsewhere", spaceOnly, g(RoleViewer, spaceB, "inbox:read_own"), true},
		{"space holder, global", spaceOnly, g(RoleOperator, Global, "inbox:write"), false},
		{"permissions across two holder grants", []Grant{g(RoleOperator, spaceA, "inbox:write"), g(RoleViewer, Global, "queue:read_own")},
			g(RoleOperator, spaceA, "inbox:write", "queue:read_own"), true},
		{"not held by the wanted role", user, g(RoleViewer, spaceA, "inbox:write"), false},
		{"unknown permission", []Grant{g(RoleAdmin, Global)}, g(RoleAdmin, Global, "inbox:purge"), false},
		{"unsorted list", []Grant{g(RoleAdmin, Global)}, g(RoleOperator, Global, "queue:read_own", "inbox:write"), false},
		{"malformed holder list", []Grant{g(RoleViewer, Global, "inbox:write")}, g(RoleOperator, Global, "inbox:write"), false},
		{"global-only permission from a space admin", []Grant{g(RoleAdmin, spaceA)}, g(RoleAdmin, Global, "node:write"), false},
	} {
		if got := Covers(c.holder, c.want); got != c.ok {
			t.Errorf("%s: Covers(%v, %v) = %v, want %v", c.name, c.holder, c.want, got, c.ok)
		}
	}
}

// Cap (Telegram links) never turns a narrowed grant into its role.
func TestCapSkipsNarrowed(t *testing.T) {
	t.Parallel()
	if got := Cap([]Grant{{Role: RoleAdmin, Domain: Global, Permissions: []string{"inbox:write"}}}, RoleOperator); len(got) != 0 {
		t.Fatalf("Cap = %v", got)
	}
}
