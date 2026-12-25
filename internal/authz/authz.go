// Package authz is SpaceMan's authorization engine (SM-AUTH-003/004, ADR-0004): Casbin RBAC with domains.
//
// A request is (subject, domain, object, action). Subjects are "user:<usr_…>", "token:<atk_…>" and "root:<rtk_…>".
// "user:<usr_…>#sso" holds the grants an identity provider's group mappings gave the user; it is the subject of SSO
// sessions only and also holds every grant of "user:<usr_…>" (Hallpass SR-26, ADR-0029).
// Domains are space IDs, or "*" for global administration. Grants g(subject, role, domain) are rows of the role_grants
// table; a grant in domain "*" applies to every space and to global objects. Role permissions (p rows) are defined in
// code (policy.go) so they are versioned with the binary and reviewed like code.
//
// The adapter is read-only: grants change only inside store write transactions, and Reload runs after commit.
// Authorization never depends on model output: agents are not Casbin subjects at all (ADR-0012).
package authz

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/casbin/casbin/v2"
	"github.com/casbin/casbin/v2/model"
	"github.com/casbin/casbin/v2/persist"

	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Global is the domain of global objects and of grants that apply to every space.
const Global = "*"

// modelText is the Casbin model. Role permissions are domain-independent (p = role, obj, act); domain scoping
// comes from the grant. A grant in "*" also matches every space domain.
const modelText = `
[request_definition]
r = sub, dom, obj, act

[policy_definition]
p = sub, obj, act

[role_definition]
g = _, _, _

[policy_effect]
e = some(where (p.eft == allow))

[matchers]
m = (g(r.sub, p.sub, r.dom) || g(r.sub, p.sub, "*")) && (p.obj == "*" || r.obj == p.obj) && (p.act == "*" || r.act == p.act)
`

// Grant is one role assignment.
type Grant struct {
	Subject   string `json:"subject"`
	Role      Role   `json:"role"`
	Domain    string `json:"domain"`
	Source    string `json:"source"`
	SourceRef string `json:"source_ref,omitempty"`
	// Permissions narrows the role to these permissions ("object:action", sorted) when set (ADR-0117): only API token
	// grants carry one. Empty means the whole role.
	Permissions []string `json:"permissions,omitempty" doc:"Set when the grant is narrowed to these permissions of its role (API tokens only)"`
}

// Narrowed reports whether the grant is limited to a permission list (ADR-0117).
func (g Grant) Narrowed() bool { return len(g.Permissions) > 0 }

// scopedPrefix starts the name of the synthetic Casbin role a narrowed grant is loaded as. It is never a built-in role,
// so RolesIn, HoldsRole and anything else that asks for a role never count a narrowed grant as its role.
const scopedPrefix = "scoped:"

// scopedRole names the synthetic role of a grant of r narrowed to perms (sorted, validated).
func scopedRole(r Role, perms []string) string {
	return scopedPrefix + string(r) + "/" + strings.Join(perms, ",")
}

// SplitPermissions parses a stored permission list (role_grants.permissions: comma-separated, "" for none).
func SplitPermissions(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// JoinPermissions renders a permission list for storage (role_grants.permissions).
func JoinPermissions(perms []string) string { return strings.Join(perms, ",") }

// GrantLoader reads every grant (the store reader in production).
type GrantLoader interface {
	ListRoleGrants(ctx context.Context) ([]db.RoleGrant, error)
}

// Engine evaluates permissions. It is safe for concurrent use.
type Engine struct {
	mu     sync.Mutex // serializes reloads
	e      *casbin.SyncedEnforcer
	loader GrantLoader
}

// New builds the engine and loads the grants.
func New(ctx context.Context, loader GrantLoader) (*Engine, error) {
	m, err := model.NewModelFromString(modelText)
	if err != nil {
		return nil, fmt.Errorf("authz model: %w", err)
	}
	ad := &adapter{ctx: ctx, loader: loader}
	e, err := casbin.NewSyncedEnforcer(m, ad)
	if err != nil {
		return nil, fmt.Errorf("authz enforcer: %w", err)
	}
	e.EnableAutoSave(false)
	return &Engine{e: e, loader: loader}, nil
}

// Reload re-reads every grant. Call it after a transaction that changed role_grants committed.
func (en *Engine) Reload(ctx context.Context) error {
	en.mu.Lock()
	defer en.mu.Unlock()
	if ad, ok := en.e.GetAdapter().(*adapter); ok {
		ad.ctx = ctx
	}
	return en.e.LoadPolicy()
}

// SSOSuffix marks the subject that holds a user's SSO-sourced grants: "user:<id>#sso".
const SSOSuffix = "#sso"

// expand returns the Casbin subjects behind subject: an SSO subject stands for its own grants and its user's.
func expand(subject string) []string {
	if base, ok := strings.CutSuffix(subject, SSOSuffix); ok && strings.HasPrefix(base, "user:") {
		return []string{base, subject}
	}
	return []string{subject}
}

// Allowed reports whether subject may perform perm in domain. Every error is a denial. An SSO subject is allowed what
// its user's grants or its SSO-sourced grants allow.
func (en *Engine) Allowed(subject, domain string, perm Permission) bool {
	if subject == "" || domain == "" || !perm.valid() {
		return false
	}
	if perm.GlobalOnly && domain != Global {
		return false
	}
	for _, s := range expand(subject) {
		if ok, err := en.e.Enforce(s, domain, perm.Object, perm.Action); err == nil && ok {
			return true
		}
	}
	return false
}

// AllowedAll reports whether every subject may perform perm in domain. Tokens are authorized as both the token and
// the user who created it, so a token can never exceed its creator's current grants.
func (en *Engine) AllowedAll(subjects []string, domain string, perm Permission) bool {
	if len(subjects) == 0 {
		return false
	}
	for _, s := range subjects {
		if !en.Allowed(s, domain, perm) {
			return false
		}
	}
	return true
}

// Domains returns the domains in which subject holds any grant ("*" first when present). The global human-action page
// and other cross-space views filter by this list (SM-HUI-003).
func (en *Engine) Domains(subject string) []string {
	var out []string
	for _, r := range en.grouping(subject) {
		if len(r) >= 3 && !slices.Contains(out, r[2]) {
			out = append(out, r[2])
		}
	}
	slices.SortFunc(out, func(a, b string) int {
		switch {
		case a == b:
			return 0
		case a == Global:
			return -1
		case b == Global:
			return 1
		}
		return strings.Compare(a, b)
	})
	return out
}

// RolesIn returns subject's roles effective in domain (grants in the domain plus global grants). Narrowed grants
// (ADR-0117) are not roles and are left out.
func (en *Engine) RolesIn(subject, domain string) []Role {
	var out []Role
	for _, r := range en.grouping(subject) {
		// A narrowed grant's synthetic role is not a role (ADR-0117): it never counts as one.
		if len(r) >= 3 && Role(r[1]).Valid() && (r[2] == domain || r[2] == Global) && !slices.Contains(out, Role(r[1])) {
			out = append(out, Role(r[1]))
		}
	}
	slices.Sort(out)
	return out
}

// HoldsRole reports whether every subject holds role r or a stronger one in domain (a grant there or in "*"). Type
// permissions name minimum roles (SM-HUI-008); like AllowedAll, a token is limited by both itself and its user.
func (en *Engine) HoldsRole(subjects []string, domain string, r Role) bool {
	if len(subjects) == 0 || domain == "" || !r.Valid() {
		return false
	}
	for _, s := range subjects {
		if s == "" || !slices.ContainsFunc(en.RolesIn(s, domain), func(have Role) bool { return have.atLeast(r) }) {
			return false
		}
	}
	return true
}

// grouping returns the grant rows of subject (and of its user, for an SSO subject).
func (en *Engine) grouping(subject string) [][]string {
	var out [][]string
	for _, s := range expand(subject) {
		rows, err := en.e.GetFilteredGroupingPolicy(0, s)
		if err != nil {
			return nil
		}
		out = append(out, rows...)
	}
	return out
}

// Covers reports whether holder's grants include every permission of want (used to keep token scopes within their
// creator's grants, ADR-0019). A whole-role grant is covered by a whole-role grant of an equal or stronger role in the
// same domain or in "*"; a narrowed grant never covers it. A narrowed grant (ADR-0117) is covered when, for each
// permission it lists, some holder grant in the same domain or in "*" holds that permission: a whole-role grant whose
// role has it, or a narrowed grant that lists it. Anything malformed (an unknown role, a list that does not validate)
// is not covered.
func Covers(holder []Grant, want Grant) bool {
	if !want.Narrowed() {
		for _, h := range holder {
			if !h.Narrowed() && (h.Domain == want.Domain || h.Domain == Global) && h.Role.atLeast(want.Role) {
				return true
			}
		}
		return false
	}
	perms, err := ScopePermissions(want.Role, want.Domain, want.Permissions)
	if err != nil || !slices.Equal(perms, want.Permissions) {
		return false // only a canonical (sorted, de-duplicated) list, as it is stored
	}
	for _, name := range perms {
		p, _ := PermissionByName(name)
		if !slices.ContainsFunc(holder, func(h Grant) bool { return (h.Domain == want.Domain || h.Domain == Global) && holds(h, p) }) {
			return false
		}
	}
	return true
}

// GrantHolds reports whether grant h holds permission p: its role has it and, for a narrowed grant (ADR-0117), its
// list names it (a narrowed grant whose list or domain does not validate holds nothing). Like RoleHas, it does not ask
// whether p is effective in h's domain.
func GrantHolds(h Grant, p Permission) bool {
	if !h.Narrowed() {
		return RoleHas(h.Role, p)
	}
	return holds(h, p)
}

// holds reports whether grant h holds permission p (in its own domain).
func holds(h Grant, p Permission) bool {
	if !h.Role.Valid() || !ValidDomain(h.Domain) {
		return false
	}
	if !h.Narrowed() {
		return RoleHas(h.Role, p)
	}
	perms, err := ScopePermissions(h.Role, h.Domain, h.Permissions)
	return err == nil && slices.Contains(perms, p.String())
}

// Cap lowers holder's grants to at most max (a Telegram link's cap, ADR-0083 decision 3): one grant per domain the
// holder has a valid grant in, with the holder's strongest role there or max, whichever is weaker, sorted by domain.
// Grants with an unknown role or domain, or an unknown max, give nothing. Every grant returned is covered by holder.
func Cap(holder []Grant, maxRole Role) []Grant {
	if !maxRole.Valid() {
		return nil
	}
	best := map[string]Role{}
	for _, h := range holder {
		if !h.Role.Valid() || !ValidDomain(h.Domain) || h.Narrowed() {
			continue // a narrowed grant is not its role (ADR-0117); capping never turns it into one
		}
		r := h.Role
		if !maxRole.atLeast(r) {
			r = maxRole
		}
		if cur, ok := best[h.Domain]; !ok || r.atLeast(cur) {
			best[h.Domain] = r
		}
	}
	out := make([]Grant, 0, len(best))
	for d, r := range best {
		out = append(out, Grant{Role: r, Domain: d})
	}
	slices.SortFunc(out, func(a, b Grant) int { return strings.Compare(a.Domain, b.Domain) })
	return out
}

// ValidDomain reports whether d is "*" or a space ID.
func ValidDomain(d string) bool {
	return d == Global || (strings.HasPrefix(d, "spc_") && len(d) == 30)
}

// adapter loads policies from code and grants from the store. Writes are not supported: grants change only
// through store transactions.
type adapter struct {
	ctx    context.Context //nolint:containedctx // casbin's adapter interface has no context parameter
	loader GrantLoader
}

var errReadOnly = errors.New("authz: the policy adapter is read-only; change grants through the store")

func (a *adapter) LoadPolicy(m model.Model) error {
	for _, p := range policyRows() {
		if err := persist.LoadPolicyArray(append([]string{"p"}, p...), m); err != nil {
			return err
		}
	}
	if a.loader == nil {
		return nil
	}
	rows, err := a.loader.ListRoleGrants(a.ctx)
	if err != nil {
		return fmt.Errorf("load grants: %w", err)
	}
	scoped := map[string]bool{}
	for _, r := range rows {
		if !Role(r.Role).Valid() || !ValidDomain(r.Domain) {
			continue // the schema CHECK and service validation make this unreachable; never widen on bad data
		}
		role := r.Role
		if r.Permissions != "" {
			// A narrowed grant (ADR-0117) is loaded as a synthetic role holding only its listed permissions. A list that
			// does not validate (now) loads nothing: never widen on bad data.
			stored := SplitPermissions(r.Permissions)
			perms, err := ScopePermissions(Role(r.Role), r.Domain, stored)
			if err != nil || !slices.Equal(perms, stored) {
				continue
			}
			role = scopedRole(Role(r.Role), perms)
			if !scoped[role] {
				scoped[role] = true
				for _, name := range perms {
					p, _ := PermissionByName(name)
					if err := persist.LoadPolicyArray([]string{"p", role, p.Object, p.Action}, m); err != nil {
						return err
					}
				}
			}
		}
		if err := persist.LoadPolicyArray([]string{"g", r.Subject, role, r.Domain}, m); err != nil {
			return err
		}
	}
	return nil
}

func (a *adapter) SavePolicy(model.Model) error                              { return errReadOnly }
func (a *adapter) AddPolicy(string, string, []string) error                  { return errReadOnly }
func (a *adapter) RemovePolicy(string, string, []string) error               { return errReadOnly }
func (a *adapter) RemoveFilteredPolicy(string, string, int, ...string) error { return errReadOnly }
