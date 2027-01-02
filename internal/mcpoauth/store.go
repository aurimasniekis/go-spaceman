package mcpoauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aurimasniekis/go-x/auth/oauth"

	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// The authorization requests waiting for a decision are bounded, in all and for each user, so that one user can't take
// the room of the others. Only signed-in users create them.
const (
	maxPendingRequests = 1000
	maxPendingPerUser  = 20
)

// payload is the library's application payload of a grant. It is empty on purpose: what a connection may do is in the
// role grants of its api_tokens row, which every request checks, and a copy here could only differ from them.
type payload = struct{}

// txQuerier is a store transaction as the library sees it.
type txQuerier struct {
	*sql.Tx
	tx *store.Tx
}

func asQuerier(tx *store.Tx) txQuerier { return txQuerier{Tx: tx.SQL, tx: tx} }

// AfterCommit implements oauth.TxQuerier.
func (q txQuerier) AfterCommit(f func()) { q.tx.AfterCommit(f) }

// dbtx gives the typed queries the library's querier. They never prepare statements.
type dbtx struct{ oauth.Querier }

// PrepareContext implements db.DBTX.
func (dbtx) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errors.New("mcpoauth: prepared statements are not supported")
}

func queries(q oauth.Querier) *db.Queries { return db.New(dbtx{q}) }

// dbStore keeps the library's records in SpaceMan's database (migration 0105). Every write runs in one transaction of
// the store's writer; the Tx forms use the caller's.
//
// It leaves out oauth.GrantStore on purpose. With it a refresh may narrow an access token's scopes, which our
// authorization (role grants) would not enforce; without it the library refuses to narrow.
type dbStore struct {
	s *store.Store
	// endToken revokes the api_tokens row of a grant that the library revokes, in the same transaction, so that a
	// connection never outlives its grant.
	endToken func(ctx context.Context, tx *store.Tx, grantID string) error
}

var (
	_ oauth.TxStore[payload] = (*dbStore)(nil)
	_ oauth.RequestPurger    = (*dbStore)(nil)
)

// write runs fn in a transaction of its own.
func (st *dbStore) write(ctx context.Context, name string, fn func(q oauth.Querier) error) error {
	return st.s.W().TxNamed(ctx, "mcpoauth."+name, func(tx *store.Tx) error { return fn(asQuerier(tx)) })
}

func micros(t time.Time) int64 { return t.UnixMicro() }

func nullMicros(t time.Time) sql.NullInt64 {
	return sql.NullInt64{Int64: t.UnixMicro(), Valid: !t.IsZero()}
}

func at(us int64) time.Time { return time.UnixMicro(us).UTC() }

func nullAt(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return at(v.Int64)
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// scopeList splits stored scopes; none is nil.
func scopeList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Fields(s)
}

// missing maps "no row" to the library's ErrNotFound.
func missing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return oauth.ErrNotFound
	}
	return err
}

// found turns an update that changed no row into ErrNotFound.
func found(n int64, err error) error {
	if err == nil && n == 0 {
		return oauth.ErrNotFound
	}
	return err
}

// --- clients ---

func (st *dbStore) PutClient(ctx context.Context, c oauth.Client) error {
	return st.write(ctx, "put_client", func(q oauth.Querier) error { return st.PutClientTx(ctx, q, c) })
}

func (st *dbStore) PutClientTx(ctx context.Context, q oauth.Querier, c oauth.Client) error {
	uris, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	return queries(q).PutMCPOAuthClient(ctx, db.PutMCPOAuthClientParams{ID: c.ID, Name: c.Name, Uri: c.URI, RedirectUris: string(uris),
		Scopes: strings.Join(c.Scopes, " "), NoRefresh: flag(c.NoRefresh), CreatedAt: micros(c.CreatedAt), LastUsedAt: nullMicros(c.LastUsedAt),
		AuthMethod: c.AuthMethod, SecretDigest: c.SecretDigest, OldSecretDigest: c.OldSecretDigest, OldSecretExpiresAt: nullMicros(c.OldSecretExpiresAt)})
}

func (st *dbStore) Client(ctx context.Context, id string) (oauth.Client, error) {
	return getClient(ctx, st.s.R(), id)
}

func (st *dbStore) ClientTx(ctx context.Context, q oauth.Querier, id string) (oauth.Client, error) {
	return getClient(ctx, queries(q), id)
}

func getClient(ctx context.Context, q *db.Queries, id string) (oauth.Client, error) {
	r, err := q.GetMCPOAuthClient(ctx, id)
	if err != nil {
		return oauth.Client{}, missing(err)
	}
	c := oauth.Client{ID: r.ID, Name: r.Name, URI: r.Uri, CreatedAt: at(r.CreatedAt), NoRefresh: r.NoRefresh == 1, Scopes: scopeList(r.Scopes),
		LastUsedAt: nullAt(r.LastUsedAt), AuthMethod: r.AuthMethod, SecretDigest: r.SecretDigest, OldSecretDigest: r.OldSecretDigest,
		OldSecretExpiresAt: nullAt(r.OldSecretExpiresAt)}
	if err := json.Unmarshal([]byte(r.RedirectUris), &c.RedirectURIs); err != nil {
		return oauth.Client{}, err
	}
	return c, nil
}

func (st *dbStore) CountUnusedClients(ctx context.Context) (int, error) {
	n, err := st.s.R().CountUnusedMCPOAuthClients(ctx)
	return int(n), err
}

func (st *dbStore) CountUnusedClientsTx(ctx context.Context, q oauth.Querier) (int, error) {
	n, err := queries(q).CountUnusedMCPOAuthClients(ctx)
	return int(n), err
}

func (st *dbStore) EvictOldestUnused(ctx context.Context, n int) error {
	return st.write(ctx, "evict_clients", func(q oauth.Querier) error { return st.EvictOldestUnusedTx(ctx, q, n) })
}

func (st *dbStore) EvictOldestUnusedTx(ctx context.Context, q oauth.Querier, n int) error {
	return queries(q).EvictUnusedMCPOAuthClients(ctx, int64(max(n, 0)))
}

func (st *dbStore) RotateClientSecret(ctx context.Context, id string, digest []byte, oldExpiresAt time.Time) error {
	return st.write(ctx, "rotate_client_secret", func(q oauth.Querier) error { return st.RotateClientSecretTx(ctx, q, id, digest, oldExpiresAt) })
}

func (st *dbStore) RotateClientSecretTx(ctx context.Context, q oauth.Querier, id string, digest []byte, oldExpiresAt time.Time) error {
	return found(queries(q).RotateMCPOAuthClientSecret(ctx, db.RotateMCPOAuthClientSecretParams{OldExpiresAt: nullMicros(oldExpiresAt), Digest: digest, ID: id}))
}

func (st *dbStore) MarkClientUsed(ctx context.Context, id string, when time.Time) error {
	return st.write(ctx, "mark_client_used", func(q oauth.Querier) error { return st.MarkClientUsedTx(ctx, q, id, when) })
}

func (st *dbStore) MarkClientUsedTx(ctx context.Context, q oauth.Querier, id string, when time.Time) error {
	return found(queries(q).MarkMCPOAuthClientUsed(ctx, db.MarkMCPOAuthClientUsedParams{LastUsedAt: nullMicros(when), ID: id}))
}

// --- authorization requests ---

func (st *dbStore) PutRequest(ctx context.Context, digest []byte, r oauth.PendingRequest) error {
	full := false
	userID, _ := ctx.Value(opener{}).(string)
	err := st.s.W().TxNamed(ctx, "mcpoauth.put_request", func(tx *store.Tx) error {
		n, err := tx.Q.CountLiveMCPOAuthRequests(ctx, micros(r.CreatedAt))
		if err != nil {
			return err
		}
		var own int64
		if userID != "" {
			if own, err = tx.Q.CountUserMCPOAuthRequests(ctx, db.CountUserMCPOAuthRequestsParams{UserID: userID, Now: micros(r.CreatedAt)}); err != nil {
				return err
			}
		}
		if full = n >= maxPendingRequests || own >= maxPendingPerUser; full {
			return nil
		}
		return tx.Q.PutMCPOAuthRequest(ctx, db.PutMCPOAuthRequestParams{Digest: digest, ClientID: r.ClientID, ClientName: r.ClientName,
			ClientUri: r.ClientURI, ClientSource: string(r.ClientSource), NoRefresh: flag(r.NoRefresh), RedirectUri: r.RedirectURI, State: r.State,
			CodeChallenge: r.CodeChallenge, Scopes: strings.Join(r.Scopes, " "), Resource: r.Resource, CreatedAt: micros(r.CreatedAt),
			ExpiresAt: micros(r.ExpiresAt), UserID: userID})
	})
	if err == nil && full {
		return oauth.ErrStoreFull
	}
	return err
}

func (st *dbStore) Request(ctx context.Context, digest []byte) (oauth.PendingRequest, error) {
	return requestOf(st.s.R().GetMCPOAuthRequest(ctx, digest))
}

func (st *dbStore) RequestTx(ctx context.Context, q oauth.Querier, digest []byte) (oauth.PendingRequest, error) {
	return requestOf(queries(q).GetMCPOAuthRequest(ctx, digest))
}

func (st *dbStore) TakeRequest(ctx context.Context, digest []byte) (r oauth.PendingRequest, err error) {
	err = st.write(ctx, "take_request", func(q oauth.Querier) (err error) { r, err = st.TakeRequestTx(ctx, q, digest); return err })
	return r, err
}

func (st *dbStore) TakeRequestTx(ctx context.Context, q oauth.Querier, digest []byte) (oauth.PendingRequest, error) {
	return requestOf(queries(q).TakeMCPOAuthRequest(ctx, digest))
}

func requestOf(r db.McpOauthRequest, err error) (oauth.PendingRequest, error) {
	if err != nil {
		return oauth.PendingRequest{}, missing(err)
	}
	return oauth.PendingRequest{ClientID: r.ClientID, ClientName: r.ClientName, ClientURI: r.ClientUri, ClientSource: oauth.ClientSource(r.ClientSource),
		NoRefresh: r.NoRefresh == 1, RedirectURI: r.RedirectUri, State: r.State, CodeChallenge: r.CodeChallenge, Scopes: scopeList(r.Scopes),
		Resource: r.Resource, CreatedAt: at(r.CreatedAt), ExpiresAt: at(r.ExpiresAt)}, nil
}

// --- authorization codes ---

func (st *dbStore) PutCode(ctx context.Context, digest []byte, c oauth.CodeRecord) error {
	return st.write(ctx, "put_code", func(q oauth.Querier) error { return st.PutCodeTx(ctx, q, digest, c) })
}

func (st *dbStore) PutCodeTx(ctx context.Context, q oauth.Querier, digest []byte, c oauth.CodeRecord) error {
	return queries(q).PutMCPOAuthCode(ctx, db.PutMCPOAuthCodeParams{Digest: digest, GrantID: c.GrantID, ClientID: c.ClientID, RedirectUri: c.RedirectURI,
		CodeChallenge: c.CodeChallenge, CreatedAt: micros(c.CreatedAt), ExpiresAt: micros(c.ExpiresAt), UsedAt: nullMicros(c.UsedAt)})
}

func (st *dbStore) Code(ctx context.Context, digest []byte) (oauth.CodeRecord, error) {
	return codeOf(st.s.R().GetMCPOAuthCode(ctx, digest))
}

func (st *dbStore) CodeTx(ctx context.Context, q oauth.Querier, digest []byte) (oauth.CodeRecord, error) {
	return codeOf(queries(q).GetMCPOAuthCode(ctx, digest))
}

func (st *dbStore) TakeCode(ctx context.Context, digest []byte, when time.Time) (c oauth.CodeRecord, err error) {
	err = st.write(ctx, "take_code", func(q oauth.Querier) (err error) { c, err = st.TakeCodeTx(ctx, q, digest, when); return err })
	return c, err
}

// TakeCodeTx is atomic because write transactions run one at a time.
func (st *dbStore) TakeCodeTx(ctx context.Context, q oauth.Querier, digest []byte, when time.Time) (oauth.CodeRecord, error) {
	before, err := codeOf(queries(q).GetMCPOAuthCode(ctx, digest))
	if err != nil {
		return oauth.CodeRecord{}, err
	}
	return before, queries(q).UseMCPOAuthCode(ctx, db.UseMCPOAuthCodeParams{UsedAt: nullMicros(when), Digest: digest})
}

func codeOf(r db.McpOauthCode, err error) (oauth.CodeRecord, error) {
	if err != nil {
		return oauth.CodeRecord{}, missing(err)
	}
	return oauth.CodeRecord{GrantID: r.GrantID, ClientID: r.ClientID, RedirectURI: r.RedirectUri, CodeChallenge: r.CodeChallenge,
		CreatedAt: at(r.CreatedAt), ExpiresAt: at(r.ExpiresAt), UsedAt: nullAt(r.UsedAt)}, nil
}

// --- grants ---

func (st *dbStore) PutGrant(ctx context.Context, g oauth.Grant[payload]) error {
	return st.write(ctx, "put_grant", func(q oauth.Querier) error { return st.PutGrantTx(ctx, q, g) })
}

func (st *dbStore) PutGrantTx(ctx context.Context, q oauth.Querier, g oauth.Grant[payload]) error {
	return queries(q).PutMCPOAuthGrant(ctx, db.PutMCPOAuthGrantParams{ID: g.ID, ClientID: g.ClientID, ClientName: g.ClientName, UserID: g.UserID,
		Resource: g.Resource, Scopes: strings.Join(g.Scopes, " "), NoRefresh: flag(g.NoRefresh), CreatedAt: micros(g.CreatedAt),
		ExpiresAt: nullMicros(g.ExpiresAt), RevokedAt: nullMicros(g.RevokedAt)})
}

func (st *dbStore) Grant(ctx context.Context, id string) (oauth.Grant[payload], error) {
	r, err := st.s.R().GetMCPOAuthGrant(ctx, id)
	return grantOf(r), missing(err)
}

func (st *dbStore) GrantTx(ctx context.Context, q oauth.Querier, id string) (oauth.Grant[payload], error) {
	r, err := queries(q).GetMCPOAuthGrant(ctx, id)
	return grantOf(r), missing(err)
}

func grantOf(r db.McpOauthGrant) oauth.Grant[payload] {
	if r.ID == "" {
		return oauth.Grant[payload]{}
	}
	return oauth.Grant[payload]{ID: r.ID, ClientID: r.ClientID, ClientName: r.ClientName, UserID: r.UserID, Resource: r.Resource,
		Scopes: scopeList(r.Scopes), NoRefresh: r.NoRefresh == 1, CreatedAt: at(r.CreatedAt), ExpiresAt: nullAt(r.ExpiresAt),
		RevokedAt: nullAt(r.RevokedAt)}
}

func grantsOf(rows []db.McpOauthGrant, err error) ([]oauth.Grant[payload], error) {
	if err != nil {
		return nil, err
	}
	out := make([]oauth.Grant[payload], len(rows))
	for i, r := range rows {
		out[i] = grantOf(r)
	}
	return out, nil
}

func (st *dbStore) RevokeGrant(ctx context.Context, id string, when time.Time) error {
	return st.write(ctx, "revoke_grant", func(q oauth.Querier) error { return st.RevokeGrantTx(ctx, q, id, when) })
}

// RevokeGrantTx revokes the grant and, in the same transaction, the api_tokens row it belongs to.
func (st *dbStore) RevokeGrantTx(ctx context.Context, q oauth.Querier, id string, when time.Time) error {
	if _, err := queries(q).GetMCPOAuthGrant(ctx, id); err != nil {
		return missing(err)
	}
	n, err := queries(q).RevokeMCPOAuthGrant(ctx, db.RevokeMCPOAuthGrantParams{RevokedAt: nullMicros(when), ID: id})
	if err != nil || n == 0 || st.endToken == nil {
		return err
	}
	own, ok := q.(txQuerier)
	if !ok {
		return fmt.Errorf("mcpoauth: unexpected querier %T", q)
	}
	return st.endToken(ctx, own.tx, id)
}

func (st *dbStore) ListGrants(ctx context.Context, userID string) ([]oauth.Grant[payload], error) {
	return grantsOf(st.s.R().ListUnrevokedMCPOAuthGrants(ctx, userID))
}

// --- tokens ---

func (st *dbStore) PutToken(ctx context.Context, digest []byte, t oauth.TokenRecord) error {
	return st.write(ctx, "put_token", func(q oauth.Querier) error { return st.PutTokenTx(ctx, q, digest, t) })
}

func (st *dbStore) PutTokenTx(ctx context.Context, q oauth.Querier, digest []byte, t oauth.TokenRecord) error {
	return queries(q).PutMCPOAuthToken(ctx, db.PutMCPOAuthTokenParams{Digest: digest, ID: t.ID, Kind: string(t.Kind), GrantID: t.GrantID,
		CreatedAt: micros(t.CreatedAt), ExpiresAt: micros(t.ExpiresAt), UsedAt: nullMicros(t.UsedAt)})
}

func (st *dbStore) TokenByDigest(ctx context.Context, digest []byte) (oauth.TokenRecord, error) {
	return tokenOf(st.s.R().GetMCPOAuthToken(ctx, digest))
}

func (st *dbStore) TokenByDigestTx(ctx context.Context, q oauth.Querier, digest []byte) (oauth.TokenRecord, error) {
	return tokenOf(queries(q).GetMCPOAuthToken(ctx, digest))
}

func tokenOf(r db.McpOauthToken, err error) (oauth.TokenRecord, error) {
	if err != nil {
		return oauth.TokenRecord{}, missing(err)
	}
	return oauth.TokenRecord{ID: r.ID, Kind: oauth.TokenKind(r.Kind), GrantID: r.GrantID, CreatedAt: at(r.CreatedAt), ExpiresAt: at(r.ExpiresAt),
		UsedAt: nullAt(r.UsedAt)}, nil
}

func (st *dbStore) MarkRefreshUsed(ctx context.Context, id string, when time.Time) (first bool, err error) {
	err = st.write(ctx, "use_refresh", func(q oauth.Querier) (err error) { first, err = st.MarkRefreshUsedTx(ctx, q, id, when); return err })
	return first, err
}

func (st *dbStore) MarkRefreshUsedTx(ctx context.Context, q oauth.Querier, id string, when time.Time) (bool, error) {
	n, err := queries(q).UseMCPOAuthRefreshToken(ctx, db.UseMCPOAuthRefreshTokenParams{UsedAt: nullMicros(when), ID: id})
	if err != nil || n == 1 {
		return n == 1, err
	}
	known, err := queries(q).CountMCPOAuthTokensByID(ctx, id)
	if err == nil && known == 0 {
		err = oauth.ErrNotFound
	}
	return false, err
}

// --- clean-up ---

func (st *dbStore) PurgeRequests(ctx context.Context, before time.Time) error {
	return st.s.W().TxNamed(ctx, "mcpoauth.purge_requests", func(tx *store.Tx) error { return tx.Q.PurgeMCPOAuthRequests(ctx, micros(before)) })
}

func (st *dbStore) Purge(ctx context.Context, before time.Time) error {
	b := micros(before)
	return st.s.W().TxNamed(ctx, "mcpoauth.purge", func(tx *store.Tx) error {
		if err := tx.Q.PurgeMCPOAuthRequests(ctx, b); err != nil {
			return err
		}
		if err := tx.Q.PurgeMCPOAuthCodes(ctx, b); err != nil {
			return err
		}
		if err := tx.Q.PurgeMCPOAuthTokens(ctx, b); err != nil {
			return err
		}
		return tx.Q.PurgeMCPOAuthGrants(ctx, nullMicros(before))
	})
}
