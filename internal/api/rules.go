package api

import (
	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
)

// Rule is the authorization rule of one operation (SM-AUTH-004).
type Rule struct {
	// Perm is checked with Casbin for every subject of the principal (AllowedAll). Zero with Public or Session.
	Perm authz.Permission
	// Public operations need no authentication (sign-in, system info).
	Public bool
	// Session operations need any authenticated principal and no specific permission (own profile, sign-out).
	Session bool
	// Limited operations are also allowed while MFA is still pending (MFA verification and enrollment).
	Limited bool
	// Space takes the Casbin domain from the {space_id} path parameter instead of "*".
	Space bool
	// Own is the permission of an own-items-only read (ADR-0117): an API token that lacks Perm but holds Own may call
	// the operation, and the handler then returns only what that token filed (ReadScopeFrom). Only read operations
	// whose handlers filter by the scope set it (TestOwnRulesFilter).
	Own authz.Permission
	// Full, when set, narrows the full read scope: Perm is then needed in every case, the full scope needs Full as well,
	// and Own (with Perm) gives the own-items scope. Used by writes whose caller without Full may touch only its own items.
	Full authz.Permission
	// Reauth requires authentication within the re-auth window; MFA additionally a fresh second factor (step-up).
	Reauth, MFA bool
	// UserOnly refuses the root token (operations that act on the caller's own user account).
	UserOnly bool
	// Filtered marks a Session read that returns only what the principal's grants reach (filtered in the handler), or
	// a global catalog any signed-in principal may read, as opposed to a personal operation (own profile, sign-out). Internal principals (the SpaceMan MCP, ADR-0063) may
	// call it; they are refused on every other Session rule.
	Filtered bool
	// TelegramSelf marks a Telegram self-service operation (the caller's own Telegram settings, their own unlink,
	// ADR-0083 §3.2): a Telegram principal may call it although it is a personal Session or UserOnly rule. It never
	// lifts the refusal of Reauth or MFA, and such rules must not set it (TestTelegramSelfRules).
	TelegramSelf bool
}

func public() Rule { return Rule{Public: true} }

// FilteredRead is the rule of a read open to any signed-in principal that returns only what the principal's grants
// reach (the handler filters by authorization). Unlike a personal Session operation, an internal principal may call it.
func FilteredRead() Rule { return Rule{Session: true, Filtered: true} }

// Global is the rule of a global operation (domain "*").
func Global(p authz.Permission) Rule { return Rule{Perm: p} }

// InSpace is the rule of a space-scoped operation: the Casbin domain is the {space_id} path parameter.
func InSpace(p authz.Permission) Rule { return Rule{Perm: p, Space: true} }

// InSpaceOwn is a space-scoped read open in full to holders of p and, limited to what the API token filed, to tokens
// holding own (ADR-0117).
func InSpaceOwn(p, own authz.Permission) Rule { return Rule{Perm: p, Space: true, Own: own} }

// WithFull makes full the permission of the full scope, on top of the rule's Perm (see Rule.Full).
func (r Rule) WithFull(full authz.Permission) Rule { r.Full = full; return r }

// StepUp is a global rule that also requires a recent re-authentication with MFA.
func StepUp(p authz.Permission) Rule { return Rule{Perm: p, Reauth: true, MFA: true} }

// rules is the authorization table of the core API. Feature packages add theirs through Deps.ExtraRules.
var rules = map[string]Rule{
	"get-system-info": public(),

	"login":           public(),
	"verify-mfa":      {Session: true, Limited: true, UserOnly: true},
	"start-enroll":    {Session: true, Limited: true, UserOnly: true},
	"confirm-enroll":  {Session: true, Limited: true, UserOnly: true},
	"get-me":          {Session: true, Limited: true},
	"logout":          {Session: true, Limited: true},
	"reauth-password": {Session: true, UserOnly: true},
	"list-sessions":   {Session: true, UserOnly: true},
	"revoke-session":  {Session: true, UserOnly: true},
	"change-password": {Session: true, UserOnly: true, Reauth: true},
	// A signed-in user's own notification preferences (SM-HUI-006).
	"get-notification-preferences": {Session: true, UserOnly: true},
	"set-notification-preferences": {Session: true, UserOnly: true},
	// Token redemption is public: the single-use token is the credential (throttled and audited by the auth service).
	"reset-password":            public(),
	"recovery-login":            public(),
	"regenerate-recovery-codes": {Session: true, UserOnly: true, Reauth: true, MFA: true},
	"get-break-glass":           Global(authz.SystemRead),
	"acknowledge-break-glass":   StepUp(authz.SystemWrite),

	"list-users":      Global(authz.UserRead),
	"get-user":        Global(authz.UserRead),
	"create-user":     StepUp(authz.UserWrite),
	"set-user-grants": StepUp(authz.UserWrite),
	"update-user":     StepUp(authz.UserWrite),
	"enable-user":     StepUp(authz.UserWrite),
	"disable-user":    StepUp(authz.UserWrite),
	"issue-reset":     StepUp(authz.UserWrite),

	"list-my-tokens":     {Session: true, UserOnly: true},
	"create-api-token":   {Session: true, UserOnly: true, Reauth: true, MFA: true},
	"revoke-my-token":    {Session: true, UserOnly: true},
	"list-all-tokens":    Global(authz.TokenAdmin),
	"revoke-any-token":   StepUp(authz.TokenAdmin),
	"get-root-token":     Global(authz.SystemWrite),
	"rotate-root-token":  StepUp(authz.SystemWrite),
	"revoke-root-token":  StepUp(authz.SystemWrite),
	"list-audit":         Global(authz.AuditRead),
	"verify-audit-chain": Global(authz.AuditRead),
}

func (d *Deps) ruleFor(op string) (Rule, bool) {
	if r, ok := rules[op]; ok {
		return r, true
	}
	r, ok := d.ExtraRules[op]
	return r, ok
}

// authorizeOps enforces the operation's rule before its handler runs. Operations without a rule are unreachable.
func (d *Deps) authorizeOps(api huma.API) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		op := ctx.Operation()
		rl, ok := d.ruleFor(op.OperationID)
		if !ok {
			writeHumaProblem(ctx, errForbidden())
			return
		}
		p := PrincipalFrom(ctx.Context())
		if ch := telegramChannelFrom(ctx.Context()); ch != channelNone || p.ViaTelegram() {
			// The Telegram classification (ADR-0083 §3.3), before anything else: an entry point Telegram may not
			// reach is refused whatever the principal's grants.
			if prob := d.telegramOpRefusal(op.OperationID, rl, p, ch); prob != nil {
				writeHumaProblem(ctx, prob)
				return
			}
		}
		if rl.Public {
			next(ctx)
			return
		}
		if p == nil {
			writeHumaProblem(ctx, errUnauthenticated())
			return
		}
		if p.Limited && !rl.Limited {
			writeHumaProblem(ctx, errLimited())
			return
		}
		if p.ViaMCP() && (rl.Session && !rl.Filtered || rl.UserOnly || rl.Reauth || rl.MFA) {
			// A SpaceMan MCP call never reaches what needs a person at the keyboard: own-account operations or step-up
			// (ADR-0063). Bearer tokens skip step-up below; internal tokens and the external MCP endpoint must not. Reads filtered by the
			// principal's grants are not personal and stay open.
			writeHumaProblem(ctx, newProblem(403, apperr.CodeForbidden, "this operation is not available through the SpaceMan MCP", nil))
			return
		}
		if p.ViaTelegram() && (rl.Reauth || rl.MFA || !rl.TelegramSelf && (rl.Session && !rl.Filtered || rl.UserOnly)) {
			// A Telegram principal has no step-up and no own-account operations but its Telegram self-service ones
			// (ADR-0083 §3.2 change 2). Step-up below would refuse it too (its AuthAt is zero), but never rely on that.
			writeHumaProblem(ctx, errTelegramRefused())
			return
		}
		if rl.UserOnly && p.User == nil {
			writeHumaProblem(ctx, newProblem(403, apperr.CodeForbidden, "this operation needs a user account, not the root token", nil))
			return
		}
		if !rl.Session {
			domain := authz.Global
			if rl.Space {
				domain = ctx.Param("space_id")
				if !authz.ValidDomain(domain) || domain == authz.Global {
					writeHumaProblem(ctx, newProblem(404, apperr.CodeNotFound, "space not found", nil))
					return
				}
			}
			baseOK := d.Authz != nil && d.Authz.AllowedAll(p.Subjects(), domain, rl.Perm)
			fullOK := baseOK && (rl.Full == (authz.Permission{}) || d.Authz.AllowedAll(p.Subjects(), domain, rl.Full))
			ownHeld := func() bool {
				return d.Authz != nil && rl.Own != (authz.Permission{}) && p.TokenID != "" && p.User != nil &&
					d.Authz.AllowedAll(p.Subjects(), domain, rl.Own)
			}
			switch {
			case fullOK:
				if rl.Own != (authz.Permission{}) {
					ctx = huma.WithValue(ctx, readScopeKey{}, ReadScope{Full: true})
				}
			case (baseOK || rl.Full == (authz.Permission{})) && ownHeld():
				// Only what this token filed (ADR-0117); the handler filters by the scope.
				ctx = huma.WithValue(ctx, readScopeKey{}, ReadScope{UserID: p.User.ID, TokenID: p.TokenID})
			default:
				// A space the caller cannot read is indistinguishable from a missing one (SM-HUI-003).
				if rl.Space && (d.Authz == nil || !d.Authz.AllowedAll(p.Subjects(), domain, authz.SpaceRead)) {
					writeHumaProblem(ctx, newProblem(404, apperr.CodeNotFound, "space not found", nil))
					return
				}
				writeHumaProblem(ctx, errForbidden())
				return
			}
		}
		// CSRF protects the ambient cookie credential; a Telegram principal carries none (the bot is in process, the Mini
		// App sends a header on a cookieless host), so it needs no CSRF token (ADR-0083 §3.2 change 3).
		if p.Method != "" && p.TokenID == "" && p.RootTokenID == "" && !p.ViaTelegram() && mutating(op.Method) && !p.VerifyCSRF(ctx.Header(CSRFHeader)) {
			writeHumaProblem(ctx, errCSRF())
			return
		}
		// Unreachable for a Telegram principal (refused above); kept unchanged so it fails safe (ADR-0083 §3.2 change 4).
		if (rl.Reauth || rl.MFA) && p.TokenID == "" && p.RootTokenID == "" {
			if err := d.Auth.RequireRecentAuth(p, rl.MFA); err != nil {
				writeHumaProblem(ctx, problemFor(err))
				return
			}
		}
		next(ctx)
	}
}

func writeHumaProblem(ctx huma.Context, p *Problem) {
	ctx.SetHeader("Content-Type", "application/problem+json")
	ctx.SetHeader("Cache-Control", "no-store")
	ctx.SetStatus(p.Status)
	_ = jsonEncode(ctx.BodyWriter(), p)
}

var errRateLimited = apperr.New(apperr.CodeRateLimited, "too many attempts; try again later")
