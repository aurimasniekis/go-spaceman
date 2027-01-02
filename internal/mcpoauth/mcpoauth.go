// Package mcpoauth lets MCP clients connect to the MCP endpoint with OAuth 2.1 (ADR-0135): the client sends its user to
// SpaceMan, the user signs in and chooses spaces and access, and the client gets short-lived tokens for that.
//
// The protocol is the go-x oauth library's; this package gives it SpaceMan's database, key, audit log and client list,
// and ties every grant to an api_tokens row of the same ID (auth.CreateMCPConnectionTx). Authorization is that row's:
// what a connection may do is decided by its role grants and its user's, on every call.
package mcpoauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-x/auth/oauth"
	"github.com/aurimasniekis/go-x/netpolicy"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/httpguard"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/keyring"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// The scopes a client can ask for. They bound the role its user can choose: viewer, or operator with ScopeWrite.
const (
	ScopeRead  = "spaceman:read"
	ScopeWrite = "spaceman:write"
	// scopeOffline is how some clients ask for a refresh token. Every client gets one, so it is only advertised.
	scopeOffline = "offline_access"
)

// AuthorizePath is the page of the web UI a client sends its user to.
const AuthorizePath = "/oauth/authorize"

const (
	wellKnown       = "/.well-known/"
	authServerPath  = wellKnown + "oauth-authorization-server"
	resourceDocPath = wellKnown + "oauth-protected-resource"
	tokenPath       = "/oauth/token" //nolint:gosec // G101 false positive: a path
	revokePath      = "/oauth/revoke"
	// tokenApp starts every code and token: spacemanmcp_at_…, never the prefix of an API or root token.
	tokenApp          = "spacemanmcp"
	accessTokenPrefix = tokenApp + "_at_"
)

// Life of the credentials (ADR-0135). A connection's own life is chosen on the consent page.
const (
	requestTTL = 10 * time.Minute
	codeTTL    = time.Minute
	accessTTL  = time.Hour
	refreshTTL = 30 * 24 * time.Hour
	// DefaultConnectionDays is the life of a connection unless its user chose another of ConnectionDays.
	DefaultConnectionDays = 90
	// purgeAfter keeps used and expired codes and tokens for a day, so that their reuse is still recognised.
	purgeAfter = 24 * time.Hour
)

// ConnectionDays are the lives a connection can have.
var ConnectionDays = []int{30, 90, 366}

// Client is a client entered by hand in the configuration.
type Client struct {
	ID, Name     string
	RedirectURIs []string
}

// Options configure a Service.
type Options struct {
	// PublicURL is central's public address without a path: the issuer. ResourcePath is the MCP endpoint under it.
	PublicURL, ResourcePath string
	// MetadataURLs are the client IDs that may ask for access and are fetched; Clients are those entered by hand.
	MetadataURLs []string
	Clients      []Client
	// TrustedProxies is http.trusted_proxies, for the client address of token requests.
	TrustedProxies []netip.Prefix
	Clock          clock.Clock
	Log            *slog.Logger
	// Fetch is the network policy for client metadata documents. The zero value allows public https addresses only; tests
	// relax it.
	Fetch netpolicy.Policy
}

// Service is the authorization server of the MCP endpoint. A nil Service is OAuth turned off: it serves 404.
type Service struct {
	s     *store.Store
	auth  *auth.Service
	audit *audit.Writer
	o     Options
	srv   *oauth.Server[payload]
	// protocol serves the token and revocation endpoints.
	protocol http.Handler
	metadata map[string]bool
}

// New builds the service.
func New(st *store.Store, kr *keyring.Keyring, a *auth.Service, aw *audit.Writer, o Options) (*Service, error) {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Clock == nil {
		o.Clock = clock.System{}
	}
	issuer := strings.TrimRight(o.PublicURL, "/")
	svc := &Service{s: st, auth: a, audit: aw, o: o, metadata: map[string]bool{}}
	for _, u := range o.MetadataURLs {
		svc.metadata[u] = true
	}
	static := make([]oauth.StaticClient, len(o.Clients))
	for i, c := range o.Clients {
		static[i] = oauth.StaticClient{ID: c.ID, Name: c.Name, RedirectURIs: c.RedirectURIs}
	}
	db := &dbStore{s: st, endToken: func(ctx context.Context, tx *store.Tx, id string) error {
		// The reason is in the audit entry the library's event writes next to this one.
		return a.RevokeAPITokenTx(ctx, tx, audit.System, id)
	}}
	srv, err := oauth.New[payload](db,
		oauth.WithIssuer(issuer), oauth.WithResource(issuer+o.ResourcePath), oauth.WithAuthorizationEndpoint(issuer+AuthorizePath),
		oauth.WithScopes([]oauth.ScopeInfo{{Name: ScopeRead, Description: "Read"}, {Name: ScopeWrite, Description: "Read and change"}}),
		oauth.WithIgnoreUnknownScopes(),
		oauth.WithTTLs(oauth.TTLs{Request: requestTTL, Code: codeTTL, Access: accessTTL, Refresh: refreshTTL, Grant: DefaultConnectionDays * 24 * time.Hour}),
		oauth.WithTokenPrefix(tokenApp), oauth.WithHasher(hasher{kr}), oauth.WithClock(o.Clock.Now),
		oauth.WithGrantIDs(func() (string, error) { return ids.New(ids.APIToken), nil }),
		oauth.WithTransactor(svc.transact), oauth.WithAuditTx(svc.record), oauth.WithAudit(svc.note),
		oauth.WithClientIP(svc.clientIP),
		oauth.WithMetadataDocuments(o.Fetch), oauth.WithStaticClients(static...),
		// Claude Code's document lists http://localhost, and one refused URI refuses the document.
		oauth.WithLocalhostRedirects())
	if err != nil {
		return nil, err
	}
	svc.srv, svc.protocol = srv, srv.Handler()
	return svc, nil
}

// hasher stores codes, tokens and request handles as MACs under the keyring's token key, like API tokens.
type hasher struct{ kr *keyring.Keyring }

func macInput(raw string) []byte { return []byte("mcpoauth|" + raw) }

func (h hasher) Digest(raw string) ([]byte, error) {
	return h.kr.MAC(keyring.PurposeToken, macInput(raw))
}

func (h hasher) Digests(raw string) ([][]byte, error) {
	return h.kr.MACAll(keyring.PurposeToken, macInput(raw))
}

// transact runs the library's changes in one write transaction. The library answers a store failure with server_error and
// doesn't report it, so it is logged here.
func (svc *Service) transact(ctx context.Context, name string, fn func(oauth.TxQuerier) error) error {
	err := svc.s.W().TxNamed(ctx, "mcp"+name, func(tx *store.Tx) error { return fn(asQuerier(tx)) })
	var oe *oauth.Error
	if err != nil && ctx.Err() == nil && (!errors.As(err, &oe) || oe.Status >= http.StatusInternalServerError) {
		cause := err
		if oe != nil && oe.Unwrap() != nil {
			cause = oe.Unwrap()
		}
		svc.o.Log.Error("MCP OAuth request failed", slog.String("operation", name), obs.Err(cause))
	}
	return err
}

// record writes the audit entry of a change in the change's transaction. An approval is recorded with its access by
// auth.CreateMCPConnectionTx, and a routine refresh is not recorded, as using an API token isn't.
func (svc *Service) record(ctx context.Context, q oauth.TxQuerier, e oauth.Event) error {
	own, ok := q.(txQuerier)
	if !ok {
		return fmt.Errorf("mcpoauth: unexpected querier %T", q)
	}
	if e.Type == oauth.EventTokenIssued || e.Type == oauth.EventTokenRefreshed {
		// An error here rolls the exchange back, so the code or refresh token is not used up.
		if err := svc.mayIssue(ctx, own.tx, e); err != nil {
			return err
		}
	}
	action := ""
	actor := audit.System
	switch e.Type {
	case oauth.EventDenied:
		action, actor = "mcp_connection.denied", audit.Actor{Type: audit.ActorUser, ID: e.UserID}
	case oauth.EventTokenIssued:
		action = "mcp_connection.connected"
	case oauth.EventReuseDetected:
		action = "mcp_connection.reuse_detected"
	case oauth.EventRevoked:
		action = "mcp_connection.ended_by_client"
	default:
		return nil
	}
	details := map[string]any{"client_id": e.ClientID}
	if e.UserID != "" {
		details["user_id"] = e.UserID
	}
	if e.Type == oauth.EventReuseDetected {
		details["what"] = e.Reason
	}
	_, err := svc.audit.Append(ctx, own.tx, audit.Event{Actor: actor, Action: action, Target: audit.Target{Type: "api_token", ID: e.GrantID}, Details: details})
	if err != nil {
		svc.o.Log.Error("audit an MCP OAuth event", slog.String("action", action), obs.Err(err))
	}
	return err
}

// mayIssue refuses tokens for a client that is off the list or a user who is disabled. The grant stays: it works again
// once the reason is gone.
func (svc *Service) mayIssue(ctx context.Context, tx *store.Tx, e oauth.Event) error {
	refused := &oauth.Error{Code: oauth.CodeInvalidGrant, Status: http.StatusBadRequest, Description: "the grant can't be used now"}
	if !svc.listed(e.ClientID) {
		return refused
	}
	u, err := tx.Q.GetUser(ctx, e.UserID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && u.Enabled == 0) {
		return refused
	}
	return err
}

// listed reports whether the configuration lists the client.
func (svc *Service) listed(clientID string) bool {
	return svc.metadata[clientID] || slices.ContainsFunc(svc.o.Clients, func(c Client) bool { return c.ID == clientID })
}

// note gets what no transaction recorded: requests, refusals, and a reuse whose transaction failed, after which the
// library ended the connection in another one. An event holds no code, token or verifier.
func (svc *Service) note(ctx context.Context, e oauth.Event) {
	switch e.Type {
	case oauth.EventRejected:
		level := slog.LevelInfo
		if e.Reason == "server_error" {
			level = slog.LevelError // the library doesn't say what failed
		}
		// A request can put anything in client_id, a token sent there by mistake included.
		client := e.ClientID
		if client != "" && !svc.listed(client) {
			client = "unlisted"
		}
		svc.o.Log.Log(ctx, level, "MCP OAuth request refused", slog.String("client_id", client), slog.String("grant_id", e.GrantID), slog.String("cause", e.Reason))
	case oauth.EventReuseDetected:
		svc.o.Log.Warn("MCP OAuth code or refresh token used twice", slog.String("grant_id", e.GrantID))
		// record logs its own failure.
		_ = svc.s.W().TxNamed(ctx, "mcpoauth.audit_reuse", func(tx *store.Tx) error { return svc.record(ctx, asQuerier(tx), e) })
	}
}

func (svc *Service) clientIP(r *http.Request) string {
	if ip := httpguard.ClientIP(r, svc.o.TrustedProxies); ip.IsValid() {
		return ip.String()
	}
	return r.RemoteAddr
}

// --- the MCP endpoint ---

// IsAccessToken reports whether a bearer claims to be an access token of this server. The MCP endpoint then asks
// Authenticate; everywhere else such a bearer is an unknown token.
func (svc *Service) IsAccessToken(bearer string) bool {
	return strings.HasPrefix(bearer, accessTokenPrefix)
}

// Authenticate returns the principal of an access token, or auth.ErrUnauthorized.
func (svc *Service) Authenticate(ctx context.Context, bearer, ip string) (*auth.Principal, error) {
	g, err := svc.srv.Authenticate(ctx, bearer)
	if errors.Is(err, oauth.ErrInvalidToken) {
		return nil, auth.ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	if !svc.listed(g.ClientID) {
		return nil, auth.ErrUnauthorized
	}
	p, err := svc.auth.MCPConnectionPrincipal(ctx, g.ID, ip)
	if err != nil {
		return nil, err
	}
	if p.User.ID != g.UserID || p.MCPClientID != g.ClientID {
		return nil, auth.ErrUnauthorized
	}
	return p, nil
}

// Challenge is the WWW-Authenticate header of a 401 on the MCP endpoint. invalid: the request had a token.
func (svc *Service) Challenge(invalid bool) string {
	c := `Bearer realm="spaceman", resource_metadata="` + svc.srv.ResourceMetadataURL() + `", scope="` + ScopeRead + " " + ScopeWrite + `"`
	if invalid {
		c += `, error="invalid_token"`
	}
	return c
}

// --- HTTP ---

// Handles reports whether the main host gives this path to the service. That includes every /.well-known/ path: the web
// UI must not answer one with its page, which a client would take for a document. While OAuth is off it includes the
// consent page.
func (svc *Service) Handles(path string) bool {
	return strings.HasPrefix(path, wellKnown) || path == tokenPath || path == revokePath || (svc == nil && path == AuthorizePath)
}

// ServeHTTP serves the metadata documents and the token and revocation endpoints. They are outside /api/, because clients
// call them without a session, an Origin or a bearer: a request stands on its code, token and verifier alone, and no
// cookie is read here, so there is nothing for another site to abuse.
func (svc *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if svc == nil {
		http.NotFound(w, r)
		return
	}
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	switch {
	case read && r.URL.Path == authServerPath:
		m := svc.srv.Metadata()
		m.ScopesSupported = append(m.ScopesSupported, scopeOffline)
		writeDocument(w, m)
	case read && (r.URL.Path == resourceDocPath || r.URL.Path == resourceDocPath+svc.o.ResourcePath):
		writeDocument(w, svc.srv.ResourceMetadata())
	default:
		r = r.WithContext(audit.WithMeta(r.Context(), audit.Meta{SourceIP: svc.clientIP(r)}))
		svc.protocol.ServeHTTP(w, r)
	}
}

func writeDocument(w http.ResponseWriter, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Access-Control-Allow-Origin", "*")
	_ = json.NewEncoder(w).Encode(v)
}

// --- consent ---

// Request is an authorization request waiting for its user's decision.
type Request struct {
	Handle string
	// ClientHost identifies a client with a metadata document: the host its ID is on. Empty for one entered by hand.
	ClientID, ClientHost string
	// ClientName and ClientURI are the client's own claims, unless it was entered by hand.
	ClientName, ClientURI string
	ByHand                bool
	RedirectURI           string
	RedirectHost          string
	// LocalRedirect: the answer goes to a program on the user's own machine.
	LocalRedirect bool
	// Write: the client asked for more than reading.
	Write     bool
	ExpiresAt time.Time
}

var errUnlisted = apperr.New(apperr.CodeForbidden, "this app is not on the list of MCP clients that may connect (mcp.oauth in the configuration)")

// opener is the context key of the user who opens a request, for the store's limit per user.
type opener struct{}

// Open checks the query a client sent its user with and stores the request. It returns the request, or the address to
// send the browser back to with an error. Any other refusal is an error to show: the address can't be trusted then.
func (svc *Service) Open(ctx context.Context, userID, ip, query string) (req *Request, redirect string, err error) {
	q, err := url.ParseQuery(strings.TrimPrefix(query, "?"))
	if err != nil {
		return nil, "", apperr.New(apperr.CodeInvalid, "the request of the app is malformed")
	}
	p := oauth.AuthorizeParamsFromQuery(q)
	if !svc.listed(p.ClientID) {
		// Checked before anything is fetched.
		return nil, "", errUnlisted
	}
	p.Scope = askedScopes(p.Scope)
	handle, oerr := svc.srv.Authorize(context.WithValue(ctx, opener{}, userID), ip, p)
	if oerr != nil {
		if u := oerr.RedirectURL(); u != "" {
			return nil, u, nil
		}
		return nil, "", requestError(oerr)
	}
	req, err = svc.request(ctx, handle)
	return req, "", err
}

// askedScopes is the scope parameter as SpaceMan reads it: write includes read, and a client that names none of ours
// leaves the choice to its user.
func askedScopes(raw string) string {
	asked := strings.Fields(raw)
	if slices.Contains(asked, ScopeRead) && !slices.Contains(asked, ScopeWrite) {
		return ScopeRead
	}
	return ScopeRead + " " + ScopeWrite
}

func requestError(e *oauth.Error) error {
	switch {
	case e.Status == http.StatusTooManyRequests:
		return apperr.New(apperr.CodeRateLimited, "too many requests; try again shortly")
	case e.Status >= http.StatusInternalServerError:
		return e
	}
	return apperr.New(apperr.CodeInvalid, "%s", e.Description)
}

var errGone = apperr.New(apperr.CodeNotFound, "this request has expired or was already answered; start again from the app")

func (svc *Service) request(ctx context.Context, handle string) (*Request, error) {
	r, err := svc.srv.Request(ctx, handle)
	if errors.Is(err, oauth.ErrUnknownRequest) {
		return nil, errGone
	}
	if err != nil {
		return nil, err
	}
	out := &Request{Handle: handle, ClientID: r.ClientID, ClientName: r.ClientName, ClientURI: r.ClientURI, ByHand: r.ClientSource == oauth.SourceStatic,
		RedirectURI: r.RedirectURI, ExpiresAt: r.ExpiresAt,
		Write: slices.ContainsFunc(r.Scopes, func(s oauth.ScopeInfo) bool { return s.Name == ScopeWrite })}
	if u, err := url.Parse(r.ClientID); err == nil && !out.ByHand {
		out.ClientHost = u.Host
	}
	if u, err := url.Parse(r.RedirectURI); err == nil {
		out.RedirectHost = u.Host
		a, _ := netip.ParseAddr(u.Hostname())
		out.LocalRedirect = u.Hostname() == "localhost" || a.IsLoopback()
	}
	return out, nil
}

// Approve connects the client with the access its signed-in user chose, and returns the address to send the browser to.
// That address holds the authorization code.
func (svc *Service) Approve(ctx context.Context, p *auth.Principal, handle string, scope []auth.TokenGrantInput, days int) (string, error) {
	if !p.WebSession() {
		return "", apperr.New(apperr.CodeForbidden, "only a person signed in to the web UI can connect an MCP client")
	}
	if days == 0 {
		days = DefaultConnectionDays
	}
	if !slices.Contains(ConnectionDays, days) {
		v := &apperr.Validation{}
		v.Add("expires_in_days", "must be 30, 90 or 366")
		return "", v.Err()
	}
	grants, write, err := auth.ValidMCPConnectionGrants(scope)
	if err != nil {
		return "", err
	}
	req, err := svc.request(ctx, handle)
	if err != nil {
		return "", err
	}
	if !svc.listed(req.ClientID) {
		return "", errUnlisted
	}
	scopes := []string{ScopeRead}
	if write {
		if !req.Write {
			v := &apperr.Validation{}
			v.Add("grants", "the app asked only to read: choose viewer")
			return "", v.Err()
		}
		scopes = append(scopes, ScopeWrite)
	}
	ttl := time.Duration(days) * 24 * time.Hour
	var res oauth.DecisionResult
	err = svc.s.W().TxNamed(ctx, "mcpoauth.approve", func(tx *store.Tx) error {
		var err error
		if res, err = svc.srv.DecideTx(ctx, asQuerier(tx), handle, oauth.Decision[payload]{UserID: p.User.ID, Approve: true,
			Scopes: oauth.OnlyScopes(scopes...), GrantTTL: ttl}); err != nil {
			return err
		}
		return svc.auth.CreateMCPConnectionTx(ctx, tx, p, auth.MCPConnectionInput{ID: res.GrantID, ClientID: res.ClientID, Name: req.ClientName,
			Grants: grants, TTL: ttl})
	})
	if errors.Is(err, oauth.ErrUnknownRequest) {
		return "", errGone
	}
	if err != nil {
		return "", err
	}
	return res.RedirectURL, nil
}

// Deny refuses the request and returns the address to send the browser to.
func (svc *Service) Deny(ctx context.Context, p *auth.Principal, handle string) (string, error) {
	if !p.WebSession() {
		return "", apperr.New(apperr.CodeForbidden, "only a person signed in to the web UI can answer an MCP client")
	}
	res, err := svc.srv.DecideWith(ctx, handle, oauth.Decision[payload]{UserID: p.User.ID})
	if errors.Is(err, oauth.ErrUnknownRequest) {
		return "", errGone
	}
	return res.RedirectURL, err
}

// Purge deletes expired requests, codes, tokens and grants. It also runs while OAuth is off (svc nil). While it is on,
// the library's clean-up does it, which also forgets old failed client sign-ins, kept in memory.
func Purge(ctx context.Context, st *store.Store, svc *Service) error {
	if svc != nil {
		return svc.srv.Purge(ctx)
	}
	db := &dbStore{s: st}
	if err := db.PurgeRequests(ctx, st.Now()); err != nil {
		return err
	}
	return db.Purge(ctx, st.Now().Add(-purgeAfter))
}
