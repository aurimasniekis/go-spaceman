package auth

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Connections of MCP clients made with OAuth (ADR-0135). A connection is an api_tokens row with ordinary role grants,
// marked by its client, so authorization, approvals, the audit and revocation treat it like any API token of its user. It
// has no secret of its own, and only MCPConnectionPrincipal makes a principal of it, for the MCP endpoint: every other
// way to use a token refuses the row.

// MCPConnectionInput is a connection its user approved.
type MCPConnectionInput struct {
	// ID is the connection's token ID, which is also the ID of its OAuth grant.
	ID string
	// ClientID and Name describe the client. The client chose its name.
	ClientID, Name string
	// Grants come from ValidMCPConnectionGrants.
	Grants []TokenGrantInput
	TTL    time.Duration
}

// ValidMCPConnectionGrants checks what a connection may be given and returns it in canonical form: viewer or operator,
// each in one space, optionally narrowed like an API token's grant. Never an administrator, never every space. write
// reports whether any grant is more than viewer.
func ValidMCPConnectionGrants(scope []TokenGrantInput) (grants []TokenGrantInput, write bool, err error) {
	if grants, err = validTokenGrants(scope); err != nil {
		return nil, false, err
	}
	v := &apperr.Validation{}
	if len(grants) == 0 {
		v.Add("grants", "at least one grant is required")
	}
	for i, g := range grants {
		if g.Role != authz.RoleViewer && g.Role != authz.RoleOperator {
			v.Add("grants", "entry %d: an MCP connection can only be viewer or operator", i)
		}
		if g.Domain == authz.Global {
			v.Add("grants", "entry %d: an MCP connection needs a space, not \"*\"", i)
		}
		write = write || g.Role != authz.RoleViewer
	}
	return grants, write, v.Err()
}

// CreateMCPConnectionTx stores the connection the signed-in user approved. Its grants must be within the user's own, as
// they are now, like those of an API token.
func (svc *Service) CreateMCPConnectionTx(ctx context.Context, tx *store.Tx, p *Principal, in MCPConnectionInput) error {
	if !p.WebSession() {
		return apperr.New(apperr.CodeForbidden, "only a person signed in to the web UI can connect an MCP client")
	}
	if in.ID == "" || in.ClientID == "" {
		return apperr.New(apperr.CodeInvalid, "an MCP connection needs an ID and a client")
	}
	grants, _, err := ValidMCPConnectionGrants(in.Grants)
	if err != nil {
		return err
	}
	if err := tokenGrantsCovered(ctx, tx, p, grants); err != nil {
		return err
	}
	// The row needs a MAC. This one is of a value nobody knows, as for internal tokens.
	random, err := randomToken()
	if err != nil {
		return err
	}
	mac, err := svc.tokenMAC("mcp_connection|" + random)
	if err != nil {
		return err
	}
	actor := audit.Actor{Type: audit.ActorUser, ID: p.User.ID}
	if err := tx.Q.InsertAPIToken(ctx, db.InsertAPITokenParams{ID: in.ID, Name: in.Name, UserID: p.User.ID, Mac: mac, CreatedAt: tx.NowMicros(),
		ExpiresAt: tx.Now.Add(in.TTL).UnixMicro(), McpClientID: in.ClientID}); err != nil {
		return err
	}
	if err := svc.insertGrantRows(ctx, tx, TokenSubject(in.ID), grants, "token", actor); err != nil {
		return err
	}
	_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "mcp_connection.created", Target: audit.Target{Type: "api_token", ID: in.ID},
		Details: map[string]any{"client_id": in.ClientID, "name": in.Name, "grants": grants, "expires_in": in.TTL.String()}})
	return err
}

// MCPConnectionPrincipal is the principal of a connection whose access token was accepted, or ErrUnauthorized when the
// connection can't be used now: ended, expired, or its user disabled. Only the MCP endpoint's authentication calls it.
func (svc *Service) MCPConnectionPrincipal(ctx context.Context, id, ip string) (*Principal, error) {
	gen := svc.rev.gen.Load()
	row, err := svc.s.R().GetAPIToken(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	if row.McpClientID == "" {
		return nil, ErrUnauthorized
	}
	p, err := svc.rowPrincipal(ctx, row, gen)
	if err != nil {
		return nil, err
	}
	p.MCPClientID = row.McpClientID
	svc.touchAPIToken(ctx, row, p.AuthAt, ip)
	return p, nil
}

// ListMCPConnections returns the user's connections that can still be used, newest first.
func (svc *Service) ListMCPConnections(ctx context.Context, userID string) ([]*APIToken, error) {
	rows, err := svc.s.R().ListMCPConnectionsByUser(ctx, db.ListMCPConnectionsByUserParams{UserID: userID, Now: svc.opts.Clock.Now().UnixMicro()})
	if err != nil {
		return nil, err
	}
	return svc.tokensWithGrants(ctx, rows)
}

// endEmptyConnections ends the connections among ids that have no grants left (their last space was purged).
func (svc *Service) endEmptyConnections(ctx context.Context, tx *store.Tx, ids []string) error {
	for _, id := range ids {
		left, err := tx.Q.ListRoleGrantsBySubject(ctx, TokenSubject(id))
		if err != nil {
			return err
		}
		if len(left) > 0 {
			continue
		}
		if err := svc.RevokeAPITokenTx(ctx, tx, audit.System, id); err != nil {
			return err
		}
	}
	return nil
}
