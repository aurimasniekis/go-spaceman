package api

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/mcpoauth"
)

// MCPOAuthRules are the rules of connecting MCP clients with OAuth (ADR-0135). Approving gives a client access, so it
// needs what creating an API token needs; the service also accepts only a browser session, never a token.
var MCPOAuthRules = map[string]Rule{
	"open-mcp-authorization":    {Session: true, UserOnly: true},
	"approve-mcp-authorization": {Session: true, UserOnly: true, Reauth: true, MFA: true},
	"deny-mcp-authorization":    {Session: true, UserOnly: true},
	"list-my-mcp-connections":   {Session: true, UserOnly: true},
	"end-my-mcp-connection":     {Session: true, UserOnly: true},
}

// MCPAuthorization is a client's request for access, as the consent page shows it.
type MCPAuthorization struct {
	Handle         string    `json:"handle" doc:"Names the request in approve and deny. A secret: keep it out of addresses and logs"`
	ClientID       string    `json:"client_id"`
	ClientHost     string    `json:"client_host,omitempty" doc:"The host that vouches for the client: show it first. Absent for a client entered by hand"`
	ClientName     string    `json:"client_name" doc:"What the client calls itself. Plain text from outside unless by_hand"`
	ClientURI      string    `json:"client_uri,omitempty" doc:"The client's own home page. Text from outside: do not link it unchecked"`
	ByHand         bool      `json:"by_hand" doc:"An administrator entered this client in the configuration"`
	RedirectURI    string    `json:"redirect_uri"`
	RedirectHost   string    `json:"redirect_host" doc:"Where the answer goes"`
	LocalRedirect  bool      `json:"local_redirect" doc:"The answer goes to a program on the user's own computer, which could be any program there"`
	MaxRole        string    `json:"max_role" enum:"viewer,operator" doc:"The most the client asked for: viewer (read only) or operator"`
	ExpiresInDays  []int     `json:"expires_in_days" doc:"The lives a connection can have"`
	DefaultExpires int       `json:"default_expires_in_days"`
	ExpiresAt      time.Time `json:"expires_at" doc:"When the request can no longer be answered"`
}

// MCPAuthorizationOpened is either the request to show or the address to go to.
type MCPAuthorizationOpened struct {
	Request     *MCPAuthorization `json:"request,omitempty"`
	RedirectURL string            `json:"redirect_url,omitempty" doc:"The client made a mistake: send the browser here instead of asking. Exactly one of request and redirect_url is set"`
}

// MCPAuthorizationAnswered is where to send the browser after the decision.
type MCPAuthorizationAnswered struct {
	RedirectURL string `json:"redirect_url" doc:"Send the browser here at once. Holds a one-time code after an approval: do not show, store or log it"`
}

// MCPConnection is an MCP client connected with OAuth.
type MCPConnection struct {
	ID         string        `json:"id" doc:"The ID of the connection's row among the API tokens (the audit and approvals name it)"`
	ClientID   string        `json:"client_id"`
	ClientName string        `json:"client_name"`
	Grants     []authz.Grant `json:"grants"`
	CreatedAt  time.Time     `json:"created_at"`
	ExpiresAt  time.Time     `json:"expires_at"`
	LastUsedAt *time.Time    `json:"last_used_at,omitempty"`
}

var errNotInBrowser = apperr.New(apperr.CodeForbidden, "only a person signed in to the web UI can see and end their connections")

var errMCPOAuthOff = apperr.New(apperr.CodeNotFound, "MCP clients can't connect with OAuth here: mcp.oauth.enabled is off")

// RegisterMCPOAuth registers the consent page's operations. With svc nil (OAuth off) each answers 404.
func RegisterMCPOAuth(svc *mcpoauth.Service) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		tags := []string{"mcp-connections"}
		huma.Register(api, huma.Operation{OperationID: "open-mcp-authorization", Method: http.MethodPost, Path: "/mcp-authorizations",
			Summary: "Check an MCP client's request for access",
			Description: "The consent page sends the query string its address was opened with. The answer is the request to show, or where to send the browser " +
				"when the client made a mistake. Any other refusal is an error to show: never send the browser to the client then. " +
				"The request can be answered for 10 minutes; opening it again is harmless. Needs a browser session.", Tags: tags},
			func(ctx context.Context, in *struct {
				Body struct {
					Query string `json:"query" minLength:"1" maxLength:"8192" doc:"The page's query string, unchanged"`
				}
			}) (*struct{ Body MCPAuthorizationOpened }, error) {
				if svc == nil {
					return nil, d.fail(ctx, "mcp_authorization.open", errMCPOAuthOff)
				}
				if !PrincipalFrom(ctx).WebSession() {
					return nil, d.fail(ctx, "mcp_authorization.open", apperr.New(apperr.CodeForbidden, "only a person signed in to the web UI can connect an MCP client"))
				}
				r, redirect, err := svc.Open(ctx, PrincipalFrom(ctx).User.ID, ClientIP(ctx), in.Body.Query)
				if err != nil {
					return nil, d.fail(ctx, "mcp_authorization.open", err)
				}
				out := MCPAuthorizationOpened{RedirectURL: redirect}
				if r != nil {
					out.Request = mcpAuthorization(r)
				}
				return &struct{ Body MCPAuthorizationOpened }{Body: out}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "approve-mcp-authorization", Method: http.MethodPost, Path: "/mcp-authorizations/approve",
			Summary: "Connect an MCP client",
			Description: "Each grant is viewer, or operator when the client asked for it (max_role), in one space, and may be narrowed to some permissions like an " +
				"API token's. It must be within your own grants; admin and \"*\" are refused. The client acts for you with them, only through the MCP endpoint, and " +
				"loses anything you lose. Needs a browser session with a recent sign-in and second factor.", Tags: tags},
			func(ctx context.Context, in *struct {
				Body struct {
					Handle        string                 `json:"handle" minLength:"1" maxLength:"200"`
					Grants        []auth.TokenGrantInput `json:"grants" minItems:"1" maxItems:"64"`
					ExpiresInDays int                    `json:"expires_in_days,omitempty" enum:"30,90,366" doc:"When the connection ends, whatever the client does. 90 when absent"`
				}
			}) (*struct{ Body MCPAuthorizationAnswered }, error) {
				if svc == nil {
					return nil, d.fail(ctx, "mcp_authorization.approve", errMCPOAuthOff)
				}
				u, err := svc.Approve(ctx, PrincipalFrom(ctx), in.Body.Handle, in.Body.Grants, in.Body.ExpiresInDays)
				if err != nil {
					return nil, d.fail(ctx, "mcp_authorization.approve", err)
				}
				return &struct{ Body MCPAuthorizationAnswered }{Body: MCPAuthorizationAnswered{RedirectURL: u}}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "deny-mcp-authorization", Method: http.MethodPost, Path: "/mcp-authorizations/deny",
			Summary: "Refuse an MCP client's request", Description: "The browser goes back to the client, which learns that access was denied. Needs a browser session.", Tags: tags},
			func(ctx context.Context, in *struct {
				Body struct {
					Handle string `json:"handle" minLength:"1" maxLength:"200"`
				}
			}) (*struct{ Body MCPAuthorizationAnswered }, error) {
				if svc == nil {
					return nil, d.fail(ctx, "mcp_authorization.deny", errMCPOAuthOff)
				}
				u, err := svc.Deny(ctx, PrincipalFrom(ctx), in.Body.Handle)
				if err != nil {
					return nil, d.fail(ctx, "mcp_authorization.deny", err)
				}
				return &struct{ Body MCPAuthorizationAnswered }{Body: MCPAuthorizationAnswered{RedirectURL: u}}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "list-my-mcp-connections", Method: http.MethodGet, Path: "/mcp-connections", Summary: "Your connected MCP clients",
			Description: "Connections that can still be used, newest first. Needs a browser session. An administrator sees everybody's in list-all-tokens, by mcp_client_id, and ends one with revoke-any-token.",
			Tags:        tags},
			func(ctx context.Context, _ *struct{}) (*struct {
				Body struct {
					Items []MCPConnection `json:"items"`
				}
			}, error) {
				if svc == nil {
					return nil, d.fail(ctx, "mcp_connections.list", errMCPOAuthOff)
				}
				if !PrincipalFrom(ctx).WebSession() {
					return nil, d.fail(ctx, "mcp_connections.list", errNotInBrowser)
				}
				ts, err := d.Auth.ListMCPConnections(ctx, PrincipalFrom(ctx).User.ID)
				if err != nil {
					return nil, d.fail(ctx, "mcp_connections.list", err)
				}
				out := &struct {
					Body struct {
						Items []MCPConnection `json:"items"`
					}
				}{}
				out.Body.Items = make([]MCPConnection, len(ts))
				for i, t := range ts {
					out.Body.Items[i] = mcpConnection(t)
				}
				return out, nil
			})
		huma.Register(api, huma.Operation{OperationID: "end-my-mcp-connection", Method: http.MethodDelete, Path: "/mcp-connections/{connection_id}",
			Summary: "Disconnect an MCP client", Description: "Its next call fails. It can only come back through a new approval. Needs a browser session.", Tags: tags, DefaultStatus: http.StatusNoContent},
			func(ctx context.Context, in *struct {
				ID string `path:"connection_id" pattern:"^atk_[0-9a-z]{26}$"`
			}) (*struct{}, error) {
				if svc == nil {
					return nil, d.fail(ctx, "mcp_connections.end", errMCPOAuthOff)
				}
				if !PrincipalFrom(ctx).WebSession() {
					return nil, d.fail(ctx, "mcp_connections.end", errNotInBrowser)
				}
				t, err := d.Auth.GetAPIToken(ctx, in.ID)
				if err != nil || t.MCPClientID == "" || t.UserID != PrincipalFrom(ctx).User.ID {
					return nil, d.fail(ctx, "mcp_connections.end", apperr.New(apperr.CodeNotFound, "connection not found"))
				}
				if _, err := d.Auth.RevokeAPIToken(ctx, Actor(ctx), in.ID); err != nil {
					return nil, d.fail(ctx, "mcp_connections.end", err)
				}
				return &struct{}{}, nil
			})
	}
}

func mcpAuthorization(r *mcpoauth.Request) *MCPAuthorization {
	role := authz.RoleViewer
	if r.Write {
		role = authz.RoleOperator
	}
	return &MCPAuthorization{Handle: r.Handle, ClientID: r.ClientID, ClientHost: r.ClientHost, ClientName: r.ClientName, ClientURI: r.ClientURI, ByHand: r.ByHand,
		RedirectURI: r.RedirectURI, RedirectHost: r.RedirectHost, LocalRedirect: r.LocalRedirect, MaxRole: string(role), ExpiresInDays: mcpoauth.ConnectionDays,
		DefaultExpires: mcpoauth.DefaultConnectionDays, ExpiresAt: r.ExpiresAt}
}

func mcpConnection(t *auth.APIToken) MCPConnection {
	c := MCPConnection{ID: t.ID, ClientID: t.MCPClientID, ClientName: t.Name, Grants: t.Grants, CreatedAt: t.CreatedAt, LastUsedAt: t.LastUsedAt}
	if t.ExpiresAt != nil {
		c.ExpiresAt = *t.ExpiresAt
	}
	return c
}
