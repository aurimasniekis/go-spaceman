package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Authentication methods recorded on sessions.
const (
	MethodPassword   = "password"
	MethodOIDC       = "oidc"
	MethodBreakGlass = "breakglass"
	// MethodToken marks a request authenticated with an automation token (Authorization: Bearer).
	MethodToken = "token"
	// MethodRoot marks a request authenticated with the bootstrap root token.
	MethodRoot = "root"
	// MethodInternal marks a principal central built from an internal token for a SpaceMan MCP call (ADR-0063).
	MethodInternal = "internal"
	// MethodTelegram marks a person acting through their Telegram link (TelegramPrincipal, ADR-0083).
	MethodTelegram = "telegram"
)

// Principal is the authenticated user behind a request.
type Principal struct {
	// User is the acting user; nil for the root token.
	User      *User
	SessionID string // display ID (safe to show)
	Method    string
	// Provider is the OIDC provider slug for SSO sessions ("" otherwise).
	Provider  string
	AuthAt    time.Time
	MFAAt     *time.Time
	CSRFToken string
	ExpiresAt time.Time
	// Limited is set while MFA verification or enrollment is still required; only MFA endpoints may be used.
	Limited     bool
	NeedsEnroll bool
	// TokenID is set when the request used an automation token instead of a browser session.
	TokenID string
	// TokenParentID is set when that token was itself issued by an API token (ADR-0117 records the parenting rules).
	TokenParentID string
	// TokenPurpose is the purpose of that token: "" for a bearer token, TokenPurposeSpacemanMCP for the internal token
	// of a SpaceMan MCP server (ADR-0063), which never comes from a request.
	TokenPurpose string
	// MCPClientID is set when the token is an MCP client's OAuth connection (ADR-0135), which only the MCP endpoint
	// accepts.
	MCPClientID string
	// RunID is the agent run a SpaceMan MCP call acts for (ADR-0063); it is recorded in the audit, never authorized.
	RunID string
	// MCPEndpoint is set on a bearer API token's principal for a call through the external MCP endpoint
	// (/api/v1/mcp, ADR-0063): an operator's own MCP client, so a model chooses the call. Only the API's endpoint
	// guard sets it, on its own copy of the authenticated principal; nothing a client sends can.
	MCPEndpoint bool
	// RootTokenID is set when the request used the bootstrap root token (SM-AUTH-005).
	RootTokenID string
	// TelegramLinkID is set on a Telegram principal (ADR-0083 §3.2): a person acting through their Telegram link, from
	// the bot (in process) or the Mini App (its session header). Only TelegramPrincipal sets it, and never together
	// with TokenID or RootTokenID (Subjects refuses that combination).
	TelegramLinkID string
	// TelegramSSO makes the user's SSO subject a Telegram principal's second subject instead of the user's own: the
	// policy allows SSO grants through Telegram, the link was confirmed from an SSO session, and that session's
	// absolute expiry (the link's sso_until) has not passed.
	TelegramSSO bool
	tokenHash   []byte
	csrfSecret  []byte
	// revGen is the revocation generation the principal was authenticated under (StreamWatch).
	revGen uint64
}

// MFASatisfied reports whether this session completed MFA (or does not need it).
func (p *Principal) MFASatisfied() bool { return !p.Limited }

// WebSession reports whether p is a person's signed-in browser session: not an API or root token, an agent, an MCP call or
// a person through Telegram, and with its second factor done.
func (p *Principal) WebSession() bool {
	return p != nil && p.User != nil && p.SessionID != "" && !p.Limited && p.TokenID == "" && p.RootTokenID == "" && p.TokenPurpose == "" &&
		p.RunID == "" && !p.MCPEndpoint && p.TelegramLinkID == ""
}

// Subjects returns the authorization subjects that must all permit a request: the user for sessions; the token and
// its user for API tokens (a token can never exceed its creator); the root token alone for root. An SSO session acts
// as the user's SSO subject, which holds the user's grants plus the grants the identity provider's group mappings gave
// it: SSO-sourced grants apply only to SSO sessions, never to password sessions or API tokens (Hallpass SR-26).
//
// A Telegram principal is its link's subject and its user's (ADR-0083 §3.2): the link's capped grants intersected with
// the user's current ones. Its user's subject is the local one unless TelegramSSO is set. A Telegram principal that
// also carries a token or the root token, or has no user, is malformed and gets no subjects, so nothing allows it.
func (p *Principal) Subjects() []string {
	switch {
	case p == nil:
		return nil
	case p.TelegramLinkID != "":
		if p.User == nil || p.TokenID != "" || p.RootTokenID != "" {
			return nil
		}
		if p.TelegramSSO {
			return []string{TelegramSubject(p.TelegramLinkID), SSOSubject(p.User.ID)}
		}
		return []string{TelegramSubject(p.TelegramLinkID), UserSubject(p.User.ID)}
	case p.RootTokenID != "":
		return []string{RootSubject(p.RootTokenID)}
	case p.User == nil:
		return nil
	case p.TokenID != "":
		return []string{TokenSubject(p.TokenID), UserSubject(p.User.ID)}
	case p.Method == MethodOIDC:
		return []string{SSOSubject(p.User.ID)}
	default:
		return []string{UserSubject(p.User.ID)}
	}
}

// Internal reports whether the principal acts through an internal token (a SpaceMan MCP call, ADR-0063) rather than
// for a request a person or a bearer token made.
func (p *Principal) Internal() bool { return p != nil && p.TokenPurpose != "" }

// ViaMCP reports whether the principal acts through one of SpaceMan's MCP entry points: a SpaceMan MCP server's
// internal token (Internal) or a bearer token on the external MCP endpoint (MCPEndpoint). Both get the same rails:
// nothing that needs a person at the keyboard, and diagnostic launches only after a person's approval.
func (p *Principal) ViaMCP() bool { return p != nil && (p.TokenPurpose != "" || p.MCPEndpoint) }

// ViaTelegram reports whether the principal is a person acting through their Telegram link (ADR-0083): no step-up, no
// own-account operations except the Telegram self-service ones, no CSRF token (there is no ambient credential), and
// only the operations the Telegram classification allows.
func (p *Principal) ViaTelegram() bool { return p != nil && p.TelegramLinkID != "" }

// IsRoot reports whether the request used the root token.
func (p *Principal) IsRoot() bool { return p != nil && p.RootTokenID != "" }

// ActorID identifies the principal in audit records.
func (p *Principal) ActorID() string {
	switch {
	case p == nil:
		return ""
	case p.RootTokenID != "":
		return p.RootTokenID
	case p.User != nil:
		return p.User.ID
	}
	return ""
}

func hashSessionToken(token string) []byte {
	h := sha256.Sum256([]byte("spaceman/session/v1|" + token))
	return h[:]
}

// SessionMeta describes the client.
type SessionMeta struct {
	IP        string
	UserAgent string
	// Provider is the OIDC provider slug that authenticated the session (SSO only).
	Provider string
}

// createSession inserts a new session inside tx and returns the bearer token (cookie value).
func (svc *Service) createSession(ctx context.Context, tx *store.Tx, userID, method string, mfaAt *time.Time, meta SessionMeta) (string, error) {
	token, _, err := svc.newSession(ctx, tx, userID, method, mfaAt, meta)
	return token, err
}

// rotatedSession creates the session that replaces the (already revoked) session oldDisplayID and carries what is
// bound to the old session over to it: the user's unfinished Telegram link codes, which only their creating session
// may confirm (ADR-0083 decision 2).
func (svc *Service) rotatedSession(ctx context.Context, tx *store.Tx, oldDisplayID, userID, method string, mfaAt *time.Time, meta SessionMeta) (string, error) {
	token, displayID, err := svc.newSession(ctx, tx, userID, method, mfaAt, meta)
	if err != nil {
		return "", err
	}
	if err := tx.Q.MoveTelegramLinkCodeSession(ctx, db.MoveTelegramLinkCodeSessionParams{OldSessionID: oldDisplayID, NewSessionID: displayID, UserID: userID}); err != nil {
		return "", err
	}
	return token, nil
}

// newSession inserts a session and returns its token and display ID.
func (svc *Service) newSession(ctx context.Context, tx *store.Tx, userID, method string, mfaAt *time.Time, meta SessionMeta) (token, displayID string, err error) {
	token, err = randomToken()
	if err != nil {
		return "", "", err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", "", err
	}
	var mfa sql.NullInt64
	if mfaAt != nil {
		mfa = sql.NullInt64{Int64: mfaAt.UnixMicro(), Valid: true}
	}
	if len(meta.UserAgent) > 256 {
		meta.UserAgent = meta.UserAgent[:256]
	}
	displayID = ids.New(ids.WebSession)
	err = tx.Q.InsertWebSession(ctx, db.InsertWebSessionParams{
		IDHash: hashSessionToken(token), UserID: userID, CsrfSecret: secret, AuthMethod: method, MfaAt: mfa,
		AuthAt: tx.NowMicros(), CreatedAt: tx.NowMicros(), LastSeenAt: tx.NowMicros(),
		AbsoluteExpiresAt: tx.Now.Add(svc.opts.SessionAbsolute).UnixMicro(), Ip: meta.IP, UserAgent: meta.UserAgent, DisplayID: displayID,
		AuthProvider: meta.Provider,
	})
	if err != nil {
		return "", "", err
	}
	if err := tx.Q.TouchUserLogin(ctx, db.TouchUserLoginParams{LastLoginAt: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, ID: userID}); err != nil {
		return "", "", err
	}
	return token, displayID, nil
}

// ErrUnauthorized means no valid session.
var ErrUnauthorized = apperr.New(apperr.CodeUnauthorized, "authentication required")

// Authenticate resolves a session token to a principal, enforcing revocation, idle and absolute expiry (Hallpass HP-AUTH-012).
// It marks the session active (idle timer), so call it only for user-initiated requests.
func (svc *Service) Authenticate(ctx context.Context, token string) (*Principal, error) {
	return svc.authenticate(ctx, token, true)
}

// Validate is Authenticate without marking the session active: background re-checks of long-lived requests (the SSE
// stream) use it so they never defeat the idle timeout (SR-09).
func (svc *Service) Validate(ctx context.Context, token string) (*Principal, error) {
	return svc.authenticate(ctx, token, false)
}

func (svc *Service) authenticate(ctx context.Context, token string, touch bool) (*Principal, error) {
	if token == "" || len(token) > 128 {
		return nil, ErrUnauthorized
	}
	gen := svc.rev.gen.Load()
	h := hashSessionToken(token)
	row, err := svc.s.R().GetWebSession(ctx, h)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	now := svc.opts.Clock.Now()
	if row.RevokedAt.Valid || !now.Before(time.UnixMicro(row.AbsoluteExpiresAt)) || now.Sub(time.UnixMicro(row.LastSeenAt)) > svc.opts.SessionIdle {
		return nil, ErrUnauthorized
	}
	op, err := svc.Get(ctx, row.UserID)
	if err != nil || !op.Enabled {
		return nil, ErrUnauthorized
	}
	p := &Principal{User: op, SessionID: row.DisplayID, Method: row.AuthMethod, Provider: row.AuthProvider, AuthAt: time.UnixMicro(row.AuthAt).UTC(),
		ExpiresAt: time.UnixMicro(row.AbsoluteExpiresAt).UTC(), tokenHash: h, csrfSecret: row.CsrfSecret, revGen: gen}
	if row.MfaAt.Valid {
		t := time.UnixMicro(row.MfaAt.Int64).UTC()
		p.MFAAt = &t
	}
	switch row.AuthMethod {
	case MethodPassword:
		p.NeedsEnroll = op.MFARequired && !op.MFAEnrolled
		p.Limited = p.NeedsEnroll || (op.MFAEnrolled && p.MFAAt == nil)
	case MethodBreakGlass:
		// Break-glass removes the lost factor; an account that policy requires MFA for enrolls a new one before the
		// recovery session can be used (SR-07).
		p.NeedsEnroll = op.MFARequired && !op.MFAEnrolled
		p.Limited = p.NeedsEnroll
	}
	p.CSRFToken = csrfToken(row.CsrfSecret, row.DisplayID)
	if touch && now.Sub(time.UnixMicro(row.LastSeenAt)) > time.Minute {
		_ = svc.s.W().TxNamed(ctx, "auth.touch_session", func(tx *store.Tx) error {
			return tx.Q.TouchWebSession(ctx, db.TouchWebSessionParams{LastSeenAt: tx.NowMicros(), IDHash: h})
		})
	}
	return p, nil
}

func csrfToken(secret []byte, displayID string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("spaceman/csrf/v1|" + displayID))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// VerifyCSRF checks a request's CSRF token in constant time (Hallpass HP-AUTH-013).
func (p *Principal) VerifyCSRF(token string) bool {
	return token != "" && hmac.Equal([]byte(token), []byte(csrfToken(p.csrfSecret, p.SessionID)))
}

// ErrReauthRequired and ErrMFARequired drive the UI's re-authentication flow (Hallpass HP-AUTH-014).
var (
	ErrReauthRequired = apperr.New(apperr.CodeReauth, "recent authentication required")
	ErrMFARequired    = apperr.New(apperr.CodeMFARequired, "multi-factor authentication required")
)

// RequireRecentAuth checks that the session authenticated within the reauth window, and with MFA when the user
// has MFA (or needMFA is set).
func (svc *Service) RequireRecentAuth(p *Principal, needMFA bool) error {
	now := svc.opts.Clock.Now()
	if now.Sub(p.AuthAt) > svc.opts.ReauthWindow {
		return ErrReauthRequired
	}
	if (needMFA || p.User.MFAEnrolled) && p.Method == MethodPassword {
		if p.MFAAt == nil || now.Sub(*p.MFAAt) > svc.opts.ReauthWindow {
			return ErrMFARequired
		}
	}
	return nil
}

// Rotate replaces the session token (after login completion, MFA, reauth or privilege change) and revokes the old one.
func (svc *Service) Rotate(ctx context.Context, p *Principal, meta SessionMeta) (string, error) {
	var token string
	err := svc.s.W().TxNamed(ctx, "auth.rotate_session", func(tx *store.Tx) error {
		old, err := tx.Q.GetWebSession(ctx, p.tokenHash)
		if err != nil {
			return err
		}
		if _, err := svc.revokeWebSessionTx(ctx, tx, p.tokenHash, "rotated"); err != nil {
			return err
		}
		var mfa *time.Time
		if old.MfaAt.Valid {
			t := time.UnixMicro(old.MfaAt.Int64)
			mfa = &t
		}
		meta.Provider = old.AuthProvider
		token, err = svc.rotatedSession(ctx, tx, old.DisplayID, old.UserID, old.AuthMethod, mfa, meta)
		if err != nil {
			return err
		}
		// Preserve the original authentication time and absolute expiry across rotation.
		return tx.Q.UpdateWebSessionAuth(ctx, db.UpdateWebSessionAuthParams{AuthAt: old.AuthAt, MfaAt: old.MfaAt, IDHash: hashSessionToken(token)})
	})
	return token, err
}

// rotateTx revokes p's session and issues a replacement for the same user, method and provider inside tx, with
// the given authentication times (mfaAt nil: no MFA). It fails with ErrUnauthorized when p's session was already
// revoked, so a session can be rotated only once.
func (svc *Service) rotateTx(ctx context.Context, tx *store.Tx, p *Principal, authAt time.Time, mfaAt *time.Time, meta SessionMeta) (string, error) {
	n, err := svc.revokeWebSessionTx(ctx, tx, p.tokenHash, "rotated")
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", ErrUnauthorized
	}
	meta.Provider = p.Provider
	token, err := svc.rotatedSession(ctx, tx, p.SessionID, p.User.ID, p.Method, mfaAt, meta)
	if err != nil {
		return "", err
	}
	var mfa sql.NullInt64
	if mfaAt != nil {
		mfa = sql.NullInt64{Int64: mfaAt.UnixMicro(), Valid: true}
	}
	return token, tx.Q.UpdateWebSessionAuth(ctx, db.UpdateWebSessionAuthParams{AuthAt: authAt.UnixMicro(), MfaAt: mfa, IDHash: hashSessionToken(token)})
}

// Logout revokes the session (Hallpass HP-OIDC-015: provider logout is separate and not global).
func (svc *Service) Logout(ctx context.Context, token string) error {
	return svc.s.W().TxNamed(ctx, "auth.logout", func(tx *store.Tx) error {
		_, err := svc.revokeWebSessionTx(ctx, tx, hashSessionToken(token), "logout")
		return err
	})
}

// SessionInfo describes an active session for management views.
type SessionInfo struct {
	ID        string    `json:"id"`
	Method    string    `json:"auth_method"`
	CreatedAt time.Time `json:"created_at"`
	LastSeen  time.Time `json:"last_seen_at"`
	ExpiresAt time.Time `json:"expires_at"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"user_agent"`
	Current   bool      `json:"current"`
}

// ListSessions returns an user's active sessions.
func (svc *Service) ListSessions(ctx context.Context, userID, currentDisplayID string) ([]SessionInfo, error) {
	rows, err := svc.s.R().ListUserSessions(ctx, db.ListUserSessionsParams{UserID: userID, AbsoluteExpiresAt: svc.opts.Clock.Now().UnixMicro()})
	if err != nil {
		return nil, err
	}
	out := make([]SessionInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, SessionInfo{ID: r.DisplayID, Method: r.AuthMethod, CreatedAt: time.UnixMicro(r.CreatedAt).UTC(),
			LastSeen: time.UnixMicro(r.LastSeenAt).UTC(), ExpiresAt: time.UnixMicro(r.AbsoluteExpiresAt).UTC(), IP: r.Ip, UserAgent: r.UserAgent,
			Current: r.DisplayID == currentDisplayID})
	}
	return out, nil
}

// RevokeSession revokes one of an user's sessions by display ID.
func (svc *Service) RevokeSession(ctx context.Context, userID, displayID, reason string) error {
	return svc.s.W().TxNamed(ctx, "auth.revoke_session", func(tx *store.Tx) error {
		n, err := tx.Q.RevokeWebSessionByDisplayID(ctx, db.RevokeWebSessionByDisplayIDParams{RevokedAt: sql.NullInt64{Int64: tx.NowMicros(), Valid: true},
			RevokeReason: sql.NullString{String: reason, Valid: true}, DisplayID: displayID, UserID: userID})
		if err == nil && n == 0 {
			return apperr.New(apperr.CodeNotFound, "session not found")
		}
		if err == nil {
			svc.revokedAfterCommit(tx, revocation{userID: userID, sessionID: displayID})
		}
		return err
	})
}

// RevokeAllSessions revokes every session of an user (admin action or security event).
func (svc *Service) RevokeAllSessions(ctx context.Context, userID, reason string) error {
	return svc.s.W().TxNamed(ctx, "auth.revoke_all", func(tx *store.Tx) error {
		return svc.revokeUserSessionsTx(ctx, tx, userID, reason, nil)
	})
}

// PurgeExpired deletes expired sessions and one-time tokens (periodic job).
func (svc *Service) PurgeExpired(ctx context.Context) error {
	return svc.s.W().TxNamed(ctx, "auth.purge", func(tx *store.Tx) error {
		if _, err := tx.Q.PurgeWebSessions(ctx, tx.Now.Add(-24*time.Hour).UnixMicro()); err != nil {
			return err
		}
		if _, err := tx.Q.PurgeTOTPPending(ctx, tx.NowMicros()); err != nil {
			return err
		}
		_, err := tx.Q.PurgeOneTimeTokens(ctx, tx.Now.Add(-7*24*time.Hour).UnixMicro())
		return err
	})
}
